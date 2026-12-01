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
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	resourcev1beta1 "k8s.io/api/resource/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	podresourcesapi "k8s.io/kubelet/pkg/apis/podresources/v1"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/collector"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
)

// allocatedClaim creates a v1 claim whose allocation is independent of request spec.
func allocatedClaim(namespace, name string, results ...resourcev1.DeviceRequestAllocationResult) *resourcev1.ResourceClaim {
	return &resourcev1.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Status: resourcev1.ResourceClaimStatus{Allocation: &resourcev1.AllocationResult{
			Devices: resourcev1.DeviceAllocationResult{Results: results},
		}},
	}
}

// claimResult identifies a device with normal, admin, or unspecified access.
func claimResult(driver, pool, device string, admin *bool) resourcev1.DeviceRequestAllocationResult {
	return resourcev1.DeviceRequestAllocationResult{Driver: driver, Pool: pool, Device: device, AdminAccess: admin}
}

// claimAsBeta copies allocation results into the supported beta API fixture.
func claimAsBeta(claim *resourcev1.ResourceClaim) *resourcev1beta1.ResourceClaim {
	beta := &resourcev1beta1.ResourceClaim{ObjectMeta: claim.ObjectMeta}
	if claim.Status.Allocation != nil {
		beta.Status.Allocation = &resourcev1beta1.AllocationResult{}
		for _, r := range claim.Status.Allocation.Devices.Results {
			beta.Status.Allocation.Devices.Results = append(beta.Status.Allocation.Devices.Results,
				resourcev1beta1.DeviceRequestAllocationResult{Request: r.Request, Driver: r.Driver, Pool: r.Pool, Device: r.Device, AdminAccess: r.AdminAccess})
		}
	}
	return beta
}

// TestDRAClaimLookup verifies allocation access and exact device identity for both APIs.
func TestDRAClaimLookup(t *testing.T) {
	admin, normal := true, false
	tests := []struct {
		name      string
		claim     *resourcev1.ResourceClaim
		want      bool
		wantError bool
	}{
		{name: "admin", claim: allocatedClaim("ns", "claim", claimResult(DRAGPUDriverName, "pool", "gpu", &admin))},
		{name: "normal", claim: allocatedClaim("ns", "claim", claimResult(DRAGPUDriverName, "pool", "gpu", &normal)), want: true},
		{name: "unset admin flag", claim: allocatedClaim("ns", "claim", claimResult(DRAGPUDriverName, "pool", "gpu", nil)), want: true},
		{name: "mixed results same device", claim: allocatedClaim("ns", "claim", claimResult(DRAGPUDriverName, "pool", "gpu", &admin), claimResult(DRAGPUDriverName, "pool", "gpu", &normal)), want: true},
		{name: "normal result for other device", claim: allocatedClaim("ns", "claim", claimResult(DRAGPUDriverName, "pool", "gpu", &admin), claimResult(DRAGPUDriverName, "pool", "other", &normal))},
		{name: "other namespace", claim: allocatedClaim("other", "claim", claimResult(DRAGPUDriverName, "pool", "gpu", nil)), wantError: true},
		{name: "other name", claim: allocatedClaim("ns", "other", claimResult(DRAGPUDriverName, "pool", "gpu", nil)), wantError: true},
		{name: "other driver", claim: allocatedClaim("ns", "claim", claimResult("other", "pool", "gpu", nil)), wantError: true},
		{name: "other pool", claim: allocatedClaim("ns", "claim", claimResult(DRAGPUDriverName, "other", "gpu", nil)), wantError: true},
		{name: "other device", claim: allocatedClaim("ns", "claim", claimResult(DRAGPUDriverName, "pool", "other", nil)), wantError: true},
		{name: "unallocated", claim: &resourcev1.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "claim"}}, wantError: true},
		{name: "missing claim", wantError: true},
	}
	for _, beta := range []bool{false, true} {
		for _, tc := range tests {
			t.Run(fmt.Sprintf("beta=%t/%s", beta, tc.name), func(t *testing.T) {
				store := cache.NewStore(cache.MetaNamespaceKeyFunc)
				if tc.claim != nil {
					var obj any = tc.claim
					if beta {
						obj = claimAsBeta(tc.claim)
					}
					require.NoError(t, store.Add(obj))
				}
				got, err := makeClaimLookup(store)("ns", "claim", DRAGPUDriverName, "pool", "gpu", selectAllClaimRequests)
				assert.Equal(t, tc.want, got)
				if tc.wantError {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
			})
		}
	}
}

