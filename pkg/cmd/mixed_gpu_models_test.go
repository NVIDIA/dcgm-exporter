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

package cmd

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockdcgmprovider "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/dcgmprovider"
	mocknvmlprovider "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/nvmlprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatchlistmanager"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/nvmlprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/registry"
)

// Profiling fields of the fake GPU models. The newer model supports all
// three; the older model lacks DRAM active.
var (
	newerModelProfiling = []dcgm.Short{
		dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE, dcgm.DCGM_FI_PROF_DRAM_ACTIVE, dcgm.DCGM_FI_PROF_PCIE_TX_BYTES,
	}
	olderModelProfiling = []dcgm.Short{dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE, dcgm.DCGM_FI_PROF_PCIE_TX_BYTES}
)

// profilingFieldTags is DCGM's name for each fake profiling field.
var profilingFieldTags = map[dcgm.Short]string{
	dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE: "gr_engine_active",
	dcgm.DCGM_FI_PROF_DRAM_ACTIVE:      "dram_active",
	dcgm.DCGM_FI_PROF_PCIE_TX_BYTES:    "pcie_tx_bytes",
}

// fakeGPU is one GPU of a fake node: its model, the profiling fields it
// supports, its DCGM status, whether its support query fails, and how many
// MIG GPU instances it has, each with one compute instance.
type fakeGPU struct {
	model          string
	profiling      []dcgm.Short
	status         dcgm.EntityStatus
	queryErr       error
	instances      int
	uuid           string
	instanceOffset uint
	computeOffset  uint
	profileID      uint
	deviceErr      error
}

// newerGPU returns a reachable GPU of the newer fake model.
func newerGPU() fakeGPU {
	return fakeGPU{model: "NVIDIA H100", profiling: newerModelProfiling, status: dcgm.EntityStatusOk}
}

// olderGPU returns a reachable GPU of the older fake model.
func olderGPU() fakeGPU {
	return fakeGPU{model: "NVIDIA T4", profiling: olderModelProfiling, status: dcgm.EntityStatusOk}
}

// withStatus returns gpu with its DCGM status set to status.
func withStatus(gpu fakeGPU, status dcgm.EntityStatus) fakeGPU {
	gpu.status = status
	return gpu
}

// mixedModelNode is a fake DCGM host engine whose GPUs may be of different
// models. Like DCGM, it rejects unavailable group members and refuses a watch
// when any available GPU in it, or a MIG instance's parent GPU, lacks a field.
type mixedModelNode struct {
	mu                sync.Mutex
	gpus              []fakeGPU
	parents           map[dcgm.GroupEntityPair]uint
	groups            map[uintptr][]dcgm.GroupEntityPair
	fieldGroups       map[uintptr][]dcgm.Short
	watched           map[dcgm.Short]bool
	queried           []uint
	discoveryErr      error
	discover          func() (uint, error)
	deviceInfoQueries int
	instanceIDBase    uint
	latestValues      func(dcgm.Field_Entity_Group, uint, []dcgm.Short) ([]dcgm.FieldValue_v1, error)
	activeWatches     map[dcgm.GroupEntityPair]map[dcgm.Short]bool
	removedEntities   map[dcgm.GroupEntityPair]bool
	watchCalls        int
	rejectedEntities  int
}

// newMixedModelNode installs fake DCGM and NVML clients that serve gpus.
func newMixedModelNode(t *testing.T, gpus []fakeGPU) *mixedModelNode {
	t.Helper()
	ctrl := gomock.NewController(t)
	client := mockdcgmprovider.NewMockDCGM(ctrl)
	previous := dcgmprovider.Client()
	dcgmprovider.SetClient(client)
	t.Cleanup(func() { dcgmprovider.SetClient(previous) })

	nvml := mocknvmlprovider.NewMockNVML(ctrl)
	previousNVML := nvmlprovider.Client()
	nvmlprovider.SetClient(nvml)
	t.Cleanup(func() { nvmlprovider.SetClient(previousNVML) })
	nvml.EXPECT().GetGPUInstanceProfileName(gomock.Any(), gomock.Any()).Return("1g.test", nil).AnyTimes()

	node := &mixedModelNode{
		gpus:            gpus,
		parents:         map[dcgm.GroupEntityPair]uint{},
		groups:          map[uintptr][]dcgm.GroupEntityPair{},
		fieldGroups:     map[uintptr][]dcgm.Short{},
		watched:         map[dcgm.Short]bool{},
		activeWatches:   map[dcgm.GroupEntityPair]map[dcgm.Short]bool{},
		removedEntities: map[dcgm.GroupEntityPair]bool{},
	}
	node.serveTopology(client)
	node.serveWatches(client)
	return node
}

// gpu returns the fake GPU with DCGM ID id.
func (n *mixedModelNode) gpu(id uint) fakeGPU {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.gpus[id]
}

// setStatus changes the DCGM status of GPU id, as a bind or unbind would.
func (n *mixedModelNode) setStatus(id uint, status dcgm.EntityStatus) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.gpus[id].status = status
}

// serveTopology makes client report the node's GPUs, their models, status
// and MIG instances, their profiling support, and the field metadata.
func (n *mixedModelNode) serveTopology(client *mockdcgmprovider.MockDCGM) {
	client.EXPECT().GetAllDeviceCount().DoAndReturn(func() (uint, error) {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.discover != nil {
			return n.discover()
		}
		return uint(len(n.gpus)), n.discoveryErr
	}).AnyTimes()
	client.EXPECT().GetGPUStatus(gomock.Any()).DoAndReturn(func(id uint) dcgm.EntityStatus {
		return n.gpu(id).status
	}).AnyTimes()
	client.EXPECT().GetDeviceInfo(gomock.Any()).DoAndReturn(func(id uint) (dcgm.Device, error) {
		n.mu.Lock()
		n.deviceInfoQueries++
		n.mu.Unlock()
		gpu := n.gpu(id)
		if gpu.deviceErr != nil {
			return dcgm.Device{}, gpu.deviceErr
		}
		device := dcgm.Device{GPU: id, UUID: gpu.uuid}
		if device.UUID == "" {
			device.UUID = fmt.Sprintf("GPU-%d", id)
		}
		device.Identifiers.Model = gpu.model
		return device, nil
	}).AnyTimes()
	reader := &migNode{}
	client.EXPECT().EntityGetLatestValues(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(kind dcgm.Field_Entity_Group, id uint, fields []dcgm.Short) ([]dcgm.FieldValue_v1, error) {
		n.mu.Lock()
		latest := n.latestValues
		n.mu.Unlock()
		if latest != nil {
			return latest(kind, id, fields)
		}
		return reader.latestValues(kind, id, fields)
	}).AnyTimes()
	client.EXPECT().GetNvLinkLinkStatus().Return(nil, nil).AnyTimes()
	client.EXPECT().GetGPUInstanceHierarchy().DoAndReturn(n.hierarchy).AnyTimes()
	client.EXPECT().EntitiesGetLatestValues(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(entities []dcgm.GroupEntityPair, _ []dcgm.Short, _ uint) ([]dcgm.FieldValue_v2, error) {
			values := make([]dcgm.FieldValue_v2, 0, len(entities))
			for _, entity := range entities {
				values = append(values, dcgm.FieldValue_v2{EntityGroupId: entity.EntityGroupId, EntityID: entity.EntityId})
			}
			return values, nil
		}).AnyTimes()
	client.EXPECT().Fv2_String(gomock.Any()).Return("1g.test").AnyTimes()
	client.EXPECT().GetSupportedMetricGroups(gomock.Any()).DoAndReturn(n.supportedMetricGroups).AnyTimes()
	client.EXPECT().FieldGetByID(gomock.Any()).DoAndReturn(func(field dcgm.Short) (dcgm.FieldMeta, error) {
		level, ok := migFieldLevels[field]
		if !ok {
			return dcgm.FieldMeta{}, fmt.Errorf("unexpected metadata field %d", field)
		}

		scope := 1
		if level == dcgm.FE_NONE {
			scope = 0
		}
		return dcgm.FieldMeta{FieldID: field, Scope: scope, EntityLevel: level, Tag: profilingFieldTags[field]}, nil
	}).AnyTimes()
}

