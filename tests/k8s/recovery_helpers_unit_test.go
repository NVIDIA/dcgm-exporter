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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/NVIDIA/dcgm-exporter/tests/internal/dcgmprobe"
	"github.com/NVIDIA/dcgm-exporter/tests/internal/metriccontract"
)

// recoveryPod builds a ready exporter pod with a stable container identity.
func recoveryPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{UID: "pod-uid", Name: "exporter", Namespace: "e2e"},
		Spec:       corev1.PodSpec{NodeName: "node-a"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "exporter", ContainerID: "container-old", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(time.Unix(10, 0))}}}}},
	}
}

// TestExporterRecoveryOutcome requires complete output and an attributable container lifecycle.
func TestExporterRecoveryOutcome(t *testing.T) {
	metrics := []byte("DCGM_FI_TEST{UUID=\"GPU-a\",dra_claim_name=\"claim-a\"} 1\n")
	want, err := metriccontract.SnapshotTopology(metrics)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		edit func(*corev1.Pod)
		text []byte
		ok   bool
	}{
		{name: "in place", ok: true},
		{name: "error restart", edit: markErrorRestart, ok: true},
		{name: "pod replaced", edit: func(p *corev1.Pod) { p.UID = "new" }},
		{name: "not ready", edit: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].Ready = false }},
		{name: "empty 200", text: []byte{}},
		{name: "partial 200", text: []byte("DCGM_FI_OTHER 1\n")},
		{name: "stale claim", text: []byte("DCGM_FI_TEST{UUID=\"GPU-a\",dra_claim_name=\"old\"} 1\n")},
		{name: "container silently changed", edit: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].ContainerID = "new" }},
		{name: "successful exit", edit: func(p *corev1.Pod) {
			markErrorRestart(p)
			p.Status.ContainerStatuses[0].LastTerminationState.Terminated.ExitCode = 0
		}},
		{name: "no exit evidence", edit: func(p *corev1.Pod) {
			markErrorRestart(p)
			p.Status.ContainerStatuses[0].LastTerminationState.Terminated = nil
		}},
		{name: "restart count reset", edit: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].RestartCount = -1 }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before, after := recoveryPod(), recoveryPod()
			if tt.edit != nil {
				tt.edit(after)
			}
			text := metrics
			if tt.text != nil {
				text = tt.text
			}
			err := exporterRecoveryError(before, after, text, want)
			if (err == nil) != tt.ok {
				t.Fatalf("recovery=%v, want success %v", err, tt.ok)
			}
		})
	}
}

// TestRecoveryBaselineProfilingWarmup rejects cold or partial profiling before
// fault injection, including missing monitoring or workload-attributed series.
func TestRecoveryBaselineProfilingWarmup(t *testing.T) {
	const energyName = "DCGM_FI_DEV_GPU_ENERGY_JOULES_TOTAL"
	const dramName = "DCGM_FI_PROF_DRAM_UTIL_RATIO"
	const grName = "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO"
	const energy = `# TYPE DCGM_FI_DEV_GPU_ENERGY_JOULES_TOTAL counter
DCGM_FI_DEV_GPU_ENERGY_JOULES_TOTAL{gpu="0",UUID="GPU-a",pod="workload",dra_claim_name="workload-claim"} 10
DCGM_FI_DEV_GPU_ENERGY_JOULES_TOTAL{gpu="0",UUID="GPU-a",pod="monitor",dra_claim_name="admin-claim"} 10
DCGM_FI_DEV_GPU_ENERGY_JOULES_TOTAL{gpu="1",UUID="GPU-b",pod="monitor",dra_claim_name="admin-other"} 20
`
	dram := strings.ReplaceAll(strings.ReplaceAll(energy, energyName, dramName), " counter", " gauge")
	gr := strings.ReplaceAll(dram, dramName, grName)
	cold := energy + gr + "# HELP " + dramName + " Memory utilization.\n# TYPE " + dramName + " gauge\n"

	// A cold scrape is syntactically valid, so snapshot capture alone cannot admit it.
	if _, err := metriccontract.SnapshotTopology([]byte(cold)); err != nil {
		t.Fatalf("cold fixture must reproduce a valid early scrape: %v", err)
	}

	for _, tc := range []struct {
		name string
		text string
		want string
	}{
		{name: "warm", text: energy + gr + dram},
		{name: "declared but no samples", text: cold, want: dramName},
		{name: "second GPU still cold", text: energy + gr + strings.ReplaceAll(dram, `DCGM_FI_PROF_DRAM_UTIL_RATIO{gpu="1",UUID="GPU-b",pod="monitor",dra_claim_name="admin-other"} 20`+"\n", ""), want: dramName},
		{name: "missing monitoring copy", text: energy + gr + strings.ReplaceAll(dram, `DCGM_FI_PROF_DRAM_UTIL_RATIO{gpu="0",UUID="GPU-a",pod="monitor",dra_claim_name="admin-claim"} 10`+"\n", ""), want: dramName},
		{name: "wrong workload attribution", text: energy + gr + strings.ReplaceAll(dram, `pod="workload"`, `pod="stale-workload"`), want: dramName},
		{name: "families omitted entirely", text: energy, want: dramName},
		{name: "cold family omitted without headers", text: energy + gr, want: dramName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := recoveryBaselineProfilingError([]byte(tc.text), []metriccontract.DefaultCounterRow{{Name: dramName}, {Name: grName}}, metriccontract.FieldSupport{})
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("baseline error = %v, want diagnostic naming %s", err, tc.want)
			}
		})
	}
}