// claimedPod builds kubelet data for one container holding the named claims.
func claimedPod(name string, claims ...string) *podresourcesapi.PodResources {
	container := &podresourcesapi.ContainerResources{Name: "main"}
	for _, claim := range claims {
		container.DynamicResources = append(container.DynamicResources, &podresourcesapi.DynamicResource{
			ClaimName: claim, ClaimNamespace: "team",
			ClaimResources: []*podresourcesapi.ClaimResource{{DriverName: DRAGPUDriverName, PoolName: "node-a", DeviceName: "gpu-0"}},
		})
	}
	return &podresourcesapi.PodResources{Name: name, Namespace: "team", Containers: []*podresourcesapi.ContainerResources{container}}
}

// TestDRAAdminAttribution verifies filtering before deduplication and both enrichment paths.
func TestDRAAdminAttribution(t *testing.T) {
	admin := true
	tests := []struct {
		name     string
		pods     []*podresourcesapi.PodResources
		wantPods []string
	}{
		{name: "admin only", pods: []*podresourcesapi.PodResources{claimedPod("exporter", "admin"), claimedPod("observer", "admin")}},
		{name: "one workload plus admins", pods: []*podresourcesapi.PodResources{claimedPod("exporter", "admin"), claimedPod("train", "normal"), claimedPod("observer", "admin")}, wantPods: []string{"train"}},
		{name: "shared normal plus admins", pods: []*podresourcesapi.PodResources{claimedPod("exporter", "admin"), claimedPod("train", "normal"), claimedPod("infer", "normal"), claimedPod("observer", "admin")}, wantPods: []string{"train", "infer"}},
		{name: "same pod admin first", pods: []*podresourcesapi.PodResources{claimedPod("train", "admin", "normal", "normal")}, wantPods: []string{"train"}},
		{name: "same pod normal first", pods: []*podresourcesapi.PodResources{claimedPod("train", "normal", "admin")}, wantPods: []string{"train"}},
		{name: "missing claim", pods: []*podresourcesapi.PodResources{claimedPod("unknown", "missing")}, wantPods: []string{"unknown"}},
	}
	for _, tc := range tests {
		for _, virtual := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/virtual=%t", tc.name, virtual), func(t *testing.T) {
				store := cache.NewStore(cache.MetaNamespaceKeyFunc)
				require.NoError(t, store.Add(allocatedClaim("team", "admin", claimResult(DRAGPUDriverName, "node-a", "gpu-0", &admin))))
				require.NoError(t, store.Add(allocatedClaim("team", "normal", claimResult(DRAGPUDriverName, "node-a", "gpu-0", nil))))
				manager := newTestDRAManagerWithDevices(map[string]testDRADeviceMapping{"node-a/gpu-0": {uuid: "GPU-test"}})
				manager.claimLookup = makeClaimLookup(store)
				mapper := &PodMapper{Config: &appconfig.Config{KubernetesEnableDRA: true, KubernetesGPUIdType: appconfig.GPUUID}, ResourceSliceManager: manager}
				cacheDRAFixturePods(t, mapper, tc.pods)
				mappings := mapper.toDeviceToPodsDRA(&podresourcesapi.ListPodResourcesResponse{PodResources: tc.pods}, nil)
				require.Len(t, mappings["GPU-test"], len(tc.wantPods))
				counter := counters.Counter{FieldName: "DCGM_FI_DEV_POWER_USAGE"}
				sample := draSample("GPU-test")
				sample.Value = "123.45"
				metrics := collector.MetricsByCounter{counter: {sample}}
				group := func() dcgm.Field_Entity_Group { return dcgm.FE_GPU }
				if virtual {
					enriched, err := mapper.enrichVirtualGPUCounter(metrics[counter], counter, map[string][]PodInfo{}, mappings, nil, group)
					require.NoError(t, err)
					metrics[counter] = enriched
				} else {
					require.NoError(t, mapper.enrichDRAMetrics(metrics, mappings, group))
				}
				if len(tc.wantPods) == 0 {
					require.Equal(t, []collector.Metric{sample}, metrics[counter])
				} else {
					require.Len(t, metrics[counter], len(tc.wantPods))
					for i, metric := range metrics[counter] {
						assert.Equal(t, tc.wantPods[i], metric.Attributes[podAttribute])
						expectedClaim := "normal"
						if tc.name == "missing claim" {
							expectedClaim = "missing"
						}
						assert.Equal(t, expectedClaim, metric.Attributes[draClaimName])
						assert.Equal(t, "123.45", metric.Value)
					}
				}
				assert.Empty(t, sample.Attributes, "enrichment must not mutate the original sample")
			})
		}
	}
}

