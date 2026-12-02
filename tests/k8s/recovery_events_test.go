//go:build k8s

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
	"encoding/json"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
)

// shouldFindDRAHostengine resolves the Service the exporter uses, restricted to its node.
func shouldFindDRAHostengine(ctx context.Context, exporter *corev1.Pod) *corev1.Pod {
	output, err := kubectlGetJSON(ctx, "-n", exporter.Namespace, "get", "service", "nvidia-dcgm-dra")
	Expect(err).NotTo(HaveOccurred())
	var service corev1.Service
	Expect(json.Unmarshal(output, &service)).To(Succeed())
	Expect(service.Spec.Selector).NotTo(BeEmpty(), "DCGM Service must select owned pods")
	pods, err := kubeClient.GetPodsByLabel(ctx, exporter.Namespace, service.Spec.Selector)
	Expect(err).NotTo(HaveOccurred())
	var selected []corev1.Pod
	for _, pod := range pods {
		if pod.Spec.NodeName == exporter.Spec.NodeName && pod.Status.Phase == corev1.PodRunning && controllerUID(pod) != "" {
			selected = append(selected, pod)
		}
	}
	Expect(selected).To(HaveLen(1), "DCGM Service must select exactly one owned hostengine on the exporter node")
	return &selected[0]
}

// shouldReplaceOwnedPod deletes one controller-owned pod and waits for its ready replacement.
func shouldReplaceOwnedPod(ctx context.Context, old corev1.Pod) *corev1.Pod {
	Expect(controllerUID(old)).NotTo(BeEmpty(), "refuse to delete an unowned pod")
	shouldRunKubectl(ctx, "-n", old.Namespace, "delete", "pod", old.Name, "--wait=true", "--timeout=60s")

	var replacement *corev1.Pod
	Eventually(func() error {
		output, err := kubectlGetJSON(ctx, "-n", old.Namespace, "get", "pods")
		if err != nil {
			return err
		}
		var pods corev1.PodList
		if err := json.Unmarshal(output, &pods); err != nil {
			return err
		}
		replacement, err = replacementOwnedPod(pods.Items, old)
		return err
	}).WithContext(ctx).WithTimeout(2 * time.Minute).WithPolling(time.Second).Should(Succeed())

	shouldCheckIfPodIsReady(ctx, kubeClient, replacement.Namespace, replacement.Name)
	replacement, err := kubeClient.GetPod(ctx, replacement.Namespace, replacement.Name)
	Expect(err).NotTo(HaveOccurred())

	return replacement
}

// shouldReplaceNodeGPUSlices deletes only the allocation's node pool and returns its complete replacement.
func shouldReplaceNodeGPUSlices(ctx context.Context, node string, allocation regularDRAAllocation) []resourcev1.ResourceSlice {
	before := shouldReadNodeGPUSlices(ctx, node, allocation)
	args := []string{"delete", "resourceslices.v1.resource.k8s.io"}
	for _, item := range before {
		args = append(args, item.Name)
	}
	args = append(args, "--wait=true", "--timeout=60s")
	shouldRunKubectl(ctx, args...)
	var recreated []resourcev1.ResourceSlice
	Eventually(func() error {
		output, err := kubectlGetJSON(ctx, "get", "resourceslices.v1.resource.k8s.io")
		if err != nil {
			return err
		}
		var list resourcev1.ResourceSliceList
		if err := json.Unmarshal(output, &list); err != nil {
			return err
		}
		after, err := nodeGPUSlices(list.Items, node, allocation.Driver, allocation.Pool)
		if err != nil {
			return err
		}
		if err := slicesRecreated(before, after); err != nil {
			return err
		}
		recreated = after
		return nil
	}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())
	return recreated
}

// shouldReadNodeGPUSlices reads the complete pool before a destructive test action.
func shouldReadNodeGPUSlices(ctx context.Context, node string, allocation regularDRAAllocation) []resourcev1.ResourceSlice {
	output, err := kubectlGetJSON(ctx, "get", "resourceslices.v1.resource.k8s.io")
	Expect(err).NotTo(HaveOccurred())
	var list resourcev1.ResourceSliceList
	Expect(json.Unmarshal(output, &list)).To(Succeed())
	selected, err := nodeGPUSlices(list.Items, node, allocation.Driver, allocation.Pool)
	Expect(err).NotTo(HaveOccurred())
	return selected
}

// shouldWaitForRegistryRecovery requires the recreated pool before a matching completed build or fresh-process cache sync.
// It uses logs and pod status only, without warming /metrics.
func shouldWaitForRegistryRecovery(ctx context.Context, before *corev1.Pod, recreated []resourcev1.ResourceSlice) {
	want, err := draPoolIdentityFromSlices(recreated)
	Expect(err).NotTo(HaveOccurred())
	old := before.Status.ContainerStatuses[0]
	Eventually(func() error {
		current, err := kubeClient.GetPod(ctx, before.Namespace, before.Name)
		if err != nil {
			return err
		}
		if err := exporterContainerRecoveryError(before, current); err != nil {
			return err
		}
		container := current.Status.ContainerStatuses[0]
		logs, err := kubeClient.GetPodLogs(ctx, before.Namespace, before.Name, old.Name, nil)
		if err != nil {
			return err
		}
		return draRegistryRecoveryEvidence(logs, want, container.ContainerID != old.ContainerID)
	}).WithContext(ctx).WithTimeout(90 * time.Second).WithPolling(time.Second).Should(Succeed())
}
