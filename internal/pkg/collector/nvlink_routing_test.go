/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 * http://www.apache.org/licenses/LICENSE-2.0
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package collector

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockdcgm "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatcher"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatchlistmanager"
)

// nvlinkRoute identifies one physical link and field without using the selector.
type nvlinkRoute struct {
	parent      dcgm.Field_Entity_Group
	owner, link uint
	field       dcgm.Short
}

// exactNVLinkRoutes rejects both extra pairs and missing pairs independently.
func exactNVLinkRoutes(want, got map[nvlinkRoute]bool) error {
	for pair := range got {
		if !want[pair] {
			return fmt.Errorf("forbidden NVLink pair: %+v", pair)
		}
	}
	for pair := range want {
		if !got[pair] {
			return fmt.Errorf("missing NVLink pair: %+v", pair)
		}
	}
	return nil
}

// TestNVLinkRouteFaultControls proves that allowing a forbidden pair and losing
// a valid pair each fail the exact-pair assertion used by the runtime test.
func TestNVLinkRouteFaultControls(t *testing.T) {
	valid := nvlinkRoute{dcgm.FE_GPU, 0, 7, dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES}
	forbidden := nvlinkRoute{dcgm.FE_SWITCH, 4, 11, dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES}
	want := map[nvlinkRoute]bool{valid: true}
	extra := maps.Clone(want)
	extra[forbidden] = true
	require.ErrorContains(t, exactNVLinkRoutes(want, extra), "forbidden")
	require.ErrorContains(t, exactNVLinkRoutes(want, map[nvlinkRoute]bool{}), "missing")
}

// nvlinkRoutingCase selects a topology, policy or failure for the shared fixture.
type nvlinkRoutingCase struct {
	name                      string
	gpu, sw                   bool
	sameIndex                 bool
	policies                  bool
	generations               bool
	watchFailure              int
	fieldFailure, readFailure bool
}

// TestNVLinkParentRouting runs runtime field resolution, native watch setup and
// collector reads against independent GPU-link and switch-link expectations.
func TestNVLinkParentRouting(t *testing.T) {
	for _, tc := range []nvlinkRoutingCase{
		{name: "mixed", gpu: true, sw: true},
		{name: "same local index across parents", gpu: true, sw: true, sameIndex: true},
		{name: "mixed watch policies", gpu: true, sw: true, policies: true},
		{name: "field selection generations", gpu: true, sw: true, generations: true},
		{name: "GPU only", gpu: true},
		{name: "switch only", sw: true},
		{name: "no matching parent"},
		{name: "first valid watch failure", gpu: true, sw: true, watchFailure: 1},
		{name: "later valid watch failure", gpu: true, sw: true, watchFailure: 2},
		{name: "field allocation failure", gpu: true, sw: true, fieldFailure: true},
		{name: "valid read failure", gpu: true, sw: true, readFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) { runNVLinkRoutingCase(t, tc) })
	}
}

// nvlinkRoutingFixture records native ownership for the parent-routing cases.
type nvlinkRoutingFixture struct {
	t                       testing.TB
	tc                      nvlinkRoutingCase
	client                  *mockdcgm.MockDCGM
	cfg                     *appconfig.Config
	configured              counters.CounterList
	want                    map[nvlinkRoute]bool
	next                    uintptr
	groups                  map[uintptr][]nvlinkRoute
	fields                  map[uintptr][]dcgm.Short
	live                    map[dcgmprovider.FieldGroupWatch]bool
	watched, reads          map[nvlinkRoute]bool
	watchCalls, failWatchAt int
	fieldCreateCalls        int
	readCalls               int
}

