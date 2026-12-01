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

package devicewatchlistmanager

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockdcgm "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatcher"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/signalcatalog"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/testutils"
)

// TestHistoricalWatchPolicies checks that a source view watches its field on
// the entities that hold it, with the policy each scope has in the list's
// plan, and that scopes with different policies are not combined.
func TestHistoricalWatchPolicies(t *testing.T) {
	type policy struct {
		interval int64
		age      float64
		samples  int32
	}
	age := 900 * time.Second
	gpu := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0}
	gi := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_I, EntityId: 7}
	ci := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_CI, EntityId: 21}
	prometheus := policy{30000000, 600, 0}
	records := policy{5000000, 900, 0}
	recordsAndLast := policy{1000000, 900, 0}
	for _, tt := range []struct {
		name string
		// prometheus are the fields configured for Prometheus output.
		prometheus []dcgm.Short
		// signals are the OTLP signals each collection watches, with its interval.
		signals map[signalcatalog.SignalID]int
		field   dcgm.Short
		want    map[dcgm.GroupEntityPair]policy
	}{
		{
			name:       "XID on every scope",
			prometheus: []dcgm.Short{dcgm.DCGM_FI_DEV_XID_ERRORS},
			field:      dcgm.DCGM_FI_DEV_XID_ERRORS,
			want:       map[dcgm.GroupEntityPair]policy{gpu: prometheus, gi: prometheus, ci: prometheus},
		},
		{
			name:       "OTLP keeps the Prometheus policy of a shared field",
			prometheus: []dcgm.Short{dcgm.DCGM_FI_DEV_XID_ERRORS},
			signals:    map[signalcatalog.SignalID]int{"gpu.xid.last": 1000},
			field:      dcgm.DCGM_FI_DEV_XID_ERRORS,
			want:       map[dcgm.GroupEntityPair]policy{gpu: prometheus, gi: prometheus, ci: prometheus},
		},
		{
			// The physical-GPU collection adds a faster policy to GPUs only, so
			// the GPU scopes and the instance scopes must stay apart.
			name:    "OTLP gives physical GPUs a different policy",
			signals: map[signalcatalog.SignalID]int{"gpu.xid.records": 5000, "gpu.xid.last": 1000},
			field:   dcgm.DCGM_FI_DEV_XID_ERRORS,
			want:    map[dcgm.GroupEntityPair]policy{gpu: recordsAndLast, gi: records, ci: records},
		},
		{
			name:       "clock events on the physical GPU only",
			prometheus: []dcgm.Short{dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS},
			field:      dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS,
			want:       map[dcgm.GroupEntityPair]policy{gpu: prometheus},
		},
		{
			name:       "OTLP keeps clock events on the physical GPU",
			prometheus: []dcgm.Short{dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS},
			signals:    map[signalcatalog.SignalID]int{"gpu.xid.records": 5000},
			field:      dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS,
			want:       map[dcgm.GroupEntityPair]policy{gpu: prometheus},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			native := mockdcgm.NewMockDCGM(ctrl)
			testutils.ExpectFieldEntityLevels(native)
			native.EXPECT().GetGPUStatus(gomock.Any()).Return(dcgm.EntityStatusUnknown).AnyTimes()
			recorder := testutils.NewWatchRecorder(native)
			instance := deviceinfo.GPUInstanceInfo{EntityId: 7, ComputeInstances: []deviceinfo.ComputeInstanceInfo{{EntityId: 21}}}
			info := testutils.MockGPUDeviceInfo(ctrl, 1, map[int][]deviceinfo.GPUInstanceInfo{0: {instance}})
			info.EXPECT().GOpts().Return(appconfig.DeviceOptions{Flex: true}).AnyTimes()

			// Build the list the way startup does, with one collection per signal.
			config := &appconfig.Config{EnableOTLP: len(tt.signals) > 0}
			for signal, interval := range tt.signals {
				sources, err := signalcatalog.WatchSourcesFor(signal, signalcatalog.ProfileDefaultV1Alpha1)
				require.NoError(t, err)
				config.OTLPWatchCollections = append(config.OTLPWatchCollections, appconfig.OTLPWatchCollection{
					Name: string(signal), Sources: sources, Interval: interval,
					Retention: appconfig.WatchRetentionOverride{MaxAge: &age},
				})
			}
			slices.SortFunc(config.OTLPWatchCollections, func(a, b appconfig.OTLPWatchCollection) int {
				return strings.Compare(a.Name, b.Name)
			})
			configured := make(counters.CounterList, 0, len(tt.prometheus))
			for _, field := range tt.prometheus {
				configured = append(configured, counters.Counter{FieldID: field, FieldName: fmt.Sprint(field), PromType: "gauge"})
			}
			watcher := devicewatcher.NewDeviceWatcherWithClient(native)
			list, err := NewWatchListManager(configured, config).WatchListFor(dcgm.FE_GPU, info, watcher, 30000)
			require.NoError(t, err)
			originalReads, err := list.Reads()
			require.NoError(t, err)

			view, err := list.SourceView([]dcgm.Short{tt.field})
			require.NoError(t, err)
			result, err := view.Watch()
			require.NoError(t, err)
			t.Cleanup(result.Close)

			// Every entity must be watched once, with its scope's policy.
			got := make(map[dcgm.GroupEntityPair]policy)
			for _, pair := range recorder.Watched() {
				require.Equal(t, []dcgm.Short{tt.field}, recorder.Fields(pair.FieldGroup))
				watched := recorder.Policy(pair)
				for _, entity := range recorder.Members(pair.Group) {
					require.NotContains(t, got, entity)
					got[entity] = policy{watched.IntervalUsec, watched.MaxKeepAge, watched.MaxKeepSamples}
				}
			}
			require.Equal(t, tt.want, got)

			reads, err := list.Reads()
			require.NoError(t, err)
			require.Equal(t, originalReads, reads, "a source view must not change the list's plan")
		})
	}
}

