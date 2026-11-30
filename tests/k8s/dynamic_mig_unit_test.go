/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 * http://www.apache.org/licenses/LICENSE-2.0
 */

package k8s

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"

	"sigs.k8s.io/yaml"

	"github.com/NVIDIA/dcgm-exporter/internal/e2e/cluster"
	"github.com/NVIDIA/dcgm-exporter/tests/internal/metriccontract"
)

// dynamicSliceFixture represents a complete pool with two GPUs and one advertised placement profile.
func dynamicSliceFixture() resourcev1.ResourceSlice {
	item := gpuSlice("slice-a", "node-a")
	text := func(v string) resourcev1.DeviceAttribute { return resourcev1.DeviceAttribute{StringValue: &v} }
	version := "10.3.0"
	item.Spec.Devices = []resourcev1.Device{
		{Name: "gpu-0", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"type": text("gpu"), "uuid": text("GPU-a")}},
		{Name: "gpu-1", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"type": text("gpu"), "uuid": text("GPU-b")}},
		{Name: "placement", Attributes: map[resourcev1.QualifiedName]resourcev1.DeviceAttribute{"type": text("mig"), "parentUUID": text("GPU-a"), "profile": text("portable-profile"), "cudaComputeCapability": {VersionValue: &version}}},
	}
	return item
}

// qualifyDynamicSliceAttributes moves fixture attributes under the NVIDIA driver name.
func qualifyDynamicSliceAttributes(s *resourcev1.ResourceSlice) {
	for i := range s.Spec.Devices {
		attributes := s.Spec.Devices[i].Attributes
		qualified := make(map[resourcev1.QualifiedName]resourcev1.DeviceAttribute, len(attributes))
		for key, value := range attributes {
			qualified[resourcev1.QualifiedName("gpu.nvidia.com/"+string(key))] = value
		}
		s.Spec.Devices[i].Attributes = qualified
	}
}

// TestDynamicMIGTargetSelection checks complete generations and real parent/profile attributes.
func TestDynamicMIGTargetSelection(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*resourcev1.ResourceSlice)
		ok   bool
	}{
		{name: "complete pool", ok: true},
		{name: "partial pool", edit: func(s *resourcev1.ResourceSlice) { s.Spec.Pool.ResourceSliceCount = 2 }},
		{name: "foreign driver", edit: func(s *resourcev1.ResourceSlice) { s.Spec.Driver = "foreign" }},
		{name: "missing parent", edit: func(s *resourcev1.ResourceSlice) { delete(s.Spec.Devices[2].Attributes, "parentUUID") }},
		{name: "missing profile", edit: func(s *resourcev1.ResourceSlice) { delete(s.Spec.Devices[2].Attributes, "profile") }},
		{name: "one parent GPU", edit: func(s *resourcev1.ResourceSlice) { s.Spec.Devices = append(s.Spec.Devices[:1], s.Spec.Devices[2:]...) }},
		{name: "old architecture", edit: func(s *resourcev1.ResourceSlice) {
			v := "8.0.0"
			s.Spec.Devices[2].Attributes["cudaComputeCapability"] = resourcev1.DeviceAttribute{VersionValue: &v}
		}},
		{name: "qualified attributes", edit: qualifyDynamicSliceAttributes, ok: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			item := dynamicSliceFixture()
			if tt.edit != nil {
				tt.edit(&item)
			}
			got, err := dynamicMIGTargetFromSlices([]resourcev1.ResourceSlice{item})
			if (err == nil) != tt.ok {
				t.Fatalf("target=%+v err=%v", got, err)
			}
			if tt.ok && (got.parent != "GPU-a" || got.profile != "portable-profile" || got.node != "node-a") {
				t.Fatalf("wrong identity: %+v", got)
			}
		})
	}
}

// TestDynamicMIGRejectsIncompleteLatestGeneration rejects older complete layouts.
func TestDynamicMIGRejectsIncompleteLatestGeneration(t *testing.T) {
	first, second := dynamicSliceFixture(), dynamicSliceFixture()
	second.Spec.Pool.Generation++
	second.Spec.Pool.ResourceSliceCount = 2
	if _, err := dynamicMIGTargetFromSlices([]resourcev1.ResourceSlice{first, second}); err == nil {
		t.Fatal("incomplete newest generation accepted")
	}
}

