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

package cluster

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// TestDynamicMIGPodOwnership preserves foreign pods and supports the workload
// identity shared with the fixture instead of a second hardcoded name.
func TestDynamicMIGPodOwnership(t *testing.T) {
	for _, tt := range []struct {
		name, podName, namespace, runID, uid string
		claims                               bool
		wantCount                            int
		wantErr                              bool
	}{
		{name: "owned workload", podName: WorkloadPodName, namespace: "e2e", runID: "run", uid: "pod", claims: true, wantCount: 1},
		{name: "renamed owned claim consumer", podName: "another-workload", namespace: "e2e", runID: "run", uid: "pod", claims: true, wantCount: 1},
		{name: "foreign workload without claim", podName: WorkloadPodName, namespace: "e2e", runID: "foreign", uid: "pod", wantErr: true},
		{name: "owned workload lost claim", podName: WorkloadPodName, namespace: "e2e", runID: "run", uid: "pod", wantErr: true},
		{name: "foreign claim consumer", podName: "other", namespace: "e2e", runID: "foreign", uid: "pod", claims: true, wantErr: true},
		{name: "missing UID", podName: WorkloadPodName, namespace: "e2e", runID: "run", claims: true, wantErr: true},
		{name: "foreign namespace", podName: WorkloadPodName, namespace: "other", runID: "run", uid: "pod", claims: true, wantErr: true},
		{name: "unrelated exporter", podName: "exporter", namespace: "e2e", uid: "pod"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: tt.podName, Namespace: tt.namespace, Labels: map[string]string{dynamicMIGRunIDLabel: tt.runID}}}
			pod.UID = types.UID(tt.uid)
			if tt.claims {
				pod.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpu"}}
			}
			objects, err := dynamicMIGPods([]corev1.Pod{pod}, "e2e", "run")
			if (err != nil) != tt.wantErr || len(objects) != tt.wantCount {
				t.Fatalf("cleanup objects=%v err=%v", objects, err)
			}
			if len(objects) > 0 && (objects[0].uid != tt.uid || objects[0].name != tt.podName) {
				t.Fatalf("cleanup lost conditional-delete identity: %v", objects)
			}
		})
	}
}