// TestDRAClaimInformerLifecycle verifies claim changes, deletion, and namespace isolation through real informers.
func TestDRAClaimInformerLifecycle(t *testing.T) {
	previous := getKubeClientFunc
	t.Cleanup(func() { getKubeClientFunc = previous })
	admin := true
	for _, beta := range []bool{false, true} {
		t.Run(fmt.Sprintf("beta=%t", beta), func(t *testing.T) {
			version := resourcev1.SchemeGroupVersion.String()
			if beta {
				version = resourcev1beta1.SchemeGroupVersion.String()
			}
			claim := allocatedClaim("team", "claim", claimResult(DRAGPUDriverName, "node-a", "gpu-0", &admin))
			var object runtime.Object = claim
			if beta {
				object = claimAsBeta(claim)
			}
			client := fakeClientWithResourcesAndObjects([]*metav1.APIResourceList{{GroupVersion: version, APIResources: []metav1.APIResource{resourceSlicesAPIResource}}}, object)
			getKubeClientFunc = func() (kubernetes.Interface, error) { return client, nil }
			manager, err := newDRAResourceSliceManager(context.Background(), nil, "team", "team")
			require.NoError(t, err)
			defer manager.Stop()
			lookup := func() (bool, error) {
				return manager.claimLookup("team", "claim", DRAGPUDriverName, "node-a", "gpu-0", selectAllClaimRequests)
			}
			require.Eventually(t, func() bool { workload, err := lookup(); return err == nil && !workload }, time.Second, time.Millisecond)
			require.Len(t, manager.claimFactories, 1, "duplicate namespaces must share one watch")
			outside, err := manager.claimLookup("other", "claim", DRAGPUDriverName, "node-a", "gpu-0", selectAllClaimRequests)
			require.NoError(t, err)
			require.True(t, outside, "unwatched namespaces retain existing attribution")
			for _, action := range client.Actions() {
				if list, ok := action.(k8stesting.ListAction); ok && action.GetResource().Resource == "resourceclaims" {
					require.Equal(t, "team", action.GetNamespace())
					require.Empty(t, list.GetListRestrictions().Fields.String(), "claims must not inherit the slice driver selector")
				}
			}
			claim.Status.Allocation.Devices.Results[0].AdminAccess = nil
			if beta {
				_, err = client.ResourceV1beta1().ResourceClaims("team").UpdateStatus(context.Background(), claimAsBeta(claim), metav1.UpdateOptions{})
			} else {
				_, err = client.ResourceV1().ResourceClaims("team").UpdateStatus(context.Background(), claim, metav1.UpdateOptions{})
			}
			require.NoError(t, err)
			require.Eventually(t, func() bool { allowed, err := lookup(); return err == nil && allowed }, time.Second, time.Millisecond)
			claim.Status.Allocation.Devices.Results[0].AdminAccess = &admin
			if beta {
				_, err = client.ResourceV1beta1().ResourceClaims("team").UpdateStatus(context.Background(), claimAsBeta(claim), metav1.UpdateOptions{})
			} else {
				_, err = client.ResourceV1().ResourceClaims("team").UpdateStatus(context.Background(), claim, metav1.UpdateOptions{})
			}
			require.NoError(t, err)
			require.Eventually(t, func() bool { allowed, err := lookup(); return err == nil && !allowed }, time.Second, time.Millisecond)

			if beta {
				err = client.ResourceV1beta1().ResourceClaims("team").Delete(context.Background(), "claim", metav1.DeleteOptions{})
			} else {
				err = client.ResourceV1().ResourceClaims("team").Delete(context.Background(), "claim", metav1.DeleteOptions{})
			}
			require.NoError(t, err)
			require.Eventually(t, func() bool { _, err := lookup(); return err != nil }, time.Second, time.Millisecond)
		})
	}
}

