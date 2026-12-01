/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0
 */

package collector

import (
	"fmt"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockdcgm "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/dcgmprovider"
	mockinfo "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatchlistmanager"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/testutils"
)

// collectionMock records latest-read membership independently of the plan under measurement.
type collectionMock struct {
	workload      collectionWorkload
	recorder      *testutils.WatchRecorder
	reads         map[dcgm.GroupEntityPair][]dcgm.Short
	readCalls     int
	metadataCalls int
}

// newCollectionMock builds a fixed mixed GPU/MIG/CPU/core/switch topology, scaled by complete two-GPU blocks.
func newCollectionMock(tb testing.TB, scale int, extra ...dcgm.FieldMeta) *collectionMock {
	tb.Helper()
	ctrl := gomock.NewController(tb)
	client := mockdcgm.NewMockDCGM(ctrl)
	f := &collectionMock{recorder: testutils.NewWatchRecorder(client), reads: map[dcgm.GroupEntityPair][]dcgm.Short{}}
	cfg := appconfig.DefaultConfig()
	age, samples := time.Duration(0), int64(3)
	cfg.WatchGroups = []appconfig.WatchGroup{{Name: "sample count", Interval: 2000, Fields: []string{"DCGM_FI_DEV_XID_ERRORS"}, Retention: appconfig.WatchRetentionOverride{MaxAge: &age, MaxSamples: &samples}}}
	selected := counters.CounterList{
		{FieldID: dcgm.DCGM_FI_DEV_GPU_TEMP, FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"},
		{FieldID: dcgm.DCGM_FI_DEV_FB_USED, FieldName: "DCGM_FI_DEV_FB_USED", PromType: "gauge"},
		{FieldID: dcgm.DCGM_FI_DEV_XID_ERRORS, FieldName: "DCGM_FI_DEV_XID_ERRORS", PromType: "gauge"},
		{FieldID: dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS, FieldName: "DCGM_FI_DEV_CLOCKS_EVENT_REASONS", PromType: "gauge"},
		{FieldID: dcgm.DCGM_FI_DEV_CPU_UTIL_RATIO, FieldName: "DCGM_FI_DEV_CPU_UTIL_RATIO", PromType: "gauge"},
		{FieldID: dcgm.DCGM_FI_DEV_NVSWITCH_TEMPERATURE_CURRENT, FieldName: "DCGM_FI_DEV_NVSWITCH_TEMPERATURE_CURRENT", PromType: "gauge"},
		{FieldID: dcgm.DCGM_FI_DRIVER_VERSION, FieldName: "driver_version", PromType: "label"},
		{FieldID: dcgm.DCGM_FI_DEV_SERIAL, FieldName: "serial", PromType: "label"},
		{FieldID: dcgm.DCGM_FI_DEV_XID_ERRORS, FieldName: "DCGM_FI_DEV_XID_ERROR", PromType: "label"},
	}
	for _, meta := range extra {
		selected = append(selected, counters.Counter{FieldID: meta.FieldID, FieldName: meta.Tag, PromType: "gauge"})
	}
	client.EXPECT().FieldGetByID(gomock.Any()).DoAndReturn(func(id dcgm.Short) (dcgm.FieldMeta, error) {
		f.metadataCalls++
		return collectionMockMetadata(id, extra)
	}).AnyTimes()
	client.EXPECT().EntityGetLatestValues(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(kind dcgm.Field_Entity_Group, id uint, fields []dcgm.Short) ([]dcgm.FieldValue_v1, error) {
		f.readCalls++
		entity := dcgm.GroupEntityPair{EntityGroupId: kind, EntityId: id}
		f.reads[entity] = append(f.reads[entity][:0], fields...)
		values := make([]dcgm.FieldValue_v1, 0, len(fields))
		for _, field := range fields {
			require.True(tb, f.recorder.WatchesField(entity, field), "unwatched read %v field %d", entity, field)
			if field == dcgm.DCGM_FI_DRIVER_VERSION || field == dcgm.DCGM_FI_DEV_SERIAL {
				values = append(values, stringFieldValue(field, "label"))
			} else {
				values = append(values, profilingFieldValue(field, dcgm.DCGM_ST_OK, 123, 42))
			}
		}
		slices.Reverse(values)
		return values, nil
	}).AnyTimes()
	gpus := make([]deviceinfo.GPUInfo, 0, 2*scale)
	options := appconfig.DeviceOptions{}
	cpus, watchedCPUs, watchedCores := map[int][]uint{}, map[uint]bool{}, map[testutils.WatchedEntityKey]bool{}
	switches := map[uint]bool{}
	for block := range scale {
		id := uint(2 * block)
		options.MajorRange = append(options.MajorRange, int(id+1))
		options.MinorRange = append(options.MinorRange, int(id))
		gpus = append(gpus, deviceinfo.GPUInfo{DeviceInfo: dcgm.Device{GPU: id, UUID: fmt.Sprintf("GPU-%d", id)}, GPUInstances: []deviceinfo.GPUInstanceInfo{
			{EntityId: id, ProfileName: "selected", Info: dcgm.MigEntityInfo{NvmlInstanceId: 3}, ComputeInstances: []deviceinfo.ComputeInstanceInfo{{EntityId: 2 * id, InstanceInfo: dcgm.MigEntityInfo{NvmlComputeInstanceId: 0}}, {EntityId: 2*id + 1, InstanceInfo: dcgm.MigEntityInfo{NvmlComputeInstanceId: 1}}}},
			{EntityId: id + 100, ComputeInstances: []deviceinfo.ComputeInstanceInfo{{EntityId: id + 100}}},
		}}, deviceinfo.GPUInfo{DeviceInfo: dcgm.Device{GPU: id + 1, UUID: fmt.Sprintf("GPU-%d", id+1)}})
		cpus[block] = []uint{uint(2 * block), uint(2*block + 1)}
		watchedCPUs[uint(block)] = true
		watchedCores[testutils.WatchedEntityKey{ParentID: uint(block), ChildID: uint(2 * block)}] = true
		switches[uint(block)] = true
	}
	info := mockinfo.NewMockProvider(ctrl)
	info.EXPECT().InfoType().Return(dcgm.FE_GPU).AnyTimes()
	info.EXPECT().GOpts().Return(options).AnyTimes()
	info.EXPECT().GPUCount().Return(uint(len(gpus))).AnyTimes()
	info.EXPECT().GPUs().Return(gpus).AnyTimes()
	for i, gpu := range gpus {
		info.EXPECT().GPU(uint(i)).Return(gpu).AnyTimes()
	}
	f.workload = collectionWorkload{client: client, config: cfg, counters: selected, kinds: []dcgm.Field_Entity_Group{dcgm.FE_GPU, dcgm.FE_CPU, dcgm.FE_CPU_CORE, dcgm.FE_SWITCH}, infos: []deviceinfo.Provider{
		info, testutils.MockCPUDeviceInfo(ctrl, scale, cpus, watchedCPUs, watchedCores, dcgm.FE_CPU), testutils.MockCPUDeviceInfo(ctrl, scale, cpus, watchedCPUs, watchedCores, dcgm.FE_CPU_CORE), testutils.MockSwitchDeviceInfo(ctrl, scale, nil, switches, nil, dcgm.FE_SWITCH),
	}}
	return f
}

// collectionMockMetadata returns the same captured field facts used by the mixed workload.
func collectionMockMetadata(id dcgm.Short, extra []dcgm.FieldMeta) (dcgm.FieldMeta, error) {
	for _, meta := range extra {
		if meta.FieldID == id {
			return meta, nil
		}
	}

	switch id {
	case dcgm.DCGM_FI_DEV_CPU_UTIL_RATIO:
		return dcgm.FieldMeta{FieldID: id, Scope: 1, EntityLevel: dcgm.FE_CPU_CORE}, nil
	case dcgm.DCGM_FI_DEV_NVSWITCH_TEMPERATURE_CURRENT:
		return dcgm.FieldMeta{FieldID: id, Scope: 1, EntityLevel: dcgm.FE_SWITCH}, nil
	default:
		meta, err := testutils.FieldEntityLevel(id)
		if meta.EntityLevel != dcgm.FE_NONE {
			meta.Scope = 1
		}

		return meta, err
	}
}

// BenchmarkWatchListConstruction measures plan storage and eager cached views, excluding fixture setup and native watch installation.
func BenchmarkWatchListConstruction(b *testing.B) {
	for _, scale := range []int{1, 4, 16} {
		b.Run(fmt.Sprintf("%dx", scale), func(b *testing.B) {
			f := newCollectionMock(b, scale)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				f.workload.plans(b)
			}
			b.StopTimer()
			reportRetainedCollectionPlans(b, f.workload)
		})
	}
}