// TestOTLPWatchRetention checks inheritance and finite bounds through collection planning.
func TestOTLPWatchRetention(t *testing.T) {
	age := 900 * time.Second
	zeroAge, minute := time.Duration(0), time.Minute
	zeroSamples, tenSamples := int64(0), int64(10)
	fastSamples, slowSamples := int64(2), int64(6)
	for _, tt := range []struct {
		name        string
		collections []appconfig.OTLPWatchCollection
		wantSamples int32
		wantErr     string
	}{
		{
			name: "conflicting PCIe metadata retention",
			collections: []appconfig.OTLPWatchCollection{
				{Name: "samples", Interval: 5000, Retention: appconfig.WatchRetentionOverride{MaxAge: &zeroAge, MaxSamples: &tenSamples}},
				{Name: "age", Interval: 5000, Retention: appconfig.WatchRetentionOverride{MaxAge: &minute, MaxSamples: &zeroSamples}},
			},
			wantErr: "field 235 has invalid merged watch policy from \"samples and age\"",
		},
		{name: "inherit global policy", collections: []appconfig.OTLPWatchCollection{{Name: "fast", Interval: 5000}}, wantSamples: 4},
		{name: "merge finite collection bounds", collections: []appconfig.OTLPWatchCollection{
			{Name: "fast", Interval: 5000, Retention: appconfig.WatchRetentionOverride{MaxAge: &age, MaxSamples: &fastSamples}},
			{Name: "slow", Interval: 30000, Retention: appconfig.WatchRetentionOverride{MaxSamples: &slowSamples}},
		}, wantSamples: 6},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			native := mockdcgm.NewMockDCGM(ctrl)
			native.EXPECT().FieldGetByID(gomock.Any()).DoAndReturn(func(id dcgm.Short) (dcgm.FieldMeta, error) {
				return dcgm.FieldMeta{FieldID: id, Scope: 1, EntityLevel: dcgm.FE_GPU}, nil
			}).AnyTimes()
			watcher := devicewatcher.NewDeviceWatcherWithClient(native)
			info := testutils.MockGPUDeviceInfo(ctrl, 1, nil)
			info.EXPECT().GOpts().Return(appconfig.DeviceOptions{Flex: true}).AnyTimes()
			sources, err := signalcatalog.WatchSourcesFor("gpu.temperature", signalcatalog.ProfileDefaultV1Alpha1)
			require.NoError(t, err)
			for i := range tt.collections {
				tt.collections[i].Sources = sources
				if tt.wantErr != "" && i == 1 {
					other, err := signalcatalog.WatchSourcesFor("gpu.power.usage", signalcatalog.ProfileDefaultV1Alpha1)
					require.NoError(t, err)
					tt.collections[i].Sources = other
				}
			}
			config := &appconfig.Config{EnableOTLP: true, WatchRetention: appconfig.WatchRetention{MaxAge: 1200 * time.Second, MaxSamples: 4}, OTLPWatchCollections: tt.collections}
			before := config.Clone()
			list := NewWatchList(info, nil, nil, watcher, 30000)
			err = NewWatchListManager(nil, config).addOTLPWatchPlan(list, watcher)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.ErrorContains(t, err, "at least one history limit must be finite")
				require.Equal(t, before, config)
				return
			}

			require.NoError(t, err)
			want := devicewatcher.FieldWatchGroup{Name: "fast", Fields: []dcgm.Short{150, 235, 236, 237, 238}, IntervalMSec: 5000, IntervalSources: []string{`OTLP collection "fast"`}, MaxKeepAge: 1200, MaxKeepSamples: tt.wantSamples}
			require.Equal(t, []devicewatcher.FieldWatchGroup{want, want}, list.FieldWatchGroups())
			reads, err := list.Reads()
			require.NoError(t, err)
			require.Len(t, reads, 1)
			require.Equal(t, []dcgm.Short{150, 235, 236, 237, 238}, reads[0].Fields)
			require.Equal(t, before, config)
		})
	}
}

