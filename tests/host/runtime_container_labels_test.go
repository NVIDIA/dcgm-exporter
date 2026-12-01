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

package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const runtimeLabelContainerName = "dcgm-e2e-runtime-label"

// runStartWithRuntimeContainerLabels verifies container-label CLI wiring against a Docker-compatible socket.
func runStartWithRuntimeContainerLabels(t testing.TB) {
	if testing.Short() {
		t.Skip("skipping test in short mode.")
	}

	state := &fakeDockerRuntimeState{}
	socketPath := filepath.Join(t.TempDir(), "docker.sock")
	_, stop, err := serveControlledFakeDockerRuntime(socketPath, state)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stop()) })
	port := getRandomAvailablePort(t)
	metricsURL := fmt.Sprintf("http://localhost:%d/metrics", port)
	process, _ := startExporterWithSeparateDCGMHome(
		t,
		filepath.Dir(socketPath),
		metricsURL,
		nil,
		"--collectors", defaultCollectorsFile(t),
		"--address", fmt.Sprintf(":%d", port),
		"--container-labels",
		"--container-runtime-socket", filepath.Base(socketPath),
	)

	require.Eventually(t, func() bool {
		if err := process.running(); err != nil {
			t.Log(err)
			return false
		}
		metricsResp, statusCode, err := fetchRaw(metricsURL)
		return err == nil && statusCode == http.StatusOK && gpuMetricContainsLabelValue(t, metricsResp, "container", runtimeLabelContainerName)
	}, 60*time.Second, 500*time.Millisecond, "expected a GPU metric with container=%q", runtimeLabelContainerName)

	state.unavailable.Store(true)
	require.Eventually(t, func() bool {
		body, status, err := fetchRaw(metricsURL)
		if err != nil || status != http.StatusOK {
			return false
		}
		found, err := seriesHaveLabel(body, containerLabel, "")
		return err == nil && !found && strings.Contains(body, enrichmentFamily+"{")
	}, 10*time.Second, 100*time.Millisecond, "expired container labels must disappear while GPU metrics continue")
	require.NoError(t, process.running(), "expiry must keep the same exporter process running")

	state.recovered.Store(true)
	state.unavailable.Store(false)
	requireEventuallyLabeled(t, metricsURL, containerLabel, runtimeLabelContainerName+"-recovered")
	body, status, err := fetchRaw(metricsURL)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)
	found, err := seriesHaveLabel(body, containerLabel, runtimeLabelContainerName)
	require.NoError(t, err)
	require.False(t, found, "recovery must replace the old container labels")
	require.NoError(t, process.running(), "recovery must keep the same exporter process running")
}

// startFakeDockerRuntime serves the runtime API endpoints used by container label
// discovery. It returns the socket path and a count of the requests it has served.
func startFakeDockerRuntime(t testing.TB) (string, *atomic.Int64) {
	t.Helper()
	socketPath := filepath.Join(t.TempDir(), "docker.sock")
	requests, stop, err := serveFakeDockerRuntime(socketPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stop()) })
	return socketPath, requests
}

// serveFakeDockerRuntime listens on socketPath and serves the runtime API
// endpoints used by container label discovery. It returns a count of the
// requests served and a function that stops the server. It does not touch a
// test, so a goroutine can start the socket late.
func serveFakeDockerRuntime(socketPath string) (*atomic.Int64, func() error, error) {
	return serveControlledFakeDockerRuntime(socketPath, nil)
}

// fakeDockerRuntimeState controls a runtime outage and a changed container after recovery.
type fakeDockerRuntimeState struct {
	unavailable atomic.Bool
	recovered   atomic.Bool
}

// serveControlledFakeDockerRuntime serves the runtime socket fixture. Callers
// must call the returned stop function; nil state disables outage control.
func serveControlledFakeDockerRuntime(socketPath string, state *fakeDockerRuntimeState) (*atomic.Int64, func() error, error) {
	const containerID = "0123456789abcdef"
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, nil, err
	}

	containerName := func() string {
		if state != nil && state.recovered.Load() {
			return runtimeLabelContainerName + "-recovered"
		}
		return runtimeLabelContainerName
	}

	var requests atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `[{"Id":%q,"Names":["/%s"]}]`, containerID, containerName())
	})
	mux.HandleFunc("/containers/"+containerID+"/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"Id":%q,"Name":"/%s","HostConfig":{"DeviceRequests":[{"Driver":"nvidia","Count":-1,"Capabilities":[["gpu"]]}]}}`, containerID, containerName())
	})

	counted := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if state != nil && state.unavailable.Load() {
			http.Error(w, "runtime unavailable", http.StatusServiceUnavailable)
			return
		}
		mux.ServeHTTP(w, r)
	})
	server := &http.Server{Handler: counted, ReadHeaderTimeout: time.Second}
	done := make(chan error, 1)
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			done <- err
		}
		close(done)
	}()

	stop := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		_ = listener.Close()
		return <-done
	}
	return &requests, stop, nil
}

// gpuMetricContainsLabelValue reports whether a GPU metric family has one label value.
func gpuMetricContainsLabelValue(t testing.TB, metricsResp string, labelName string, labelValue string) bool {
	t.Helper()

	families, err := parseMetricFamilies(metricsResp)
	require.NoError(t, err)
	for name, family := range families {
		if !strings.HasPrefix(name, "DCGM_FI_DEV_") {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == labelName && label.GetValue() == labelValue {
					return true
				}
			}
		}
	}
	return false
}