// BenchmarkDCGMCollection measures real collector work on fixed mixed inputs, including parent-specific links.
func BenchmarkDCGMCollection(b *testing.B) {
	f := newCollectionMock(b, 1)
	collectors := f.workload.collectors(b)
	b.Cleanup(func() { closeCollectionCollectors(collectors) })
	links := newNVLinkRoutingFixture(b, nvlinkRoutingCase{gpu: true, sw: true, policies: true})
	linkCollector, err := links.build(links.configured)
	require.NoError(b, err)
	linkCollector.now = func() time.Time { return time.Unix(1, 0) }
	b.Cleanup(linkCollector.Cleanup)
	collectors = append(collectors, linkCollector)
	f.readCalls, links.readCalls = 0, 0
	metadataBefore := f.metadataCalls
	collectWorkload(b, collectors)
	require.Equal(b, metadataBefore, f.metadataCalls, "collection must not resolve metadata")
	readCalls := f.readCalls + links.readCalls
	groups, fieldGroups := map[uintptr]bool{}, map[uintptr]bool{}
	for _, pair := range f.recorder.Watched() {
		groups[pair.Group.GetHandle()] = true
		fieldGroups[pair.FieldGroup.GetHandle()] = true
	}

	require.NoError(b, exactNVLinkRoutes(links.want, links.reads))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		collectWorkload(b, collectors)
	}
	b.StopTimer()
	b.ReportMetric(float64(readCalls), "native-read-calls/op")
	b.ReportMetric(float64(len(groups)+len(links.groups)), "native-groups")
	b.ReportMetric(float64(len(fieldGroups)+len(links.fields)), "native-field-groups")
	b.ReportMetric(float64(len(f.recorder.Watched())+len(links.live)), "native-watches")
	require.Equal(b, metadataBefore, f.metadataCalls, "collection must not resolve metadata")
}