// TestMergeWatchGroups checks shared-field cadence, retention conflicts, stable order, and disabled behavior.
func TestMergeWatchGroups(t *testing.T) {
	prometheus := []devicewatcher.FieldWatchGroup{{Name: "default", Fields: []dcgm.Short{150, 155}, IntervalMSec: 30000, MaxKeepAge: 600}}
	tests := []struct {
		name       string
		prometheus []devicewatcher.FieldWatchGroup
		selected   []devicewatcher.FieldWatchGroup
		want       []devicewatcher.FieldWatchGroup
		wantErr    string
	}{
		{name: "disabled leaves Prometheus unchanged", want: prometheus},
		{
			name:     "identical policies share one group",
			selected: []devicewatcher.FieldWatchGroup{{Name: "otel", Fields: []dcgm.Short{157}, IntervalMSec: 30000, MaxKeepAge: 600}},
			want:     []devicewatcher.FieldWatchGroup{{Name: "default", Fields: []dcgm.Short{150, 155, 157}, IntervalMSec: 30000, MaxKeepAge: 600}},
		},
		{
			name:     "shared fields retain Prometheus interval and age",
			selected: []devicewatcher.FieldWatchGroup{{Name: "otel", Fields: []dcgm.Short{150, 157, 157}, IntervalMSec: 5000, MaxKeepAge: 900, MaxKeepSamples: 10}},
			want: []devicewatcher.FieldWatchGroup{
				{Name: "default", Fields: []dcgm.Short{150, 155}, IntervalMSec: 30000, MaxKeepAge: 600},
				{Name: "otel", Fields: []dcgm.Short{157}, IntervalMSec: 5000, MaxKeepAge: 900, MaxKeepSamples: 10},
			},
		},
		{
			name: "shared fields retain individual Prometheus policies",
			prometheus: []devicewatcher.FieldWatchGroup{
				{Name: "temperature", Fields: []dcgm.Short{150}, IntervalMSec: 30000, MaxKeepAge: 600, MaxKeepSamples: 4},
				{Name: "power", Fields: []dcgm.Short{155}, IntervalMSec: 60000, MaxKeepAge: 1200, MaxKeepSamples: 8},
			},
			selected: []devicewatcher.FieldWatchGroup{{Name: "otel", Fields: []dcgm.Short{150, 155, 157}, IntervalMSec: 5000, MaxKeepAge: 900}},
			want: []devicewatcher.FieldWatchGroup{
				{Name: "temperature", Fields: []dcgm.Short{150}, IntervalMSec: 30000, MaxKeepAge: 600, MaxKeepSamples: 4},
				{Name: "power", Fields: []dcgm.Short{155}, IntervalMSec: 60000, MaxKeepAge: 1200, MaxKeepSamples: 8},
				{Name: "otel", Fields: []dcgm.Short{157}, IntervalMSec: 5000, MaxKeepAge: 900},
			},
		},
		{
			name:     "zero age stays unbounded",
			selected: []devicewatcher.FieldWatchGroup{{Name: "otel", Fields: []dcgm.Short{157}, IntervalMSec: 5000, MaxKeepSamples: 20}},
			want: []devicewatcher.FieldWatchGroup{
				{Name: "default", Fields: []dcgm.Short{150, 155}, IntervalMSec: 30000, MaxKeepAge: 600},
				{Name: "otel", Fields: []dcgm.Short{157}, IntervalMSec: 5000, MaxKeepSamples: 20},
			},
		},
		{
			name: "conflicting OTLP-only unbounded dimensions rejected",
			selected: []devicewatcher.FieldWatchGroup{
				{Name: "age", Fields: []dcgm.Short{157}, IntervalMSec: 30000, MaxKeepAge: 600},
				{Name: "samples", Fields: []dcgm.Short{157}, IntervalMSec: 5000, MaxKeepSamples: 20},
			},
			wantErr: "age and samples",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prometheus == nil {
				tt.prometheus = prometheus
			}
			got, err := mergeWatchGroups(tt.prometheus, tt.selected)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, []dcgm.Short{150, 155}, prometheus[0].Fields)
		})
	}
}