// newNVLinkRoutingFixture builds independent expectations and records one case's native calls.
func newNVLinkRoutingFixture(t testing.TB, tc nvlinkRoutingCase) *nvlinkRoutingFixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	client := mockdcgm.NewMockDCGM(ctrl)
	old := dcgmprovider.Client()
	dcgmprovider.SetClient(client)
	t.Cleanup(func() { dcgmprovider.SetClient(old) })
	configured := counters.CounterList{
		{FieldID: dcgm.DCGM_FI_DEV_GPU_TEMP, FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"},
		{FieldID: dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES, FieldName: "DCGM_FI_PROF_NVLINK_TX_BYTES", PromType: "gauge"},
		{FieldID: dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES, FieldName: "DCGM_FI_PROF_NVLINK_RX_BYTES", PromType: "gauge"},
		{FieldID: dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES_PER_LINK, FieldName: "DCGM_FI_PROF_NVLINK_TX_BYTES_PER_LINK", PromType: "gauge"},
		{FieldID: dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES_PER_LINK, FieldName: "DCGM_FI_PROF_NVLINK_RX_BYTES_PER_LINK", PromType: "gauge"},
		{FieldID: dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX, FieldName: "DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX", PromType: "gauge"},
		{FieldID: dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX, FieldName: "DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX", PromType: "gauge"},
		{FieldID: dcgm.DCGM_FI_DRIVER_VERSION, FieldName: "driver_version", PromType: "label"},
	}
	cfg := appconfig.DefaultConfig()
	cfg.GPUDeviceOptions = appconfig.DeviceOptions{Flex: true}
	cfg.SwitchDeviceOptions = appconfig.DeviceOptions{Flex: true}
	if tc.policies {
		age, samples := time.Duration(0), int64(3)
		cfg.WatchGroups = []appconfig.WatchGroup{{Name: "sample count", Interval: 2000, Fields: []string{"DCGM_FI_PROF_NVLINK_TX_BYTES", "DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX"}, Retention: appconfig.WatchRetentionOverride{MaxAge: &age, MaxSamples: &samples}}}
	}

	r := &nvlinkRoutingFixture{
		t: t, tc: tc, client: client, cfg: cfg, configured: configured, want: expectedNVLinkRoutes(tc),
		groups: map[uintptr][]nvlinkRoute{}, fields: map[uintptr][]dcgm.Short{},
		live: map[dcgmprovider.FieldGroupWatch]bool{}, watched: map[nvlinkRoute]bool{}, reads: map[nvlinkRoute]bool{}, failWatchAt: tc.watchFailure,
	}
	mockNVLinkDiscovery(client, tc)
	r.mockResources()
	return r
}

// mockNVLinkDiscovery supplies field metadata and the selected physical topology.
func mockNVLinkDiscovery(client *mockdcgm.MockDCGM, tc nvlinkRoutingCase) {
	client.EXPECT().FieldGetByID(gomock.Any()).DoAndReturn(func(id dcgm.Short) (dcgm.FieldMeta, error) {
		level := dcgm.FE_LINK
		if id == dcgm.DCGM_FI_DEV_GPU_TEMP || id == dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES || id == dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES {
			level = dcgm.FE_GPU
		}
		if id == dcgm.DCGM_FI_DRIVER_VERSION {
			level = dcgm.FE_NONE
		}
		scope := 1
		if level == dcgm.FE_NONE {
			scope = 0
		}
		return dcgm.FieldMeta{FieldID: id, Scope: scope, EntityLevel: level}, nil
	}).AnyTimes()
	var links []dcgm.NvLinkStatus
	if tc.gpu {
		links = append(links, dcgm.NvLinkStatus{Index: 7, ParentType: dcgm.FE_GPU, ParentId: 0, State: dcgm.LS_UP})
	}
	if tc.sw {
		index := uint(11)
		if tc.sameIndex {
			index = 7
		}
		links = append(links, dcgm.NvLinkStatus{Index: index, ParentType: dcgm.FE_SWITCH, ParentId: 4, State: dcgm.LS_UP})
	}
	client.EXPECT().GetNvLinkLinkStatus().Return(links, nil).AnyTimes()
	var switches []uint
	if tc.sw {
		switches = []uint{4}
	}
	client.EXPECT().GetEntityGroupEntities(dcgm.FE_SWITCH).Return(switches, nil).AnyTimes()
	client.EXPECT().GetAllDeviceCount().Return(uint(1), nil).AnyTimes()
	client.EXPECT().GetGPUStatus(uint(0)).Return(dcgm.EntityStatusUnknown).AnyTimes()
	client.EXPECT().GetDeviceInfo(uint(0)).Return(dcgm.Device{GPU: 0, UUID: "GPU-routing"}, nil).AnyTimes()
	client.EXPECT().GetGPUInstanceHierarchy().Return(dcgm.MigHierarchy_v2{}, nil).AnyTimes()
}