// hierarchy returns the MIG hierarchy of the node and records the parent GPU
// of every GPU instance and compute instance. GPU instance IDs count up across
// GPUs; compute instance IDs are offset by 100.
func (n *mixedModelNode) hierarchy() (dcgm.MigHierarchy_v2, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	var hierarchy dcgm.MigHierarchy_v2
	instanceID := n.instanceIDBase
	for gpuID, gpu := range n.gpus {
		parent := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: uint(gpuID)} //nolint:gosec // test nodes are small
		uuid := gpu.uuid
		if uuid == "" {
			uuid = fmt.Sprintf("GPU-%d", gpuID)
		}
		for i := range gpu.instances {
			instance := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_I, EntityId: instanceID}
			compute := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_CI, EntityId: instanceID + 100}
			hierarchy.EntityList[hierarchy.Count] = dcgm.MigHierarchyInfo_v2{
				Entity: instance, Parent: parent, Info: dcgm.MigEntityInfo{GpuUuid: uuid, NvmlInstanceId: uint(i) + gpu.instanceOffset, NvmlMigProfileId: gpu.profileID}, //nolint:gosec // test nodes are small
			}
			hierarchy.EntityList[hierarchy.Count+1] = dcgm.MigHierarchyInfo_v2{Entity: compute, Parent: instance, Info: dcgm.MigEntityInfo{GpuUuid: uuid, NvmlInstanceId: uint(i) + gpu.instanceOffset, NvmlComputeInstanceId: gpu.computeOffset, NvmlMigProfileId: gpu.profileID}}
			hierarchy.Count += 2
			n.parents[instance], n.parents[compute] = parent.EntityId, parent.EntityId
			instanceID++
		}
	}

	return hierarchy, nil
}

// supportedMetricGroups answers DCGM's profiling support query for one GPU
// and records which GPUs were asked.
func (n *mixedModelNode) supportedMetricGroups(id uint) ([]dcgm.MetricGroup, error) {
	n.mu.Lock()
	n.queried = append(n.queried, id)
	gpu := n.gpus[id]
	n.mu.Unlock()

	if gpu.queryErr != nil {
		return nil, gpu.queryErr
	}
	if gpu.status != dcgm.EntityStatusOk {
		return nil, errors.New("GPU is not reachable")
	}

	fieldIDs := make([]uint, 0, len(gpu.profiling))
	for _, field := range gpu.profiling {
		fieldIDs = append(fieldIDs, uint(field))
	}
	return []dcgm.MetricGroup{{FieldIds: fieldIDs}}, nil
}

// serveWatches makes client hand out group handles and apply DCGM's group
// rule to every watch.
func (n *mixedModelNode) serveWatches(client *mockdcgmprovider.MockDCGM) {
	client.EXPECT().CreateGroup(gomock.Any()).DoAndReturn(func(string) (dcgm.GroupHandle, error) {
		n.mu.Lock()
		defer n.mu.Unlock()
		var group dcgm.GroupHandle
		group.SetHandle(uintptr(len(n.groups) + 1))
		n.groups[group.GetHandle()] = nil
		return group, nil
	}).AnyTimes()
	client.EXPECT().AddEntityToGroup(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(group dcgm.GroupHandle, kind dcgm.Field_Entity_Group, id uint) error {
			n.mu.Lock()
			defer n.mu.Unlock()

			entity := dcgm.GroupEntityPair{EntityGroupId: kind, EntityId: id}
			if n.removedEntities[entity] {
				n.rejectedEntities++
				return fmt.Errorf("entity %s %d was removed: %w", kind, id, &dcgm.Error{Code: dcgm.DCGM_ST_BADPARAM})
			}

			gpuID := id
			if kind != dcgm.FE_GPU {
				var ok bool
				gpuID, ok = n.parents[entity]
				if !ok {
					return fmt.Errorf("entity %s %d is unavailable for group", kind, id)
				}
			}

			if gpuID >= uint(len(n.gpus)) || (n.gpus[gpuID].status != dcgm.EntityStatusOk && n.gpus[gpuID].status != dcgm.EntityStatusFake) {
				return fmt.Errorf("gpu %d is unavailable for group", gpuID)
			}

			n.groups[group.GetHandle()] = append(n.groups[group.GetHandle()], entity)
			return nil
		}).AnyTimes()
	client.EXPECT().FieldGroupCreate(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ string, fields []dcgm.Short) (dcgm.FieldHandle, error) {
			n.mu.Lock()
			defer n.mu.Unlock()
			var handle dcgm.FieldHandle
			handle.SetHandle(uintptr(len(n.fieldGroups) + 1))
			n.fieldGroups[handle.GetHandle()] = slices.Clone(fields)
			return handle, nil
		}).AnyTimes()
	client.EXPECT().WatchFieldsWithGroupExNoRefresh(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(fields dcgm.FieldHandle, group dcgm.GroupHandle, _ int64, _ float64, _ int32) error {
			return n.watch(fields.GetHandle(), group.GetHandle())
		}).AnyTimes()
	client.EXPECT().UnwatchFields(gomock.Any(), gomock.Any()).DoAndReturn(n.unwatch).AnyTimes()
	client.EXPECT().FieldGroupDestroy(gomock.Any()).Return(nil).AnyTimes()
	client.EXPECT().DestroyGroup(gomock.Any()).Return(nil).AnyTimes()
}

// watch applies DCGM's group rule to one watch and records its fields when
// the watch succeeds.
func (n *mixedModelNode) watch(fieldHandle, groupHandle uintptr) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.watchCalls++
	fields := n.fieldGroups[fieldHandle]
	for _, entity := range n.groups[groupHandle] {
		if err := n.checkWatchFields(entity, fields); err != nil {
			return err
		}
	}

	for _, entity := range n.groups[groupHandle] {
		if n.activeWatches[entity] == nil {
			n.activeWatches[entity] = make(map[dcgm.Short]bool)
		}

		for _, field := range fields {
			n.activeWatches[entity][field] = true
			n.watched[field] = true
		}
	}

	return nil
}

// checkWatchFields checks whether the entity can sample the requested fields.
// Callers hold mu.
func (n *mixedModelNode) checkWatchFields(entity dcgm.GroupEntityPair, fields []dcgm.Short) error {
	if n.removedEntities[entity] {
		return &dcgm.Error{Code: dcgm.DCGM_ST_INSTANCE_NOT_FOUND}
	}

	gpu := n.gpus[n.parentGPU(entity)]
	if gpu.status == dcgm.EntityStatusDetached || gpu.status == dcgm.EntityStatusInaccessible {
		return nil
	}

	for _, field := range fields {
		if isTestProfilingField(field) && !slices.Contains(gpu.profiling, field) {
			return errors.New("Feature not supported")
		}
	}

	return nil
}

// unwatch clears native entity/field watches, including pairs shared by another group.
func (n *mixedModelNode) unwatch(fields dcgm.FieldHandle, group dcgm.GroupHandle) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	for _, entity := range n.groups[group.GetHandle()] {
		for _, field := range n.fieldGroups[fields.GetHandle()] {
			delete(n.activeWatches[entity], field)
		}
	}

	return nil
}

// parentGPU returns the physical GPU an entity belongs to. Callers hold mu.
func (n *mixedModelNode) parentGPU(entity dcgm.GroupEntityPair) uint {
	if entity.EntityGroupId == dcgm.FE_GPU {
		return entity.EntityId
	}
	return n.parents[entity]
}

// isTestProfilingField reports whether field is one of the profiling fields
// the fake GPU models know about.
func isTestProfilingField(field dcgm.Short) bool {
	_, ok := profilingFieldTags[field]
	return ok
}

