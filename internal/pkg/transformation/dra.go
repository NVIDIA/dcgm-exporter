/*
 * Copyright (c) 2025, NVIDIA CORPORATION.  All rights reserved.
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
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	resourcev1 "k8s.io/api/resource/v1"
	resourcev1beta1 "k8s.io/api/resource/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/kubeclient"
)

const (
	informerResyncPeriod   = 10 * time.Minute
	resourceSliceIndex     = "draResourceSliceDevice"
	resourceSlicePoolIndex = "draResourceSlicePool"
)

var (
	// draDynamicMIGNameRegex matches the NVIDIA DRA driver's dynamic MIG schema:
	// gpu-<parentMinor>-mig-<profile>-<profileID>-<placementStart>.
	// Source: https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/blob/main/cmd/gpu-kubelet-plugin/mig.go#L113
	// Mapping context: https://github.com/NVIDIA/dcgm-exporter/issues/714
	draDynamicMIGNameRegex            = regexp.MustCompile(`^gpu-(\d+)-mig-.+-(\d+)-(\d+)$`)
	getKubeClientFunc                 = kubeclient.GetKubeClient
	waitForResourceSliceCacheSyncFunc = cache.WaitForCacheSync
	shutdownResourceSliceFactoryFunc  = func(factory informers.SharedInformerFactory) { factory.Shutdown() }
	resourceSliceCacheSyncTimeout     = 30 * time.Second
)

// resourceSliceAPIVersion identifies which ResourceSlice API version the cluster serves.
type resourceSliceAPIVersion int

const (
	resourceSliceAPIUnknown resourceSliceAPIVersion = iota
	resourceSliceAPIV1
	resourceSliceAPIV1beta1
)

// String names the served ResourceSlice API or the unknown-version sentinel.
func (v resourceSliceAPIVersion) String() string {
	switch v {
	case resourceSliceAPIV1:
		return resourcev1.SchemeGroupVersion.String()
	case resourceSliceAPIV1beta1:
		return resourcev1beta1.SchemeGroupVersion.String()
	default:
		return "unknown"
	}
}

// detectResourceSliceAPIVersion returns the ResourceSlice API version served by
// the cluster. It prefers resource.k8s.io/v1 and falls back to v1beta1.
func detectResourceSliceAPIVersion(client kubernetes.Interface) resourceSliceAPIVersion {
	apiVersions := []struct {
		groupVersion string
		version      resourceSliceAPIVersion
	}{
		{resourcev1.SchemeGroupVersion.String(), resourceSliceAPIV1},
		{resourcev1beta1.SchemeGroupVersion.String(), resourceSliceAPIV1beta1},
	}

	for _, apiVersion := range apiVersions {
		resources, err := client.Discovery().ServerResourcesForGroupVersion(apiVersion.groupVersion)
		if err != nil {
			slog.Debug("ResourceSlice discovery failed", "groupVersion", apiVersion.groupVersion, "error", err)
			continue
		}
		for _, resource := range resources.APIResources {
			if resource.Name == "resourceslices" {
				return apiVersion.version
			}
		}
	}

	return resourceSliceAPIUnknown
}

// NewDRAResourceSliceManager starts synchronized DRA discovery without reload callbacks.
func NewDRAResourceSliceManager() (*DRAResourceSliceManager, error) {
	return newDRAResourceSliceManager(context.Background(), nil)
}

// newDRAResourceSliceManager starts a ResourceSlice informer and optionally
// notifies the caller when a complete pool generation changes after the
// initial cache baseline has been established. Cancelling ctx stops the
// informer and ends a cache sync that is still waiting.
func newDRAResourceSliceManager(ctx context.Context, onGenerationChange func()) (*DRAResourceSliceManager, error) {
	client, err := getKubeClientFunc()
	if err != nil {
		return nil, fmt.Errorf("error getting kube client: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("DRA setup stopped: %w", err)
	}

	apiVersion := detectResourceSliceAPIVersion(client)
	if apiVersion == resourceSliceAPIUnknown {
		return nil, fmt.Errorf("ResourceSlice API not served by cluster (looked for %s and %s)",
			resourcev1.SchemeGroupVersion, resourcev1beta1.SchemeGroupVersion)
	}

	factory := informers.NewSharedInformerFactoryWithOptions(
		client,
		informerResyncPeriod,
		informers.WithTweakListOptions(func(options *metav1.ListOptions) {
			options.FieldSelector = fields.OneTermEqualSelector("spec.driver", DRAGPUDriverName).String()
		}),
	)

	// Claims do not support the ResourceSlice driver field selector.
	claimFactory := informers.NewSharedInformerFactory(client, informerResyncPeriod)
	m := &DRAResourceSliceManager{
		claimFactory:        claimFactory,
		factory:             factory,
		onGenerationChange:  onGenerationChange,
		generationBaselines: make(map[string]draPoolSnapshot),
	}
	var hasSynced, claimsSynced cache.InformerSynced

	switch apiVersion {
	case resourceSliceAPIV1:
		claims := claimFactory.Resource().V1().ResourceClaims().Informer()
		m.claimLookup = makeClaimLookup(claims.GetStore())
		claimsSynced = claims.HasSynced
		informer := factory.Resource().V1().ResourceSlices().Informer()
		if err := informer.AddIndexers(cache.Indexers{
			resourceSliceIndex:     indexV1ResourceSliceByDevice,
			resourceSlicePoolIndex: indexV1ResourceSliceByPool,
		}); err != nil {
			return nil, fmt.Errorf("error adding ResourceSlice indexer: %w", err)
		}

		m.indexer = informer.GetIndexer()
		m.lookup = makeV1Lookup(m.indexer)
		m.poolName = v1ResourceSlicePoolName
		hasSynced = informer.HasSynced
		if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    m.observeResourceSlice,
			UpdateFunc: func(_, newObj any) { m.observeResourceSlice(newObj) },
			DeleteFunc: m.observeResourceSlice,
		}); err != nil {
			return nil, fmt.Errorf("error adding v1 ResourceSlice event handler: %w", err)
		}
	case resourceSliceAPIV1beta1:
		claims := claimFactory.Resource().V1beta1().ResourceClaims().Informer()
		m.claimLookup = makeClaimLookup(claims.GetStore())
		claimsSynced = claims.HasSynced
		informer := factory.Resource().V1beta1().ResourceSlices().Informer()
		if err := informer.AddIndexers(cache.Indexers{
			resourceSliceIndex:     indexV1beta1ResourceSliceByDevice,
			resourceSlicePoolIndex: indexV1beta1ResourceSliceByPool,
		}); err != nil {
			return nil, fmt.Errorf("error adding ResourceSlice indexer: %w", err)
		}

		m.indexer = informer.GetIndexer()
		m.lookup = makeV1beta1Lookup(m.indexer)
		m.poolName = v1beta1ResourceSlicePoolName
		hasSynced = informer.HasSynced
		if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    m.observeResourceSlice,
			UpdateFunc: func(_, newObj any) { m.observeResourceSlice(newObj) },
			DeleteFunc: m.observeResourceSlice,
		}); err != nil {
			return nil, fmt.Errorf("error adding v1beta1 ResourceSlice event handler: %w", err)
		}
	default:
		return nil, fmt.Errorf("unsupported ResourceSlice API version: %s", apiVersion)
	}

	slog.Info("Using ResourceSlice API", "groupVersion", apiVersion.String())

	parent := ctx
	ctx, cancel := context.WithCancel(parent)
	m.cancelContext = cancel
	factory.Start(ctx.Done())
	claimFactory.Start(ctx.Done())

	syncCtx, syncCancel := context.WithTimeout(ctx, resourceSliceCacheSyncTimeout)
	defer syncCancel()
	if !waitForResourceSliceCacheSyncFunc(syncCtx.Done(), hasSynced, claimsSynced) {
		cancel()
		shutdownResourceSliceFactoryFunc(factory)
		claimFactory.Shutdown()
		if parent.Err() != nil {
			return nil, fmt.Errorf("DRA informer cache sync stopped: %w", parent.Err())
		}
		if syncCtx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("DRA informer cache sync timed out after %s (check RBAC: list/watch on resource.k8s.io/resourceslices and resourceclaims)", resourceSliceCacheSyncTimeout)
		}
		return nil, fmt.Errorf("DRA informer cache sync failed")
	}
	m.establishGenerationBaseline()

	return m, nil
}

// Stop cancels the informer and shuts down its factory once.
func (m *DRAResourceSliceManager) Stop() {
	m.generationTrackingMu.Lock()
	if m.stopped {
		m.generationTrackingMu.Unlock()
		return
	}
	m.stopped = true
	cancelContext := m.cancelContext
	factory := m.factory
	claimFactory := m.claimFactory
	m.generationTrackingMu.Unlock()

	if cancelContext != nil {
		cancelContext()
	}
	if factory != nil {
		shutdownResourceSliceFactoryFunc(factory)
	}
	if claimFactory != nil {
		claimFactory.Shutdown()
	}
}

// draPoolSnapshot identifies a complete generation and its sorted slice UIDs.
type draPoolSnapshot struct {
	generation int64
	uids       string
}

// establishGenerationBaseline records synchronized pools without scheduling reloads.
func (m *DRAResourceSliceManager) establishGenerationBaseline() {
	if m.indexer == nil || m.poolName == nil {
		return
	}

	m.generationTrackingMu.Lock()
	defer m.generationTrackingMu.Unlock()
	if m.stopped {
		return
	}

	pools := make(map[string]struct{})
	for _, obj := range m.indexer.List() {
		if pool, ok := m.poolName(obj); ok {
			pools[pool] = struct{}{}
		}
	}

	for pool := range pools {
		snapshot, complete, _ := m.readPoolSnapshot(pool)
		if complete {
			m.generationBaselines[pool] = snapshot
			logPoolObservation(pool, snapshot, true, true)
		}
	}
	m.generationTrackingReady = true
}

// observeResourceSlice schedules a reload for a changed complete pool or an empty pool.
func (m *DRAResourceSliceManager) observeResourceSlice(obj any) {
	pool, ok := m.poolName(obj)
	if !ok {
		return
	}

	m.generationTrackingMu.Lock()
	if m.stopped || !m.generationTrackingReady {
		m.generationTrackingMu.Unlock()
		return
	}

	snapshot, complete, empty := m.readPoolSnapshot(pool)
	previous, known := m.generationBaselines[pool]
	switch {
	case complete && (!known || previous != snapshot):
		m.generationBaselines[pool] = snapshot
	case empty && known:
		snapshot = draPoolSnapshot{generation: previous.generation}
		delete(m.generationBaselines, pool)
	default:
		m.generationTrackingMu.Unlock()
		return
	}

	onGenerationChange := m.onGenerationChange
	m.generationTrackingMu.Unlock()

	logPoolObservation(pool, snapshot, complete, false)
	if onGenerationChange != nil {
		onGenerationChange()
	}
}

// readPoolSnapshot distinguishes a complete pool, a removed pool and an incomplete pool.
func (m *DRAResourceSliceManager) readPoolSnapshot(pool string) (draPoolSnapshot, bool, bool) {
	objects, err := m.indexer.ByIndex(resourceSlicePoolIndex, draPoolIndexKey(DRAGPUDriverName, pool))
	if err != nil {
		slog.Debug("looking up indexed ResourceSlice pool failed", "pool", pool, "error", err)
		return draPoolSnapshot{}, false, false
	}

	snapshot, complete := completePoolSnapshot(objects)
	return snapshot, complete, len(objects) == 0
}

// logPoolObservation provides debug evidence of the cache snapshot used to schedule a reload.
func logPoolObservation(pool string, snapshot draPoolSnapshot, present, initial bool) {
	slog.Debug("DRA ResourceSlice pool observed", "pool", pool, "generation", snapshot.generation,
		"slice_uids", snapshot.uids, "present", present, "initial_sync", initial)
}

// completePoolSnapshot selects the newest generation only when all its slices are present.
func completePoolSnapshot(objects []any) (draPoolSnapshot, bool) {
	var generation, expected int64
	var uids []string
	consistent := true
	for _, object := range objects {
		var current, count int64
		var uid string
		switch slice := object.(type) {
		case *resourcev1.ResourceSlice:
			current, count, uid = slice.Spec.Pool.Generation, slice.Spec.Pool.ResourceSliceCount, string(slice.UID)
		case *resourcev1beta1.ResourceSlice:
			current, count, uid = slice.Spec.Pool.Generation, slice.Spec.Pool.ResourceSliceCount, string(slice.UID)
		default:
			return draPoolSnapshot{}, false
		}

		switch {
		case len(uids) == 0 || current > generation:
			generation, expected = current, count
			uids = append(uids[:0], uid)
			consistent = uid != ""
		case current == generation:
			uids = append(uids, uid)
			consistent = consistent && uid != "" && expected == count
		}
	}

	if !consistent || expected <= 0 || int64(len(uids)) != expected {
		return draPoolSnapshot{}, false
	}

	sort.Strings(uids)
	return draPoolSnapshot{generation: generation, uids: strings.Join(uids, ",")}, true
}

// v1ResourceSlicePoolName returns the GPU DRA pool named by a v1 ResourceSlice
// event. It accepts deletion tombstones so removals update generation tracking.
func v1ResourceSlicePoolName(obj any) (string, bool) {
	slice, ok := v1ResourceSliceFromEvent(obj)
	if !ok || slice.Spec.Driver != DRAGPUDriverName || slice.Spec.Pool.Name == "" {
		return "", false
	}
	return slice.Spec.Pool.Name, true
}

// v1beta1ResourceSlicePoolName returns the GPU DRA pool named by a v1beta1
// ResourceSlice event. It accepts deletion tombstones for the same reason as v1.
func v1beta1ResourceSlicePoolName(obj any) (string, bool) {
	slice, ok := v1beta1ResourceSliceFromEvent(obj)
	if !ok || slice.Spec.Driver != DRAGPUDriverName || slice.Spec.Pool.Name == "" {
		return "", false
	}
	return slice.Spec.Pool.Name, true
}

// v1ResourceSliceFromEvent unwraps a v1 ResourceSlice or its delete tombstone
// so event handlers can process additions, updates, and removals uniformly.
func v1ResourceSliceFromEvent(obj any) (*resourcev1.ResourceSlice, bool) {
	if slice, ok := obj.(*resourcev1.ResourceSlice); ok {
		return slice, true
	}
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		slice, ok := tombstone.Obj.(*resourcev1.ResourceSlice)
		return slice, ok
	}
	return nil, false
}

// v1beta1ResourceSliceFromEvent unwraps a v1beta1 ResourceSlice or its delete
// tombstone so event handlers can process additions, updates, and removals uniformly.
func v1beta1ResourceSliceFromEvent(obj any) (*resourcev1beta1.ResourceSlice, bool) {
	if slice, ok := obj.(*resourcev1beta1.ResourceSlice); ok {
		return slice, true
	}
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		slice, ok := tombstone.Obj.(*resourcev1beta1.ResourceSlice)
		return slice, ok
	}
	return nil, false
}

// GetDeviceInfo returns the mapping UUID and MIG device info if applicable.
// For MIG devices: returns (parentUUID, *DRAMigDeviceInfo).
// For full GPUs: returns (deviceUUID, nil).
func (m *DRAResourceSliceManager) GetDeviceInfo(pool, device string) (string, *DRAMigDeviceInfo) {
	if m.lookup == nil {
		return "", nil
	}
	return m.lookup(pool, device)
}

// deviceLookupFunc resolves a DRA (pool, device) tuple from the informer cache.
type deviceLookupFunc func(pool, device string) (string, *DRAMigDeviceInfo)

// draDeviceKey identifies a device within a DRA pool for allocation deduplication.
func draDeviceKey(pool, device string) string {
	return pool + "/" + device
}

// draPoolIndexKey separates pools belonging to different DRA drivers.
func draPoolIndexKey(driver, pool string) string {
	return driver + "/" + pool
}

// draDeviceIndexKey identifies a driver, pool, and device in the informer index.
func draDeviceIndexKey(driver, pool, device string) string {
	return draPoolIndexKey(driver, pool) + "/" + device
}

// indexV1ResourceSliceByDevice indexes NVIDIA v1 slices by each advertised device.
func indexV1ResourceSliceByDevice(obj any) ([]string, error) {
	slice, ok := obj.(*resourcev1.ResourceSlice)
	if !ok {
		return nil, fmt.Errorf("expected *resourcev1.ResourceSlice, got %T", obj)
	}
	if slice.Spec.Driver != DRAGPUDriverName {
		return nil, nil
	}

	keys := make([]string, 0, len(slice.Spec.Devices))
	for _, device := range slice.Spec.Devices {
		keys = append(keys, draDeviceIndexKey(slice.Spec.Driver, slice.Spec.Pool.Name, device.Name))
	}
	return keys, nil
}

// indexV1beta1ResourceSliceByDevice indexes NVIDIA v1beta1 slices by advertised device.
func indexV1beta1ResourceSliceByDevice(obj any) ([]string, error) {
	slice, ok := obj.(*resourcev1beta1.ResourceSlice)
	if !ok {
		return nil, fmt.Errorf("expected *resourcev1beta1.ResourceSlice, got %T", obj)
	}
	if slice.Spec.Driver != DRAGPUDriverName {
		return nil, nil
	}

	keys := make([]string, 0, len(slice.Spec.Devices))
	for _, device := range slice.Spec.Devices {
		keys = append(keys, draDeviceIndexKey(slice.Spec.Driver, slice.Spec.Pool.Name, device.Name))
	}
	return keys, nil
}

// indexV1ResourceSliceByPool indexes NVIDIA v1 slices by their driver and pool.
func indexV1ResourceSliceByPool(obj any) ([]string, error) {
	slice, ok := obj.(*resourcev1.ResourceSlice)
	if !ok {
		return nil, fmt.Errorf("expected *resourcev1.ResourceSlice, got %T", obj)
	}
	if slice.Spec.Driver != DRAGPUDriverName {
		return nil, nil
	}
	return []string{draPoolIndexKey(slice.Spec.Driver, slice.Spec.Pool.Name)}, nil
}

// indexV1beta1ResourceSliceByPool indexes NVIDIA v1beta1 slices by driver and pool.
func indexV1beta1ResourceSliceByPool(obj any) ([]string, error) {
	slice, ok := obj.(*resourcev1beta1.ResourceSlice)
	if !ok {
		return nil, fmt.Errorf("expected *resourcev1beta1.ResourceSlice, got %T", obj)
	}
	if slice.Spec.Driver != DRAGPUDriverName {
		return nil, nil
	}
	return []string{draPoolIndexKey(slice.Spec.Driver, slice.Spec.Pool.Name)}, nil
}

// latestV1PoolGeneration accepts the newest generation only after its slice count is present.
func latestV1PoolGeneration(indexer cache.Indexer, pool string) (int64, bool) {
	objects, err := indexer.ByIndex(resourceSlicePoolIndex, draPoolIndexKey(DRAGPUDriverName, pool))
	if err != nil {
		slog.Debug("looking up indexed v1 ResourceSlice pool failed", "pool", pool, "error", err)
		return 0, false
	}

	var latestGeneration, observed, expected int64
	found := false
	for _, obj := range objects {
		slice, ok := obj.(*resourcev1.ResourceSlice)
		if !ok || slice.Spec.Driver != DRAGPUDriverName || slice.Spec.Pool.Name != pool {
			continue
		}
		gen := slice.Spec.Pool.Generation
		switch {
		case !found || gen > latestGeneration:
			latestGeneration = gen
			observed = 1
			expected = slice.Spec.Pool.ResourceSliceCount
			found = true
		case gen == latestGeneration:
			observed++
		}
	}
	if !found || expected <= 0 || observed < expected {
		return 0, false
	}
	return latestGeneration, true
}

// latestV1beta1PoolGeneration requires the newest generation's declared slice count.
func latestV1beta1PoolGeneration(indexer cache.Indexer, pool string) (int64, bool) {
	objects, err := indexer.ByIndex(resourceSlicePoolIndex, draPoolIndexKey(DRAGPUDriverName, pool))
	if err != nil {
		slog.Debug("looking up indexed v1beta1 ResourceSlice pool failed", "pool", pool, "error", err)
		return 0, false
	}

	var latestGeneration, observed, expected int64
	found := false
	for _, obj := range objects {
		slice, ok := obj.(*resourcev1beta1.ResourceSlice)
		if !ok || slice.Spec.Driver != DRAGPUDriverName || slice.Spec.Pool.Name != pool {
			continue
		}
		gen := slice.Spec.Pool.Generation
		switch {
		case !found || gen > latestGeneration:
			latestGeneration = gen
			observed = 1
			expected = slice.Spec.Pool.ResourceSliceCount
			found = true
		case gen == latestGeneration:
			observed++
		}
	}
	if !found || expected <= 0 || observed < expected {
		return 0, false
	}
	return latestGeneration, true
}

// makeV1Lookup resolves devices in the newest complete pool with a stable slice-key tie break.
func makeV1Lookup(indexer cache.Indexer) deviceLookupFunc {
	return func(pool, device string) (string, *DRAMigDeviceInfo) {
		latestGeneration, ok := latestV1PoolGeneration(indexer, pool)
		if !ok {
			return "", nil
		}

		objects, err := indexer.ByIndex(resourceSliceIndex, draDeviceIndexKey(DRAGPUDriverName, pool, device))
		if err != nil {
			slog.Debug("looking up indexed v1 ResourceSlice failed", "pool", pool, "device", device, "error", err)
			return "", nil
		}

		var selected *resourcev1.Device
		var selectedKey string
		for _, obj := range objects {
			slice, ok := obj.(*resourcev1.ResourceSlice)
			if !ok || slice.Spec.Driver != DRAGPUDriverName || slice.Spec.Pool.Name != pool || slice.Spec.Pool.Generation != latestGeneration {
				continue
			}
			for i := range slice.Spec.Devices {
				candidate := &slice.Spec.Devices[i]
				if candidate.Name != device {
					continue
				}
				sliceKey, err := cache.MetaNamespaceKeyFunc(slice)
				if err != nil {
					slog.Debug("ignoring v1 ResourceSlice with invalid metadata", "error", err)
					continue
				}
				if selected == nil || sliceKey > selectedKey {
					selected = candidate
					selectedKey = sliceKey
				}
			}
		}
		if selected == nil || selected.Attributes == nil {
			return "", nil
		}

		return buildDeviceMapping(
			selected.Name,
			getV1AttrString(selected.Attributes, "type"),
			getV1AttrString(selected.Attributes, "uuid"),
			getV1AttrString(selected.Attributes, "parentUUID"),
			getV1AttrString(selected.Attributes, "profile"),
		)
	}
}

// makeV1beta1Lookup resolves v1beta1 devices using complete generation and slice-key order.
func makeV1beta1Lookup(indexer cache.Indexer) deviceLookupFunc {
	return func(pool, device string) (string, *DRAMigDeviceInfo) {
		latestGeneration, ok := latestV1beta1PoolGeneration(indexer, pool)
		if !ok {
			return "", nil
		}

		objects, err := indexer.ByIndex(resourceSliceIndex, draDeviceIndexKey(DRAGPUDriverName, pool, device))
		if err != nil {
			slog.Debug("looking up indexed v1beta1 ResourceSlice failed", "pool", pool, "device", device, "error", err)
			return "", nil
		}

		var selected *resourcev1beta1.Device
		var selectedKey string
		for _, obj := range objects {
			slice, ok := obj.(*resourcev1beta1.ResourceSlice)
			if !ok || slice.Spec.Driver != DRAGPUDriverName || slice.Spec.Pool.Name != pool || slice.Spec.Pool.Generation != latestGeneration {
				continue
			}
			for i := range slice.Spec.Devices {
				candidate := &slice.Spec.Devices[i]
				if candidate.Name != device {
					continue
				}
				sliceKey, err := cache.MetaNamespaceKeyFunc(slice)
				if err != nil {
					slog.Debug("ignoring v1beta1 ResourceSlice with invalid metadata", "error", err)
					continue
				}
				if selected == nil || sliceKey > selectedKey {
					selected = candidate
					selectedKey = sliceKey
				}
			}
		}
		if selected == nil || selected.Basic == nil || selected.Basic.Attributes == nil {
			return "", nil
		}

		return buildDeviceMapping(
			selected.Name,
			getV1beta1AttrString(selected.Basic.Attributes, "type"),
			getV1beta1AttrString(selected.Basic.Attributes, "uuid"),
			getV1beta1AttrString(selected.Basic.Attributes, "parentUUID"),
			getV1beta1AttrString(selected.Basic.Attributes, "profile"),
		)
	}
}

// buildDeviceMapping converts DRA attributes into the exporter lookup key and optional MIG metadata.
func buildDeviceMapping(deviceName, deviceType, uuid, parentUUID, profile string) (string, *DRAMigDeviceInfo) {
	switch deviceType {
	case "gpu":
		return uuid, nil
	case "mig":
		if parentUUID == "" {
			slog.Debug("MIG device missing parent UUID", "uuid", uuid)
			return "", nil
		}
		migInfo := &DRAMigDeviceInfo{
			MIGDeviceUUID: uuid,
			Profile:       profile,
			ParentUUID:    parentUUID,
		}
		if uuid == "" {
			spec, err := parseDRAMigSpec(deviceName)
			if err != nil {
				slog.Debug("Dynamic MIG device name is not resolvable",
					"device", deviceName,
					"parentUUID", parentUUID,
					"error", err)
			} else {
				migInfo.spec = spec
			}
		}
		return parentUUID, migInfo
	default:
		slog.Debug("Unknown DRA device type", "type", deviceType)
		return "", nil
	}
}

// parseDRAMigSpec parses the canonical dynamic MIG device name emitted by the NVIDIA DRA driver.
func parseDRAMigSpec(deviceName string) (*draMIGSpec, error) {
	matches := draDynamicMIGNameRegex.FindStringSubmatch(deviceName)
	if matches == nil {
		return nil, fmt.Errorf("device name %q does not match the canonical dynamic MIG format", deviceName)
	}

	parentMinor, err := strconv.ParseUint(matches[1], 10, 32)
	if err != nil {
		return nil, fmt.Errorf("parse parent minor from device name %q: %w", deviceName, err)
	}
	profileID, err := strconv.ParseUint(matches[2], 10, 32)
	if err != nil {
		return nil, fmt.Errorf("parse GPU instance profile ID from device name %q: %w", deviceName, err)
	}
	placementStart, err := strconv.ParseUint(matches[3], 10, 32)
	if err != nil {
		return nil, fmt.Errorf("parse MIG placement start from device name %q: %w", deviceName, err)
	}

	return &draMIGSpec{
		ParentMinor:    uint32(parentMinor),
		ProfileID:      uint32(profileID),
		PlacementStart: uint32(placementStart),
	}, nil
}

// getV1AttrString returns a string-valued v1 attribute, or empty when absent or nonstring.
func getV1AttrString(attrs map[resourcev1.QualifiedName]resourcev1.DeviceAttribute, key resourcev1.QualifiedName) string {
	if attr, ok := attrs[key]; ok && attr.StringValue != nil {
		return *attr.StringValue
	}
	return ""
}

// getV1beta1AttrString returns a v1beta1 string attribute, or empty when unavailable.
func getV1beta1AttrString(attrs map[resourcev1beta1.QualifiedName]resourcev1beta1.DeviceAttribute, key resourcev1beta1.QualifiedName) string {
	if attr, ok := attrs[key]; ok && attr.StringValue != nil {
		return *attr.StringValue
	}
	return ""
}
