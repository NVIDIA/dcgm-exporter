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

package transformation

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	resourcev1beta1 "k8s.io/api/resource/v1beta1"
	"k8s.io/client-go/tools/cache"
)

// claimLookupFunc verifies workload access for an exact allocated claim device.
// An error means access could not be verified, so attribution must be omitted.
type claimLookupFunc func(namespace, name, driver, pool, device string, selected claimRequestSelector) (bool, error)

// claimRequestSelector reports whether the container consumes an allocation request.
// An error means the pod metadata needed to make that decision is unavailable.
type claimRequestSelector func(request string) (bool, error)

// makeClaimLookup reads allocation results from either supported claim cache.
// A nil adminAccess flag denotes normal access. Any normal result for the exact
// device preserves workload attribution only when its request is selected by the container.
func makeClaimLookup(store cache.Store) claimLookupFunc {
	return func(namespace, name, driver, pool, device string, selected claimRequestSelector) (bool, error) {
		obj, exists, err := store.GetByKey(namespace + "/" + name)
		if err != nil {
			return false, fmt.Errorf("read ResourceClaim cache: %w", err)
		}
		if !exists {
			return false, fmt.Errorf("ResourceClaim %s/%s is not cached", namespace, name)
		}

		matched := false
		switch claim := obj.(type) {
		case *resourcev1.ResourceClaim:
			if claim.Status.Allocation != nil {
				for _, result := range claim.Status.Allocation.Devices.Results {
					if result.Driver == driver && result.Pool == pool && result.Device == device {
						matched = true
						if result.AdminAccess == nil || !*result.AdminAccess {
							allowed, err := selected(result.Request)
							if err != nil {
								return false, err
							}
							if allowed {
								return true, nil
							}
						}
					}
				}
			}
		case *resourcev1beta1.ResourceClaim:
			if claim.Status.Allocation != nil {
				for _, result := range claim.Status.Allocation.Devices.Results {
					if result.Driver == driver && result.Pool == pool && result.Device == device {
						matched = true
						if result.AdminAccess == nil || !*result.AdminAccess {
							allowed, err := selected(result.Request)
							if err != nil {
								return false, err
							}
							if allowed {
								return true, nil
							}
						}
					}
				}
			}
		default:
			return false, fmt.Errorf("unexpected ResourceClaim cache object %T", obj)
		}
		if !matched {
			return false, fmt.Errorf("ResourceClaim %s/%s has no allocation for %s/%s/%s", namespace, name, driver, pool, device)
		}

		return false, nil
	}
}

// draRequestSelector resolves the container's selected requests once per claim
// from the Pod informer. Kubelet pod-resources data does not carry this selection.
func (p *PodMapper) draRequestSelector(namespace, podName, containerName, claimNamespace, claimName string) claimRequestSelector {
	var requests []string
	var loaded bool
	var loadErr error

	return func(request string) (bool, error) {
		if !loaded {
			loaded = true
			switch {
			case namespace != claimNamespace:
				loadErr = fmt.Errorf("ResourceClaim %s/%s is outside pod namespace %s", claimNamespace, claimName, namespace)
			case p.podLister == nil || (p.podInformerSynced != nil && !p.podInformerSynced()):
				loadErr = fmt.Errorf("pod cache is unavailable for DRA request selection")
			default:
				pod, err := p.podLister.Pods(namespace).Get(podName)
				if err != nil {
					loadErr = fmt.Errorf("read pod %s/%s for DRA request selection: %w", namespace, podName, err)
				} else {
					requests, loadErr = containerClaimRequests(pod, containerName, claimName)
				}
			}
		}
		if loadErr != nil {
			return false, loadErr
		}

		for _, selected := range requests {
			// A parent request selects whichever prioritized subrequest was allocated.
			if selected == "" || request == selected || strings.HasPrefix(request, selected+"/") {
				return true, nil
			}
		}

		return false, nil
	}
}

// containerClaimRequests returns the request names a container selects from a
// claim. An empty name selects all requests; an empty slice selects none.
func containerClaimRequests(pod *corev1.Pod, containerName, claimName string) ([]string, error) {
	var claims []corev1.ResourceClaim
	found := false
	for _, containers := range [][]corev1.Container{pod.Spec.Containers, pod.Spec.InitContainers} {
		for _, container := range containers {
			if container.Name == containerName {
				claims = container.Resources.Claims
				found = true
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("container %s is not cached in pod %s/%s", containerName, pod.Namespace, pod.Name)
	}

	aliases := make(map[string]bool)
	for _, claim := range pod.Spec.ResourceClaims {
		if claim.ResourceClaimName != nil && *claim.ResourceClaimName == claimName {
			aliases[claim.Name] = true
		}
	}
	for _, status := range pod.Status.ResourceClaimStatuses {
		if status.ResourceClaimName != nil && *status.ResourceClaimName == claimName {
			aliases[status.Name] = true
		}
	}

	var requests []string
	for _, claim := range claims {
		if aliases[claim.Name] {
			requests = append(requests, claim.Request)
		}
	}
	if extended := pod.Status.ExtendedResourceClaimStatus; extended != nil && extended.ResourceClaimName == claimName {
		for _, mapping := range extended.RequestMappings {
			if mapping.ContainerName == containerName {
				requests = append(requests, mapping.RequestName)
			}
		}
	}

	return requests, nil
}