// watchedProfilingFields returns the profiling fields of successful watches.
func (n *mixedModelNode) watchedProfilingFields() []dcgm.Short {
	n.mu.Lock()
	defer n.mu.Unlock()

	var fields []dcgm.Short
	for field := range n.watched {
		if isTestProfilingField(field) {
			fields = append(fields, field)
		}
	}
	return slices.Sorted(slices.Values(fields))
}

// watchedProfilingFieldsOn returns the profiling fields actively watched on
// gpu or any of its MIG instances, or nil when there are none.
func (n *mixedModelNode) watchedProfilingFieldsOn(gpu uint) []dcgm.Short {
	n.mu.Lock()
	defer n.mu.Unlock()

	var fields []dcgm.Short
	for entity, watched := range n.activeWatches {
		if n.parentGPU(entity) != gpu {
			continue
		}
		for field, active := range watched {
			if active && isTestProfilingField(field) && !slices.Contains(fields, field) {
				fields = append(fields, field)
			}
		}
	}
	if len(fields) == 0 {
		return nil
	}
	return slices.Sorted(slices.Values(fields))
}

// queriedGPUs returns the GPUs asked for their profiling support.
func (n *mixedModelNode) queriedGPUs() []uint {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Sorted(slices.Values(n.queried))
}

// mixedModelMetrics is a metric list with one ordinary field and every
// profiling field the fake models know about.
var mixedModelMetrics = []appconfig.MetricField{
	{Name: "DCGM_FI_DEV_POWER_USAGE", PrometheusType: "gauge", Help: "Power draw."},
	{Name: "DCGM_FI_PROF_GR_ENGINE_ACTIVE", PrometheusType: "gauge", Help: "Graphics engine active."},
	{Name: "DCGM_FI_PROF_DRAM_ACTIVE", PrometheusType: "gauge", Help: "Memory interface active."},
	{Name: "DCGM_FI_PROF_PCIE_TX_BYTES", PrometheusType: "counter", Help: "PCIe bytes sent."},
}

// startMixedModelNode installs a fake node with gpus and runs startup's
// profiling support query for the GPU selection devices. It returns the node,
// the coordinator holding the profiling snapshot, and the config.
func startMixedModelNode(
	t *testing.T, gpus []fakeGPU, devices string,
) (*mixedModelNode, *reloadCoordinator, *appconfig.Config) {
	t.Helper()
	restoreStartupSeams(t)
	node := newMixedModelNode(t, gpus)
	options, err := parseDeviceOptions(devices)
	require.NoError(t, err)

	config := &appconfig.Config{
		NoHostname:       true,
		GPUDeviceOptions: options,
		CollectInterval:  1000,
		MetricSource:     appconfig.MetricSource{Kind: appconfig.MetricSourceInline, Fields: mixedModelMetrics},
	}
	coord := newTestCoordinator(t)
	require.NoError(t, coord.queryDCPMetrics(context.Background(), config, 0))

	return node, coord, config
}

// buildMixedModelRegistry runs startup's profiling support query and initial
// registry build on a fake node, with the given GPU selection.
func buildMixedModelRegistry(t *testing.T, gpus []fakeGPU, devices string) (*mixedModelNode, error) {
	t.Helper()
	node, coord, config := startMixedModelNode(t, gpus, devices)

	reg, _, err := buildRegistry(context.Background(), config, coord.dcp, coord.dcpGPUInfo)
	if err == nil {
		t.Cleanup(func() { reg.Cleanup(); <-reg.Retire() })
	}

	return node, err
}

// TestStartupWatchesProfilingFieldsEveryGPUSupports checks that startup on a
// node with more than one GPU model watches only the profiling fields every
// selected GPU supports, so DCGM accepts the watch.
func TestStartupWatchesProfilingFieldsEachGPUSupports(t *testing.T) {
	queryFailure := errors.New("profiling module unavailable")
	olderWithInstance := olderGPU()
	olderWithInstance.instances = 1
	newerWithInstance := newerGPU()
	newerWithInstance.instances = 1

	tests := []struct {
		name    string
		gpus    []fakeGPU
		devices string
		// wantWatched lists the profiling fields watched on each GPU,
		// including its MIG instances; a GPU not listed watches none.
		wantWatched map[uint][]dcgm.Short
		wantQueried []uint
	}{
		{
			name:        "two models each watch their own fields",
			gpus:        []fakeGPU{newerGPU(), olderGPU()},
			devices:     FlexKey,
			wantWatched: map[uint][]dcgm.Short{0: newerModelProfiling, 1: olderModelProfiling},
			wantQueried: []uint{0, 1},
		},
		{
			name:        "a GPU without profiling keeps ordinary metrics",
			gpus:        []fakeGPU{newerGPU(), {model: "NVIDIA T400", status: dcgm.EntityStatusOk}},
			devices:     FlexKey,
			wantWatched: map[uint][]dcgm.Short{0: newerModelProfiling},
			wantQueried: []uint{0, 1},
		},
		{
			name: "disjoint profiling sets each keep their fields",
			gpus: []fakeGPU{
				{model: "NVIDIA H100", status: dcgm.EntityStatusOk, profiling: newerModelProfiling[:1]},
				{model: "NVIDIA T4", status: dcgm.EntityStatusOk, profiling: olderModelProfiling[1:]},
			},
			devices:     FlexKey,
			wantWatched: map[uint][]dcgm.Short{0: newerModelProfiling[:1], 1: olderModelProfiling[1:]},
			wantQueried: []uint{0, 1},
		},
		{
			name:        "MIG instances watch their parent GPU's fields",
			gpus:        []fakeGPU{newerWithInstance, olderWithInstance},
			devices:     FlexKey,
			wantWatched: map[uint][]dcgm.Short{0: newerModelProfiling, 1: olderModelProfiling},
			wantQueried: []uint{0, 1},
		},
		{
			name:        "one model watches all its fields",
			gpus:        []fakeGPU{newerGPU(), newerGPU()},
			devices:     FlexKey,
			wantWatched: map[uint][]dcgm.Short{0: newerModelProfiling, 1: newerModelProfiling},
			wantQueried: []uint{0, 1},
		},
		{
			name:        "a failed query on a later GPU turns profiling off",
			gpus:        []fakeGPU{newerGPU(), {model: "NVIDIA T4", status: dcgm.EntityStatusOk, queryErr: queryFailure}},
			devices:     FlexKey,
			wantQueried: []uint{0, 1},
		},
		{
			name:        "a failed query on the first GPU turns profiling off",
			gpus:        []fakeGPU{{model: "NVIDIA T4", status: dcgm.EntityStatusOk, queryErr: queryFailure}, newerGPU()},
			devices:     FlexKey,
			wantQueried: []uint{0},
		},
		{
			name:        "a detached GPU of another model is not asked",
			gpus:        []fakeGPU{newerGPU(), withStatus(olderGPU(), dcgm.EntityStatusDetached)},
			devices:     FlexKey,
			wantWatched: map[uint][]dcgm.Short{0: newerModelProfiling},
			wantQueried: []uint{0},
		},
		{
			name:        "a detached first GPU leaves the attached GPU's fields",
			gpus:        []fakeGPU{withStatus(olderGPU(), dcgm.EntityStatusDetached), newerGPU()},
			devices:     FlexKey,
			wantWatched: map[uint][]dcgm.Short{1: newerModelProfiling},
			wantQueried: []uint{1},
		},
		{
			name:        "selecting one model on a mixed node keeps its fields",
			gpus:        []fakeGPU{newerGPU(), olderGPU()},
			devices:     MajorKey + ":0",
			wantWatched: map[uint][]dcgm.Short{0: newerModelProfiling},
			wantQueried: []uint{0},
		},
		{
			name:        "selecting the other model on a mixed node keeps its fields",
			gpus:        []fakeGPU{newerGPU(), olderGPU()},
			devices:     MajorKey + ":1",
			wantWatched: map[uint][]dcgm.Short{1: olderModelProfiling},
			wantQueried: []uint{1},
		},
		{
			name:        "selecting a MIG instance asks its parent GPU",
			gpus:        []fakeGPU{newerGPU(), olderWithInstance},
			devices:     MinorKey + ":0",
			wantWatched: map[uint][]dcgm.Short{1: olderModelProfiling},
			wantQueried: []uint{1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node, err := buildMixedModelRegistry(t, tt.gpus, tt.devices)

			require.NoError(t, err)
			for gpu := range tt.gpus {
				var want []dcgm.Short
				if fields := tt.wantWatched[uint(gpu)]; len(fields) > 0 {
					want = slices.Sorted(slices.Values(fields))
				}
				assert.Equal(t, want, node.watchedProfilingFieldsOn(uint(gpu)), "profiling fields watched on GPU %d", gpu)
			}
			assert.Equal(t, tt.wantQueried, node.queriedGPUs())
			node.mu.Lock()
			assert.True(t, node.watched[dcgm.DCGM_FI_DEV_POWER_USAGE], "ordinary GPU metrics remain watched")
			node.mu.Unlock()
		})
	}
}