// TestDRAClaimCachePermissionFailure checks namespace isolation, fail-open
// attribution and recovery after ResourceClaim read permission is restored.
func TestDRAClaimCachePermissionFailure(t *testing.T) {
	previousClient := getKubeClientFunc
	t.Cleanup(func() { getKubeClientFunc = previousClient })
	admin := true
	claim := allocatedClaim("team", "admin", claimResult(DRAGPUDriverName, "node-a", "gpu-0", &admin))
	other := claim.DeepCopy()
	other.Namespace = "other-observer"
	client := fakeClientWithResourcesAndObjects([]*metav1.APIResourceList{{GroupVersion: resourcev1.SchemeGroupVersion.String(), APIResources: []metav1.APIResource{resourceSlicesAPIResource}}}, claim, other)
	var permitted atomic.Bool
	client.PrependReactor("list", "resourceclaims", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == "team" && !permitted.Load() {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "resource.k8s.io", Resource: "resourceclaims"}, "", errors.New("RBAC denied"))
		}

		return false, nil, nil
	})
	getKubeClientFunc = func() (kubernetes.Interface, error) { return client, nil }
	manager, err := newDRAResourceSliceManager(context.Background(), nil, "team", "other-observer")
	require.NoError(t, err)
	defer manager.Stop()
	require.Len(t, manager.claimFactories, 2)
	_, err = manager.claimLookup("team", "admin", DRAGPUDriverName, "node-a", "gpu-0", selectAllClaimRequests)
	require.ErrorContains(t, err, "not synchronized")
	require.Eventually(t, func() bool {
		workload, err := manager.claimLookup("other-observer", "admin", DRAGPUDriverName, "node-a", "gpu-0", selectAllClaimRequests)
		return err == nil && !workload
	}, time.Second, time.Millisecond)

	// Claim filtering must not suppress a pod while its namespace lacks permission.
	manager.lookup = newTestDRAManagerWithDevices(map[string]testDRADeviceMapping{"node-a/gpu-0": {uuid: "GPU-test"}}).lookup
	mapper := &PodMapper{Config: &appconfig.Config{KubernetesEnableDRA: true}, ResourceSliceManager: manager}
	response := &podresourcesapi.ListPodResourcesResponse{PodResources: []*podresourcesapi.PodResources{claimedPod("observer", "admin")}}
	require.Len(t, mapper.toDeviceToPodsDRA(response, nil)["GPU-test"], 1)

	permitted.Store(true)
	require.Eventually(t, func() bool {
		workload, err := manager.claimLookup("team", "admin", DRAGPUDriverName, "node-a", "gpu-0", selectAllClaimRequests)
		return err == nil && !workload
	}, 5*time.Second, 5*time.Millisecond)
	require.Empty(t, mapper.toDeviceToPodsDRA(response, nil), "recovered claim metadata excludes the verified observer")
}

// selectAllClaimRequests models a container consuming the whole claim.
func selectAllClaimRequests(string) (bool, error) { return true, nil }