// TestSharedWatchSplitting checks native chunks at the combined 127/128-field boundary.
func TestSharedWatchSplitting(t *testing.T) {
	for _, tt := range []struct {
		name            string
		prometheusCount int
		wantChunks      []int
		otlpInterval    int
	}{
		{name: "127 union fields", prometheusCount: 122, wantChunks: []int{127}, otlpInterval: 30000},
		{name: "128 union fields", prometheusCount: 123, wantChunks: []int{127, 1}, otlpInterval: 30000},
		{name: "split retains separate policies", prometheusCount: 128, wantChunks: []int{127, 1, 5}, otlpInterval: 5000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			native := mockdcgm.NewMockDCGM(ctrl)
			native.EXPECT().FieldGetByID(gomock.Any()).DoAndReturn(func(id dcgm.Short) (dcgm.FieldMeta, error) {
				return dcgm.FieldMeta{FieldID: id, Scope: 1, EntityLevel: dcgm.FE_GPU}, nil
			}).AnyTimes()
			native.EXPECT().GetGPUStatus(gomock.Any()).Return(dcgm.EntityStatusUnknown).AnyTimes()
			info := testutils.MockGPUDeviceInfo(ctrl, 1, nil)
			info.EXPECT().GOpts().Return(appconfig.DeviceOptions{Flex: true}).AnyTimes()
			watcher := devicewatcher.NewDeviceWatcherWithClient(native)
			prometheus := make([]dcgm.Short, tt.prometheusCount)
			for i := range prometheus {
				prometheus[i] = dcgm.Short(i + 1)
			}
			list := NewWatchList(info, prometheus, nil, watcher, 30000)
			sources, err := signalcatalog.WatchSourcesFor("gpu.power.usage", signalcatalog.ProfileDefaultV1Alpha1)
			require.NoError(t, err)
			manager := NewWatchListManager(nil, &appconfig.Config{EnableOTLP: true, OTLPWatchCollections: []appconfig.OTLPWatchCollection{{Name: "telemetry", Sources: sources, Interval: tt.otlpInterval}}})
			require.NoError(t, manager.addOTLPWatchPlan(list, watcher))
			group := dcgm.GroupHandle{}
			group.SetHandle(1)
			native.EXPECT().CreateGroup(gomock.Any()).Return(group, nil)
			native.EXPECT().AddEntityToGroup(group, dcgm.FE_GPU, uint(0)).Return(nil)
			var chunks []int
			var watched []dcgm.Short
			fieldGroups := make(map[uintptr][]dcgm.Short)
			native.EXPECT().FieldGroupCreate(gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, fields []dcgm.Short) (dcgm.FieldHandle, error) {
				chunks = append(chunks, len(fields))
				watched = append(watched, fields...)
				handle := dcgm.FieldHandle{}
				handle.SetHandle(uintptr(len(chunks) + 10))
				fieldGroups[handle.GetHandle()] = append([]dcgm.Short(nil), fields...)
				return handle, nil
			}).Times(len(tt.wantChunks))
			native.EXPECT().WatchFieldsWithGroupExNoRefresh(gomock.Any(), group, gomock.Any(), float64(600), int32(0)).DoAndReturn(
				func(handle dcgm.FieldHandle, _ dcgm.GroupHandle, interval int64, _ float64, _ int32) error {
					for _, field := range fieldGroups[handle.GetHandle()] {
						wantInterval := int64(30000000)
						if int(field) > tt.prometheusCount {
							wantInterval = int64(tt.otlpInterval) * 1000
						}
						require.Equal(t, wantInterval, interval, "field %d", field)
					}
					return nil
				},
			).Times(len(tt.wantChunks))
			native.EXPECT().UnwatchFields(gomock.Any(), group).Return(nil).Times(len(tt.wantChunks))
			native.EXPECT().FieldGroupDestroy(gomock.Any()).Return(nil).Times(len(tt.wantChunks))
			native.EXPECT().DestroyGroup(group).Return(nil)
			result, err := list.Watch()
			require.NoError(t, err)
			defer result.Close()
			require.Equal(t, tt.wantChunks, chunks)
			require.Equal(t, append(prometheus, 157, 235, 236, 237, 238), watched)
		})
	}
}