// TestScrapeOnMixedNodeReadsOnlyWatchedProfilingFields scrapes a mixed-model
// node and checks that no read asks an entity for a profiling field that is not
// watched on it, which DCGM answers with DCGM_ST_NOT_WATCHED, and that each GPU
// reports the profiling metrics its own model supports.
func TestScrapeOnMixedNodeReadsOnlyWatchedProfilingFields(t *testing.T) {
	newerWithInstance := newerGPU()
	newerWithInstance.instances = 1
	olderWithInstance := olderGPU()
	olderWithInstance.instances = 1

	for _, tt := range []struct {
		name string
		gpus []fakeGPU
	}{
		{name: "whole GPUs", gpus: []fakeGPU{newerGPU(), olderGPU()}},
		{name: "MIG instances", gpus: []fakeGPU{newerWithInstance, olderWithInstance}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			node, coord, config := startMixedModelNode(t, tt.gpus, FlexKey)
			var unwatchedReads []string
			node.mu.Lock()
			node.latestValues = func(kind dcgm.Field_Entity_Group, id uint, fields []dcgm.Short) ([]dcgm.FieldValue_v1, error) {
				node.mu.Lock()
				defer node.mu.Unlock()
				entity := dcgm.GroupEntityPair{EntityGroupId: kind, EntityId: id}
				values := make([]dcgm.FieldValue_v1, 0, len(fields))
				for _, field := range fields {
					value := dcgm.FieldValue_v1{FieldID: field, FieldType: dcgm.DCGM_FT_INT64, TS: time.Now().UnixMicro()}
					binary.LittleEndian.PutUint64(value.Value[:], 7)
					if isTestProfilingField(field) && !node.activeWatches[entity][field] {
						unwatchedReads = append(unwatchedReads, fmt.Sprintf("%s %d field %d", kind, id, field))
						value.Status = dcgm.DCGM_ST_NOT_WATCHED
					}
					values = append(values, value)
				}
				return values, nil
			}
			node.mu.Unlock()

			reg, _, err := buildRegistry(context.Background(), config, coord.dcp, coord.dcpGPUInfo)
			require.NoError(t, err)
			t.Cleanup(func() { reg.Cleanup(); <-reg.Retire() })

			var metrics registry.MetricsByCounterGroup
			for range 2 {
				metrics, err = reg.Gather()
				require.NoError(t, err)
			}

			node.mu.Lock()
			assert.Empty(t, unwatchedReads)
			node.mu.Unlock()
			gpusReporting := map[string][]string{}
			for _, families := range metrics {
				for counter, samples := range families {
					for _, sample := range samples {
						if !slices.Contains(gpusReporting[counter.FieldName], sample.GPU) {
							gpusReporting[counter.FieldName] = append(gpusReporting[counter.FieldName], sample.GPU)
						}
					}
				}
			}
			for name := range gpusReporting {
				slices.Sort(gpusReporting[name])
			}
			assert.Equal(t, []string{"0", "1"}, gpusReporting["DCGM_FI_PROF_GR_ENGINE_ACTIVE"])
			assert.Equal(t, []string{"0"}, gpusReporting["DCGM_FI_PROF_DRAM_ACTIVE"], "only the newer model supports DRAM activity")
		})
	}
}

// TestGPURecoveryQueriesAnAttachedGPUOfAnotherModel checks that when GPU
// recovery attaches a GPU of an older model, the new GPU is asked, and the
// profiling snapshot still offers the newer model's fields, which its GPU
// keeps watching.
func TestGPURecoveryQueriesAnAttachedGPUOfAnotherModel(t *testing.T) {
	node, coord, config := startMixedModelNode(t,
		[]fakeGPU{newerGPU(), withStatus(olderGPU(), dcgm.EntityStatusDetached)}, FlexKey)
	require.Equal(t, []uint{1001, 1005, 1009}, coord.dcp.FieldIDs())

	node.setStatus(1, dcgm.EntityStatusOk)
	require.NoError(t, coord.queryDCPMetrics(context.Background(), config, 1))

	assert.Equal(t, []uint{1001, 1005, 1009}, coord.dcp.FieldIDs())
	assert.Equal(t, []uint{0, 0, 1}, node.queriedGPUs())
}

// TestStartupLogsDifferentGPUModelsOnce checks that the support query logs
// once, naming each GPU's model and the fields only some GPUs support, only
// when the selected GPUs support different profiling fields.
func TestStartupLogsDifferentGPUModelsOnce(t *testing.T) {
	const warning = "Selected GPUs support different profiling fields"
	sameFieldsOtherName := newerGPU()
	sameFieldsOtherName.model = "NVIDIA H100 NVL"

	tests := []struct {
		name      string
		gpus      []fakeGPU
		wantCount int
	}{
		{name: "two models", gpus: []fakeGPU{newerGPU(), olderGPU()}, wantCount: 1},
		{name: "one model", gpus: []fakeGPU{newerGPU(), newerGPU()}, wantCount: 0},
		{name: "two model names with the same fields", gpus: []fakeGPU{newerGPU(), sameFieldsOtherName}, wantCount: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			original := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(original) })

			_, err := buildMixedModelRegistry(t, tt.gpus, FlexKey)

			require.NoError(t, err)
			assert.Equal(t, tt.wantCount, strings.Count(logs.String(), warning), logs.String())
			if tt.wantCount > 0 {
				assert.Contains(t, logs.String(), "GPU 0 (NVIDIA H100): 3 profiling fields; GPU 1 (NVIDIA T4): 2 profiling fields")
				assert.Contains(t, logs.String(), "partially_supported_fields=dram_active")
			}
		})
	}
}

// reloadMixedModelNode builds a real candidate and checks ordinary fields survive.
func reloadMixedModelNode(t *testing.T, node *mixedModelNode, coord *reloadCoordinator, cfg *appconfig.Config) {
	t.Helper()
	node.mu.Lock()
	node.watched = map[dcgm.Short]bool{}
	node.mu.Unlock()

	require.True(t, coord.doConfigReload(context.Background(), cfg, 1))
	node.mu.Lock()
	assert.True(t, node.watched[dcgm.DCGM_FI_DEV_POWER_USAGE])
	node.mu.Unlock()
}

// cleanupMixedModelRegistry retires the final published registry before mocks go away.
func cleanupMixedModelRegistry(t *testing.T, coord *reloadCoordinator) {
	t.Helper()
	t.Cleanup(func() {
		if reg := coord.server.ClearRegistry(); reg != nil {
			reg.Cleanup()
			<-reg.Retire()
		}
	})
}