// BenchmarkWatchReplacement measures actual link watch installation and cleanup using bounded recorder state.
func BenchmarkWatchReplacement(b *testing.B) {
	r := newNVLinkRoutingFixture(b, nvlinkRoutingCase{gpu: true, sw: true, policies: true})
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		c, err := r.build(r.configured)
		require.NoError(b, err)
		c.Cleanup()
	}
}

// TestCollectionMeasurementWorkload checks independently expected family cardinality and all selected native scopes.
func TestCollectionMeasurementWorkload(t *testing.T) {
	f := newCollectionMock(t, 1)
	collectors := f.workload.collectors(t)
	t.Cleanup(func() { closeCollectionCollectors(collectors) })
	xidWatches := 0
	for _, pair := range f.recorder.Watched() {
		want := testutils.WatchPolicy{IntervalUsec: 30000000, MaxKeepAge: 600, MaxKeepSamples: 0}
		if slices.Contains(f.recorder.Fields(pair.FieldGroup), dcgm.DCGM_FI_DEV_XID_ERRORS) {
			want = testutils.WatchPolicy{IntervalUsec: 2000000, MaxKeepAge: 0, MaxKeepSamples: 3}
			xidWatches++
		}
		require.Equal(t, want, f.recorder.Policy(pair), "exact installed field policy")
	}
	require.Equal(t, 4, xidWatches, "each disjoint GPU scope retains the XID policy")
	got := map[dcgm.Short]int{}
	for _, c := range collectors {
		metrics, err := c.GetMetrics()
		require.NoError(t, err)
		for counter, rows := range metrics {
			got[counter.FieldID] += len(rows)
		}
	}
	require.Equal(t, map[dcgm.Short]int{dcgm.DCGM_FI_DEV_GPU_TEMP: 2, dcgm.DCGM_FI_DEV_FB_USED: 3, dcgm.DCGM_FI_DEV_XID_ERRORS: 5, dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS: 2, dcgm.DCGM_FI_DEV_CPU_UTIL_RATIO: 2, dcgm.DCGM_FI_DEV_NVSWITCH_TEMPERATURE_CURRENT: 1}, got)
	expectedReads := map[dcgm.GroupEntityPair][]dcgm.Short{}
	for _, kind := range []dcgm.Field_Entity_Group{dcgm.FE_CPU, dcgm.FE_CPU_CORE} {
		expectedReads[dcgm.GroupEntityPair{EntityGroupId: kind, EntityId: 0}] = []dcgm.Short{dcgm.DCGM_FI_DEV_CPU_UTIL_RATIO, dcgm.DCGM_FI_DRIVER_VERSION}
	}
	expectedReads[dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_SWITCH, EntityId: 0}] = []dcgm.Short{dcgm.DCGM_FI_DEV_NVSWITCH_TEMPERATURE_CURRENT, dcgm.DCGM_FI_DRIVER_VERSION}
	for _, id := range []uint{0, 1} {
		expectedReads[dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: id}] = []dcgm.Short{dcgm.DCGM_FI_DEV_GPU_TEMP, dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS, dcgm.DCGM_FI_DEV_XID_ERRORS, dcgm.DCGM_FI_DRIVER_VERSION, dcgm.DCGM_FI_DEV_SERIAL}
		expectedReads[dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_CI, EntityId: id}] = []dcgm.Short{dcgm.DCGM_FI_DEV_FB_USED, dcgm.DCGM_FI_DEV_XID_ERRORS, dcgm.DCGM_FI_DRIVER_VERSION}
	}
	expectedReads[dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 1}] = append(expectedReads[dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 1}], dcgm.DCGM_FI_DEV_FB_USED)
	expectedReads[dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_I, EntityId: 0}] = []dcgm.Short{dcgm.DCGM_FI_DEV_XID_ERRORS, dcgm.DCGM_FI_DRIVER_VERSION}
	require.Len(t, f.reads, len(expectedReads))
	for entity, fields := range expectedReads {
		require.ElementsMatch(t, fields, f.reads[entity], "exact read fields for %v", entity)
	}
	for _, entity := range []dcgm.GroupEntityPair{{EntityGroupId: dcgm.FE_GPU, EntityId: 0}, {EntityGroupId: dcgm.FE_GPU, EntityId: 1}, {EntityGroupId: dcgm.FE_GPU_I, EntityId: 0}, {EntityGroupId: dcgm.FE_GPU_CI, EntityId: 0}, {EntityGroupId: dcgm.FE_GPU_CI, EntityId: 1}, {EntityGroupId: dcgm.FE_CPU, EntityId: 0}, {EntityGroupId: dcgm.FE_CPU_CORE, EntityId: 0}, {EntityGroupId: dcgm.FE_SWITCH, EntityId: 0}} {
		require.Contains(t, f.reads, entity)
	}
	closeCollectionCollectors(collectors)
	require.True(t, f.recorder.ReleasedOnce())
}