// TestPhysicalFieldScopes checks physical source placement and unchanged Prometheus fields.
func TestPhysicalFieldScopes(t *testing.T) {
	tests := []struct {
		name             string
		prometheusFields []dcgm.Short
		labelFields      []dcgm.Short
		enabled          bool
		gpuLevel         bool
	}{
		{name: "GPU-level Prometheus fields stay on physical GPUs", prometheusFields: []dcgm.Short{150, 155}, enabled: true, gpuLevel: true},
		{
			name:             "GPU-instance label alone does not add a watch",
			prometheusFields: []dcgm.Short{dcgm.DCGM_FI_DEV_GPU_TEMP},
			labelFields:      []dcgm.Short{dcgm.DCGM_FI_PROF_DRAM_ACTIVE},
			enabled:          true,
			gpuLevel:         true,
		},
		{name: "Prometheus numeric fields", prometheusFields: []dcgm.Short{150, 155}, enabled: true},
		{name: "Prometheus label does not suppress numeric source", labelFields: []dcgm.Short{157}, enabled: true},
		{name: "OTLP only", enabled: true},
		{name: "disabled OTLP keeps Prometheus watches", prometheusFields: []dcgm.Short{150, 155}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			native := mockdcgm.NewMockDCGM(ctrl)
			native.EXPECT().FieldGetByID(gomock.Any()).DoAndReturn(func(id dcgm.Short) (dcgm.FieldMeta, error) {
				return dcgm.FieldMeta{FieldID: id, Scope: 1, EntityLevel: dcgm.FE_GPU}, nil
			}).AnyTimes()
			watcher := devicewatcher.NewDeviceWatcherWithClient(native)
			instance := deviceinfo.GPUInstanceInfo{EntityId: 7, ComputeInstances: []deviceinfo.ComputeInstanceInfo{{EntityId: 21}}}
			info := testutils.MockGPUDeviceInfo(ctrl, 2, map[int][]deviceinfo.GPUInstanceInfo{0: {instance}})
			info.EXPECT().GOpts().Return(appconfig.DeviceOptions{Flex: true}).AnyTimes()
			sources, err := signalcatalog.WatchSourcesFor("gpu.power.usage", signalcatalog.ProfileDefaultV1Alpha1)
			require.NoError(t, err)
			config := &appconfig.Config{EnableOTLP: tt.enabled, OTLPWatchCollections: []appconfig.OTLPWatchCollection{{Name: "otel", Sources: sources, Interval: 5000}}, WatchRetention: appconfig.DefaultWatchRetention()}
			manager := NewWatchListManager(counters.CounterList{}, config)
			list := NewWatchList(info, tt.prometheusFields, tt.labelFields, watcher, 30000)
			if tt.gpuLevel {
				list.gpuLevelFields = append([]dcgm.Short(nil), tt.prometheusFields...)
			}
			before := append([]dcgm.Short(nil), tt.prometheusFields...)
			require.NoError(t, manager.addOTLPWatchPlan(list, watcher))
			if !tt.enabled {
				assert.Equal(t, before, list.DeviceFields())
				assert.False(t, list.HasOTLPWatches())
				return
			}
			assert.Contains(t, list.DeviceFields(), dcgm.Short(157))
			reads, err := list.Reads()
			require.NoError(t, err)
			got := make(map[dcgm.GroupEntityPair][]dcgm.Short)
			for _, read := range reads {
				got[read.Entity.Entity] = read.Fields
			}
			wantParent := []dcgm.Short{157, 235, 236, 237, 238}
			if tt.gpuLevel {
				prometheus := append(append([]dcgm.Short(nil), before...), tt.labelFields...)
				wantParent = append(prometheus, wantParent...)
				assert.NotContains(t, got, dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_I, EntityId: 7})
			}
			assert.Equal(t, wantParent, got[dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0}])
			assert.NotContains(t, got[dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_I, EntityId: 7}], dcgm.Short(235))
			assert.NotContains(t, got, dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_CI, EntityId: 21})
			assert.Contains(t, got[dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 1}], dcgm.Short(157))
			assert.Equal(t, before, tt.prometheusFields)
		})
	}
}