// TestProfilingRetryOnOrdinaryReload checks failure then success, successful reuse,
// and success followed by a transient failure and recovery on the same inventory.
func TestProfilingRetryOnOrdinaryReload(t *testing.T) {
	logs := captureTextLogs(t)
	unavailable := errors.New("profiling module temporarily unavailable")
	gpu := newerGPU()
	gpu.queryErr = unavailable
	node, coord, cfg := startMixedModelNode(t, []fakeGPU{gpu}, FlexKey)
	cleanupMixedModelRegistry(t, coord)
	assert.Empty(t, coord.dcp.FieldIDs())
	assert.True(t, coord.dcpRetry)
	assert.Contains(t, logs(), "Failed to query DCP profiling support: query profiling support of GPU 0 (NVIDIA H100)")
	assert.Contains(t, logs(), "using_last_good=false")

	node.mu.Lock()
	node.gpus[0].queryErr = nil
	node.mu.Unlock()
	reloadMixedModelNode(t, node, coord, cfg)
	assert.Equal(t, newerModelProfiling, node.watchedProfilingFields())
	assert.False(t, coord.dcpRetry)
	assert.Len(t, node.queriedGPUs(), 2)

	// An unchanged successful inventory uses the snapshot without querying again.
	reloadMixedModelNode(t, node, coord, cfg)
	assert.Len(t, node.queriedGPUs(), 2)

	node.mu.Lock()
	node.gpus[0].queryErr = unavailable
	node.mu.Unlock()
	require.NoError(t, coord.queryDCPMetrics(context.Background(), cfg, 2))
	assert.True(t, coord.dcpRetry)
	assert.Len(t, coord.dcp.FieldIDs(), len(newerModelProfiling))
	assert.Contains(t, logs(), "using_last_good=true")
	assert.NotContains(t, logs(), "Not collecting DCP metrics")
	reloadMixedModelNode(t, node, coord, cfg)
	assert.Equal(t, newerModelProfiling, node.watchedProfilingFields())
	assert.Len(t, node.queriedGPUs(), 4)

	node.mu.Lock()
	node.gpus[0].queryErr = nil
	node.mu.Unlock()
	reloadMixedModelNode(t, node, coord, cfg)
	assert.False(t, coord.dcpRetry)
	assert.Len(t, node.queriedGPUs(), 5)
	assert.Equal(t, newerModelProfiling, node.watchedProfilingFields())
}

// TestReloadChecksProfilingOnlyForValidDemand proves the normal reload path
// validates definitions first and accounts for Prometheus and OTLP fields.
func TestReloadChecksProfilingOnlyForValidDemand(t *testing.T) {
	for _, tt := range []struct {
		name, source string
		wantQueries  int
	}{
		{name: "base metrics", source: "base"},
		{name: "conflicting profiling definitions", source: "invalid"},
		{name: "Prometheus profiling", source: "prometheus", wantQueries: 1},
		{name: "OTLP-only profiling", source: "otlp", wantQueries: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			node := newMixedModelNode(t, []fakeGPU{newerGPU()})
			coord := newTestCoordinator(t)
			cfg := coord.reloadConfig.Clone()
			switch tt.source {
			case "invalid", "prometheus":
				cfg.MetricSource.Fields = append(cfg.MetricSource.Fields, appconfig.MetricField{
					Name: "DCGM_FI_PROF_GR_ENGINE_ACTIVE", PrometheusType: "gauge", Help: "GPU engine activity.",
				})
				if tt.source == "invalid" {
					duplicate := cfg.MetricSource.Fields[len(cfg.MetricSource.Fields)-1]
					duplicate.Help = "Conflicting definition."
					cfg.MetricSource.Fields = append(cfg.MetricSource.Fields, duplicate)
				}
			case "otlp":
				cfg.EnableOTLP = true
				cfg.DisablePrometheus = true
				cfg.MetricSource.Fields = nil
				cfg.OTLPWatchCollections = []appconfig.OTLPWatchCollection{{
					Sources: []appconfig.WatchSource{{Source: appconfig.Source{
						Kind: appconfig.SourceDCGM, FieldID: uint16(dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE),
					}}},
				}}
			}

			previous := registry.NewRegistry()
			coord.server.SetRegistry(previous)
			cleanupMixedModelRegistry(t, coord)
			builds := 0
			coord.buildRegistry = func(_ context.Context, _ *appconfig.Config, dcp counters.DCPCapabilities, info *deviceinfo.Info, prepared *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
				builds++
				require.NotNil(t, prepared)
				assert.Equal(t, tt.wantQueries > 0, info != nil)
				assert.Equal(t, tt.wantQueries > 0, dcp.Supports(uint(dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE)))
				return registry.NewRegistry(), topologyManager(), nil
			}

			valid := tt.source != "invalid"
			require.Equal(t, valid, coord.doConfigReload(context.Background(), cfg, 1))
			assert.Equal(t, valid, coord.server.GetRegistry() != previous)
			assert.Equal(t, valid, builds == 1)
			assert.Len(t, node.queriedGPUs(), tt.wantQueries)
			assert.Equal(t, tt.wantQueries, node.deviceInfoQueries, "invalid candidates must fail before discovery")
		})
	}
}

// TestProfilingRetryRejectsChangedInventory checks reused DCGM IDs cannot make
// replacement GPUs or changed MIG layouts inherit the old profiling fields.
func TestProfilingRetryRejectsChangedInventory(t *testing.T) {
	for _, change := range []string{"GPU UUID", "MIG GPU instance", "MIG compute instance", "MIG profile", "MIG selection", "MIG topology"} {
		t.Run(change, func(t *testing.T) {
			gpu := newerGPU()
			gpu.instances = 2
			node, coord, cfg := startMixedModelNode(t, []fakeGPU{gpu}, MinorKey+":0")
			cleanupMixedModelRegistry(t, coord)
			node.mu.Lock()
			node.gpus[0].queryErr = errors.New("profiling module temporarily unavailable")
			switch change {
			case "GPU UUID":
				node.gpus[0].uuid = "GPU-replaced"
			case "MIG GPU instance":
				node.gpus[0].instanceOffset = 7
			case "MIG compute instance":
				node.gpus[0].computeOffset = 5
			case "MIG profile":
				node.gpus[0].profileID = 9
			case "MIG selection":
				cfg.GPUDeviceOptions.MinorRange = []int{1}
			case "MIG topology":
				node.gpus[0].instances = 3
			}
			node.mu.Unlock()

			reloadMixedModelNode(t, node, coord, cfg)
			assert.Empty(t, node.watchedProfilingFields())
			assert.True(t, coord.dcpRetry)
			assert.Len(t, node.queriedGPUs(), 2)

			node.mu.Lock()
			node.gpus[0].queryErr = nil
			node.gpus[0].profiling = olderModelProfiling
			node.mu.Unlock()
			reloadMixedModelNode(t, node, coord, cfg)
			assert.Equal(t, olderModelProfiling, node.watchedProfilingFields())
			assert.False(t, coord.dcpRetry)
			assert.Len(t, node.queriedGPUs(), 3)
		})
	}
}