// TestDynamicMIGManifestUsesLiveSelectors keeps driver attributes and workload identity explicit.
func TestDynamicMIGManifestUsesLiveSelectors(t *testing.T) {
	manifest := dynamicMIGWorkloadManifest("e2e", "cuda:latest", "run-id", dynamicMIGTarget{node: "node-a", parent: "GPU-a", profile: "portable-profile"})
	var claim resourcev1.ResourceClaimTemplate
	if err := yaml.Unmarshal([]byte(strings.Split(manifest, "---")[0]), &claim); err != nil {
		t.Fatal(err)
	}
	if claim.Labels["e2eRunID"] != "run-id" || claim.Spec.Labels["e2eRunID"] != "run-id" {
		t.Fatal("template and generated claims need invocation ownership labels")
	}
	requests := claim.Spec.Spec.Devices.Requests
	if len(requests) != 1 || requests[0].Exactly == nil || len(requests[0].Exactly.Selectors) != 1 || requests[0].Exactly.Selectors[0].CEL == nil {
		t.Fatalf("invalid claim selectors: %+v", requests)
	}
	expression := requests[0].Exactly.Selectors[0].CEL.Expression
	if expression != `device.attributes['gpu.nvidia.com'].parentUUID == "GPU-a" && device.attributes['gpu.nvidia.com'].profile == "portable-profile"` {
		t.Fatalf("unexpected CEL: %s", expression)
	}
	pod := regularDRAWorkloadPod(t, manifest)
	if pod.Name != cluster.WorkloadPodName {
		t.Fatalf("dynamic workload name %q differs from cleanup identity", pod.Name)
	}
	if pod.Spec.NodeSelector["kubernetes.io/hostname"] != "node-a" {
		t.Fatal("target node absent")
	}
	if requests[0].Exactly.DeviceClassName != "mig.nvidia.com" || pod.Labels["e2eRunID"] != "run-id" {
		t.Fatalf("wrong claim class or pod invocation label: %s %q", requests[0].Exactly.DeviceClassName, pod.Labels)
	}
}

