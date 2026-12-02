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
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/NVIDIA/dcgm-exporter/tests/internal/metriccontract"
)

// hostengineClaimPod models the operator DaemonSet's one administrative template claim and its resolved status.
func hostengineClaimPod(name, claim string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "gpu-operator"},
		Spec: corev1.PodSpec{
			Containers:     []corev1.Container{{Name: "nvidia-dcgm-ctr", Resources: corev1.ResourceRequirements{Claims: []corev1.ResourceClaim{{Name: "admin-gpus"}}}}},
			ResourceClaims: []corev1.PodResourceClaim{{Name: "admin-gpus", ResourceClaimTemplateName: ptr.To("nvidia-dcgm-admin")}},
		},
		Status: corev1.PodStatus{ResourceClaimStatuses: []corev1.PodResourceClaimStatus{{Name: "admin-gpus", ResourceClaimName: ptr.To(claim)}}},
	}
}

// sharedHostengineMetrics models two monitored GPUs and a workload allocated to the first GPU.
func sharedHostengineMetrics(pod, claim string) string {
	var out strings.Builder
	for _, family := range []string{"DCGM_FI_DEV_GPU_TEMP_CELSIUS", "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO"} {
		fmt.Fprintf(&out, "# TYPE %s gauge\n", family)
		for i, gpu := range []string{"GPU-a", "GPU-b"} {
			for _, identity := range []struct{ namespace, pod, container, claim string }{
				{"gpu-operator", pod, "nvidia-dcgm-ctr", claim},
				{"gpu-operator", "nvidia-dcgm-exporter-stable", "nvidia-dcgm-exporter", "exporter-admin-stable"},
				{"workloads", "cuda-workload", "cuda-workload", "workload-stable"},
			} {
				if identity.namespace == "workloads" && i != 0 {
					continue
				}

				fmt.Fprintf(&out, `%s{UUID=%q,gpu=%q,device=%q,modelName="NVIDIA GB300",Hostname="node-a",namespace=%q,pod=%q,container=%q,dra_claim_namespace=%q,dra_claim_name=%q,dra_driver_name="gpu.nvidia.com",dra_pool_name="node-a",dra_device_name=%q} 1`+"\n", family, gpu, fmt.Sprint(i), fmt.Sprintf("nvidia%d", i), identity.namespace, identity.pod, identity.container, identity.namespace, identity.claim, fmt.Sprintf("gpu-%d", i))
			}
		}
	}
	return out.String()
}

// TestHostengineReplacementTopology permits the known pod/claim transition while keeping the full series contract.
func TestHostengineReplacementTopology(t *testing.T) {
	before := hostengineClaimPod("nvidia-dcgm-dra-old", "admin-old")
	after := hostengineClaimPod("nvidia-dcgm-dra-new", "admin-new")
	baseline := sharedHostengineMetrics(before.Name, "admin-old")
	current := sharedHostengineMetrics(after.Name, "admin-new")
	original, err := metriccontract.SnapshotTopology([]byte(baseline))
	if err != nil {
		t.Fatal(err)
	}
	if err := metriccontract.CompareTopology(original, []byte(current)); err == nil {
		t.Fatal("original topology unexpectedly accepts recreated hostengine identity")
	}

	expected, err := hostengineReplacementTopology([]byte(baseline), before, after)
	if err != nil {
		t.Fatal(err)
	}
	if err := metriccontract.CompareTopology(original, []byte(baseline)); err != nil {
		t.Fatalf("original snapshot changed: %v", err)
	}

	var withoutOneSeries strings.Builder
	for _, line := range strings.Split(current, "\n") {
		if strings.HasPrefix(line, "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO{") && strings.Contains(line, `UUID="GPU-b"`) && strings.Contains(line, `pod="nvidia-dcgm-dra-new"`) {
			continue
		}

		withoutOneSeries.WriteString(line + "\n")
	}

	for _, tt := range []struct {
		name, text string
		ok         bool
	}{
		{name: "expected replacement", text: current, ok: true},
		{name: "original hostengine labels stale", text: baseline},
		{name: "missing GPU series while family remains", text: withoutOneSeries.String()},
		{name: "missing family", text: strings.Split(current, "# TYPE DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO")[0]},
		{name: "family type changed", text: strings.Replace(current, "# TYPE DCGM_FI_DEV_GPU_TEMP_CELSIUS gauge", "# TYPE DCGM_FI_DEV_GPU_TEMP_CELSIUS untyped", 1)},
		{name: "workload label changed", text: strings.Replace(current, `pod="cuda-workload"`, `pod="wrong-workload"`, 1)},
		{name: "exporter label changed", text: strings.Replace(current, `pod="nvidia-dcgm-exporter-stable"`, `pod="wrong-exporter"`, 1)},
		{name: "GPU identity changed", text: strings.Replace(current, `UUID="GPU-a"`, `UUID="GPU-other"`, 1)},
		{name: "GPU device changed", text: strings.Replace(current, `device="nvidia0"`, `device="nvidia9"`, 1)},
		{name: "hostengine namespace changed", text: strings.Replace(current, `namespace="gpu-operator"`, `namespace="other"`, 1)},
		{name: "hostengine container changed", text: strings.Replace(current, `container="nvidia-dcgm-ctr"`, `container="other"`, 1)},
		{name: "unknown monitoring claim", text: strings.Replace(current, `dra_claim_name="admin-new"`, `dra_claim_name="unknown"`, 1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := metriccontract.CompareTopology(expected, []byte(tt.text))
			if (err == nil) != tt.ok {
				t.Fatalf("comparison=%v, want success=%t", err, tt.ok)
			}
		})
	}
}