// BenchmarkWatchListFieldBoundary measures real field metadata across native watch and read batch limits.
func BenchmarkWatchListFieldBoundary(b *testing.B) {
	for _, count := range []int{127, 128, 129} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			f := newCollectionMock(b, 1, collectionBoundaryMetadata[:count-6]...)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				f.workload.plans(b)
			}
		})
	}
}

// retainedCollectionPlans keeps only the plan objects alive for the retained-heap snapshot.
var retainedCollectionPlans []devicewatchlistmanager.WatchList

// reportRetainedCollectionPlans measures retained normal/source-view heap after collecting construction garbage.
func reportRetainedCollectionPlans(b *testing.B, w collectionWorkload) {
	b.Helper()
	retainedCollectionPlans = nil
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	plans := w.plans(b)
	for _, list := range slices.Clone(plans) {
		if list.DeviceInfo().InfoType() != dcgm.FE_GPU {
			continue
		}
		for _, field := range []dcgm.Short{dcgm.DCGM_FI_DEV_XID_ERRORS, dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS} {
			if !containsCollectionField(list.DeviceFields(), field) {
				continue
			}
			view, err := list.SourceView([]dcgm.Short{field})
			require.NoError(b, err)
			_, err = view.Reads()
			require.NoError(b, err)
			plans = append(plans, view)
		}
	}
	retainedCollectionPlans = plans
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(w)
	b.ReportMetric(float64(after.HeapAlloc)-float64(before.HeapAlloc), "retained-B")
}