// TestDynamicMIGOutcome checks missing families, attribution, stale instances and container lifecycle together.
func TestDynamicMIGOutcome(t *testing.T) {
	base := "DCGM_FI_DEV_FB_USED_BYTES{UUID=\"GPU-a\",gpu=\"0\"} 1\nDCGM_FI_DEV_FB_USED_BYTES{UUID=\"GPU-b\",gpu=\"1\"} 1\nDCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID=\"GPU-a\",gpu=\"0\"} 1\nDCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID=\"GPU-b\",gpu=\"1\"} 1\n"
	baselineFamilies, err := metriccontract.ParseText([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	healthy, err := topologyWithoutGPU(baselineFamilies, "GPU-a")
	if err != nil {
		t.Fatal(err)
	}
	labels := `UUID="GPU-a",gpu="0",GPU_I_ID="3",GPU_I_PROFILE="MIG portable-profile",pod="cuda-workload",namespace="e2e",container="cuda-workload",dra_claim_name="claim-a",dra_claim_namespace="e2e",dra_driver_name="gpu.nvidia.com",dra_pool_name="pool",dra_device_name="placement",dra_mig_profile="portable-profile"`
	if err := dynamicMIGBaselineMetrics(baselineFamilies, dynamicMIGTarget{parents: []string{"GPU-a", "GPU-b"}}); err != nil {
		t.Fatal(err)
	}
	if err := dynamicMIGBaselineMetrics(baselineFamilies, dynamicMIGTarget{parents: []string{"GPU-a", "GPU-missing"}}); err == nil {
		t.Fatal("baseline accepted missing parent")
	}
	created := fmt.Sprintf("DCGM_FI_DEV_FB_USED_BYTES{%s} 1\nDCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{%s} 1\n", labels, labels) + "DCGM_FI_DEV_FB_USED_BYTES{UUID=\"GPU-b\",gpu=\"1\"} 1\nDCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID=\"GPU-b\",gpu=\"1\"} 1\n"
	target := dynamicMIGTarget{parent: "GPU-a", profile: "portable-profile"}
	allocation := regularDRAAllocation{ClaimName: "claim-a", ClaimNamespace: "e2e", Driver: "gpu.nvidia.com", Pool: "pool", Device: "placement"}
	for _, tt := range []struct {
		name, text  string
		created, ok bool
		edit        func(*corev1.Pod)
	}{
		{name: "created", text: created, created: true, ok: true},
		{name: "error restart", text: created, created: true, edit: markDynamicMIGRestart},
		{name: "healthy profiling missing", text: strings.Replace(created, `DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID="GPU-b",gpu="1"} 1`+"\n", "", 1), created: true},
		{name: "healthy ordinary missing", text: strings.Replace(created, `DCGM_FI_DEV_FB_USED_BYTES{UUID="GPU-b",gpu="1"} 1`+"\n", "", 1), created: true},
		{name: "instance profiling missing", text: strings.Replace(created, fmt.Sprintf("DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{%s} 1\n", labels), "", 1), created: true},
		{name: "whole parent carries pod", text: created + `DCGM_FI_DEV_GPU_TEMP_CELSIUS{UUID="GPU-a",gpu="0",pod="cuda-workload"} 42` + "\n", created: true},
		{name: "whole parent carries claim", text: created + `DCGM_FI_DEV_GPU_TEMP_CELSIUS{UUID="GPU-a",gpu="0",dra_claim_name="claim-a"} 42` + "\n", created: true},
		{name: "wrong claim", text: strings.ReplaceAll(created, `dra_claim_name="claim-a"`, `dra_claim_name="old"`), created: true},
		{name: "wrong instance", text: strings.ReplaceAll(created, `GPU_I_ID="3"`, `GPU_I_ID="4"`), created: true},
		{name: "removed", text: base, ok: true},
		{name: "stale instance", text: created},
		{name: "retired profile without instance ID", text: strings.Replace(base, `UUID="GPU-a",gpu="0"`, `UUID="GPU-a",gpu="0",GPU_I_PROFILE="MIG portable-profile"`, 1)},
		{name: "retired compute instance without GPU instance", text: strings.Replace(base, `UUID="GPU-a",gpu="0"`, `UUID="GPU-a",gpu="0",GPU_CI_ID="0"`, 1)},
		{name: "stale container without pod or claim", text: strings.Replace(base, `UUID="GPU-b",gpu="1"`, `UUID="GPU-b",gpu="1",container="cuda-workload"`, 1)},
		{name: "stale claim profile without pod or claim name", text: strings.Replace(base, `UUID="GPU-a",gpu="0"`, `UUID="GPU-a",gpu="0",dra_mig_profile="portable-profile"`, 1)},
		{name: "instance blank framebuffer", text: strings.Replace(created, fmt.Sprintf("DCGM_FI_DEV_FB_USED_BYTES{%s} 1", labels), fmt.Sprintf("DCGM_FI_DEV_FB_USED_BYTES{%s} 9223372036854775792", labels), 1), created: true},
		{name: "instance non-finite profiling", text: strings.Replace(created, fmt.Sprintf("DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{%s} 1", labels), fmt.Sprintf("DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{%s} NaN", labels), 1), created: true},
		{name: "duplicate instance", text: created + fmt.Sprintf("DCGM_FI_DEV_FB_USED_BYTES{%s} 1\n", labels), created: true},
		{name: "empty output", text: "", created: true},
		{name: "stale pod on healthy GPU", text: strings.Replace(base, `UUID="GPU-b",gpu="1"`, `UUID="GPU-b",gpu="1",pod="cuda-workload"`, 1)},
		{name: "clean exit", text: created, created: true, edit: func(p *corev1.Pod) {
			markDynamicMIGRestart(p)
			p.Status.ContainerStatuses[0].LastTerminationState.Terminated.ExitCode = 0
			p.Status.ContainerStatuses[0].LastTerminationState.Terminated.Reason = "Completed"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkDynamicMIGOutcome(t, tt.text, tt.edit, healthy, dynamicMIGExpectation{target: target, allocation: allocation, instance: "3", created: tt.created}, tt.ok)
		})
	}
}

// checkDynamicMIGOutcome validates one scrape fixture and exporter status.
func checkDynamicMIGOutcome(t *testing.T, text string, edit func(*corev1.Pod), healthy metriccontract.TopologySnapshot, expectation dynamicMIGExpectation, ok bool) {
	t.Helper()

	before, after := recoveryPod(), recoveryPod()
	if edit != nil {
		edit(after)
	}
	families, err := metriccontract.ParseText([]byte(text))
	if err != nil {
		if ok {
			t.Fatal(err)
		}
		return
	}
	err = dynamicMIGOutcomeError(before, after, families, healthy, expectation)
	if (err == nil) != ok {
		t.Fatalf("outcome error=%v, want success=%t", err, ok)
	}
}

// TestDynamicMIGObservationKeepsFailures covers a gap seen only by a foreground scrape and repeated HTTP errors.
func TestDynamicMIGObservationKeepsFailures(t *testing.T) {
	profiling := "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID=\"GPU-b\",gpu=\"1\"} 1\n"
	base := []byte("DCGM_FI_DEV_FB_USED_BYTES{UUID=\"GPU-b\",gpu=\"1\"} 1\n" + profiling +
		"DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID=\"GPU-c\",gpu=\"2\"} 1\n" +
		"DCGM_FI_DEV_FB_USED_BYTES{UUID=\"GPU-c\",gpu=\"2\"} 2\n")
	partial := bytes.Replace(base, []byte(profiling), nil, 1)
	baseline, err := metriccontract.SnapshotTopology(base)
	if err != nil {
		t.Fatal(err)
	}

	unavailable := errors.New("exporter unavailable")
	for _, tc := range []struct {
		name      string
		body      []byte
		scrapeErr error
		repeat    bool
		want      string
	}{
		{name: "partial foreground scrape", body: partial, want: "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO"},
		{name: "unparseable successful scrape", body: []byte("DCGM_FI_TEST{UUID=\"GPU-b"), want: "incomplete scrape"},
		{name: "repeated scrape errors across observers", scrapeErr: unavailable, repeat: true, want: "repeated scrape errors"},
		{name: "isolated scrape error", scrapeErr: unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observation := &dynamicMIGObservation{changedGPU: "GPU-a", baseline: baseline}
			if _, err := observation.record(tc.body, tc.scrapeErr); tc.scrapeErr != nil && !errors.Is(err, tc.scrapeErr) {
				t.Fatalf("recovery received %v, want %v", err, tc.scrapeErr)
			}
			observeDynamicMIGTestScrapes(observation, base, unavailable, tc.repeat)

			got := healthyMIGTransitionError(recoveryPod(), recoveryPod(), observation.failure())
			if (tc.want == "" && got != nil) || (tc.want != "" && (got == nil || !strings.Contains(got.Error(), tc.want))) {
				t.Fatalf("transition failure = %v, want %q", got, tc.want)
			}
		})
	}
}

// observeDynamicMIGTestScrapes delivers two background ticks and then stops the observer.
func observeDynamicMIGTestScrapes(observation *dynamicMIGObservation, base []byte, unavailable error, repeat bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ticks := make(chan time.Time, 2)
	ticks <- time.Time{}
	ticks <- time.Time{}
	calls := 0
	observation.observe(ctx, ticks, func(context.Context) ([]byte, error) {
		calls++
		if calls == 1 && repeat {
			return nil, unavailable
		}
		if calls == 2 {
			cancel()
		}
		return base, nil
	})
}

// TestHealthyMIGTransitionRejectsRestarts rejects error and clean restarts while preserving continuity failures.
func TestHealthyMIGTransitionRejectsRestarts(t *testing.T) {
	gap := errors.New("unaffected GPU profiling missing")
	for _, tt := range []struct {
		name     string
		restart  bool
		exitCode int32
	}{
		{name: "same container"},
		{name: "error restart", restart: true, exitCode: 1},
		{name: "clean restart", restart: true, exitCode: 0},
	} {
		for _, scrapeErr := range []error{nil, gap} {
			t.Run(fmt.Sprintf("%s/gap=%t", tt.name, scrapeErr != nil), func(t *testing.T) {
				checkHealthyMIGTransition(t, tt.restart, tt.exitCode, scrapeErr)
			})
		}
	}
}

// checkHealthyMIGTransition checks that a scrape retains both restart and continuity evidence.
func checkHealthyMIGTransition(t *testing.T, restart bool, exitCode int32, scrapeErr error) {
	t.Helper()

	before, after := recoveryPod(), recoveryPod()
	if restart {
		markDynamicMIGRestart(after)
		after.Status.ContainerStatuses[0].LastTerminationState.Terminated.ExitCode = exitCode
		if exitCode == 0 {
			after.Status.ContainerStatuses[0].LastTerminationState.Terminated.Reason = "Completed"
		}
	}

	err := healthyMIGTransitionError(before, after, scrapeErr)
	if (err == nil) != (!restart && scrapeErr == nil) {
		t.Fatalf("restart=%t exit=%d gap=%v: %v", restart, exitCode, scrapeErr, err)
	}
	if scrapeErr != nil && !errors.Is(err, scrapeErr) {
		t.Fatalf("lost continuity evidence: %v", err)
	}
}

// TestDynamicMIGContainerEvidence preserves actual exit evidence even though restarts cannot qualify.
func TestDynamicMIGContainerEvidence(t *testing.T) {
	for _, exitCode := range []int32{0, 1} {
		t.Run(fmt.Sprintf("exit=%d", exitCode), func(t *testing.T) {
			before, after := recoveryPod(), recoveryPod()
			markDynamicMIGRestart(after)
			terminated := after.Status.ContainerStatuses[0].LastTerminationState.Terminated
			terminated.ExitCode = exitCode
			if exitCode == 0 {
				terminated.Reason = "Completed"
			}

			evidence := dynamicMIGContainerEvidence(before, after)
			for _, want := range []string{
				"pod_uid=" + string(before.UID) + "->" + string(after.UID),
				"container_id=" + before.Status.ContainerStatuses[0].ContainerID + "->" + after.Status.ContainerStatuses[0].ContainerID,
				"terminated_container_id=" + before.Status.ContainerStatuses[0].ContainerID,
				fmt.Sprintf("exit_code=%d", exitCode),
				fmt.Sprintf("reason=%q", terminated.Reason),
			} {
				if !strings.Contains(evidence, want) {
					t.Fatalf("missing %q in lifecycle evidence: %s", want, evidence)
				}
			}
		})
	}
}

// TestDynamicMIGRequiresHostOwnership rejects missing setup evidence even on an owned cluster.
func TestDynamicMIGRequiresHostOwnership(t *testing.T) {
	for _, bits := range [][3]bool{{false, true, true}, {true, false, true}, {true, true, false}, {true, true, true}} {
		err := dynamicMIGOwnershipError(bits[0], bits[1], bits[2])
		if (err == nil) != (bits[0] && bits[1] && bits[2]) {
			t.Fatalf("ownership %v: %v", bits, err)
		}
	}
}

// markDynamicMIGRestart records both the exit cause and the old container identity.
func markDynamicMIGRestart(p *corev1.Pod) {
	oldID := p.Status.ContainerStatuses[0].ContainerID
	markErrorRestart(p)
	p.Status.ContainerStatuses[0].LastTerminationState.Terminated.Reason = "Error"
	p.Status.ContainerStatuses[0].LastTerminationState.Terminated.ContainerID = oldID
}

// TestDynamicMIGRealSamples validates every parent and latches invalid values
// through both transitions even when the next scrape recovers.
func TestDynamicMIGRealSamples(t *testing.T) {
	base := ""
	for i, uuid := range []string{"GPU-a", "GPU-b", "GPU-c"} {
		base += fmt.Sprintf("DCGM_FI_DEV_FB_USED_BYTES{UUID=%q,gpu=%q} 1\nDCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID=%q,gpu=%q} 1\n", uuid, fmt.Sprint(i), uuid, fmt.Sprint(i))
	}
	families, err := metriccontract.ParseText([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	healthy, err := topologyWithoutGPU(families, "GPU-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"create", "delete"} {
		for i, uuid := range []string{"GPU-a", "GPU-b", "GPU-c"} {
			for _, field := range []string{fbUsedFamily, "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO"} {
				checkDynamicMIGSampleValues(t, base, healthy, i, phase, uuid, field)
			}
		}
	}
	// A parsed family can exist without a numeric sample; labels are insufficient.
	families[fbUsedFamily].Metric[0].Untyped.Value = nil
	if err := dynamicMIGSampleError(families); err == nil {
		t.Fatal("missing numeric value accepted")
	}
}

// checkDynamicMIGSampleValues exercises valid, invalid, and missing numeric samples.
func checkDynamicMIGSampleValues(t *testing.T, base string, healthy metriccontract.TopologySnapshot, i int, phase, uuid, field string) {
	t.Helper()

	values := []string{"0", "NaN", "+Inf", "-1", "2147483632", "9223372036854775792", "140737488355328", "2"}
	if uuid != "GPU-a" {
		values = append(values, "missing")
	}
	for _, value := range values {
		t.Run(phase+"/"+uuid+"/"+field+"/"+value, func(t *testing.T) {
			checkDynamicMIGRealSample(t, base, healthy, i, uuid, field, value)
		})
	}
}

// checkDynamicMIGRealSample checks a changed value in the baseline and continuity observer.
func checkDynamicMIGRealSample(t *testing.T, base string, healthy metriccontract.TopologySnapshot, i int, uuid, field, value string) {
	t.Helper()

	original := fmt.Sprintf("%s{UUID=%q,gpu=%q} 1", field, uuid, fmt.Sprint(i))
	changed := strings.Replace(base, original, strings.TrimSuffix(original, "1")+value, 1)
	if value == "missing" {
		changed = strings.Replace(base, original+"\n", "", 1)
	}
	if changed == base {
		t.Fatal("fixture did not change a sample")
	}
	current, err := metriccontract.ParseText([]byte(changed))
	if err != nil {
		t.Fatal(err)
	}
	valid := value == "0" || (value == "2" && field == fbUsedFamily)
	err = dynamicMIGBaselineMetrics(current, dynamicMIGTarget{parents: []string{"GPU-a", "GPU-b", "GPU-c"}})
	if (err == nil) != valid {
		t.Fatalf("baseline accepted invalid sample or rejected valid value %s: %v", value, err)
	}
	observation := &dynamicMIGObservation{changedGPU: "GPU-a", baseline: healthy}
	_, _ = observation.record([]byte(changed), nil)
	_, _ = observation.record([]byte(base), nil)
	if (observation.failure() == nil) != valid {
		t.Fatalf("continuity accepted invalid sample or lost its failure: %v", observation.failure())
	}
}

// dynamicMIGObservationFixture supplies one unchanged GPU with both required measurements.
func dynamicMIGObservationFixture(t *testing.T) (*dynamicMIGObservation, []byte) {
	t.Helper()
	body := []byte("DCGM_FI_DEV_FB_USED_BYTES{UUID=\"GPU-b\",gpu=\"1\"} 1\nDCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{UUID=\"GPU-b\",gpu=\"1\"} 0.5\n")
	baseline, err := metriccontract.SnapshotTopology(body)
	if err != nil {
		t.Fatal(err)
	}
	return &dynamicMIGObservation{changedGPU: "GPU-a", baseline: baseline}, body
}

// dynamicMIGWindowCase describes one test input and expected outcome.
type dynamicMIGWindowCase struct {
	name                                 string
	start, end                           int
	record, invalid, foreground, sampled bool
	state                                string
}

// TestDynamicMIGMutationWindow distinguishes observations during a mutation
// from preflight, recovery-only, overlapping, and missing probes.
func TestDynamicMIGMutationWindow(t *testing.T) {
	at := func(second int) time.Time { return time.Unix(int64(second), 0) }
	for _, tt := range []dynamicMIGWindowCase{
		{name: "no observations", state: "unsampled"},
		{name: "preflight only", start: 8, end: 9, record: true, state: "unsampled"},
		{name: "overlaps start", start: 9, end: 11, record: true, state: "unsampled"},
		{name: "overlaps end", start: 19, end: 21, record: true, state: "unsampled"},
		{name: "recovery only", start: 21, end: 22, record: true, state: "unsampled"},
		{name: "untimed foreground", foreground: true, state: "unsampled"},
		{name: "contained probe", start: 12, end: 13, record: true, sampled: true, state: "sampled"},
		{name: "exact boundaries", start: 10, end: 20, record: true, sampled: true, state: "sampled"},
		{name: "instantaneous probe", start: 15, end: 15, record: true, sampled: true, state: "sampled"},
		{name: "invalid probe", start: 12, end: 13, record: true, invalid: true, state: "failed"},
		{name: "reversed request bounds", start: 13, end: 12, record: true, state: "unsampled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkDynamicMIGMutationWindow(t, at, tt)
		})
	}
	observation, _ := dynamicMIGObservationFixture(t)
	if sampled, evidence := observation.windowEvidence(at(10), time.Time{}); sampled || !strings.Contains(evidence, "incomplete") {
		t.Fatalf("unfinished mutation: %s", evidence)
	}
}

// checkDynamicMIGMutationWindow reports whether one probe falls within the mutation window.
func checkDynamicMIGMutationWindow(t *testing.T, at func(int) time.Time, tt dynamicMIGWindowCase) {
	t.Helper()

	observation, body := dynamicMIGObservationFixture(t)
	if tt.foreground {
		_, _ = observation.record(body, nil)
	}
	if tt.record {
		sample := body
		if tt.invalid {
			sample = []byte("incomplete{")
		}
		observation.recordTimed(at(tt.start), at(tt.end), sample, nil)
	}
	sampled, evidence := observation.windowEvidence(at(10), at(20))
	if sampled != tt.sampled || !strings.Contains(evidence, "continuity="+tt.state) {
		t.Fatalf("sampled=%t evidence=%s", sampled, evidence)
	}
	if tt.invalid && observation.failure() == nil {
		t.Fatal("invalid in-transition observation lost its failure")
	}
}

// TestDynamicMIGObserverProbesImmediately requires a probe before any timer tick.
func TestDynamicMIGObserverProbesImmediately(t *testing.T) {
	observation, body := dynamicMIGObservationFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	calls := 0
	started := time.Now()
	observation.observe(ctx, make(chan time.Time), func(context.Context) ([]byte, error) { calls++; cancel(); return body, nil })
	if calls != 1 {
		t.Fatalf("observer waited for a timer instead of probing immediately: %d calls", calls)
	}
	if sampled, evidence := observation.windowEvidence(started, time.Now()); !sampled {
		t.Fatalf("immediate probe missing: %s", evidence)
	}
}

// dynamicMIGIdentityCase describes one test input and expected outcome.
type dynamicMIGIdentityCase struct {
	name                       string
	edit                       func(*corev1.Pod)
	httpError, statusError, ok bool
}

// TestDynamicMIGIdentityAfterScrape rejects a restart or termination change
// between the status check and an otherwise valid HTTP response.
func TestDynamicMIGIdentityAfterScrape(t *testing.T) {
	for _, tt := range []dynamicMIGIdentityCase{
		{name: "stable identity", ok: true},
		{name: "restart during GET", edit: markDynamicMIGRestart},
		{name: "replacement during GET", edit: func(p *corev1.Pod) { p.UID = "replacement" }},
		{name: "termination evidence changed", edit: func(p *corev1.Pod) {
			p.Status.ContainerStatuses[0].LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 1}
		}},
		{name: "became unready", edit: func(p *corev1.Pod) { p.Status.ContainerStatuses[0].Ready = false }},
		{name: "HTTP failed", httpError: true},
		{name: "post-GET status failed", statusError: true},
		{name: "both reads failed", httpError: true, statusError: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkDynamicMIGScrapeIdentity(t, tt)
		})
	}
}