// TestProfilingRetryKeepsRegistryOnDiscoveryOrFatalFailure checks shared native
// classification rejects terminal candidates and retains capabilities while waiting for NVML.
func TestProfilingRetryKeepsRegistryOnDiscoveryOrFatalFailure(t *testing.T) {
	connectionText := errors.New("Host engine connection invalid/disconnected")
	for _, failure := range []struct {
		name         string
		queryErr     error
		discoveryErr error
		wantReload   bool
	}{
		{name: "discovery", discoveryErr: errors.New("GPU discovery unavailable")},
		{name: "typed connection lost", queryErr: &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID}},
		{name: "status text connection lost", queryErr: connectionText},
		{name: "wrapped status text", queryErr: fmt.Errorf("profiling request: %w", connectionText)},
		{name: "joined transient and terminal", queryErr: errors.Join(&dcgm.Error{Code: dcgm.DCGM_ST_TIMEOUT}, connectionText)},
		{name: "NVML waiting", queryErr: &dcgm.Error{Code: dcgm.DCGM_ST_NVML_NOT_LOADED}, wantReload: true},
	} {
		t.Run(failure.name, func(t *testing.T) {
			node, coord, cfg := startMixedModelNode(t, []fakeGPU{newerGPU()}, FlexKey)
			cleanupMixedModelRegistry(t, coord)
			reloadMixedModelNode(t, node, coord, cfg)
			original := coord.server.GetRegistry()
			node.mu.Lock()
			node.discoveryErr = failure.discoveryErr
			node.gpus[0].queryErr = failure.queryErr
			node.watched = map[dcgm.Short]bool{}
			node.mu.Unlock()
			coord.dcpRetry = true

			assert.Equal(t, failure.wantReload, coord.doConfigReload(context.Background(), cfg, 2))
			if failure.wantReload {
				assert.NotSame(t, original, coord.server.GetRegistry())
				assert.Equal(t, newerModelProfiling, node.watchedProfilingFields())
				node.mu.Lock()
				assert.True(t, node.watched[dcgm.DCGM_FI_DEV_POWER_USAGE])
				node.mu.Unlock()
			} else {
				assert.Same(t, original, coord.server.GetRegistry())
			}
			assert.True(t, coord.dcpRetry)
		})
	}
}

// startupDiscoveryCase describes the failures injected before or after the
// first registry build and the expected startup outcome.
type startupDiscoveryCase struct {
	name       string
	detach     bool
	failures   int
	failure    error
	cancel     bool
	queryError error
	wantReads  int
	wantBuilds int
	wantError  error
}

// TestStartupDetachRetriesTransientDiscovery checks initial inventory timeouts
// and post-detach rediscovery through the exporter startup path.
func TestStartupDetachRetriesTransientDiscovery(t *testing.T) {
	timeout := &dcgm.Error{Code: dcgm.DCGM_ST_TIMEOUT}
	terminal := &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID}
	stopAfterBuild := errors.New("stop after registry build")
	for _, tt := range []startupDiscoveryCase{
		{name: "first inventory timeout", failures: 1, failure: timeout, wantReads: 2, wantBuilds: 1, wantError: stopAfterBuild},
		{name: "one timeout after detach", detach: true, failures: 1, failure: timeout, wantReads: 3, wantBuilds: 2, wantError: stopAfterBuild},
		{name: "success on final attempt", detach: true, failures: maxGPURecoveryRetries - 1, failure: timeout, wantReads: maxGPURecoveryRetries + 1, wantBuilds: 2, wantError: stopAfterBuild},
		{name: "discovery exhausts budget", detach: true, failures: maxGPURecoveryRetries, failure: timeout, wantReads: maxGPURecoveryRetries + 1, wantBuilds: 1, wantError: timeout},
		{name: "terminal error after detach", detach: true, failures: 1, failure: terminal, wantReads: 2, wantBuilds: 1, wantError: terminal},
		{name: "terminal initial error", failures: 1, failure: terminal, wantReads: 1, wantError: terminal},
		{name: "fatal profiling query", queryError: terminal, wantReads: 1, wantError: terminal},
		{name: "cancellation during backoff", detach: true, failures: 1, failure: timeout, cancel: true, wantReads: 2, wantBuilds: 1, wantError: context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkStartupDiscovery(t, tt, stopAfterBuild)
			})
		})
	}
}

// checkStartupDiscovery drives the real startup path with scripted inventory
// reads and a registry builder that stops before the metrics server starts.
func checkStartupDiscovery(t *testing.T, tt startupDiscoveryCase, stopAfterBuild error) {
	t.Helper()
	restoreStartupSeams(t)
	gpu := newerGPU()
	gpu.queryErr = tt.queryError

	node := newMixedModelNode(t, []fakeGPU{gpu})
	client := dcgmprovider.Client().(*mockdcgmprovider.MockDCGM)
	client.EXPECT().Cleanup()
	initializeDCGMProviderFunc = successfulDCGMInitialize
	initializeNVMLProviderFunc = func() error { return nil }
	nvmlCleanups := 0
	cleanupNVMLProviderFunc = func() { nvmlCleanups++ }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reads := 0
	node.discover = func() (uint, error) {
		reads++
		attempt := reads
		if tt.detach {
			attempt--
		}
		if attempt > 0 && attempt <= tt.failures {
			if tt.cancel {
				time.AfterFunc(lifecycleRetryInitial/2, cancel)
			}
			return 0, tt.failure
		}

		return 1, nil
	}

	builds := 0
	buildRegistryFunc = func(_ context.Context, _ *appconfig.Config, _ counters.DCPCapabilities, info *deviceinfo.Info, _ *counters.CounterSet, _ func()) (*registry.Registry, devicewatchlistmanager.Manager, error) {
		require.NotNil(t, info)
		builds++
		if tt.detach && builds == 1 {
			return nil, nil, errGPUDetachedDuringBuild
		}

		return nil, nil, stopAfterBuild
	}

	err := runDCGMExporter(ctx, newTestCLIContext(t), nil)
	require.ErrorIs(t, err, tt.wantError)
	assert.Equal(t, tt.wantReads, reads)
	assert.Equal(t, tt.wantBuilds, builds)
	assert.Equal(t, 1, nvmlCleanups)
}

// TestProfilingLifecycleDiscoveryRetry checks failed lifecycle reads do not
// publish a candidate and retries resume without repeating provider teardown.
func TestProfilingLifecycleDiscoveryRetry(t *testing.T) {
	for _, failure := range []string{"initial discovery", "registry retry discovery"} {
		t.Run(failure, func(t *testing.T) {
			node, coord, cfg := startMixedModelNode(t, []fakeGPU{newerGPU()}, FlexKey)
			cleanupMixedModelRegistry(t, coord)
			coord.reloadConfig = cfg.Clone()
			coord.server.SetRegistry(registry.NewRegistry())
			var dcgmCleanups, nvmlCleanups, dcgmStarts, nvmlStarts int
			coord.cleanupDCGM = func() { dcgmCleanups++ }
			coord.cleanupNVML = func() { nvmlCleanups++ }
			coord.initializeDCGM = func(*appconfig.Config) error { dcgmStarts++; return nil }
			coord.initializeNVML = func() error {
				nvmlStarts++
				return errors.New("NVML unavailable")
			}
			var retry func()
			scheduled := 0
			coord.scheduleRetry = func(_ context.Context, _ time.Duration, callback func()) context.CancelFunc {
				scheduled++
				retry = callback
				return func() {}
			}
			builds := 0
			var published *registry.Registry
			coord.buildRegistry = func(ctx context.Context, config *appconfig.Config, dcp counters.DCPCapabilities, gpuInfo *deviceinfo.Info, prepared *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
				builds++
				if failure == "registry retry discovery" && builds == 1 {
					node.mu.Lock()
					node.discoveryErr = errors.New("hierarchy unavailable")
					node.mu.Unlock()
					return nil, nil, errors.New("candidate construction failed")
				}
				assert.Equal(t, []uint{1001, 1009}, dcp.FieldIDs(), "retry uses the newly queried support")
				reg, manager, err := buildRegistryPrepared(ctx, config, dcp, gpuInfo, prepared, coord.requestTopologyRecheck)
				published = reg
				return reg, manager, err
			}
			node.mu.Lock()
			if failure == "initial discovery" {
				node.discoveryErr = errors.New("hierarchy unavailable")
			}
			node.mu.Unlock()

			coord.handle(context.Background(), evGPUReinitialized)
			wantStage := gpuRecoveryQueryProfiling
			wantBuilds := 0
			if failure == "registry retry discovery" {
				wantStage, wantBuilds = gpuRecoveryBuildRegistry, 1
				require.NotNil(t, retry)
				retry()
				coord.handlePending(context.Background(), coord.takePending())
				assert.Equal(t, 2, scheduled)
			} else {
				assert.Equal(t, 1, scheduled)
			}
			assert.Equal(t, wantStage, coord.gpuRecoveryStage)
			assert.Equal(t, wantBuilds, builds, "failed discovery must not build a candidate")
			assert.Nil(t, coord.server.ClearRegistry(), "reset must not publish before discovery succeeds")

			node.mu.Lock()
			node.discoveryErr = nil
			node.gpus[0].queryErr = nil
			node.gpus[0].profiling = olderModelProfiling
			node.mu.Unlock()
			require.NotNil(t, retry)
			retry()
			coord.handlePending(context.Background(), coord.takePending())
			assert.Equal(t, wantBuilds+1, builds)
			assert.Equal(t, gpuRecoveryIdle, coord.gpuRecoveryStage)
			require.NotNil(t, published)
			assert.Same(t, published, coord.server.GetRegistry())
			assert.Equal(t, 1, dcgmCleanups)
			assert.Equal(t, 1, nvmlCleanups)
			assert.Equal(t, 1, dcgmStarts)
			assert.Equal(t, 1, nvmlStarts, "profiling retries must not reinitialize NVML")
			node.mu.Lock()
			assert.True(t, node.watched[dcgm.DCGM_FI_DEV_POWER_USAGE])
			node.mu.Unlock()
		})
	}
}