// expectedNVLinkRoutes lists allowed physical pairs independently of compatibility helpers.
func expectedNVLinkRoutes(tc nvlinkRoutingCase) map[nvlinkRoute]bool {
	want := map[nvlinkRoute]bool{}
	// These lists deliberately do not call a compatibility helper.
	if tc.gpu {
		for _, id := range []dcgm.Short{1011, 1012, 1532, 1533, dcgm.DCGM_FI_DRIVER_VERSION} {
			want[nvlinkRoute{dcgm.FE_GPU, 0, 7, id}] = true
		}
	}
	if tc.sw {
		for _, id := range []dcgm.Short{dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX, dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX, dcgm.DCGM_FI_DRIVER_VERSION} {
			index := uint(11)
			if tc.sameIndex {
				index = 7
			}
			want[nvlinkRoute{dcgm.FE_SWITCH, 4, index, id}] = true
		}
	}

	return want
}

// mockResources records native allocation and releases, rejecting duplicate cleanup.
func (r *nvlinkRoutingFixture) mockResources() {
	r.t.Helper()
	r.client.EXPECT().CreateGroup(gomock.Any()).DoAndReturn(func(string) (dcgm.GroupHandle, error) {
		r.next++
		h := dcgm.GroupHandle{}
		h.SetHandle(r.next)
		r.groups[r.next] = nil
		return h, nil
	}).AnyTimes()
	r.client.EXPECT().AddLinkEntityToGroup(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(h dcgm.GroupHandle, index uint, parent dcgm.Field_Entity_Group, owner uint) error {
		r.groups[h.GetHandle()] = append(r.groups[h.GetHandle()], nvlinkRoute{parent, owner, index, 0})
		return nil
	}).AnyTimes()
	r.client.EXPECT().FieldGroupCreate(gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, ids []dcgm.Short) (dcgm.FieldHandle, error) {
		r.fieldCreateCalls++
		if r.tc.fieldFailure {
			return dcgm.FieldHandle{}, errors.New("field allocation refused")
		}
		r.next++
		h := dcgm.FieldHandle{}
		h.SetHandle(r.next)
		r.fields[r.next] = append([]dcgm.Short(nil), ids...)
		return h, nil
	}).AnyTimes()
	r.client.EXPECT().WatchFieldsWithGroupExNoRefresh(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(r.watchFields).AnyTimes()
	r.client.EXPECT().UnwatchFields(gomock.Any(), gomock.Any()).DoAndReturn(func(f dcgm.FieldHandle, g dcgm.GroupHandle) error {
		key := dcgmprovider.FieldGroupWatch{FieldGroup: f, Group: g}
		require.True(r.t, r.live[key])
		delete(r.live, key)
		return nil
	}).AnyTimes()
	r.client.EXPECT().FieldGroupDestroy(gomock.Any()).DoAndReturn(func(h dcgm.FieldHandle) error {
		require.Contains(r.t, r.fields, h.GetHandle())
		delete(r.fields, h.GetHandle())
		return nil
	}).AnyTimes()
	r.client.EXPECT().DestroyGroup(gomock.Any()).DoAndReturn(func(h dcgm.GroupHandle) error {
		require.Contains(r.t, r.groups, h.GetHandle())
		delete(r.groups, h.GetHandle())
		return nil
	}).AnyTimes()
	r.client.EXPECT().EntityGetLatestValues(dcgm.FE_LINK, gomock.Any(), gomock.Any()).DoAndReturn(func(_ dcgm.Field_Entity_Group, native uint, ids []dcgm.Short) ([]dcgm.FieldValue_v1, error) {
		// Match literal packed keys independently of the planner and binding helper.
		switch native {
		case 1793:
			return r.readLink(7, dcgm.FE_GPU, 0, ids)
		case 67110659:
			return r.readLink(7, dcgm.FE_SWITCH, 4, ids)
		case 67111683:
			return r.readLink(11, dcgm.FE_SWITCH, 4, ids)
		default:
			return nil, fmt.Errorf("unexpected native link key %d", native)
		}
	}).AnyTimes()
}