// checkDynamicMIGScrapeIdentity checks pod identity and errors across one scrape.
func checkDynamicMIGScrapeIdentity(t *testing.T, tt dynamicMIGIdentityCase) {
	t.Helper()

	before, after := recoveryPod(), recoveryPod()
	if tt.edit != nil {
		tt.edit(after)
	}
	_, body := dynamicMIGObservationFixture(t)
	reads, gets := 0, 0
	httpErr, statusErr := errors.New("HTTP failure"), errors.New("status failure")
	result, current, err := dynamicMIGScrapeWithIdentity(context.Background(), before, func(context.Context) (*corev1.Pod, error) {
		reads++
		if reads == 1 {
			return before, nil
		}
		if tt.statusError {
			return after, statusErr
		}
		return after, nil
	}, func(context.Context) ([]byte, error) {
		gets++
		if tt.httpError {
			return nil, httpErr
		}
		return body, nil
	})
	if (err == nil) != tt.ok || reads != 2 || gets != 1 || current != after {
		t.Fatalf("identity result err=%v status_reads=%d GETs=%d", err, reads, gets)
	}
	if tt.ok && !bytes.Equal(result, body) {
		t.Fatal("valid response was changed")
	}
	if tt.httpError && !errors.Is(err, httpErr) {
		t.Fatalf("HTTP failure lost: %v", err)
	}
	if tt.statusError && !errors.Is(err, statusErr) {
		t.Fatalf("status failure lost: %v", err)
	}
}
