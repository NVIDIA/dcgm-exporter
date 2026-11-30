/*
 * Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package k8s

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/NVIDIA/dcgm-exporter/tests/internal/metriccontract"
)

// exporterRecoveryError accepts an unchanged running container or a verified error restart.
// The pod must keep its identity and the same scrape must match all expected DCGM series.
func exporterRecoveryError(before, after *corev1.Pod, metrics []byte, want metriccontract.TopologySnapshot) error {
	if err := exporterContainerRecoveryError(before, after); err != nil {
		return err
	}
	return metriccontract.CompareTopology(want, metrics)
}

// recoveryBaselineProfilingError requires configured profiling families with native support.
func recoveryBaselineProfilingError(metrics []byte, rows []metriccontract.DefaultCounterRow, support metriccontract.FieldSupport) error {
	topology, err := metriccontract.SnapshotTopology(metrics)
	if err != nil {
		return err
	}

	isType := func(series string) bool { return strings.HasPrefix(series, "type=") }
	want := slices.DeleteFunc(slices.Clone(topology["DCGM_FI_DEV_GPU_ENERGY_JOULES_TOTAL"]), isType)
	if len(want) == 0 {
		return fmt.Errorf("recovery baseline has no physical energy series")
	}

	var expected int
	var incomplete []string
	for _, row := range rows {
		status, _ := support.Classify(row.Name)
		if !strings.HasPrefix(row.Name, "DCGM_FI_PROF_") || (status == metriccontract.FieldUnsupported && topology[row.Name] == nil) {
			continue
		}

		expected++
		got := slices.DeleteFunc(slices.Clone(topology[row.Name]), isType)
		if !slices.Equal(want, got) {
			incomplete = append(incomplete, fmt.Sprintf("%s: want energy-matched series %v, got %v", row.Name, want, got))
		}
	}

	if expected == 0 {
		return fmt.Errorf("recovery baseline has no required profiling families")
	}
	if len(incomplete) != 0 {
		return fmt.Errorf("profiling baseline is not warm:\n%s", strings.Join(incomplete, "\n"))
	}

	return nil
}

// readRecoveryMetrics sends one direct request over the exporter port-forward.
func readRecoveryMetrics(ctx context.Context, address string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/metrics", nil)
	if err != nil {
		return nil, err
	}

	// The zero-value transport bypasses environment proxies. Each scrape uses a fresh connection.
	client := http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return nil, recoveryMetricsHTTPError{status: response.StatusCode}
	}

	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, recoveryMetricsBodyError{err: err}
	}
	return body, nil
}

// recoveryMetricsHTTPError records a response from the exporter rather than a dead tunnel.
type recoveryMetricsHTTPError struct {
	status int
}

// Error describes the exporter response.
func (e recoveryMetricsHTTPError) Error() string {
	return fmt.Sprintf("metrics returned HTTP %d", e.status)
}

// recoveryMetricsBodyError records an incomplete response after HTTP 200.
type recoveryMetricsBodyError struct {
	err error
}

// Error describes the body read failure.
func (e recoveryMetricsBodyError) Error() string {
	return fmt.Sprintf("read metrics after HTTP 200: %v", e.err)
}

// Unwrap returns the underlying body read error.
func (e recoveryMetricsBodyError) Unwrap() error {
	return e.err
}

// recoveryScrape opens a fresh tunnel for one request and closes it on every path.
// Opening the tunnel must not send any exporter HTTP requests.
func recoveryScrape(ctx context.Context, open func(context.Context) (string, error), read func(context.Context, string) ([]byte, error)) ([]byte, error) {
	operationCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	address, err := open(operationCtx)
	if err != nil {
		return nil, fmt.Errorf("open exporter tunnel: %w", err)
	}

	return read(operationCtx, address)
}

// recoveryHostengineUnchanged verifies that the slice-only control kept the same ready DCGM process.
func recoveryHostengineUnchanged(before, after *corev1.Pod) error {
	if before == nil || after == nil || before.UID == "" || before.UID != after.UID ||
		len(before.Status.ContainerStatuses) != 1 || len(after.Status.ContainerStatuses) != 1 {
		return fmt.Errorf("hostengine pod identity or container status changed")
	}

	old, current := before.Status.ContainerStatuses[0], after.Status.ContainerStatuses[0]
	if old.ContainerID == "" || old.ContainerID != current.ContainerID || old.RestartCount != current.RestartCount ||
		old.State.Running == nil || current.State.Running == nil ||
		!old.State.Running.StartedAt.Equal(&current.State.Running.StartedAt) || !current.Ready {
		return fmt.Errorf("hostengine restarted or is unready in the slice-only control")
	}

	return nil
}

// exporterContainerRecoveryError verifies a ready running container or a recorded non-zero-exit restart.
func exporterContainerRecoveryError(before, after *corev1.Pod) error {
	if before == nil || after == nil || before.UID == "" || before.UID != after.UID {
		return fmt.Errorf("exporter pod identity changed or is missing")
	}
	if len(before.Status.ContainerStatuses) != 1 || len(after.Status.ContainerStatuses) != 1 {
		return fmt.Errorf("recovery needs exactly one exporter container")
	}
	old, current := before.Status.ContainerStatuses[0], after.Status.ContainerStatuses[0]
	if old.Name != current.Name || old.ContainerID == "" || current.ContainerID == "" ||
		old.State.Running == nil || current.State.Running == nil || !current.Ready {
		return fmt.Errorf("exporter container identity or ready running state is missing")
	}
	if current.RestartCount == old.RestartCount {
		if current.ContainerID != old.ContainerID || !current.State.Running.StartedAt.Equal(&old.State.Running.StartedAt) {
			return fmt.Errorf("container changed without a recorded restart")
		}
	} else {
		terminated := current.LastTerminationState.Terminated
		if current.RestartCount < old.RestartCount || current.ContainerID == old.ContainerID ||
			terminated == nil || terminated.ExitCode == 0 ||
			!current.State.Running.StartedAt.After(old.State.Running.StartedAt.Time) {
			return fmt.Errorf("exporter restart lacks a non-zero exit and a new running container")
		}
	}
	return nil
}

// freshRecoveryClusterError rejects direct or external runs without the CLI's fresh-cluster evidence.
func freshRecoveryClusterError(owned, fresh bool) error {
	if !owned || !fresh {
		return fmt.Errorf("DRA first-scrape recovery requires a fresh E2E-owned local k3d cluster prepared by the e2e CLI")
	}
	return nil
}

// renderLongRunningDRAWorkloadManifestForIdentity keeps the claimed device alive through recovery and exits promptly on TERM.
func renderLongRunningDRAWorkloadManifestForIdentity(namespace, image string, nodeSelector map[string]string, runID, podName, containerName string) string {
	return renderDRAWorkloadManifest(namespace, image, nodeSelector, runID, podName, containerName, longRunningDRAWorkloadProcess())
}

// longRunningDRAWorkloadProcess keeps the claimed device active and exits promptly on TERM.
func longRunningDRAWorkloadProcess() draWorkloadProcess {
	return draWorkloadProcess{command: "nvidia-smi || exit $?; trap 'exit 0' TERM; sleep 600 & wait", graceSeconds: 5}
}

// recoveryWorkloadRunningError rejects expired, unready or replaced workloads before the first metrics request.
func recoveryWorkloadRunningError(before, after *corev1.Pod) error {
	if before == nil || after == nil || before.UID == "" || after.UID != before.UID || after.Name != before.Name || after.Namespace != before.Namespace {
		return fmt.Errorf("recovery workload identity changed or is missing")
	}

	if after.DeletionTimestamp != nil || after.Status.Phase != corev1.PodRunning || len(after.Status.ContainerStatuses) != 1 {
		return fmt.Errorf("recovery workload %s/%s is not running before first scrape: phase=%s", after.Namespace, after.Name, after.Status.Phase)
	}

	current := after.Status.ContainerStatuses[0]
	if len(before.Spec.Containers) != 1 || current.Name != before.Spec.Containers[0].Name || !current.Ready || current.State.Running == nil {
		return fmt.Errorf("recovery workload %s/%s has no ready running container before first scrape", after.Namespace, after.Name)
	}

	return nil
}