// TestComputeFieldScopes checks memory and exporter-backed XID fields retain native scopes.
func TestComputeFieldScopes(t *testing.T) {
	tests := []struct {
		name       string
		signal     signalcatalog.SignalID
		field      dcgm.Short
		multiScope bool
	}{
		{name: "memory", signal: "gpu.memory.usage", field: dcgm.DCGM_FI_DEV_FB_USED},
		{name: "exporter XID dependency", signal: "gpu.xid.records", field: dcgm.DCGM_FI_DEV_XID_ERRORS, multiScope: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			native := mockdcgm.NewMockDCGM(ctrl)
			native.EXPECT().FieldGetByID(gomock.Any()).DoAndReturn(func(field dcgm.Short) (dcgm.FieldMeta, error) {
				level := dcgm.FE_GPU
				if field == tt.field {
					level = dcgm.FE_GPU_CI
				}
				return dcgm.FieldMeta{FieldID: field, Scope: 1, EntityLevel: level}, nil
			}).AnyTimes()
			watcher := devicewatcher.NewDeviceWatcherWithClient(native)
			instance := deviceinfo.GPUInstanceInfo{EntityId: 7, ComputeInstances: []deviceinfo.ComputeInstanceInfo{{EntityId: 21}}}
			info := testutils.MockGPUDeviceInfo(ctrl, 1, map[int][]deviceinfo.GPUInstanceInfo{0: {instance}})
			info.EXPECT().GOpts().Return(appconfig.DeviceOptions{Flex: true}).AnyTimes()
			sources, err := signalcatalog.WatchSourcesFor(tt.signal, signalcatalog.ProfileDefaultV1Alpha1)
			require.NoError(t, err)
			manager := NewWatchListManager(nil, &appconfig.Config{EnableOTLP: true, OTLPWatchCollections: []appconfig.OTLPWatchCollection{{Name: "otel", Sources: sources, Interval: 5000}}})
			list := NewWatchList(info, nil, nil, watcher, 30000)
			require.NoError(t, manager.addOTLPWatchPlan(list, watcher))
			assert.Equal(t, []dcgm.Short{tt.field}, list.computeInstanceFields)
			assert.Equal(t, tt.multiScope, len(list.fieldsAtMultipleScopes) > 0)
			reads, err := list.Reads()
			require.NoError(t, err)
			got := make(map[dcgm.GroupEntityPair][]dcgm.Short)
			for _, read := range reads {
				got[read.Entity.Entity] = read.Fields
			}
			assert.Equal(t, []dcgm.Short{tt.field}, got[dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_CI, EntityId: 21}])
			assert.NotContains(t, got[dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_CI, EntityId: 21}], dcgm.Short(235))
		})
	}
}

// TestWatchListReadErrors checks that Reads and MonitoredEntities name the
// watch scope they cannot list entities for.
func TestWatchListReadErrors(t *testing.T) {
	list := gpuWatchListFor(t, mockDeviceInfoFunc(gomock.NewController(t)), []dcgm.Short{dcgm.DCGM_FI_DEV_GPU_TEMP}, nil, &scopeRecorder{})
	list.setPlan([]scopedWatchGroups{{
		scope:  devicewatcher.WatchScope(99),
		groups: []devicewatcher.FieldWatchGroup{{Name: "default", Fields: []dcgm.Short{dcgm.DCGM_FI_DEV_GPU_TEMP}, IntervalMSec: 1}},
	}})

	for _, tt := range []struct {
		name string
		read func() error
	}{
		{name: "reads", read: func() error { _, err := list.Reads(); return err }},
		{name: "monitored entities", read: func() error { _, err := list.MonitoredEntities(); return err }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.ErrorContains(t, tt.read(), "list the entities of watch scope 99: unsupported watch scope 99")
		})
	}
}