// coreBoundaryWorkload selects every core of one CPU using real contiguous native core IDs.
func coreBoundaryWorkload(tb testing.TB, count int) *collectionMock {
	tb.Helper()
	f := newCollectionMock(tb, 1)
	cores := make([]uint, count)
	watched := make(map[testutils.WatchedEntityKey]bool, count)
	for i := range cores {
		cores[i] = uint(i)
		watched[testutils.WatchedEntityKey{ParentID: 0, ChildID: uint(i)}] = true
	}
	info := testutils.MockCPUDeviceInfo(gomock.NewController(tb), 1, map[int][]uint{0: cores}, map[uint]bool{0: true}, watched, dcgm.FE_CPU_CORE)
	f.workload.kinds = []dcgm.Field_Entity_Group{dcgm.FE_CPU_CORE}
	f.workload.infos = []deviceinfo.Provider{info}
	return f
}

// BenchmarkWatchListEntityBoundary measures compact core plans across DCGM's entity-group capacity.
func BenchmarkWatchListEntityBoundary(b *testing.B) {
	for _, count := range []int{1023, 1024, 1025} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			f := coreBoundaryWorkload(b, count)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				f.workload.plans(b)
			}
		})
	}
}

// TestCollectionMeasurementBoundaries checks exact field and entity counts before any timed comparison.
func TestCollectionMeasurementBoundaries(t *testing.T) {
	for _, count := range []int{127, 128, 129} {
		t.Run(fmt.Sprintf("fields/%d", count), func(t *testing.T) {
			checkCollectionFieldBoundary(t, count)
		})
	}
	f := coreBoundaryWorkload(t, 1025)
	collectors := f.workload.collectors(t)
	t.Cleanup(func() { closeCollectionCollectors(collectors) })
	require.Len(t, f.recorder.Watched(), 2)
	members := 0
	for _, pair := range f.recorder.Watched() {
		members += len(f.recorder.Members(pair.Group))
	}
	require.Equal(t, 1025, members)
	closeCollectionCollectors(collectors)
	require.True(t, f.recorder.ReleasedOnce())
}