// cacheDRAFixturePods supplies whole-claim Pod metadata for kubelet fixtures.
func cacheDRAFixturePods(t *testing.T, mapper *PodMapper, resources []*podresourcesapi.PodResources) {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, resource := range resources {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: resource.Name, Namespace: resource.Namespace}}
		seen := make(map[string]bool)
		for _, container := range resource.Containers {
			podContainer := corev1.Container{Name: container.Name}
			for _, dr := range container.DynamicResources {
				name := dr.ClaimName
				if !seen[name] {
					pod.Spec.ResourceClaims = append(pod.Spec.ResourceClaims, corev1.PodResourceClaim{Name: name, ResourceClaimName: &name})
					seen[name] = true
				}
				podContainer.Resources.Claims = append(podContainer.Resources.Claims, corev1.ResourceClaim{Name: name})
			}
			pod.Spec.Containers = append(pod.Spec.Containers, podContainer)
		}
		require.NoError(t, indexer.Add(pod))
	}
	mapper.podLister = corelisters.NewPodLister(indexer)
	mapper.podInformerSynced = func() bool { return true }
}

// TestDRARequestScopedMappings checks container request selection and preserves
// attribution when Pod metadata is incomplete.
func TestDRARequestScopedMappings(t *testing.T) {
	tests := []struct {
		name                   string
		requests               []string
		resultRequest          string
		template               bool
		init                   bool
		extended               bool
		missingClaimStatus     bool
		unresolvedClaimName    bool
		missingRequestMappings bool
		missingPod             bool
		missingContainer       bool
		unsynced               bool
		sameDevice             bool
		foreignNamespace       bool
		wantWorkload           bool
	}{
		{name: "claim namespace differs from pod", requests: []string{"workload"}, foreignNamespace: true, wantWorkload: true},
		{name: "admin-only container", requests: []string{"observer"}},
		{name: "normal-only container", requests: []string{"workload"}, wantWorkload: true},
		{name: "whole claim", requests: []string{""}, wantWorkload: true},
		{name: "multiple selected requests", requests: []string{"observer", "workload"}, wantWorkload: true},
		{name: "unselected request", requests: []string{"unselected"}},
		{name: "template status missing", requests: []string{"workload"}, template: true, missingClaimStatus: true, wantWorkload: true},
		{name: "init template status missing", requests: []string{"workload"}, template: true, init: true, missingClaimStatus: true, wantWorkload: true},
		{name: "template claim name unresolved", requests: []string{"workload"}, template: true, unresolvedClaimName: true, wantWorkload: true},
		{name: "extended claim status missing", requests: []string{"workload"}, extended: true, missingClaimStatus: true, wantWorkload: true},
		{name: "extended container mapping missing", requests: []string{"workload"}, extended: true, missingRequestMappings: true, wantWorkload: true},
		{name: "known claim unselected by container"},
		{name: "template admin-only", requests: []string{"observer"}, template: true},
		{name: "template normal-only", requests: []string{"workload"}, template: true, wantWorkload: true},
		{name: "init admin-only", requests: []string{"observer"}, init: true},
		{name: "init normal-only", requests: []string{"workload"}, init: true, wantWorkload: true},
		{name: "parent request selects subrequest", requests: []string{"workload"}, resultRequest: "workload/first", wantWorkload: true},
		{name: "specific subrequest", requests: []string{"workload/first"}, resultRequest: "workload/first", wantWorkload: true},
		{name: "other subrequest", requests: []string{"workload/second"}, resultRequest: "workload/first"},
		{name: "request prefix is not a match", requests: []string{"work"}},
		{name: "missing Pod metadata", requests: []string{"workload"}, missingPod: true, wantWorkload: true},
		{name: "missing container", requests: []string{"workload"}, missingContainer: true, wantWorkload: true},
		{name: "Pod cache not synced", requests: []string{"workload"}, unsynced: true, wantWorkload: true},
		{name: "extended resource selects normal request", requests: []string{"workload"}, extended: true, wantWorkload: true},
		{name: "extended resource selects admin request", requests: []string{"observer"}, extended: true},
		{name: "same device admin-only", requests: []string{"observer"}, sameDevice: true},
		{name: "same device normal-only", requests: []string{"workload"}, sameDevice: true, wantWorkload: true},
	}
	admin := true
	for _, beta := range []bool{false, true} {
		for _, tc := range tests {
			t.Run(fmt.Sprintf("beta=%t/%s", beta, tc.name), func(t *testing.T) {
				normalDevice := "gpu-1"
				if tc.sameDevice {
					normalDevice = "gpu-0"
				}
				observer := claimResult(DRAGPUDriverName, "node-a", "gpu-0", &admin)
				observer.Request = "observer"
				workload := claimResult(DRAGPUDriverName, "node-a", normalDevice, nil)
				workload.Request = tc.resultRequest
				if workload.Request == "" {
					workload.Request = "workload"
				}
				claim := allocatedClaim("team", "mixed-claim", observer, workload)
				if tc.foreignNamespace {
					claim.Namespace = "other"
				}
				store := cache.NewStore(cache.MetaNamespaceKeyFunc)
				var object any = claim
				if beta {
					object = claimAsBeta(claim)
				}
				require.NoError(t, store.Add(object))
				devices := map[string]testDRADeviceMapping{
					"node-a/gpu-0": {uuid: "GPU-admin"},
					"node-a/gpu-1": {uuid: "GPU-workload"},
				}
				manager := newTestDRAManagerWithDevices(devices)
				manager.claimLookup = makeClaimLookup(store)
				resource := claimedPod("pod", "mixed-claim")
				if tc.foreignNamespace {
					resource.Containers[0].DynamicResources[0].ClaimNamespace = "other"
				}
				if !tc.sameDevice {
					dynamic := resource.Containers[0].DynamicResources[0]
					dynamic.ClaimResources = append(dynamic.ClaimResources, &podresourcesapi.ClaimResource{DriverName: DRAGPUDriverName, PoolName: "node-a", DeviceName: normalDevice})
				}
				mapper := &PodMapper{Config: &appconfig.Config{KubernetesEnableDRA: true}, ResourceSliceManager: manager}
				cacheDRAFixturePods(t, mapper, []*podresourcesapi.PodResources{resource})
				pod, err := mapper.podLister.Pods("team").Get("pod")
				require.NoError(t, err)
				pod = pod.DeepCopy()
				pod.Spec.Containers[0].Resources.Claims = nil
				for _, request := range tc.requests {
					pod.Spec.Containers[0].Resources.Claims = append(pod.Spec.Containers[0].Resources.Claims, corev1.ResourceClaim{Name: "mixed-claim", Request: request})
				}
				if tc.template {
					template := "template"
					name := "mixed-claim"
					pod.Spec.ResourceClaims[0].ResourceClaimName = nil
					pod.Spec.ResourceClaims[0].ResourceClaimTemplateName = &template
					pod.Status.ResourceClaimStatuses = []corev1.PodResourceClaimStatus{{Name: "mixed-claim", ResourceClaimName: &name}}
				}
				if tc.init {
					pod.Spec.InitContainers = pod.Spec.Containers
					pod.Spec.Containers = nil
				}
				if tc.extended {
					pod.Spec.ResourceClaims = nil
					pod.Spec.Containers[0].Resources.Claims = nil
					pod.Status.ExtendedResourceClaimStatus = &corev1.PodExtendedResourceClaimStatus{ResourceClaimName: "mixed-claim"}
					for _, request := range tc.requests {
						pod.Status.ExtendedResourceClaimStatus.RequestMappings = append(pod.Status.ExtendedResourceClaimStatus.RequestMappings,
							corev1.ContainerExtendedResourceRequest{ContainerName: "main", RequestName: request})
					}
					// Another container's normal request cannot supply this one's attribution.
					pod.Status.ExtendedResourceClaimStatus.RequestMappings = append(pod.Status.ExtendedResourceClaimStatus.RequestMappings,
						corev1.ContainerExtendedResourceRequest{ContainerName: "other", RequestName: "workload"})
				}
				if tc.missingClaimStatus {
					pod.Status.ResourceClaimStatuses = nil
					pod.Status.ExtendedResourceClaimStatus = nil
				}
				if tc.unresolvedClaimName {
					pod.Status.ResourceClaimStatuses[0].ResourceClaimName = nil
				}
				if tc.missingRequestMappings {
					pod.Status.ExtendedResourceClaimStatus.RequestMappings = []corev1.ContainerExtendedResourceRequest{{ContainerName: "other", RequestName: "workload"}}
				}
				if tc.missingContainer {
					pod.Spec.Containers = nil
				}
				indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
				if !tc.missingPod {
					require.NoError(t, indexer.Add(pod))
				}
				mapper.podLister = corelisters.NewPodLister(indexer)
				mapper.podInformerSynced = func() bool { return !tc.unsynced }
				mappings := mapper.toDeviceToPodsDRA(&podresourcesapi.ListPodResourcesResponse{PodResources: []*podresourcesapi.PodResources{resource}}, nil)
				if tc.wantWorkload {
					key := "GPU-workload"
					if tc.sameDevice {
						key = "GPU-admin"
					}
					require.Len(t, mappings, 1)
					require.Len(t, mappings[key], 1)
					require.Equal(t, "main", mappings[key][0].Container)
				} else {
					require.Empty(t, mappings)
				}
			})
		}
	}
}