// markErrorRestart gives a fixture a new container after a non-zero exit.
func markErrorRestart(p *corev1.Pod) {
	c := &p.Status.ContainerStatuses[0]
	c.ContainerID = "container-new"
	c.RestartCount = 1
	c.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1}
	c.State.Running.StartedAt = metav1.NewTime(time.Unix(20, 0))
}

// TestReplacementOwnedPodSelection rejects unrelated nodes, controllers, deleted and ambiguous pods.
func TestReplacementOwnedPodSelection(t *testing.T) {
	old := recoveryPod()
	old.Spec.Containers = []corev1.Container{{Name: "exporter"}}
	old.OwnerReferences = []metav1.OwnerReference{{UID: "controller", Controller: ptr.To(true)}}
	replacement := old.DeepCopy()
	replacement.UID = "replacement"
	for _, tt := range []struct {
		name  string
		edit  func(*corev1.Pod)
		extra bool
		ok    bool
	}{
		{name: "same controller and node", ok: true},
		{name: "other node", edit: func(p *corev1.Pod) { p.Spec.NodeName = "node-b" }},
		{name: "other namespace", edit: func(p *corev1.Pod) { p.Namespace = "other" }},
		{name: "other controller", edit: func(p *corev1.Pod) { p.OwnerReferences[0].UID = "other" }},
		{name: "original pod", edit: func(p *corev1.Pod) { p.UID = old.UID }},
		{name: "unowned", edit: func(p *corev1.Pod) { p.OwnerReferences = nil }},
		{name: "deleting", edit: func(p *corev1.Pod) { now := metav1.Now(); p.DeletionTimestamp = &now }},
		{name: "pending", edit: func(p *corev1.Pod) { p.Status.Phase = corev1.PodPending }},
		{name: "ambiguous", extra: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := replacement.DeepCopy()
			if tt.edit != nil {
				tt.edit(p)
			}
			pods := []corev1.Pod{*old, *p}
			if tt.extra {
				extra := replacement.DeepCopy()
				extra.UID = "another"
				pods = append(pods, *extra)
			}
			got, err := replacementOwnedPod(pods, *old)
			if (err == nil) != tt.ok {
				t.Fatalf("replacement=%v,error=%v", got, err)
			}
		})
	}
}

// gpuSlice builds one node's single-slice regular GPU pool.
func gpuSlice(name, node string) resourcev1.ResourceSlice {
	return resourcev1.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name)}, Spec: resourcev1.ResourceSliceSpec{
		Driver: "gpu.nvidia.com", NodeName: ptr.To(node), Pool: resourcev1.ResourcePool{Name: "pool", Generation: 1, ResourceSliceCount: 1},
		Devices: []resourcev1.Device{{Name: "gpu-0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"type": {StringValue: ptr.To("gpu")}}}},
	}}
}