// checkCollectionFieldBoundary verifies one field-group/read-batch boundary through actual collection.
func checkCollectionFieldBoundary(t *testing.T, count int) {
	t.Helper()

	f := newCollectionMock(t, 1, collectionBoundaryMetadata[:count-6]...)
	plans := f.workload.plans(t)
	reads, err := plans[0].Reads()
	require.NoError(t, err)

	found := false
	for _, read := range reads {
		if read.Entity.Entity.EntityGroupId == dcgm.FE_GPU && read.Entity.Entity.EntityId == 1 {
			require.Len(t, read.Fields, count)
			found = true
		}
	}
	require.True(t, found)

	collectors := f.workload.collectors(t)
	for _, pair := range f.recorder.Watched() {
		require.LessOrEqual(t, len(f.recorder.Fields(pair.FieldGroup)), 127)
	}

	f.readCalls = 0
	families := map[dcgm.Short][]Metric{}
	for _, c := range collectors {
		metrics, err := c.GetMetrics()
		require.NoError(t, err)
		for counter, rows := range metrics {
			families[counter.FieldID] = append(families[counter.FieldID], rows...)
		}
	}

	require.Equal(t, map[int]int{127: 8, 128: 8, 129: 9}[count], f.readCalls, "native read batching")
	require.Len(t, families, count)
	for _, meta := range collectionBoundaryMetadata[:count-6] {
		require.Len(t, families[meta.FieldID], 2, "GPU field %d survives read chunks", meta.FieldID)
	}

	closeCollectionCollectors(collectors)
	require.True(t, f.recorder.ReleasedOnce())
}

// TestNativeCollectionExpectedFamilies checks the native benchmark's required families against raw discovered identities.
func TestNativeCollectionExpectedFamilies(t *testing.T) {
	ctrl := gomock.NewController(t)
	info := mockinfo.NewMockProvider(ctrl)
	gpu := deviceinfo.GPUInfo{DeviceInfo: dcgm.Device{GPU: 0, UUID: "GPU-native"}, NvLinks: []dcgm.NvLinkStatus{{Index: 7, ParentId: 0, ParentType: dcgm.FE_GPU, State: dcgm.LS_UP}}}
	info.EXPECT().GPUs().Return([]deviceinfo.GPUInfo{gpu}).AnyTimes()
	info.EXPECT().Switches().Return([]deviceinfo.SwitchInfo{{EntityId: 4, NvLinks: []dcgm.NvLinkStatus{{Index: 11, ParentId: 4, ParentType: dcgm.FE_SWITCH, State: dcgm.LS_UP}}}}).AnyTimes()
	info.EXPECT().CPUs().Return([]deviceinfo.CPUInfo{{EntityId: 0, Cores: []uint{0, 1}}}).AnyTimes()
	cfg := appconfig.DefaultConfig()
	cfg.GPUDeviceOptions = appconfig.DeviceOptions{MajorRange: []int{0}}
	cfg.SwitchDeviceOptions = appconfig.DeviceOptions{MajorRange: []int{4}, MinorRange: []int{11}}
	cfg.CPUDeviceOptions = appconfig.DeviceOptions{MajorRange: []int{0}, MinorRange: []int{0}}
	w := collectionWorkload{config: cfg, infos: []deviceinfo.Provider{info, info}}
	want := map[collectionSample]bool{
		{field: 150, gpu: "0", uuid: "GPU-native"}:             true,
		{field: 1011, gpu: "0", uuid: "GPU-native"}:            true,
		{field: 1012, gpu: "0", uuid: "GPU-native"}:            true,
		{field: 1011, gpu: "0", uuid: "GPU-native", link: "7"}: true,
		{field: 1012, gpu: "0", uuid: "GPU-native", link: "7"}: true,
		{field: 1532, gpu: "0", uuid: "GPU-native", link: "7"}: true,
		{field: 1533, gpu: "0", uuid: "GPU-native", link: "7"}: true,
		{field: 780, sw: "nvswitch4", link: "11"}:              true,
		{field: 781, sw: "nvswitch4", link: "11"}:              true,
	}
	require.Equal(t, want, nativeCollectionExpected(t, w, "GPUFabric"))
	cpuWant := map[collectionSample]bool{{field: 1100, cpu: "0"}: true, {field: 1100, cpu: "0", core: "0"}: true}
	require.Equal(t, cpuWant, nativeCollectionExpected(t, w, "GraceCPU"))
}

