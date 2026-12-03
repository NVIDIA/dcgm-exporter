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

package devicewatcher

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockdcgm "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/dcgmprovider"
	mockdeviceinfo "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicemonitoring"
)

const (
	// fbUsed is an ordinary field and is never filtered.
	fbUsed = dcgm.DCGM_FI_DEV_FB_USED
	// fp64Active stands in for a profiling field only some models support.
	fp64Active = dcgm.DCGM_FI_PROF_PIPE_FP64_ACTIVE
	// smActive stands in for a profiling field every model supports.
	smActive = dcgm.DCGM_FI_PROF_SM_ACTIVE
)

// recordDCPSupport records perGPU and shared as client's profiling support
// for the rest of the test.
func recordDCPSupport(t *testing.T, client *mockdcgm.MockDCGM, perGPU map[uint][]dcgm.Short, shared []dcgm.Short) {
	t.Helper()
	support := counters.ProfilingSupport{Shared: dcpCapabilities(shared)}
	for gpu, fields := range perGPU {
		support.PerGPU = append(support.PerGPU, counters.GPUProfilingFields{
			GPU: counters.ProfilingGPU{ID: gpu}, FieldIDs: dcpCapabilities(fields).FieldIDs(),
		})
	}
	SetDCPSupport(client, support)
	t.Cleanup(ResetDCPSupport)
}

func dcpCapabilities(fields []dcgm.Short) counters.DCPCapabilities {
	ids := make([]uint, 0, len(fields))
	for _, field := range fields {
		ids = append(ids, uint(field))
	}
	return counters.NewDCPCapabilities([]dcgm.MetricGroup{{FieldIds: ids}})
}

// gpuWatchFake records the groups, field groups and watches a watch creates.
type gpuWatchFake struct {
	members     map[uintptr][]dcgm.GroupEntityPair
	fieldGroups map[uintptr][]dcgm.Short
	// watched lists, per group, the fields of every field group watched on it.
	watched map[uintptr][]dcgm.Short
	next    uintptr
}

func newGPUWatchFake(ctrl *gomock.Controller) (*gpuWatchFake, *mockdcgm.MockDCGM) {
	fake := &gpuWatchFake{
		members:     map[uintptr][]dcgm.GroupEntityPair{},
		fieldGroups: map[uintptr][]dcgm.Short{},
		watched:     map[uintptr][]dcgm.Short{},
	}
	client := mockdcgm.NewMockDCGM(ctrl)
	client.EXPECT().CreateGroup(gomock.Any()).DoAndReturn(func(string) (dcgm.GroupHandle, error) {
		fake.next++
		var group dcgm.GroupHandle
		group.SetHandle(fake.next)
		fake.members[fake.next] = nil
		return group, nil
	}).AnyTimes()
	client.EXPECT().AddEntityToGroup(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(group dcgm.GroupHandle, kind dcgm.Field_Entity_Group, id uint) error {
			fake.members[group.GetHandle()] = append(fake.members[group.GetHandle()], dcgm.GroupEntityPair{EntityGroupId: kind, EntityId: id})
			return nil
		}).AnyTimes()
	client.EXPECT().FieldGroupCreate(gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, fields []dcgm.Short) (dcgm.FieldHandle, error) {
		fake.next++
		var handle dcgm.FieldHandle
		handle.SetHandle(fake.next)
		fake.fieldGroups[fake.next] = slices.Clone(fields)
		return handle, nil
	}).AnyTimes()
	client.EXPECT().WatchFieldsWithGroupExNoRefresh(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(fields dcgm.FieldHandle, group dcgm.GroupHandle, _ int64, _ float64, _ int32) error {
			fake.watched[group.GetHandle()] = append(fake.watched[group.GetHandle()], fake.fieldGroups[fields.GetHandle()]...)
			return nil
		}).AnyTimes()
	client.EXPECT().FieldGetByID(gomock.Any()).Return(dcgm.FieldMeta{}, nil).AnyTimes()
	client.EXPECT().UnwatchFields(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	client.EXPECT().FieldGroupDestroy(gomock.Any()).Return(nil).AnyTimes()
	client.EXPECT().DestroyGroup(gomock.Any()).Return(nil).AnyTimes()
	return fake, client
}