// TestProfilingLifecycleDisconnectStopsExporter keeps a failed DCGM session
// disconnected and verifies that recovery hands it to the process supervisor.
func TestProfilingLifecycleDisconnectStopsExporter(t *testing.T) {
	for _, duringRetry := range []bool{false, true} {
		t.Run(fmt.Sprintf("registry-retry=%t", duringRetry), func(t *testing.T) {
			node, coord, cfg := startMixedModelNode(t, []fakeGPU{newerGPU()}, FlexKey)
			coord.reloadConfig = cfg.Clone()
			previous := registry.NewRegistry()
			coord.server.SetRegistry(previous)
			fatal := &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID}
			var retry func()
			coord.scheduleRetry = func(_ context.Context, _ time.Duration, callback func()) context.CancelFunc {
				require.Nil(t, retry, "a disconnected session must not schedule another attempt")
				require.True(t, duringRetry, "initial disconnection must stop immediately")
				retry = callback
				return func() {}
			}
			builds := 0
			coord.buildRegistry = func(context.Context, *appconfig.Config, counters.DCPCapabilities, *deviceinfo.Info, *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
				builds++
				require.True(t, duringRetry)
				require.Equal(t, 1, builds)
				node.mu.Lock()
				node.discoveryErr = fatal
				node.mu.Unlock()
				return nil, nil, errors.New("candidate build failed")
			}
			if !duringRetry {
				node.mu.Lock()
				node.gpus[0].queryErr = fatal
				node.mu.Unlock()
			}

			coord.handle(context.Background(), evGPUReinitialized)
			if duringRetry {
				require.NotNil(t, retry)
				retry()
				coord.handlePending(context.Background(), coord.takePending())
			}

			require.ErrorIs(t, coord.server.TerminalError(), fatal)
			assert.NotSame(t, previous, coord.server.GetRegistry())
			assert.Nil(t, coord.server.ClearRegistry())
			assert.False(t, coord.nativeCleanupBlocked.Load(), "completed native calls allow regular shutdown")
		})
	}
}

// TestProfilingPlaceholderIdentityNeverReusesCapabilities exercises the real
// deviceinfo fallback and fake-GPU paths rather than assuming a UUID format.
func TestProfilingPlaceholderIdentityNeverReusesCapabilities(t *testing.T) {
	for _, fake := range []bool{false, true} {
		t.Run(fmt.Sprintf("fake=%t", fake), func(t *testing.T) {
			node, coord, cfg := startMixedModelNode(t, []fakeGPU{newerGPU()}, FlexKey)
			cleanupMixedModelRegistry(t, coord)
			cfg.UseFakeGPUs = fake
			node.mu.Lock()
			node.gpus[0].deviceErr = &dcgm.Error{Code: dcgm.DCGM_ST_FUNCTION_NOT_FOUND}
			node.mu.Unlock()
			require.NoError(t, coord.queryDCPMetrics(context.Background(), cfg, 1))
			require.True(t, coord.dcpGPUInfo.GPU(0).SyntheticGPUUUID)
			require.False(t, coord.dcpReusable)
			node.mu.Lock()
			node.gpus[0].queryErr = errors.New("profiling temporarily unavailable")
			node.mu.Unlock()

			reloadMixedModelNode(t, node, coord, cfg)
			assert.Empty(t, node.watchedProfilingFields())
			assert.Len(t, node.queriedGPUs(), 3, "a placeholder must not authorize a cache hit")
			assert.True(t, coord.dcpRetry)
		})
	}
}

// TestProfilingReloadReusesFreshDiscovery checks a cache-hit reload discovers
// GPUs once and builds watches from that exact fresh snapshot.
func TestProfilingReloadReusesFreshDiscovery(t *testing.T) {
	for _, gpuCount := range []int{1, 8, 32} {
		t.Run(fmt.Sprintf("%d GPUs", gpuCount), func(t *testing.T) {
			gpus := make([]fakeGPU, gpuCount)
			for i := range gpus {
				gpus[i] = newerGPU()
			}
			node, coord, cfg := startMixedModelNode(t, gpus, FlexKey)
			cleanupMixedModelRegistry(t, coord)
			initial, _, err := buildRegistry(context.Background(), cfg, coord.dcp, coord.dcpGPUInfo)
			require.NoError(t, err)
			coord.server.SetRegistry(initial)
			previous := coord.dcpGPUInfo
			initialDiscoveryCalls := node.deviceInfoQueries

			coord.buildRegistry = func(ctx context.Context, cfg *appconfig.Config, dcp counters.DCPCapabilities, info *deviceinfo.Info, prepared *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
				reg, manager, err := buildRegistryPrepared(ctx, cfg, dcp, info, prepared, coord.requestTopologyRecheck)
				if err == nil {
					watch, exists := manager.EntityWatchList(dcgm.FE_GPU)
					require.True(t, exists)
					assert.Same(t, info, watch.DeviceInfo())
					assert.Same(t, coord.dcpGPUInfo, info)
				}
				return reg, manager, err
			}
			require.True(t, coord.doConfigReload(context.Background(), cfg, 1))
			assert.Equal(t, gpuCount, node.deviceInfoQueries-initialDiscoveryCalls, "reload discovers each GPU once")
			assert.Len(t, node.queriedGPUs(), gpuCount, "unchanged successful capabilities are cached")
			assert.NotSame(t, previous, coord.dcpGPUInfo, "cache hits still use a fresh discovery snapshot")
		})
	}
}

// TestProfilingStartupReusesDiscovery checks startup discovers each GPU once
// and builds its watch list from the same snapshot used for profiling support.
func TestProfilingStartupReusesDiscovery(t *testing.T) {
	for _, gpuCount := range []int{1, 8, 32} {
		t.Run(fmt.Sprintf("%d GPUs", gpuCount), func(t *testing.T) {
			gpus := make([]fakeGPU, gpuCount)
			for i := range gpus {
				gpus[i] = newerGPU()
			}
			node, coord, cfg := startMixedModelNode(t, gpus, FlexKey)
			require.Equal(t, gpuCount, node.deviceInfoQueries)

			reg, manager, err := buildRegistry(context.Background(), cfg, coord.dcp, coord.dcpGPUInfo)
			require.NoError(t, err)
			t.Cleanup(func() { reg.Cleanup(); <-reg.Retire() })
			watch, exists := manager.EntityWatchList(dcgm.FE_GPU)
			require.True(t, exists)
			assert.Same(t, coord.dcpGPUInfo, watch.DeviceInfo())
			assert.Equal(t, gpuCount, node.deviceInfoQueries, "startup must not discover GPUs twice")
			assert.Len(t, node.queriedGPUs(), gpuCount)
		})
	}
}

