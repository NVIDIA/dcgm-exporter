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
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
)

// controllerUID returns the controller that owns a pod, rejecting unowned targets.
func controllerUID(pod corev1.Pod) string {
	for _, owner := range pod.OwnerReferences {
		if owner.Controller != nil && *owner.Controller {
			return string(owner.UID)
		}
	}
	return ""
}

// replacementOwnedPod selects exactly one new running pod of the same controller and node.
func replacementOwnedPod(pods []corev1.Pod, old corev1.Pod) (*corev1.Pod, error) {
	owner := controllerUID(old)
	if owner == "" {
		return nil, fmt.Errorf("pod %s has no owning controller", old.Name)
	}

	var matches []corev1.Pod
	for _, pod := range pods {
		if pod.Namespace == old.Namespace && pod.Spec.NodeName == old.Spec.NodeName &&
			controllerUID(pod) == owner && pod.UID != old.UID && pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning {
			matches = append(matches, pod)
		}
	}

	if len(matches) != 1 {
		return nil, fmt.Errorf("found %d replacement owned pods for %s on %s", len(matches), old.Name, old.Spec.NodeName)
	}

	return &matches[0], nil
}

// nodeGPUSlices selects the complete GPU pool allocated to a workload on one node.
// Removing the whole pool creates an observable disappearance even when it spans slices.
func nodeGPUSlices(items []resourcev1.ResourceSlice, node, driver, pool string) ([]resourcev1.ResourceSlice, error) {
	if node == "" || driver == "" || pool == "" {
		return nil, fmt.Errorf("slice selection needs node, driver and pool")
	}

	var selected []resourcev1.ResourceSlice
	for _, item := range items {
		if item.Spec.Driver == driver && item.Spec.Pool.Name == pool && item.Spec.NodeName != nil &&
			*item.Spec.NodeName == node && item.DeletionTimestamp == nil {
			selected = append(selected, item)
		}
	}

	if len(selected) == 0 {
		return nil, fmt.Errorf("no GPU ResourceSlices for node %s pool %s", node, pool)
	}

	var gpuCount int
	generation := selected[0].Spec.Pool.Generation
	for _, item := range selected {
		if item.Spec.Pool.Generation != generation || item.Spec.Pool.ResourceSliceCount != int64(len(selected)) {
			return nil, fmt.Errorf("GPU pool %s is incomplete or has mixed generations", pool)
		}
		gpuCount += countDRAGPUDevices(item.Spec.Devices)
	}

	if gpuCount == 0 {
		return nil, fmt.Errorf("pool %s contains no GPU devices", pool)
	}

	slices.SortFunc(selected, func(a, b resourcev1.ResourceSlice) int { return strings.Compare(a.Name, b.Name) })
	return selected, nil
}

// slicesRecreated rejects surviving original objects and requires the same pool's device inventory.
func slicesRecreated(before, after []resourcev1.ResourceSlice) error {
	oldUIDs := map[string]bool{}
	oldDevices := map[string]bool{}
	for _, item := range before {
		oldUIDs[string(item.UID)] = true
		for _, device := range item.Spec.Devices {
			oldDevices[device.Name] = true
		}
	}
	newDevices := map[string]bool{}
	for _, item := range after {
		if item.UID == "" || oldUIDs[string(item.UID)] {
			return fmt.Errorf("ResourceSlice %s was not recreated", item.Name)
		}
		for _, device := range item.Spec.Devices {
			newDevices[device.Name] = true
		}
	}
	if len(oldDevices) != len(newDevices) {
		return fmt.Errorf("recreated pool device count changed")
	}
	for name := range oldDevices {
		if !newDevices[name] {
			return fmt.Errorf("recreated pool lost device %s", name)
		}
	}
	return nil
}