// TestWatchListReadsAreBuiltOnceAndCopied checks that concurrent scrapes share
// one build of the reads, and that a caller changing what it got does not
// change what later callers get.
func TestWatchListReadsAreBuiltOnceAndCopied(t *testing.T) {
	ctrl := gomock.NewController(t)
	instance := deviceinfo.GPUInstanceInfo{EntityId: 7, ComputeInstances: []deviceinfo.ComputeInstanceInfo{{EntityId: 21}}}
	info := testutils.MockGPUDeviceInfo(ctrl, 2, map[int][]deviceinfo.GPUInstanceInfo{0: {instance}})
	info.EXPECT().GOpts().Return(appconfig.DeviceOptions{Flex: true}).AnyTimes()
	fields := []dcgm.Short{dcgm.DCGM_FI_DEV_GPU_TEMP, dcgm.DCGM_FI_DEV_FB_USED, dcgm.DCGM_FI_DEV_XID_ERRORS}
	list := gpuWatchListFor(t, info, fields, []dcgm.Short{dcgm.DCGM_FI_DRIVER_VERSION}, &scopeRecorder{})

	// Concurrent first reads build the reads once, under the race detector.
	var wg sync.WaitGroup
	results := make([][]ReadRequest, 8)
	for index := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reads, err := list.Reads()
			assert.NoError(t, err)
			results[index] = reads
		}()
	}
	wg.Wait()
	for _, reads := range results[1:] {
		require.Equal(t, results[0], reads)
		// One build means every caller's field list is the same array; a
		// build per call would give each caller its own.
		assert.Same(t, &results[0][0].Fields[0], &reads[0].Fields[0])
	}

	for _, a := range results[0] {
		require.Equal(t, a.Entity.Entity, a.NativeEntity)
		require.NotNil(t, a.Layout)
		for _, b := range results[0] {
			if len(a.Fields) > 0 && len(b.Fields) > 0 && &a.Fields[0] == &b.Fields[0] {
				require.Same(t, a.Layout, b.Layout)
			}
		}
	}
	want := slices.Clone(results[0])
	wantFields := slices.Clone(want[0].Fields)
	results[0][0].NativeEntity.EntityId = 99
	results[0][0].Layout = nil
	results[0][0].Entity.Entity.EntityId = 99
	results[0][0].Fields = append(results[0][0].Fields, dcgm.DCGM_FI_DEV_POWER_USAGE)
	entities, err := list.MonitoredEntities()
	require.NoError(t, err)
	entities[0].Entity.EntityId = 99

	reads, err := list.Reads()
	require.NoError(t, err)
	assert.Equal(t, want, reads)
	assert.Equal(t, wantFields, reads[0].Fields)
	entities, err = list.MonitoredEntities()
	require.NoError(t, err)
	assert.Equal(t, want[0].Entity, entities[0])
}

// TestWatchListScopesOfLabelOnlyFields checks that a label field gives an
// entity no scope of its own: compute instances are read only when a metric
// field is held there.
func TestWatchListScopesOfLabelOnlyFields(t *testing.T) {
	ci := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_CI, EntityId: 21}
	for _, tt := range []struct {
		name           string
		fields, labels []dcgm.Short
		wantCI         []dcgm.Short
	}{
		{
			name:   "compute-instance label only",
			fields: []dcgm.Short{dcgm.DCGM_FI_PROF_DRAM_ACTIVE}, labels: []dcgm.Short{dcgm.DCGM_FI_DEV_UUID},
		},
		{
			name:   "compute-instance metric with a label",
			fields: []dcgm.Short{dcgm.DCGM_FI_DEV_FB_USED}, labels: []dcgm.Short{dcgm.DCGM_FI_DEV_UUID},
			wantCI: []dcgm.Short{dcgm.DCGM_FI_DEV_FB_USED, dcgm.DCGM_FI_DEV_UUID},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			instance := deviceinfo.GPUInstanceInfo{EntityId: 7, ComputeInstances: []deviceinfo.ComputeInstanceInfo{{EntityId: 21}}}
			info := testutils.MockGPUDeviceInfo(ctrl, 1, map[int][]deviceinfo.GPUInstanceInfo{0: {instance}})
			info.EXPECT().GOpts().Return(appconfig.DeviceOptions{Flex: true}).AnyTimes()
			list := gpuWatchListFor(t, info, tt.fields, tt.labels, &scopeRecorder{})

			reads, err := list.Reads()
			require.NoError(t, err)
			got := map[dcgm.GroupEntityPair][]dcgm.Short{}
			for _, read := range reads {
				got[read.Entity.Entity] = read.Fields
			}
			assert.Equal(t, tt.wantCI, got[ci])
		})
	}
}