// TestNodeGPUSliceSelection limits deletion to the complete allocated GPU pool.
func TestNodeGPUSliceSelection(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*resourcev1.ResourceSlice)
		ok   bool
	}{
		{name: "GPU pool", ok: true},
		{name: "other node", edit: func(s *resourcev1.ResourceSlice) { s.Spec.NodeName = ptr.To("other") }},
		{name: "no node", edit: func(s *resourcev1.ResourceSlice) { s.Spec.NodeName = nil }},
		{name: "other driver", edit: func(s *resourcev1.ResourceSlice) { s.Spec.Driver = "other" }},
		{name: "other pool", edit: func(s *resourcev1.ResourceSlice) { s.Spec.Pool.Name = "other" }},
		{name: "no GPU", edit: func(s *resourcev1.ResourceSlice) { s.Spec.Devices[0].Attributes = nil }},
		{name: "partial pool", edit: func(s *resourcev1.ResourceSlice) { s.Spec.Pool.ResourceSliceCount = 2 }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := gpuSlice("slice", "node-a")
			if tt.edit != nil {
				tt.edit(&s)
			}
			got, err := nodeGPUSlices([]resourcev1.ResourceSlice{s, gpuSlice("unrelated", "node-b")}, "node-a", "gpu.nvidia.com", "pool")
			if (err == nil) != tt.ok {
				t.Fatalf("selected=%v,error=%v", got, err)
			}
			if tt.ok && (len(got) != 1 || got[0].Name != "slice") {
				t.Fatalf("wrong selection: %v", got)
			}
		})
	}

	assertNodeGPUSlicePoolCases(t)
	assertGPUSlicesRecreated(t)
}

// assertNodeGPUSlicePoolCases rejects incomplete pools and keeps complete pools sorted.
func assertNodeGPUSlicePoolCases(t *testing.T) {
	t.Helper()

	for _, tt := range []struct {
		name    string
		edit    func([]resourcev1.ResourceSlice)
		wantErr bool
	}{
		{name: "complete two-slice pool is sorted"},
		{name: "mixed generations", edit: func(items []resourcev1.ResourceSlice) { items[0].Spec.Pool.Generation++ }, wantErr: true},
		{name: "deleting target leaves incomplete pool", edit: func(items []resourcev1.ResourceSlice) { now := metav1.Now(); items[0].DeletionTimestamp = &now }, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertNodeGPUSlicePool(t, tt.edit, tt.wantErr)
		})
	}
}

// assertGPUSlicesRecreated requires new UIDs and unchanged device inventory.
func assertGPUSlicesRecreated(t *testing.T) {
	t.Helper()

	before := []resourcev1.ResourceSlice{gpuSlice("old", "node-a")}
	after := []resourcev1.ResourceSlice{gpuSlice("new", "node-a")}
	if err := slicesRecreated(before, after); err != nil {
		t.Fatal(err)
	}
	if err := slicesRecreated(before, before); err == nil {
		t.Fatal("surviving UID accepted")
	}
	after[0].Spec.Devices[0].Name = "different"
	if err := slicesRecreated(before, after); err == nil {
		t.Fatal("changed inventory accepted")
	}
}