// TestHostengineReplacementRejectsUnknownIdentity requires a complete, stable claim-to-container mapping.
func TestHostengineReplacementRejectsUnknownIdentity(t *testing.T) {
	for _, tt := range []struct {
		name             string
		edit             func(*corev1.Pod, *corev1.Pod)
		replaceOld, with string
	}{
		{name: "new namespace", edit: func(_, after *corev1.Pod) { after.Namespace = "other" }},
		{name: "new container", edit: func(_, after *corev1.Pod) { after.Spec.Containers[0].Name = "other" }},
		{name: "new logical claim", edit: func(_, after *corev1.Pod) { after.Spec.ResourceClaims[0].Name = "other" }},
		{name: "new template", edit: func(_, after *corev1.Pod) { after.Spec.ResourceClaims[0].ResourceClaimTemplateName = ptr.To("other") }},
		{name: "old resolved status missing", edit: func(before, _ *corev1.Pod) { before.Status.ResourceClaimStatuses = nil }},
		{name: "new generated name missing", edit: func(_, after *corev1.Pod) { after.Status.ResourceClaimStatuses[0].ResourceClaimName = nil }},
		{name: "new status logical name unknown", edit: func(_, after *corev1.Pod) { after.Status.ResourceClaimStatuses[0].Name = "other" }},
		{name: "new container consumes other claim", edit: func(_, after *corev1.Pod) { after.Spec.Containers[0].Resources.Claims[0].Name = "other" }},
		{name: "baseline unknown monitoring claim", replaceOld: `dra_claim_name="admin-old"`, with: `dra_claim_name="unknown"`},
		{name: "baseline hostengine namespace mismatch", replaceOld: `namespace="gpu-operator"`, with: `namespace="other"`},
		{name: "baseline hostengine container mismatch", replaceOld: `container="nvidia-dcgm-ctr"`, with: `container="other"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := hostengineClaimPod("nvidia-dcgm-dra-old", "admin-old")
			after := hostengineClaimPod("nvidia-dcgm-dra-new", "admin-new")
			if tt.edit != nil {
				tt.edit(&before, &after)
			}
			baseline := sharedHostengineMetrics("nvidia-dcgm-dra-old", "admin-old")
			if tt.replaceOld != "" {
				baseline = strings.Replace(baseline, tt.replaceOld, tt.with, 1)
			}
			if _, err := hostengineReplacementTopology([]byte(baseline), before, after); err == nil {
				t.Fatal("invalid hostengine transition accepted")
			}
		})
	}
}