// TestWatchListChangesDropOTLPWatches checks that replacing a list's fields
// and taking a source view both leave the OTLP collections out, without
// changing the list a view was taken from.
func TestWatchListChangesDropOTLPWatches(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*WatchList) (WatchList, error)
	}{
		{name: "replaced fields", change: func(list *WatchList) (WatchList, error) {
			list.SetDeviceFields([]dcgm.Short{dcgm.DCGM_FI_DEV_GPU_TEMP})
			return *list, nil
		}},
		{name: "source view", change: func(list *WatchList) (WatchList, error) {
			return list.SourceView([]dcgm.Short{dcgm.DCGM_FI_DEV_GPU_TEMP})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			native := mockdcgm.NewMockDCGM(ctrl)
			testutils.ExpectFieldEntityLevels(native)
			info := testutils.MockGPUDeviceInfo(ctrl, 1, nil)
			info.EXPECT().GOpts().Return(appconfig.DeviceOptions{Flex: true}).AnyTimes()
			sources, err := signalcatalog.WatchSourcesFor("gpu.power.usage", signalcatalog.ProfileDefaultV1Alpha1)
			require.NoError(t, err)
			config := &appconfig.Config{
				EnableOTLP:           true,
				OTLPWatchCollections: []appconfig.OTLPWatchCollection{{Name: "otel", Sources: sources, Interval: 5000}},
			}
			configured := counters.CounterList{{FieldID: dcgm.DCGM_FI_DEV_GPU_TEMP, FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"}}
			list, err := NewWatchListManager(configured, config).WatchListFor(dcgm.FE_GPU, info, devicewatcher.NewDeviceWatcherWithClient(native), 30000)
			require.NoError(t, err)
			require.True(t, list.HasOTLPWatches())

			changed, err := tt.change(list)
			require.NoError(t, err)

			assert.False(t, changed.HasOTLPWatches())
			reads, err := changed.Reads()
			require.NoError(t, err)
			require.Len(t, reads, 1)
			assert.Equal(t, []dcgm.Short{dcgm.DCGM_FI_DEV_GPU_TEMP}, reads[0].Fields)
			if tt.name == "source view" {
				assert.True(t, list.HasOTLPWatches(), "a view must not change its list")
			}
		})
	}
}

// TestMergeWatchGroupsNamesEveryIntervalSource checks that a merged watch
// names the setting behind its interval: the faster request for a shared
// field, and every request whose fields share one watch.
func TestMergeWatchGroupsNamesEveryIntervalSource(t *testing.T) {
	slow := `OTLP collection "slow"`
	fast := `OTLP collection "fast"`
	tests := []struct {
		name     string
		selected []devicewatcher.FieldWatchGroup
		want     []devicewatcher.FieldWatchGroup
	}{
		{
			name: "faster request for the same field",
			selected: []devicewatcher.FieldWatchGroup{
				{Name: "slow", Fields: []dcgm.Short{150}, IntervalMSec: 30000, IntervalSources: []string{slow}, MaxKeepAge: 600},
				{Name: "fast", Fields: []dcgm.Short{150}, IntervalMSec: 50, IntervalSources: []string{fast}, MaxKeepAge: 600},
			},
			want: []devicewatcher.FieldWatchGroup{
				{Name: "slow", Fields: []dcgm.Short{150}, IntervalMSec: 50, IntervalSources: []string{fast}, MaxKeepAge: 600},
			},
		},
		{
			name: "same interval for the same field",
			selected: []devicewatcher.FieldWatchGroup{
				{Name: "slow", Fields: []dcgm.Short{150}, IntervalMSec: 50, IntervalSources: []string{slow}, MaxKeepAge: 600},
				{Name: "fast", Fields: []dcgm.Short{150}, IntervalMSec: 50, IntervalSources: []string{fast}, MaxKeepAge: 600},
			},
			want: []devicewatcher.FieldWatchGroup{
				{Name: "slow", Fields: []dcgm.Short{150}, IntervalMSec: 50, IntervalSources: []string{slow, fast}, MaxKeepAge: 600},
			},
		},
		{
			name: "different fields sharing one watch",
			selected: []devicewatcher.FieldWatchGroup{
				{Name: "slow", Fields: []dcgm.Short{150}, IntervalMSec: 50, IntervalSources: []string{slow}, MaxKeepAge: 600},
				{Name: "fast", Fields: []dcgm.Short{1001}, IntervalMSec: 50, IntervalSources: []string{fast}, MaxKeepAge: 600},
			},
			want: []devicewatcher.FieldWatchGroup{
				{Name: "slow", Fields: []dcgm.Short{150, 1001}, IntervalMSec: 50, IntervalSources: []string{slow, fast}, MaxKeepAge: 600},
			},
		},
		{
			name: "names that contain the word and",
			selected: []devicewatcher.FieldWatchGroup{
				{Name: "power", Fields: []dcgm.Short{150}, IntervalMSec: 50, IntervalSources: []string{`OTLP collection "temperatures and power"`}, MaxKeepAge: 600},
				{Name: "fans", Fields: []dcgm.Short{150}, IntervalMSec: 50, IntervalSources: []string{`OTLP collection "temperatures and fans"`}, MaxKeepAge: 600},
			},
			want: []devicewatcher.FieldWatchGroup{
				{
					Name: "power", Fields: []dcgm.Short{150}, IntervalMSec: 50, MaxKeepAge: 600,
					IntervalSources: []string{`OTLP collection "temperatures and power"`, `OTLP collection "temperatures and fans"`},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := mergeWatchGroups(nil, tt.selected)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
