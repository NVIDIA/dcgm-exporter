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

	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"

	"github.com/NVIDIA/dcgm-exporter/tests/internal/metriccontract"
)

// hostengineReplacementTopology changes only the owned hostengine's expected pod and generated claim names.
// Every other sample label, entity and family remains subject to the full topology comparison.
func hostengineReplacementTopology(metrics []byte, before, after corev1.Pod) (metriccontract.TopologySnapshot, error) {
	if before.Namespace == "" || before.Namespace != after.Namespace || before.Name == "" || after.Name == "" || before.Name == after.Name {
		return nil, fmt.Errorf("hostengine replacement requires distinct pod names in the same namespace")
	}

	oldClaim, err := hostengineAdministrativeClaim(before)
	if err != nil {
		return nil, err
	}

	newClaim, err := hostengineAdministrativeClaim(after)
	if err != nil {
		return nil, err
	}

	if oldClaim.logical != newClaim.logical || oldClaim.template != newClaim.template || oldClaim.container != newClaim.container {
		return nil, fmt.Errorf("hostengine replacement changed the logical claim, template or container")
	}

	families, err := metriccontract.ParseText(metrics)
	if err != nil {
		return nil, err
	}

	owner := hostengineSampleOwner{namespace: before.Namespace, pod: before.Name, container: oldClaim.container, claim: oldClaim.generated}
	if err := replaceHostengineMetrics(families, owner, after.Name, newClaim.generated); err != nil {
		return nil, err
	}

	return metriccontract.SnapshotTopologyFamilies(families)
}

// hostengineClaim identifies the template claim consumed by the administrative container.
type hostengineClaim struct {
	logical, template, container, generated string
}

// hostengineAdministrativeClaim requires one container consuming one resolved template claim.
func hostengineAdministrativeClaim(pod corev1.Pod) (hostengineClaim, error) {
	if len(pod.Spec.Containers) != 1 || pod.Spec.Containers[0].Name == "" || len(pod.Spec.ResourceClaims) != 1 || len(pod.Status.ResourceClaimStatuses) != 1 {
		return hostengineClaim{}, fmt.Errorf("hostengine pod %s needs one container and one resolved template claim", pod.Name)
	}

	claim, status := pod.Spec.ResourceClaims[0], pod.Status.ResourceClaimStatuses[0]
	consumed := pod.Spec.Containers[0].Resources.Claims
	if claim.Name == "" || claim.ResourceClaimTemplateName == nil || *claim.ResourceClaimTemplateName == "" || claim.ResourceClaimName != nil ||
		status.Name != claim.Name || status.ResourceClaimName == nil || *status.ResourceClaimName == "" || len(consumed) != 1 || consumed[0].Name != claim.Name {
		return hostengineClaim{}, fmt.Errorf("hostengine pod %s has an incomplete or unknown administrative claim mapping", pod.Name)
	}

	return hostengineClaim{logical: claim.Name, template: *claim.ResourceClaimTemplateName, container: pod.Spec.Containers[0].Name, generated: *status.ResourceClaimName}, nil
}

// hostengineSampleOwner identifies the pod and administrative claim on baseline samples.
type hostengineSampleOwner struct {
	namespace, pod, container, claim string
}

// replaceHostengineSample updates only samples attributed to the replaced hostengine after checking their ownership.
func replaceHostengineSample(name string, sample *dto.Metric, owner hostengineSampleOwner, newPod, newClaim string) (bool, error) {
	labels := regularDRAMetricLabels(sample.Label)
	if labels["pod"] != owner.pod {
		return false, nil
	}

	if labels["namespace"] != owner.namespace || labels["container"] != owner.container || labels["dra_claim_namespace"] != owner.namespace || labels["dra_claim_name"] != owner.claim {
		return false, fmt.Errorf("%s has mismatched hostengine namespace, container or administrative claim: %v", name, labels)
	}

	for _, label := range sample.Label {
		switch label.GetName() {
		case "pod":
			replacement := newPod
			label.Value = &replacement
		case "dra_claim_name":
			label.Value = &newClaim
		}
	}
	return true, nil
}

// replaceHostengineMetrics rewrites only the owned hostengine's labels in the parsed DCGM families.
func replaceHostengineMetrics(families map[string]*dto.MetricFamily, owner hostengineSampleOwner, newPod, newClaim string) error {
	matched := false
	for name, family := range families {
		if !strings.HasPrefix(name, "DCGM_") {
			continue
		}

		for _, sample := range family.Metric {
			replaced, err := replaceHostengineSample(name, sample, owner, newPod, newClaim)
			if err != nil {
				return err
			}
			matched = matched || replaced
		}
	}

	if !matched {
		return fmt.Errorf("baseline has no samples for owned hostengine %s/%s", owner.namespace, owner.pod)
	}

	return nil
}