// BenchmarkDCGMReadBoundary measures actual collection across the 128-field native read limit.
func BenchmarkDCGMReadBoundary(b *testing.B) {
	f := newCollectionMock(b, 1, collectionBoundaryMetadata[:123]...)
	collectors := f.workload.collectors(b)
	b.Cleanup(func() { closeCollectionCollectors(collectors) })
	f.readCalls = 0
	collectWorkload(b, collectors)
	require.Equal(b, 9, f.readCalls)
	readCalls := f.readCalls
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		collectWorkload(b, collectors)
	}
	b.StopTimer()
	b.ReportMetric(float64(readCalls), "native-read-calls/op")
}

// TestVGPUReportingRoles preserves ordinary GPU/GI metric scope and CI label reads.
func TestVGPUReportingRoles(t *testing.T) {
	for _, role := range []string{"gauge", "label"} {
		t.Run(role, func(t *testing.T) {
			f := newCollectionMock(t, 1, dcgm.FieldMeta{FieldID: 526, Scope: 1, EntityLevel: dcgm.FE_VGPU, Tag: "DCGM_FI_DEV_VGPU_LICENSE_STATUS"})
			f.workload.counters[len(f.workload.counters)-1].PromType = role
			lists := f.workload.plans(t)
			reads, err := lists[0].Reads()
			require.NoError(t, err)
			assertVGPUReadRoles(t, role, reads)
			collectors := f.workload.collectors(t)
			t.Cleanup(func() { closeCollectionCollectors(collectors) })
			metrics, err := collectors[0].GetMetrics()
			require.NoError(t, err)
			assertVGPUMetricRoles(t, role, metrics)
		})
	}
}

// assertVGPUReadRoles keeps ordinary license reads on GPU/GI and label reads on all existing scopes.
func assertVGPUReadRoles(t *testing.T, role string, reads []devicewatchlistmanager.ReadRequest) {
	t.Helper()

	var got []dcgm.GroupEntityPair
	for _, read := range reads {
		if slices.Contains(read.Fields, dcgm.Short(526)) {
			got = append(got, read.NativeEntity)
		}
	}

	want := []dcgm.GroupEntityPair{{EntityGroupId: dcgm.FE_GPU, EntityId: 1}, {EntityGroupId: dcgm.FE_GPU_I, EntityId: 0}}
	if role == "label" {
		want = append(want, dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0}, dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_CI, EntityId: 0}, dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_CI, EntityId: 1})
	}
	require.ElementsMatch(t, want, got)

	var reported []dcgm.GroupEntityPair
	for _, read := range reads {
		if slices.Contains(read.ReportedFields, dcgm.Short(526)) {
			reported = append(reported, read.NativeEntity)
		}
	}

	require.ElementsMatch(t, want, reported)
}

// assertVGPUMetricRoles checks emitted license samples and labels against literal GPU/GI/CI identities.
func assertVGPUMetricRoles(t *testing.T, role string, metrics MetricsByCounter) {
	t.Helper()

	identities := map[string]bool{}

	for counter, samples := range metrics {
		require.False(t, counter.IsLabel())
		for _, sample := range samples {
			if role == "gauge" && counter.FieldID != 526 {
				continue
			}

			if role == "label" {
				require.Equal(t, "42", sample.Labels["DCGM_FI_DEV_VGPU_LICENSE_STATUS"])
			} else {
				require.Equal(t, "42", sample.Value)
			}
			key := sample.GPU + "/" + sample.GPUInstanceID + "/" + sample.GPUComputeInstanceID
			if role == "gauge" {
				require.False(t, identities[key], "duplicate license sample %s", key)
			}
			identities[key] = true
		}
	}

	wantIdentities := map[string]bool{"1//": true, "0/3/": true}
	if role == "label" {
		wantIdentities["0//"] = true
		wantIdentities["0/3/0"] = true
		wantIdentities["0/3/1"] = true
	}

	require.Equal(t, wantIdentities, identities)
}