// TestRecoveryFreshness rejects cached output even when its family and labels are correct.
func TestRecoveryFreshness(t *testing.T) {
	metrics := []byte("# TYPE DCGM_FI_DEV_GPU_ENERGY_JOULES_TOTAL counter\nDCGM_FI_DEV_GPU_ENERGY_JOULES_TOTAL{gpu=\"0\",UUID=\"GPU-a\"} 12\n")
	baseline := map[string]float64{"gpu=0 UUID=GPU-a GPU_I_ID=": 10}
	for _, tt := range []struct {
		name      string
		edit      func(*dcgmprobe.CacheCounts)
		baseline  map[string]float64
		wantError string
		ok        bool
	}{
		{name: "post-event matching sample", ok: true},
		{name: "identity missing from baseline", baseline: map[string]float64{"gpu=1 UUID=GPU-b GPU_I_ID=": 10}, wantError: "has no baseline counterpart"},
		{name: "energy unchanged from baseline", baseline: map[string]float64{"gpu=0 UUID=GPU-a GPU_I_ID=": 12}, wantError: "has not advanced from baseline 12"},
		{name: "old timestamp", edit: func(r *dcgmprobe.CacheCounts) { r.History[0].TimestampUsec = 1 }},
		{name: "different sampled value", edit: func(r *dcgmprobe.CacheCounts) { r.History[0].Value = 13 }},
		{name: "native error", edit: func(r *dcgmprobe.CacheCounts) { r.History[0].Status = -1 }},
		{name: "other GPU", edit: func(r *dcgmprobe.CacheCounts) { r.EntityLabels["1:0"]["UUID"] = "GPU-other" }},
		{name: "wrong field", edit: func(r *dcgmprobe.CacheCounts) { r.History[0].FieldID = 150 }},
		{name: "empty native history", edit: func(r *dcgmprobe.CacheCounts) { r.History = nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			report := dcgmprobe.CacheCounts{
				Version:      dcgmprobe.CurrentCacheCountsVersion,
				EntityLabels: map[string]map[string]string{"1:0": {"gpu": "0", "UUID": "GPU-a"}},
				History:      []dcgmprobe.HistorySample{{Entity: dcgmprobe.Entity{Group: 1, ID: 0}, FieldID: restartEnergyFieldID, FieldType: dcgmInt64FieldType, TimestampUsec: time.Unix(20, 0).UnixMicro(), Value: 12}},
			}
			if tt.edit != nil {
				tt.edit(&report)
			}
			caseBaseline := baseline
			if tt.baseline != nil {
				caseBaseline = tt.baseline
			}

			err := energyFreshnessError(metrics, caseBaseline, report, time.Unix(15, 0))
			if (err == nil) != tt.ok {
				t.Fatalf("freshness=%v, want success %v", err, tt.ok)
			}

			if tt.wantError != "" && (err == nil || !strings.Contains(err.Error(), tt.wantError)) {
				t.Fatalf("freshness=%v, want error containing %q", err, tt.wantError)
			}
		})
	}
}

// TestFreshNativeEnergyGate checks that waiting for native samples cannot accept old cache data.
func TestFreshNativeEnergyGate(t *testing.T) {
	baseline := map[string]float64{"gpu=0 UUID=GPU-a GPU_I_ID=": 10}
	for _, tt := range []struct {
		name      string
		timestamp int64
		value     int64
		ok        bool
	}{
		{name: "new sample", timestamp: 20, value: 12, ok: true},
		{name: "old sample", timestamp: 10, value: 12},
		{name: "unchanged energy", timestamp: 20, value: 10},
		{name: "DCGM blank", timestamp: 20, value: 1 << 53},
	} {
		t.Run(tt.name, func(t *testing.T) {
			report := dcgmprobe.CacheCounts{
				Version:      dcgmprobe.CurrentCacheCountsVersion,
				EntityLabels: map[string]map[string]string{"1:0": {"gpu": "0", "UUID": "GPU-a"}},
				History:      []dcgmprobe.HistorySample{{Entity: dcgmprobe.Entity{Group: 1}, FieldID: restartEnergyFieldID, FieldType: dcgmInt64FieldType, TimestampUsec: time.Unix(tt.timestamp, 0).UnixMicro(), Value: tt.value}},
			}
			err := freshNativeEnergyError(report, baseline, time.Unix(15, 0))
			if (err == nil) != tt.ok {
				t.Fatalf("native freshness=%v, want success %v", err, tt.ok)
			}
		})
	}
	if err := freshNativeEnergyError(dcgmprobe.CacheCounts{}, baseline, time.Time{}); err == nil {
		t.Fatal("missing native report accepted")
	}
	if err := freshNativeEnergyError(dcgmprobe.CacheCounts{Version: dcgmprobe.CurrentCacheCountsVersion}, nil, time.Time{}); err == nil {
		t.Fatal("empty baseline accepted")
	}
}