// TestDRAClaimLookupCacheFailures denies attribution when the cache cannot be
// read or contains a non-claim object, retaining the original error for callers.
func TestDRAClaimLookupCacheFailures(t *testing.T) {
	cacheErr := errors.New("claim cache read failed")
	invalidStore := cache.NewStore(cache.MetaNamespaceKeyFunc)
	require.NoError(t, invalidStore.Add(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "normal"}}))
	tests := []struct {
		name      string
		store     cache.Store
		wantError string
		cause     error
	}{
		{
			name: "cache read error",
			store: &cache.FakeCustomStore{GetByKeyFunc: func(key string) (any, bool, error) {
				require.Equal(t, "team/normal", key)
				return nil, false, cacheErr
			}},
			wantError: "read ResourceClaim cache",
			cause:     cacheErr,
		},
		{name: "wrong cached object type", store: invalidStore, wantError: "unexpected ResourceClaim cache object"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			selected := false
			workload, err := makeClaimLookup(tc.store)("team", "normal", DRAGPUDriverName, "node-a", "gpu-0", func(string) (bool, error) {
				selected = true
				return true, nil
			})
			require.ErrorContains(t, err, tc.wantError)
			if tc.cause != nil {
				require.ErrorIs(t, err, tc.cause)
			}
			require.False(t, workload, "unverified claims cannot supply workload attribution")
			require.False(t, selected, "unverified objects cannot reach request selection")
		})
	}
}