// watchFields validates parent routing and policy before installing one owned binding.
func (r *nvlinkRoutingFixture) watchFields(f dcgm.FieldHandle, g dcgm.GroupHandle, interval int64, age float64, samples int32) error {
	r.t.Helper()
	r.watchCalls++
	for _, entity := range r.groups[g.GetHandle()] {
		for _, id := range r.fields[f.GetHandle()] {
			pair := entity
			pair.field = id
			if !r.want[pair] {
				return fmt.Errorf("forbidden watch: %+v", pair)
			}
			if r.tc.policies && (id == dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES || id == dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX) {
				require.Equal(r.t, int64(2000000), interval)
				require.Zero(r.t, age)
				require.Equal(r.t, int32(3), samples)
			} else {
				require.Equal(r.t, int64(1000000), interval)
				require.Equal(r.t, float64(600), age)
				require.Zero(r.t, samples)
			}
			r.watched[pair] = true
		}
	}
	if r.watchCalls == r.failWatchAt {
		return errors.New("module not loaded")
	}
	r.live[dcgmprovider.FieldGroupWatch{FieldGroup: f, Group: g}] = true
	return nil
}

// hasLiveWatch checks the current handles rather than historical installation records.
func (r *nvlinkRoutingFixture) hasLiveWatch(pair nvlinkRoute) bool {
	for binding := range r.live {
		if !slices.Contains(r.fields[binding.FieldGroup.GetHandle()], pair.field) {
			continue
		}
		for _, member := range r.groups[binding.Group.GetHandle()] {
			if member.parent == pair.parent && member.owner == pair.owner && member.link == pair.link {
				return true
			}
		}
	}
	return false
}

// readLink refuses unsupported or currently unwatched pairs and returns fixed native samples.
func (r *nvlinkRoutingFixture) readLink(index uint, parent dcgm.Field_Entity_Group, owner uint, ids []dcgm.Short) ([]dcgm.FieldValue_v1, error) {
	r.readCalls++
	r.t.Helper()
	if r.tc.readFailure {
		return nil, errors.New("read refused")
	}

	var values []dcgm.FieldValue_v1
	for _, id := range ids {
		pair := nvlinkRoute{parent, owner, index, id}
		active := r.hasLiveWatch(pair)
		if !r.want[pair] || !active {
			return nil, fmt.Errorf("unwatched or forbidden read: %+v", pair)
		}

		r.reads[pair] = true
		if id == dcgm.DCGM_FI_DRIVER_VERSION {
			value := stringFieldValue(id, "580.80")
			value.TS = 123
			values = append(values, value)
		} else {
			values = append(values, profilingFieldValue(id, dcgm.DCGM_ST_OK, 123, 42))
		}
	}
	return values, nil
}

// build resolves each generation's original counter selection through the runtime manager.
func (r *nvlinkRoutingFixture) build(selected counters.CounterList) (*DCGMCollector, error) {
	r.t.Helper()
	manager := devicewatchlistmanager.NewWatchListManager(selected, r.cfg)
	require.NoError(r.t, manager.CreateEntityWatchList(dcgm.FE_LINK, devicewatcher.NewDeviceWatcherWithClient(r.client), 1000))
	list, ok := manager.EntityWatchList(dcgm.FE_LINK)
	require.True(r.t, ok)
	return newDCGMCollectorWithClient(r.client, selected, "host", r.cfg, list)
}