// TestFreshRecoveryClusterEvidence rejects direct-suite bypasses without both ownership and fresh setup evidence.
func TestFreshRecoveryClusterEvidence(t *testing.T) {
	for _, tt := range []struct{ owned, fresh, ok bool }{
		{false, false, false}, {false, true, false}, {true, false, false}, {true, true, true},
	} {
		if err := freshRecoveryClusterError(tt.owned, tt.fresh); (err == nil) != tt.ok {
			t.Fatalf("owned=%t fresh=%t error=%v", tt.owned, tt.fresh, err)
		}
	}
}

// TestRecoveryEnergySharedSamples requires identical native values across distinct attributed copies.
func TestRecoveryEnergySharedSamples(t *testing.T) {
	const header = "# TYPE DCGM_FI_DEV_GPU_ENERGY_JOULES_TOTAL counter\n"
	const workload = `DCGM_FI_DEV_GPU_ENERGY_JOULES_TOTAL{gpu="0",UUID="GPU-a",pod="workload"} 12` + "\n"
	const monitor = `DCGM_FI_DEV_GPU_ENERGY_JOULES_TOTAL{gpu="0",UUID="GPU-a",pod="exporter"} 12` + "\n"
	for _, tc := range []struct {
		name, text string
		ok         bool
	}{
		{name: "distinct shared copies", text: workload + monitor, ok: true},
		{name: "identical series", text: workload + workload},
		{name: "conflicting values", text: workload + strings.Replace(monitor, "} 12", "} 13", 1)},
		{name: "nonfinite copy", text: workload + strings.Replace(monitor, "} 12", "} NaN", 1)},
		{name: "missing native identity", text: workload + strings.Replace(monitor, `UUID="GPU-a"`, `UUID=""`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			samples, err := restartEnergySamples([]byte(header + tc.text))
			if (err == nil) != tc.ok {
				t.Fatalf("samples=%v error=%v, want success=%t", samples, err, tc.ok)
			}
			if tc.ok && (len(samples) != 1 || samples["gpu=0 UUID=GPU-a GPU_I_ID="] != 12) {
				t.Fatalf("samples=%v, want one native value", samples)
			}
		})
	}
}

// TestRecoveryDRAWorkloadLifetime preserves the claim identity and scheduling while extending only the recovery command.
func TestRecoveryDRAWorkloadLifetime(t *testing.T) {
	selector := map[string]string{"kubernetes.io/hostname": "node-a"}
	regularManifest := renderRegularDRAWorkloadManifestForIdentity("workloads", "cuda:latest", selector, "stable-run", "test-workload", "test-container")
	recoveryManifest := renderLongRunningDRAWorkloadManifestForIdentity("workloads", "cuda:latest", selector, "stable-run", "test-workload", "test-container")
	if strings.Split(regularManifest, "---")[0] != strings.Split(recoveryManifest, "---")[0] {
		t.Fatal("recovery changed ResourceClaimTemplate")
	}

	regular := regularDRAWorkloadPod(t, regularManifest)
	recovery := regularDRAWorkloadPod(t, recoveryManifest)
	wantCommand := []string{"sh", "-c", "nvidia-smi || exit $?; trap 'exit 0' TERM; sleep 600 & wait"}
	if !reflect.DeepEqual(recovery.Spec.Containers[0].Command, wantCommand) || recovery.Spec.TerminationGracePeriodSeconds == nil || *recovery.Spec.TerminationGracePeriodSeconds != 5 {
		t.Fatalf("recovery lifetime command/grace=%v/%v", recovery.Spec.Containers[0].Command, recovery.Spec.TerminationGracePeriodSeconds)
	}
	if !reflect.DeepEqual(regular.Spec.Containers[0].Command, []string{"sh", "-c", "nvidia-smi && sleep 120"}) || regular.Spec.TerminationGracePeriodSeconds != nil {
		t.Fatal("ordinary DRA workload lifetime changed")
	}

	recovery.Spec.Containers[0].Command = regular.Spec.Containers[0].Command
	recovery.Spec.TerminationGracePeriodSeconds = regular.Spec.TerminationGracePeriodSeconds
	if !reflect.DeepEqual(recovery, regular) {
		t.Fatal("recovery changed workload identity, labels, image, selectors or claims")
	}
}