// TestDRAAttributionSurvivesClaimCacheFailure preserves labels and limits warnings
// while claim discovery is unavailable, including after the cache recovers.
func TestDRAAttributionSurvivesClaimCacheFailure(t *testing.T) {
	logs := captureDefaultSlog(t)
	manager := newTestDRAManagerWithDevices(map[string]testDRADeviceMapping{"node-a/gpu-0": {uuid: "GPU-test"}})
	manager.claimLookup = nil
	mapper := &PodMapper{Config: &appconfig.Config{KubernetesEnableDRA: true, KubernetesGPUIdType: appconfig.GPUUID}, ResourceSliceManager: manager}
	pod := claimedPod("training", "normal")
	cacheDRAFixturePods(t, mapper, []*podresourcesapi.PodResources{pod})
	response := &podresourcesapi.ListPodResourcesResponse{PodResources: []*podresourcesapi.PodResources{pod}}
	sample := draSample("GPU-test")
	counter := counters.Counter{FieldName: "DCGM_FI_DEV_BOARD_POWER_WATTS"}
	group := func() dcgm.Field_Entity_Group { return dcgm.FE_GPU }
	for range 2 {
		mappings := mapper.toDeviceToPodsDRA(response, nil)
		require.Len(t, mappings["GPU-test"], 1)
		metrics := collector.MetricsByCounter{counter: {sample}}
		require.NoError(t, mapper.enrichDRAMetrics(metrics, mappings, group))
		require.Len(t, metrics[counter], 1)
		require.Equal(t, "training", metrics[counter][0].Attributes[podAttribute])
		require.Equal(t, sample.Value, metrics[counter][0].Value)
	}
	require.Equal(t, 1, strings.Count(logs.String(), "DRA claim cache is unavailable"), "the warning must not repeat on every scrape")

	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	require.NoError(t, store.Add(allocatedClaim("team", "normal", claimResult(DRAGPUDriverName, "node-a", "gpu-0", nil))))
	manager.claimLookup = makeClaimLookup(store)
	mappings := mapper.toDeviceToPodsDRA(response, nil)
	metrics := collector.MetricsByCounter{counter: {sample}}
	require.NoError(t, mapper.enrichDRAMetrics(metrics, mappings, group))
	require.Len(t, metrics[counter], 1)
	require.Equal(t, "training", metrics[counter][0].Attributes[podAttribute])
	require.Equal(t, "normal", metrics[counter][0].Attributes[draClaimName])
	require.Equal(t, sample.Value, metrics[counter][0].Value)
	require.Empty(t, sample.Attributes, "recovery must not mutate the original device sample")
}