// runNVLinkRoutingCase checks one topology or failure case and releases its native resources.
func runNVLinkRoutingCase(t *testing.T, tc nvlinkRoutingCase) {
	t.Helper()
	r := newNVLinkRoutingFixture(t, tc)
	if tc.generations {
		r.checkGenerations()
		return
	}

	c, err := r.build(r.configured)
	if r.tc.watchFailure > 0 || r.tc.fieldFailure {
		if r.tc.fieldFailure {
			require.ErrorContains(r.t, err, "field allocation refused")
			require.Equal(r.t, 1, r.fieldCreateCalls)
			require.Zero(r.t, r.watchCalls)
		} else {
			require.ErrorContains(r.t, err, "module not loaded")
			require.Equal(r.t, r.tc.watchFailure, r.watchCalls)
		}
		require.Empty(r.t, r.live)
		require.Empty(r.t, r.groups)
		require.Empty(r.t, r.fields)
		return
	}
	require.NoError(r.t, err)
	if tc.sameIndex {
		require.Len(t, c.reads, 2)
		require.ElementsMatch(t, []uint{1793, 67110659}, []uint{c.reads[0].NativeEntity.EntityId, c.reads[1].NativeEntity.EntityId})
		for _, read := range c.reads {
			require.Equal(t, uint(7), read.Entity.Entity.EntityId)
		}
		// Both routes share this fixture field, so it exposes a native identity collision.
		// The numeric version string and positive timestamp make it usable as a synthetic profiling sample.
		c.profilingStaleWindows = map[dcgm.Short]time.Duration{dcgm.DCGM_FI_DRIVER_VERSION: time.Hour}
		c.profilingSamples = map[profilingSampleKey]profilingSample{}
	}
	metrics, err := c.GetMetrics()
	if tc.sameIndex {
		require.Len(t, c.profilingSamples, 2)
		require.Contains(t, c.profilingSamples, profilingSampleKey{dcgm.FE_LINK, 1793, dcgm.DCGM_FI_DRIVER_VERSION})
		require.Contains(t, c.profilingSamples, profilingSampleKey{dcgm.FE_LINK, 67110659, dcgm.DCGM_FI_DRIVER_VERSION})
	}
	if r.tc.readFailure {
		require.ErrorContains(r.t, err, "read refused")
	} else {
		require.NoError(r.t, err)
		require.NoError(r.t, exactNVLinkRoutes(r.want, r.watched))
		require.NoError(r.t, exactNVLinkRoutes(r.want, r.reads))
		r.checkMetrics(metrics, r.want)
	}
	c.Cleanup()
	c.Cleanup()
	require.Empty(r.t, r.live)
	require.Empty(r.t, r.groups)
	require.Empty(r.t, r.fields)
}