// TestRecoveryWorkloadStillRunning rejects a completed or replaced workload before metrics can be requested.
func TestRecoveryWorkloadStillRunning(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*corev1.Pod)
		ok   bool
	}{
		{name: "same ready running workload", ok: true},
		{name: "completed cleanly", edit: func(p *corev1.Pod) {
			p.Status.Phase = corev1.PodSucceeded
			p.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"}}
		}},
		{name: "not ready", edit: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].Ready = false }},
		{name: "missing running state", edit: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].State.Running = nil }},
		{name: "replaced workload", edit: func(p *corev1.Pod) { p.UID = "replacement" }},
		{name: "missing container status", edit: func(p *corev1.Pod) { p.Status.ContainerStatuses = nil }},
		{name: "different container", edit: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].Name = "other" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := recoveryPod()
			before.Spec.Containers = []corev1.Container{{Name: before.Status.ContainerStatuses[0].Name}}
			after := before.DeepCopy()
			if tt.edit != nil {
				tt.edit(after)
			}
			err := recoveryWorkloadRunningError(before, after)
			if (err == nil) != tt.ok {
				t.Fatalf("workload check=%v, want success=%t", err, tt.ok)
			}
			if tt.name == "completed cleanly" && !strings.Contains(err.Error(), "phase=Succeeded") {
				t.Fatalf("expiry diagnostic lacks phase: %v", err)
			}
		})
	}
}

// assertNodeGPUSlicePool checks pool completeness after the supplied fixture edit.
func assertNodeGPUSlicePool(t *testing.T, edit func([]resourcev1.ResourceSlice), wantErr bool) {
	t.Helper()

	items := []resourcev1.ResourceSlice{gpuSlice("slice-b", "node-a"), gpuSlice("slice-a", "node-a")}
	for i := range items {
		items[i].Spec.Pool.ResourceSliceCount = 2
	}
	items[0].Spec.Devices[0].Name = "gpu-1"
	if edit != nil {
		edit(items)
	}
	items = append(items, gpuSlice("unrelated", "node-b"))

	got, err := nodeGPUSlices(items, "node-a", "gpu.nvidia.com", "pool")
	if wantErr {
		if err == nil || !strings.Contains(err.Error(), "pool pool is incomplete or has mixed generations") {
			t.Fatalf("selected=%v, error=%v, want incomplete or mixed-generation pool rejection", got, err)
		}
		return
	}

	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "slice-a" || got[1].Name != "slice-b" {
		t.Fatalf("selected=%v, want sorted complete two-slice pool", got)
	}
}

// TestRecoveryEnergyInventory rejects baseline and recovery snapshots that both omit an instance.
func TestRecoveryEnergyInventory(t *testing.T) {
	report := dcgmprobe.CacheCounts{
		Version: dcgmprobe.CurrentCacheCountsVersion,
		EntityLabels: map[string]map[string]string{
			"1:0": {"gpu": "0", "UUID": "GPU-a"},
			"4:2": {"gpu": "0", "UUID": "GPU-a", "GPU_I_ID": "2"},
		},
	}
	samples := map[string]float64{"gpu=0 UUID=GPU-a GPU_I_ID=": 10}
	if err := recoveryEnergyInventoryError(samples, report); err == nil || !strings.Contains(err.Error(), "GPU_I_ID=2") {
		t.Fatalf("missing instance error = %v", err)
	}

	samples["gpu=0 UUID=GPU-a GPU_I_ID=2"] = 8
	if err := recoveryEnergyInventoryError(samples, report); err != nil {
		t.Fatal(err)
	}
}