// TestDRAClaimNamespaceDefaults checks own-namespace discovery and its safe fallback.
func TestDRAClaimNamespaceDefaults(t *testing.T) {
	previous := readDRAAdminNamespace
	t.Cleanup(func() { readDRAAdminNamespace = previous })
	for _, tc := range []struct {
		name, data string
		err        error
		watched    bool
	}{
		{name: "own namespace", data: "team\n", watched: true},
		{name: "missing mount", err: errors.New("missing namespace mount")},
		{name: "empty mount"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			readDRAAdminNamespace = func() ([]byte, error) { return []byte(tc.data), tc.err }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			client := fakeClientWithResources(&metav1.APIResourceList{GroupVersion: resourcev1.SchemeGroupVersion.String(), APIResources: []metav1.APIResource{resourceSlicesAPIResource}})
			manager := &DRAResourceSliceManager{cancelContext: cancel}
			manager.startClaimInformers(ctx, client, resourceSliceAPIV1, nil)
			defer manager.Stop()
			if !tc.watched {
				require.Nil(t, manager.claimLookup)
				require.Empty(t, manager.claimFactories)
				return
			}

			require.Len(t, manager.claimFactories, 1)
			require.Eventually(t, func() bool {
				_, err := manager.claimLookup("team", "absent", DRAGPUDriverName, "node-a", "gpu-0", selectAllClaimRequests)
				return err != nil && strings.Contains(err.Error(), "not cached")
			}, time.Second, time.Millisecond)
			for _, action := range client.Actions() {
				require.Equal(t, "team", action.GetNamespace())
			}
		})
	}
}

// TestDRAOptionalPodMetadataDoesNotBlock checks DRA can run with an unsynchronized Pod cache.
func TestDRAOptionalPodMetadataDoesNotBlock(t *testing.T) {
	client := fakeClientWithResources()
	mapper := &PodMapper{
		Config:             &appconfig.Config{KubernetesEnableDRA: true},
		podInformerFactory: informers.NewSharedInformerFactory(client, 0),
		podInformerSynced:  func() bool { return false },
		stopChan:           make(chan struct{}),
	}
	defer close(mapper.stopChan)
	defer mapper.podInformerFactory.Shutdown()
	done := make(chan struct{})
	go func() { mapper.Run(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("optional Pod metadata blocked DRA startup")
	}
}