// checkGenerations checks replacements, rejection rollback and surviving exact reads.
func (r *nvlinkRoutingFixture) checkGenerations() {
	r.t.Helper()
	gpuOnly := append(counters.CounterList{}, r.configured[1:5]...)
	gpuOnly = append(gpuOnly, r.configured[7])
	switchOnly := r.configured[5:]
	gpuWant, switchWant := map[nvlinkRoute]bool{}, map[nvlinkRoute]bool{}
	for pair := range r.want {
		if pair.parent == dcgm.FE_GPU {
			gpuWant[pair] = true
		} else {
			switchWant[pair] = true
		}
	}
	scrape := func(c *DCGMCollector, expected map[nvlinkRoute]bool) {
		r.reads = map[nvlinkRoute]bool{}
		// Repeated scrapes use fixed native timestamps without aging into repair.
		c.now = func() time.Time { return time.Unix(1, 0) }
		metrics, err := c.GetMetrics()
		require.NoError(r.t, err)
		require.NoError(r.t, exactNVLinkRoutes(expected, r.reads))
		r.checkMetrics(metrics, expected)
	}
	gpu, err := r.build(gpuOnly)
	require.NoError(r.t, err)
	r.t.Cleanup(gpu.Cleanup)
	scrape(gpu, gpuWant)

	sw, err := r.build(switchOnly)
	require.NoError(r.t, err)
	r.t.Cleanup(sw.Cleanup)
	require.Len(r.t, r.live, 2)
	gpu.Cleanup()
	gpu.Cleanup()
	require.Len(r.t, r.live, 1)
	scrape(sw, switchWant)

	mixed, err := r.build(r.configured)
	require.NoError(r.t, err)
	r.t.Cleanup(mixed.Cleanup)
	require.Len(r.t, r.live, 3)
	sw.Cleanup()
	sw.Cleanup()
	require.Len(r.t, r.live, 2)
	scrape(mixed, r.want)

	// A refused replacement must release only its own partial resources.
	beforeLive, beforeGroups, beforeFields := maps.Clone(r.live), maps.Clone(r.groups), maps.Clone(r.fields)
	r.failWatchAt = r.watchCalls + 2
	rejected, err := r.build(r.configured)
	require.ErrorContains(r.t, err, "module not loaded")
	require.Nil(r.t, rejected)
	require.Equal(r.t, beforeLive, r.live)
	require.Equal(r.t, beforeGroups, r.groups)
	require.Equal(r.t, beforeFields, r.fields)
	scrape(mixed, r.want)
	mixed.Cleanup()
	mixed.Cleanup()
	require.Empty(r.t, r.live)
	require.Empty(r.t, r.groups)
	require.Empty(r.t, r.fields)
}

// checkMetrics checks exact emitted families, single samples, and physical link identities.
func (r *nvlinkRoutingFixture) checkMetrics(metrics MetricsByCounter, expected map[nvlinkRoute]bool) {
	r.t.Helper()
	want := map[nvlinkRoute]bool{}
	for pair := range expected {
		if pair.field == dcgm.DCGM_FI_DRIVER_VERSION {
			continue
		}
		want[pair] = true
	}
	configured := map[dcgm.Short]counters.Counter{}
	for _, counter := range r.configured {
		configured[counter.FieldID] = counter
	}

	got := map[nvlinkRoute]bool{}
	for counter, samples := range metrics {
		require.Equal(r.t, configured[counter.FieldID], counter)
		require.False(r.t, counter.IsLabel())
		require.Len(r.t, samples, 1, counter.FieldName)
		metric := samples[0]
		pair := nvlinkRoute{dcgm.FE_GPU, 0, 7, counter.FieldID}
		if metric.ParentType == dcgm.FE_GPU {
			require.Equal(r.t, "0", metric.GPU)
			require.Equal(r.t, "GPU-routing", metric.GPUUUID)
			require.Empty(r.t, metric.NvSwitch)
		} else {
			require.Equal(r.t, dcgm.FE_SWITCH, metric.ParentType)
			index := uint(11)
			if r.tc.sameIndex {
				index = 7
			}
			pair = nvlinkRoute{dcgm.FE_SWITCH, 4, index, counter.FieldID}
			require.Equal(r.t, "nvswitch4", metric.NvSwitch)
			require.Empty(r.t, metric.GPU)
			require.Empty(r.t, metric.GPUUUID)
		}
		require.Equal(r.t, fmt.Sprint(pair.link), metric.NvLink)
		require.Equal(r.t, counter, metric.Counter)
		require.Equal(r.t, "42", metric.Value)
		require.Equal(r.t, int64(123), metric.Timestamp)
		require.Equal(r.t, "host", metric.Hostname)
		require.Equal(r.t, map[string]string{"driver_version": "580.80"}, metric.Labels)
		require.False(r.t, got[pair], "duplicate metric pair: %+v", pair)
		got[pair] = true
	}
	require.NoError(r.t, exactNVLinkRoutes(want, got))
}