// TestRecoveryMetricsMakesOneRequest rejects redirects and lost responses without another scrape.
func TestRecoveryMetricsMakesOneRequest(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusServiceUnavailable, http.StatusOK} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				switch status {
				case http.StatusTemporaryRedirect:
					http.Redirect(w, r, "/second", status)
				case http.StatusOK:
					dropRecoveryResponse(t, w)
				default:
					w.WriteHeader(status)
				}
			}))
			defer server.Close()

			_, err := readRecoveryMetrics(t.Context(), strings.TrimPrefix(server.URL, "http://"))
			if err == nil || requests.Load() != 1 {
				t.Fatalf("scrape error = %v, requests = %d", err, requests.Load())
			}
		})
	}
}

// TestRecoveryMetricsIdentifiesTruncatedHTTP200 preserves proof that response headers arrived.
func TestRecoveryMetricsIdentifiesTruncatedHTTP200(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("partial")); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	_, err := readRecoveryMetrics(t.Context(), strings.TrimPrefix(server.URL, "http://"))
	var bodyError recoveryMetricsBodyError
	if !errors.As(err, &bodyError) {
		t.Fatalf("expected an incomplete HTTP 200 error, got %v", err)
	}
}

// dropRecoveryResponse closes a test request after the handler runs and before it writes a response.
func dropRecoveryResponse(t *testing.T, w http.ResponseWriter) {
	t.Helper()

	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Error(err)
		return
	}

	if err := conn.Close(); err != nil {
		t.Error(err)
	}
}

// TestRecoveryHostengineUnchanged rejects an in-pod restart in the slice-only control.
func TestRecoveryHostengineUnchanged(t *testing.T) {
	before := recoveryPod()
	after := before.DeepCopy()
	if err := recoveryHostengineUnchanged(before, after); err != nil {
		t.Fatal(err)
	}

	after.Status.ContainerStatuses[0].RestartCount++
	if err := recoveryHostengineUnchanged(before, after); err == nil {
		t.Fatal("hostengine restarted within the same pod")
	}
}

// TestRecoveryScrapeReopensTunnel proves retries and the decisive scrape share one request path.
func TestRecoveryScrapeReopensTunnel(t *testing.T) {
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, "sample 1\n")
	}))
	defer server.Close()

	var contexts []context.Context
	attempts := 0
	open := func(ctx context.Context) (string, error) {
		contexts = append(contexts, ctx)
		attempts++
		if attempts == 1 {
			return "", fmt.Errorf("tunnel failed")
		}
		if requests.Load() != int64(attempts-2) {
			t.Fatal("opening tunnel sent a warm-up request")
		}
		return strings.TrimPrefix(server.URL, "http://"), nil
	}
	if _, err := recoveryScrape(t.Context(), open, readRecoveryMetrics); err == nil {
		t.Fatal("open failure was hidden")
	}
	if requests.Load() != 0 {
		t.Fatal("failed tunnel made a request")
	}

	for range 2 {
		metrics, err := recoveryScrape(t.Context(), open, readRecoveryMetrics)
		if err != nil || string(metrics) != "sample 1\n" {
			t.Fatalf("metrics=%q error=%v", metrics, err)
		}
	}
	if requests.Load() != 2 || attempts != 3 {
		t.Fatalf("requests=%d opens=%d", requests.Load(), attempts)
	}
	for _, ctx := range contexts {
		if ctx.Err() != context.Canceled {
			t.Fatal("operation tunnel was not canceled")
		}
	}
}

// TestRecoveryScrapeCancellationAndReadFailure closes tunnels on cancellation and failed reads.
func TestRecoveryScrapeCancellationAndReadFailure(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		var operation context.Context
		open := func(ctx context.Context) (string, error) {
			operation = ctx
			return "address", nil
		}
		read := func(ctx context.Context, address string) ([]byte, error) {
			if canceled {
				cancel()
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("dead local tunnel")
		}
		if _, err := recoveryScrape(ctx, open, read); err == nil {
			t.Fatal("read failure was hidden")
		}
		if operation.Err() != context.Canceled {
			t.Fatal("read failure left tunnel open")
		}
		cancel()
	}
}