// TestGPURecoveryRetryRefreshesPairedProfilingSnapshot checks each recovery retry
// validates inventory before pairing supported fields with the candidate topology.
func TestGPURecoveryRetryRefreshesPairedProfilingSnapshot(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed inventory=%t", changed), func(t *testing.T) {
			checkGPURecoveryRetryProfilingSnapshot(t, changed)
		})
	}
}

// checkGPURecoveryRetryProfilingSnapshot checks a retry with unchanged or replaced GPUs.
func checkGPURecoveryRetryProfilingSnapshot(t *testing.T, changed bool) {
	t.Helper()

	node, coord, cfg := startMixedModelNode(t, []fakeGPU{newerGPU(), newerGPU()}, FlexKey)
	coord.reloadConfig = cfg.Clone()
	var retry func()
	coord.scheduleRetry = func(_ context.Context, _ time.Duration, callback func()) context.CancelFunc {
		retry = callback
		return func() {}
	}
	initialSupport := coord.dcp.FieldIDs()
	wantSecondGPUFields := newerModelProfiling
	var snapshot *deviceinfo.Info
	builds := 0
	coord.buildRegistry = func(ctx context.Context, cfg *appconfig.Config, dcp counters.DCPCapabilities, info *deviceinfo.Info, prepared *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
		builds++
		if builds == 1 {
			require.NotNil(t, info)
			snapshot = info
			assert.Equal(t, initialSupport, dcp.FieldIDs())
			return nil, nil, errors.New("temporary registry build failure")
		}
		if changed {
			assert.NotSame(t, snapshot, info, "changed inventory needs a new paired snapshot")
			require.NotNil(t, info)
			assert.Equal(t, "GPU-replaced", info.GPU(1).DeviceInfo.UUID)
		}
		// GPU 0 still supports every field, so the snapshot offers all of
		// them either way; the replaced GPU's own watch shrinks instead.
		assert.Equal(t, initialSupport, dcp.FieldIDs())
		return buildRegistryPrepared(ctx, cfg, dcp, info, prepared, coord.requestTopologyRecheck)
	}
	t.Cleanup(func() {
		if reg := coord.server.ClearRegistry(); reg != nil {
			reg.Cleanup()
			<-reg.Retire()
		}
	})

	coord.handle(context.Background(), evGPUReinitialized)
	require.Equal(t, 1, builds)
	assert.Same(t, snapshot, coord.dcpGPUInfo)
	assert.Equal(t, gpuRecoveryBuildRegistry, coord.gpuRecoveryStage)
	discoveries, queries := node.deviceInfoQueries, len(node.queriedGPUs())
	require.NotNil(t, retry)
	if changed {
		node.mu.Lock()
		node.gpus[1] = olderGPU()
		node.gpus[1].uuid = "GPU-replaced"
		node.mu.Unlock()
		wantSecondGPUFields = olderModelProfiling
	}

	retry()
	coord.handlePending(context.Background(), coord.takePending())
	assert.Equal(t, 2, builds)
	assert.Equal(t, discoveries+2, node.deviceInfoQueries, "retry discovers each GPU once")
	if changed {
		assert.Len(t, node.queriedGPUs(), queries+2, "changed inventory must refresh support before publishing")
	} else {
		assert.Len(t, node.queriedGPUs(), queries, "same inventory may reuse successful capabilities")
	}
	assert.Equal(t, newerModelProfiling, node.watchedProfilingFieldsOn(0))
	assert.Equal(t, wantSecondGPUFields, node.watchedProfilingFieldsOn(1))
	assert.Equal(t, gpuRecoveryIdle, coord.gpuRecoveryStage)
	assert.Nil(t, coord.dcpGPUInfo, "completed recovery releases its temporary snapshot")
	node.mu.Lock()
	assert.True(t, node.watched[dcgm.DCGM_FI_DEV_POWER_USAGE])
	node.mu.Unlock()
}

// TestStartupRejectsInaccessibleGPUAfterSkippingItsProfilingQuery checks that
// skipping a capability query does not make an unavailable group member valid.
func TestStartupRejectsInaccessibleGPUAfterSkippingItsProfilingQuery(t *testing.T) {
	node, coord, cfg := startMixedModelNode(t,
		[]fakeGPU{newerGPU(), withStatus(olderGPU(), dcgm.EntityStatusInaccessible)}, FlexKey)
	require.Equal(t, []uint{0}, node.queriedGPUs())
	require.Equal(t, []uint{1001, 1005, 1009}, coord.dcp.FieldIDs())

	reg, _, err := buildRegistry(context.Background(), cfg, coord.dcp, coord.dcpGPUInfo)
	if reg != nil {
		t.Cleanup(func() { reg.Cleanup(); <-reg.Retire() })
	}

	require.ErrorContains(t, err, "unavailable for group")
}

// TestGPURecoveryRetryRefreshesChangedMIGEntities checks that recovery drops
// removed MIG entities and refreshes their parent's profiling capabilities.
func TestGPURecoveryRetryRefreshesChangedMIGEntities(t *testing.T) {
	gpu := newerGPU()
	gpu.instances = 2
	node, coord, cfg := startMixedModelNode(t, []fakeGPU{gpu}, FlexKey)
	coord.reloadConfig = cfg.Clone()
	var retry func()
	coord.scheduleRetry = func(_ context.Context, _ time.Duration, callback func()) context.CancelFunc {
		retry = callback
		return func() {}
	}

	t.Cleanup(func() {
		if reg := coord.server.ClearRegistry(); reg != nil {
			reg.Cleanup()
			<-reg.Retire()
		}
	})

	builds := 0
	var firstBuildErr error
	coord.buildRegistry = func(ctx context.Context, cfg *appconfig.Config, dcp counters.DCPCapabilities, info *deviceinfo.Info, prepared *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
		builds++
		if builds == 1 {
			// Remove the second instance after discovery but before group creation.
			node.mu.Lock()
			node.gpus[0].instances = 1
			node.gpus[0].profiling = olderModelProfiling
			delete(node.parents, dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_I, EntityId: 1})
			delete(node.parents, dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_CI, EntityId: 101})
			node.mu.Unlock()
		}

		reg, manager, err := buildRegistryPrepared(ctx, cfg, dcp, info, prepared, coord.requestTopologyRecheck)
		if builds == 1 {
			firstBuildErr = err
		}

		return reg, manager, err
	}

	coord.handle(context.Background(), evGPUReinitialized)
	require.ErrorContains(t, firstBuildErr, "unavailable for group")
	require.Equal(t, gpuRecoveryBuildRegistry, coord.gpuRecoveryStage)
	require.NotNil(t, retry)

	retry()
	coord.handlePending(context.Background(), coord.takePending())
	require.Equal(t, gpuRecoveryIdle, coord.gpuRecoveryStage)
	require.Equal(t, 2, builds)
	assert.Nil(t, coord.dcpGPUInfo, "completed recovery releases its temporary snapshot")
	assert.Equal(t, []uint{1001, 1009}, coord.dcp.FieldIDs())
	reg := coord.server.GetRegistry()
	require.NotNil(t, reg)

	metrics, err := reg.Gather()
	require.NoError(t, err)
	got := map[string][]string{}
	for _, families := range metrics {
		for counter, samples := range families {
			for _, sample := range samples {
				got[counter.FieldName] = append(got[counter.FieldName], metricKey(sample))
			}
		}
	}

	assert.Equal(t, map[string][]string{
		"DCGM_FI_DEV_POWER_USAGE":       {"gpu=0 GPU_I_ID= GPU_CI_ID="},
		"DCGM_FI_PROF_GR_ENGINE_ACTIVE": {"gpu=0 GPU_I_ID=0 GPU_CI_ID=0"},
		"DCGM_FI_PROF_PCIE_TX_BYTES":    {"gpu=0 GPU_I_ID= GPU_CI_ID="},
	}, got)
}