// groups returns each group's members with the fields watched on it, keyed
// by the members, so the order in which groups were created does not matter.
func (f *gpuWatchFake) groups() map[string][]dcgm.Short {
	groups := map[string][]dcgm.Short{}
	for handle, members := range f.members {
		if len(members) == 0 {
			continue
		}
		groups[entityList(members)] = f.watched[handle]
	}
	return groups
}

func entityList(entities []dcgm.GroupEntityPair) string {
	names := make([]string, 0, len(entities))
	for _, entity := range entities {
		names = append(names, fmt.Sprintf("%s:%d", entity.EntityGroupId, entity.EntityId))
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

// gpuTopology returns a GPU device provider for gpus selected in flex mode.
func gpuTopology(ctrl *gomock.Controller, gpus []deviceinfo.GPUInfo) *mockdeviceinfo.MockProvider {
	for i := range gpus {
		gpus[i].DeviceInfo.GPU = uint(i)
		gpus[i].Status = dcgm.EntityStatusOk
	}
	provider := mockdeviceinfo.NewMockProvider(ctrl)
	provider.EXPECT().InfoType().Return(dcgm.FE_GPU).AnyTimes()
	provider.EXPECT().GOpts().Return(appconfig.DeviceOptions{Flex: true}).AnyTimes()
	provider.EXPECT().GPUCount().Return(uint(len(gpus))).AnyTimes()
	provider.EXPECT().GPUs().Return(gpus).AnyTimes()
	for i := range gpus {
		provider.EXPECT().GPU(uint(i)).Return(gpus[i]).AnyTimes()
	}
	return provider
}

// migGPU returns a MIG-enabled GPU with one GPU instance and one compute instance.
func migGPU(instance, compute uint) deviceinfo.GPUInfo {
	return deviceinfo.GPUInfo{
		MigEnabled: true,
		GPUInstances: []deviceinfo.GPUInstanceInfo{{
			EntityId:         instance,
			ComputeInstances: []deviceinfo.ComputeInstanceInfo{{EntityId: compute}},
		}},
	}
}

func TestDCPSupportForGPU(t *testing.T) {
	ctrl := gomock.NewController(t)
	client, other := mockdcgm.NewMockDCGM(ctrl), mockdcgm.NewMockDCGM(ctrl)

	_, ok := dcpSupportForGPU(client, 0)
	assert.False(t, ok, "nothing is recorded before SetDCPSupport")

	recordDCPSupport(t, client, map[uint][]dcgm.Short{0: {fp64Active, smActive}}, []dcgm.Short{smActive})
	supported, ok := dcpSupportForGPU(client, 0)
	require.True(t, ok)
	assert.Equal(t, map[dcgm.Short]bool{fp64Active: true, smActive: true}, supported)

	supported, ok = dcpSupportForGPU(client, 7)
	require.True(t, ok)
	assert.Equal(t, map[dcgm.Short]bool{smActive: true}, supported, "an unqueried GPU gets the shared fields")

	_, ok = dcpSupportForGPU(other, 0)
	assert.False(t, ok, "support belongs to the client that recorded it")

	// A refresh replaces the previous answers, including GPUs no longer present.
	recordDCPSupport(t, client, map[uint][]dcgm.Short{1: {smActive}}, []dcgm.Short{smActive})
	supported, _ = dcpSupportForGPU(client, 0)
	assert.Equal(t, map[dcgm.Short]bool{smActive: true}, supported)

	ResetDCPSupport()
	assert.False(t, dcpSupportActive(client))
}

func TestFilterFieldsForSupport(t *testing.T) {
	fields := []dcgm.Short{fbUsed, smActive}
	got := filterFieldsForSupport(fields, map[dcgm.Short]bool{smActive: true})
	assert.Equal(t, fields, got)
	assert.Same(t, &fields[0], &got[0], "the input is returned when nothing is dropped")

	assert.Equal(t, []dcgm.Short{fbUsed, smActive},
		filterFieldsForSupport([]dcgm.Short{fp64Active, fbUsed, smActive}, map[dcgm.Short]bool{smActive: true}))
	assert.Equal(t, []dcgm.Short{fbUsed}, filterFieldsForSupport([]dcgm.Short{fbUsed, fp64Active}, nil),
		"ordinary fields pass without any profiling support")
}

func TestPartitionEntitiesByDCPSupport(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := mockdcgm.NewMockDCGM(ctrl)
	recordDCPSupport(t, client, map[uint][]dcgm.Short{
		0: {fp64Active, smActive},
		1: {smActive},
		2: {smActive, fp64Active},
	}, []dcgm.Short{smActive})

	entity := func(kind dcgm.Field_Entity_Group, id, gpu uint) devicemonitoring.Info {
		return devicemonitoring.Info{Entity: dcgm.GroupEntityPair{EntityGroupId: kind, EntityId: id}, DeviceInfo: dcgm.Device{GPU: gpu}}
	}
	gpu0, gpu1, gpu2 := entity(dcgm.FE_GPU, 0, 0), entity(dcgm.FE_GPU, 1, 1), entity(dcgm.FE_GPU, 2, 2)
	instanceOf1 := entity(dcgm.FE_GPU_I, 9, 1)

	partitions := partitionEntitiesByDCPSupport(client, []devicemonitoring.Info{gpu0, gpu1, gpu2, instanceOf1})

	require.Len(t, partitions, 2)
	assert.Equal(t, []devicemonitoring.Info{gpu0, gpu2}, partitions[0].entities)
	assert.Equal(t, []devicemonitoring.Info{gpu1, instanceOf1}, partitions[1].entities, "a MIG instance follows its GPU")
}

// TestWatchScopesGroupsGPUsBySupportedProfilingFields checks that GPUs with
// the same profiling support share a group, and each group watches only the
// profiling fields its GPUs support.
func TestWatchScopesGroupsGPUsBySupportedProfilingFields(t *testing.T) {
	ctrl := gomock.NewController(t)
	fake, client := newGPUWatchFake(ctrl)
	devices := gpuTopology(ctrl, make([]deviceinfo.GPUInfo, 3))
	recordDCPSupport(t, client, map[uint][]dcgm.Short{
		0: {fp64Active, smActive},
		1: {smActive},
		2: {fp64Active, smActive},
	}, []dcgm.Short{smActive})

	result, err := NewDeviceWatcherWithClient(client).Watch(
		[]FieldWatchGroup{{Name: "default", Fields: []dcgm.Short{fbUsed, fp64Active, smActive}, IntervalMSec: 1000}},
		devices, WatchConfiguredEntities)

	require.NoError(t, err)
	t.Cleanup(result.Close)
	assert.Equal(t, map[string][]dcgm.Short{
		"GPU:0,GPU:2": {fbUsed, fp64Active, smActive},
		"GPU:1":       {fbUsed, smActive},
	}, fake.groups())
}

// TestWatchScopesSkipsGPUsWithNothingToWatch checks that GPUs supporting none
// of the requested fields get no group.
func TestWatchScopesSkipsGPUsWithNothingToWatch(t *testing.T) {
	ctrl := gomock.NewController(t)
	fake, client := newGPUWatchFake(ctrl)
	devices := gpuTopology(ctrl, make([]deviceinfo.GPUInfo, 2))
	recordDCPSupport(t, client, map[uint][]dcgm.Short{0: {fp64Active}, 1: {smActive}}, nil)

	result, err := NewDeviceWatcherWithClient(client).Watch(
		[]FieldWatchGroup{{Name: "profiling", Fields: []dcgm.Short{fp64Active}, IntervalMSec: 1000}},
		devices, WatchConfiguredEntities)

	require.NoError(t, err)
	t.Cleanup(result.Close)
	assert.Equal(t, map[string][]dcgm.Short{"GPU:0": {fp64Active}}, fake.groups())
}

// TestWatchScopesKeepsOneGroupWithoutRecordedSupport checks that a watcher
// whose client has no recorded support watches all GPUs in one group.
func TestWatchScopesKeepsOneGroupWithoutRecordedSupport(t *testing.T) {
	ctrl := gomock.NewController(t)
	fake, client := newGPUWatchFake(ctrl)
	devices := gpuTopology(ctrl, make([]deviceinfo.GPUInfo, 2))

	result, err := NewDeviceWatcherWithClient(client).Watch(
		[]FieldWatchGroup{{Name: "default", Fields: []dcgm.Short{fbUsed, fp64Active}, IntervalMSec: 1000}},
		devices, WatchConfiguredEntities)

	require.NoError(t, err)
	t.Cleanup(result.Close)
	assert.Equal(t, map[string][]dcgm.Short{"GPU:0,GPU:1": {fbUsed, fp64Active}}, fake.groups())
}

// TestWatchScopesChunksFieldsAfterFiltering checks that each group's fields
// are filtered before they are split into field groups of at most 127 IDs.
func TestWatchScopesChunksFieldsAfterFiltering(t *testing.T) {
	ctrl := gomock.NewController(t)
	fake, client := newGPUWatchFake(ctrl)
	devices := gpuTopology(ctrl, make([]deviceinfo.GPUInfo, 2))
	recordDCPSupport(t, client, map[uint][]dcgm.Short{0: {fp64Active}, 1: nil}, nil)
	// 127 ordinary fields (IDs below the profiling range) plus one profiling field.
	fields := make([]dcgm.Short, 0, 128)
	for id := range 127 {
		fields = append(fields, dcgm.Short(id+1))
	}
	fields = append(fields, fp64Active)

	result, err := NewDeviceWatcherWithClient(client).Watch(
		[]FieldWatchGroup{{Name: "large", Fields: fields, IntervalMSec: 1000}}, devices, WatchConfiguredEntities)

	require.NoError(t, err)
	t.Cleanup(result.Close)
	var sizes []int
	for _, chunk := range fake.fieldGroups {
		sizes = append(sizes, len(chunk))
	}
	slices.Sort(sizes)
	assert.Equal(t, []int{1, 127, 127}, sizes, "GPU 0 needs two field groups, GPU 1 one")
	assert.Equal(t, map[string][]dcgm.Short{"GPU:0": fields, "GPU:1": fields[:127]}, fake.groups())
}

// TestWatchScopesSplitsEveryGPUScope checks the split for MIG instances and
// whole GPUs in the configured, compute-instance and parent-GPU scopes: each
// entity joins the group of its GPU's profiling support.
func TestWatchScopesSplitsEveryGPUScope(t *testing.T) {
	tests := []struct {
		name  string
		scope WatchScope
		want  map[string][]dcgm.Short
	}{
		{name: "configured entities", scope: WatchConfiguredEntities, want: map[string][]dcgm.Short{
			"GPU Instance:7": {fbUsed, fp64Active}, "GPU:1": {fbUsed},
		}},
		{name: "compute instances", scope: WatchComputeInstanceEntities, want: map[string][]dcgm.Short{
			"GPU Compute Instance:5": {fbUsed, fp64Active}, "GPU:1": {fbUsed},
		}},
		{name: "unselected parent GPUs", scope: WatchUnselectedParentGPUs, want: map[string][]dcgm.Short{
			"GPU:0": {fbUsed, fp64Active},
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			fake, client := newGPUWatchFake(ctrl)
			devices := gpuTopology(ctrl, []deviceinfo.GPUInfo{migGPU(7, 5), {}})
			recordDCPSupport(t, client, map[uint][]dcgm.Short{0: {fp64Active}, 1: nil}, nil)

			result, err := NewDeviceWatcherWithClient(client).Watch(
				[]FieldWatchGroup{{Name: "mixed", Fields: []dcgm.Short{fbUsed, fp64Active}, IntervalMSec: 1000}},
				devices, tt.scope)

			require.NoError(t, err)
			t.Cleanup(result.Close)
			assert.Equal(t, tt.want, fake.groups())
		})
	}
}

func TestReadFields(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := mockdcgm.NewMockDCGM(ctrl)
	recordDCPSupport(t, client, map[uint][]dcgm.Short{0: {smActive}}, nil)
	watcher := NewDeviceWatcherWithClient(client)
	fields := []dcgm.Short{fbUsed, fp64Active, smActive}

	gpu := devicemonitoring.Info{Entity: dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU}, DeviceInfo: dcgm.Device{GPU: 0}}
	assert.Equal(t, []dcgm.Short{fbUsed, smActive}, watcher.ReadFields(gpu, fields))

	link := devicemonitoring.Info{Entity: dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_LINK}, DeviceInfo: dcgm.Device{GPU: 0}}
	assert.Equal(t, fields, watcher.ReadFields(link, fields), "non-GPU entities are not filtered")

	ResetDCPSupport()
	assert.Equal(t, fields, watcher.ReadFields(gpu, fields), "no recorded support reads every field")
}
