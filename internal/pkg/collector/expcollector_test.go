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

package collector

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockdcgm "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatcher"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatchlistmanager"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/testutils"
)

// TestCountSource checks that each count family resolves to the DCGM field its
// collectors watch and the field name they log, and that a name that is not a
// count family returns an error.
func TestCountSource(t *testing.T) {
	for _, tt := range []struct {
		family    string
		wantField dcgm.Short
		wantName  string
	}{
		{counters.DCGMExpXIDErrorsCount, dcgm.DCGM_FI_DEV_XID_ERRORS, "DCGM_FI_DEV_XID_ERROR"},
		{counters.DCGMExpClockEventsCount, dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS, "DCGM_FI_DEV_CLOCKS_EVENT_REASONS"},
	} {
		t.Run(tt.family, func(t *testing.T) {
			source, err := countSource(tt.family)

			require.NoError(t, err)
			assert.Equal(t, tt.wantField, source.FieldID)
			assert.Equal(t, tt.wantName, source.Name)
		})
	}

	_, err := countSource(counters.DCGMExpGPUHealthStatus)
	assert.ErrorContains(t, err, counters.DCGMExpGPUHealthStatus+" has no DCGM source field")
}

// exporterCounterFixture serves the source history of the exporter counter
// collectors. It returns history only for entities and fields that are really
// watched, as the watch recorder saw them, never for what a collector expects
// to read.
type exporterCounterFixture struct {
	client         *mockdcgm.MockDCGM
	recorder       *testutils.WatchRecorder
	list           devicewatchlistmanager.WatchList
	history        []dcgm.FieldValue_v2
	reads          []testutils.WatchPair
	failBinding    int
	readError      error
	updateCalls    int
	labelReadCalls int
}

// newExporterCounterFixture builds a fixture for the device selection options
// on the MIG topology of testutils.MockMIGDeviceInfo. Its GPU watch list is
// the one startup builds for GPU temperature, framebuffer use, XIDs, clock
// event reasons and the label fields labels, with the entity levels DCGM
// declares: XIDs use the "xids" watch group and every other field the
// "ordinary" one. Label reads return a fixed value for every label.
func newExporterCounterFixture(t testing.TB, options appconfig.DeviceOptions, labels []dcgm.Short) *exporterCounterFixture {
	t.Helper()
	ctrl := gomock.NewController(t)
	f := &exporterCounterFixture{client: mockdcgm.NewMockDCGM(ctrl), failBinding: -1}
	testutils.ExpectFieldEntityLevels(f.client)
	f.recorder = testutils.NewWatchRecorder(f.client)
	f.recorder.CheckWatch = checkExporterCounterWatch
	f.client.EXPECT().GetValuesSince(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(group dcgm.GroupHandle, fields dcgm.FieldHandle, since time.Time) ([]dcgm.FieldValue_v2, time.Time, error) {
			return f.historySince(t, testutils.WatchPair{Group: group, FieldGroup: fields}, since)
		}).AnyTimes()
	f.client.EXPECT().UpdateAllFields().DoAndReturn(func() error { f.updateCalls++; return nil }).AnyTimes()
	f.client.EXPECT().EntityGetLatestValues(gomock.Any(), gomock.Any(), labels).DoAndReturn(
		func(dcgm.Field_Entity_Group, uint, []dcgm.Short) ([]dcgm.FieldValue_v1, error) {
			f.labelReadCalls++
			return exporterCounterLabelValues(labels), nil
		}).AnyTimes()

	// Resolve the fields the way startup does, with the configured watch
	// groups. Labels come first, so a field that is both a label and a source
	// keeps its source name for the watch-group match.
	var configured counters.CounterList
	for _, label := range labels {
		configured = append(configured, counters.Counter{FieldID: label, FieldName: fmt.Sprintf("label_%d", label), PromType: "label"})
	}
	configured = append(configured,
		counters.Counter{FieldID: dcgm.DCGM_FI_DEV_GPU_TEMP, FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"},
		counters.Counter{FieldID: dcgm.DCGM_FI_DEV_FB_USED, FieldName: "DCGM_FI_DEV_FB_USED", PromType: "gauge"},
		counters.Counter{FieldID: dcgm.DCGM_FI_DEV_XID_ERRORS, FieldName: "DCGM_FI_DEV_XID_ERRORS", PromType: "gauge"},
		counters.Counter{FieldID: dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS, FieldName: "DCGM_FI_DEV_CLOCKS_EVENT_REASONS", PromType: "gauge"},
	)
	xidAge, ordinaryAge := 37*time.Second, 41*time.Second
	xidSamples, ordinarySamples := int64(11), int64(13)
	config := &appconfig.Config{WatchGroups: []appconfig.WatchGroup{
		{
			Name: "xids", Interval: 250, Fields: []string{"DCGM_FI_DEV_XID_ERRORS"},
			Retention: appconfig.WatchRetentionOverride{MaxAge: &xidAge, MaxSamples: &xidSamples},
		},
		{
			Name: "ordinary", Interval: 500, Fields: []string{"DCGM_FI_DEV_CLOCKS_EVENT_REASONS", "DCGM_FI_DEV_GPU_TEMP", "DCGM_FI_DEV_FB_USED"},
			Retention: appconfig.WatchRetentionOverride{MaxAge: &ordinaryAge, MaxSamples: &ordinarySamples},
		},
	}}
	list, err := devicewatchlistmanager.NewWatchListManager(configured, config).WatchListFor(
		dcgm.FE_GPU, testutils.MockMIGDeviceInfo(ctrl, options), devicewatcher.NewDeviceWatcherWithClient(f.client), 1000)
	require.NoError(t, err)
	f.list = *list
	return f
}

// checkExporterCounterWatch accepts a watch of the fixture's source fields
// with their group's policy, and rejects GPU-level fields on GPU instances or
// compute instances, where DCGM does not keep them.
func checkExporterCounterWatch(members []dcgm.GroupEntityPair, fields []dcgm.Short, policy testutils.WatchPolicy) error {
	want := testutils.WatchPolicy{IntervalUsec: 500000, MaxKeepAge: 41, MaxKeepSamples: 13}
	if slices.Contains(fields, dcgm.DCGM_FI_DEV_XID_ERRORS) {
		want = testutils.WatchPolicy{IntervalUsec: 250000, MaxKeepAge: 37, MaxKeepSamples: 11}
	}
	if policy != want {
		return fmt.Errorf("watch policy %+v, want %+v", policy, want)
	}

	gpuLevel := slices.Contains(fields, dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS) || slices.Contains(fields, dcgm.DCGM_FI_DEV_GPU_TEMP)
	for _, member := range members {
		if gpuLevel && member.EntityGroupId != dcgm.FE_GPU {
			return fmt.Errorf("GPU-level fields %v watched on %v", fields, member)
		}
	}
	return nil
}

// exporterCounterLabelValues returns one value for each label field: 45 for
// the XID label and "label-value" for every other label.
func exporterCounterLabelValues(labels []dcgm.Short) []dcgm.FieldValue_v1 {
	var values []dcgm.FieldValue_v1
	for _, field := range labels {
		v := dcgm.FieldValue_v1{FieldID: field, FieldType: dcgm.DCGM_FT_STRING}
		if field == dcgm.DCGM_FI_DEV_XID_ERRORS {
			v.FieldType = dcgm.DCGM_FT_INT64
			v.Value = createInt64ByteArray(45)
		} else {
			copy(v.Value[:], "label-value")
		}
		values = append(values, v)
	}
	return values
}

// exporterCounterSample returns one good int64 sample of field on an entity
// at the given Unix second.
func exporterCounterSample(kind dcgm.Field_Entity_Group, id uint, field dcgm.Short, value int64, second int64) dcgm.FieldValue_v2 {
	return dcgm.FieldValue_v2{
		EntityGroupId: kind, EntityID: id, FieldID: field, FieldType: dcgm.DCGM_FT_INT64,
		TS: time.Unix(second, 0).UnixMicro(), Value: createInt64ByteArray(value),
	}
}

// exporterCounterOf returns the configured counter of the exporter counter
// family name, with the Prometheus type that family uses.
func exporterCounterOf(name string) counters.Counter {
	kind := "gauge"
	if name == counters.DCGMExpXIDErrorsTotal || name == counters.DCGMExpClockEventsTotal {
		kind = "counter"
	}
	return counters.Counter{FieldName: name, PromType: kind, Help: "sampled observations"}
}

// TestXIDSourcesKeepComputeInstanceHistoryAndIdentity checks that XID
// history from GPUs, GPU instances and compute instances keeps each entity's
// MIG identity. Keys are "GPU instance:compute instance:xid". COUNT also
// reports XID 0; TOTAL skips it.
func TestXIDSourcesKeepComputeInstanceHistoryAndIdentity(t *testing.T) {
	labels := []dcgm.Short{dcgm.DCGM_FI_DEV_XID_ERRORS, dcgm.DCGM_FI_DRIVER_VERSION}
	countWant := map[string]string{"::31": "1", "3::32": "1", "3:0:45": "2", "3:1:45": "1", "3:0:0": "1"}
	totalWant := map[string]string{"::31": "1", "3::32": "1", "3:0:45": "2", "3:1:45": "1"}
	for _, test := range []xidSourceCase{
		{name: "count", family: counters.DCGMExpXIDErrorsCount, want: countWant},
		{name: "total", family: counters.DCGMExpXIDErrorsTotal, want: totalWant},
		{name: "count with labels and legacy namespace", family: counters.DCGMExpXIDErrorsCount, labels: labels, oldNamespace: true, want: countWant},
		{name: "total with labels and legacy namespace", family: counters.DCGMExpXIDErrorsTotal, labels: labels, oldNamespace: true, want: totalWant},
	} {
		t.Run(test.name, func(t *testing.T) {
			runXIDHistoryIdentity(t, test)
		})
	}
}

// xidSourceCase is one XID family run of TestXIDSourcesKeepComputeInstanceHistoryAndIdentity.
type xidSourceCase struct {
	name         string
	family       string
	labels       []dcgm.Short
	oldNamespace bool
	want         map[string]string
}

// TestClockSourcesReadPhysicalGPUs checks that the clock event counters read
// the clock event reasons field on physical GPUs only: selected GPUs and the
// parent GPUs of selected GPU instances.
func TestClockSourcesReadPhysicalGPUs(t *testing.T) {
	for _, total := range []bool{false, true} {
		t.Run(fmt.Sprintf("total=%v", total), func(t *testing.T) {
			runClockSourceTargets(t, total)
		})
	}
}

// TestExporterCounterSourcesRejectMissingFieldBeforeAcquiringWatches checks
// that each exporter counter collector fails, before it watches anything,
// when the GPU watch list did not resolve its source field.
func TestExporterCounterSourcesRejectMissingFieldBeforeAcquiringWatches(t *testing.T) {
	ctrl := gomock.NewController(t)
	client := mockdcgm.NewMockDCGM(ctrl)
	list := *devicewatchlistmanager.NewWatchList(nil, nil, nil, devicewatcher.NewDeviceWatcherWithClient(client), 1000)
	for _, family := range []struct {
		name      string
		construct func(dcgmprovider.DCGM, counters.CounterList, string, *appconfig.Config, devicewatchlistmanager.WatchList) (Collector, error)
	}{
		{counters.DCGMExpXIDErrorsCount, newXIDCollectorWithClient},
		{counters.DCGMExpXIDErrorsTotal, newXIDTotalCollectorWithClient},
		{counters.DCGMExpClockEventsCount, newClockEventsCollectorWithClient},
		{counters.DCGMExpClockEventsTotal, newClockEventsTotalCollectorWithClient},
	} {
		t.Run(family.name, func(t *testing.T) {
			got, err := family.construct(client, counters.CounterList{exporterCounterOf(family.name)}, "host", &appconfig.Config{}, list)
			require.ErrorContains(t, err, "is not resolved")
			require.Nil(t, got)
		})
	}
}

// TestXIDMixedSelectionCountsEveryObservationOnce checks that selecting a GPU
// and a GPU instance of another GPU reads each entity's XID history once.
func TestXIDMixedSelectionCountsEveryObservationOnce(t *testing.T) {
	for _, selection := range []struct {
		name     string
		options  appconfig.DeviceOptions
		expected map[string]string
	}{
		{
			"parent-and-child",
			appconfig.DeviceOptions{MajorRange: []int{7, 9}, MinorRange: []int{7}},
			map[string]string{"7::": "2", "7:3:": "2", "7:3:0": "2", "7:3:1": "2", "9::": "2"},
		},
	} {
		t.Run(selection.name, func(t *testing.T) {
			f := newExporterCounterFixture(t, selection.options, nil)
			for _, source := range []struct {
				kind dcgm.Field_Entity_Group
				id   uint
			}{{dcgm.FE_GPU, 7}, {dcgm.FE_GPU_I, 7}, {dcgm.FE_GPU_CI, 7}, {dcgm.FE_GPU_CI, 22}, {dcgm.FE_GPU, 9}, {dcgm.FE_GPU_CI, 23}} {
				value := exporterCounterSample(source.kind, source.id, dcgm.DCGM_FI_DEV_XID_ERRORS, 45, 999)
				f.history = append(f.history, value, value)
			}
			counter := exporterCounterOf(counters.DCGMExpXIDErrorsCount)
			got, err := newXIDCollectorWithClient(f.client, counters.CounterList{counter}, "host", &appconfig.Config{XIDCountWindowSize: 10000}, f.list)
			require.NoError(t, err)
			defer got.Cleanup()
			got.(*xidCollector).now = func() time.Time { return time.Unix(1000, 0) }
			metrics, err := got.GetMetrics()
			require.NoError(t, err)
			actual := map[string]string{}
			for _, metric := range metrics[counter] {
				require.Equal(t, "45", metric.Labels["xid"])
				key := metric.GPU + ":" + metric.GPUInstanceID + ":" + metric.GPUComputeInstanceID
				require.NotContains(t, actual, key, "duplicate full metric identity")
				actual[key] = metric.Value
			}
			require.Equal(t, selection.expected, actual)
		})
	}
}

// TestExporterCounterSourcesEmptyHistoryAndReadErrors checks that blank and
// failed samples count as no events, and that a failed history read fails the
// scrape or poll.
func TestExporterCounterSourcesEmptyHistoryAndReadErrors(t *testing.T) {
	for _, name := range []string{
		counters.DCGMExpXIDErrorsCount, counters.DCGMExpXIDErrorsTotal,
		counters.DCGMExpClockEventsCount, counters.DCGMExpClockEventsTotal,
	} {
		for _, failedRead := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/error=%v", name, failedRead), func(t *testing.T) {
				runEmptySourceHistory(t, name, failedRead)
			})
		}
	}
}

// historySince returns the samples of a watched pair at or after since, and
// fails the read of the binding at failBinding.
func (f *exporterCounterFixture) historySince(t testing.TB, pair testutils.WatchPair, since time.Time) ([]dcgm.FieldValue_v2, time.Time, error) {
	require.True(t, f.recorder.IsWatched(pair), "history read outside an active watch")
	f.reads = append(f.reads, pair)
	if slices.Index(f.recorder.Watched(), pair) == f.failBinding {
		return nil, time.Time{}, f.readError
	}
	var result []dcgm.FieldValue_v2
	for _, value := range f.history {
		if f.recorder.Covers(pair, value) && value.TS >= since.UnixMicro() {
			result = append(result, value)
		}
	}
	return result, time.Unix(1100, 0), nil
}

// runXIDHistoryIdentity runs one XID family over history on every MIG scope.
func runXIDHistoryIdentity(t *testing.T, test xidSourceCase) {
	t.Helper()
	total := test.family == counters.DCGMExpXIDErrorsTotal
	f := newExporterCounterFixture(t, appconfig.DeviceOptions{MinorRange: []int{7}}, test.labels)
	for _, sample := range []struct {
		kind   dcgm.Field_Entity_Group
		id     uint
		value  int64
		second int64
	}{
		{dcgm.FE_GPU, 7, 31, 999},
		{dcgm.FE_GPU_I, 7, 32, 999},
		{dcgm.FE_GPU_CI, 7, 45, 999},
		{dcgm.FE_GPU_CI, 7, 45, 999},
		{dcgm.FE_GPU_CI, 22, 45, 999},
		{dcgm.FE_GPU_CI, 7, 0, 999},
		{dcgm.FE_GPU_CI, 7, 99, 980},
		{dcgm.FE_GPU_CI, 23, 88, 999},
	} {
		f.history = append(f.history, exporterCounterSample(sample.kind, sample.id, dcgm.DCGM_FI_DEV_XID_ERRORS, sample.value, sample.second))
	}
	blank := exporterCounterSample(dcgm.FE_GPU_CI, 7, dcgm.DCGM_FI_DEV_XID_ERRORS, dcgm.DCGM_FT_INT64_BLANK, 999)
	failed := exporterCounterSample(dcgm.FE_GPU_CI, 7, dcgm.DCGM_FI_DEV_XID_ERRORS, 70, 999)
	failed.Status = 1
	f.history = append(f.history, blank, failed)
	counter := exporterCounterOf(test.family)
	list := counters.CounterList{counter}
	for _, label := range test.labels {
		list = append(list, counters.Counter{FieldID: label, FieldName: fmt.Sprintf("label_%d", label), PromType: "label"})
	}
	config := &appconfig.Config{UseOldNamespace: test.oldNamespace, XIDCountWindowSize: 10000, CollectInterval: int(time.Hour / time.Millisecond)}
	var collector Collector
	var err error
	if total {
		collector, err = newXIDTotalCollectorWithClient(f.client, list, "host", config, f.list)
	} else {
		collector, err = newXIDCollectorWithClient(f.client, list, "host", config, f.list)
	}
	require.NoError(t, err)
	defer collector.Cleanup()
	if total {
		c := collector.(*xidTotalCollector)
		c.initialSince = time.Unix(990, 0)
		require.NoError(t, c.collectNewEvents())
	} else {
		collector.(*xidCollector).now = func() time.Time { return time.Unix(1000, 0) }
	}
	got, err := collector.GetMetrics()
	require.NoError(t, err)
	actual := map[string]string{}
	for _, metric := range got[counter] {
		assertXIDSourceMetric(t, metric, actual, total, test.oldNamespace, test.labels)
	}
	require.Equal(t, test.want, actual)
	watched := f.recorder.Watched()
	require.Len(t, f.reads, len(watched))
	for _, pair := range watched {
		require.Equal(t, []dcgm.Short{dcgm.DCGM_FI_DEV_XID_ERRORS}, f.recorder.Fields(pair.FieldGroup))
	}
}

// runClockSourceTargets runs one clock event family over history on the
// physical GPUs.
func runClockSourceTargets(t *testing.T, total bool) {
	t.Helper()
	f := newExporterCounterFixture(t, appconfig.DeviceOptions{MajorRange: []int{9}, MinorRange: []int{7}}, []dcgm.Short{dcgm.DCGM_FI_DRIVER_VERSION})
	// DCGM keeps clock event reasons on physical GPUs only: selected GPU 9 and
	// GPU 7, the parent of the selected GPU instance 7.
	for _, sample := range []struct {
		kind dcgm.Field_Entity_Group
		id   uint
	}{{dcgm.FE_GPU, 9}, {dcgm.FE_GPU, 7}} {
		for _, observation := range []struct {
			value  int64
			second int64
		}{{0, 995}, {int64(DCGM_CLOCKS_THROTTLE_REASON_SW_POWER_CAP), 996}, {int64(DCGM_CLOCKS_THROTTLE_REASON_SW_POWER_CAP), 997}} {
			value := exporterCounterSample(sample.kind, sample.id, dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS, observation.value, observation.second)
			f.history = append(f.history, value)
		}
	}
	name := counters.DCGMExpClockEventsCount
	if total {
		name = counters.DCGMExpClockEventsTotal
	}
	counter := exporterCounterOf(name)
	list := counters.CounterList{counter, {FieldID: dcgm.DCGM_FI_DRIVER_VERSION, FieldName: "driver", PromType: "label"}}
	config := &appconfig.Config{ClockEventsCountWindowSize: 10000, CollectInterval: int(time.Hour / time.Millisecond)}
	var collector Collector
	var err error
	if total {
		collector, err = newClockEventsTotalCollectorWithClient(f.client, list, "host", config, f.list)
	} else {
		collector, err = newClockEventsCollectorWithClient(f.client, list, "host", config, f.list)
	}
	require.NoError(t, err)
	defer collector.Cleanup()
	if total {
		c := collector.(*clockEventsTotalCollector)
		c.initialSince = time.Unix(990, 0)
		require.NoError(t, c.collectNewEvents())
	} else {
		collector.(*clockEventsCollector).now = func() time.Time { return time.Unix(1000, 0) }
	}
	got, err := collector.GetMetrics()
	require.NoError(t, err)
	require.Len(t, got[counter], 2)
	var gpus []string
	for _, metric := range got[counter] {
		gpus = append(gpus, metric.GPU)
		require.Empty(t, metric.GPUInstanceID)
		require.Empty(t, metric.GPUComputeInstanceID)
		require.Equal(t, "power_cap", metric.Labels["clock_event"])
		require.Equal(t, "label-value", metric.Labels["driver"])
		count := "2"
		if total {
			count = "1"
		}
		require.Equal(t, count, metric.Value)
	}
	require.ElementsMatch(t, []string{"9", "7"}, gpus)
	watched := f.recorder.Watched()
	require.Len(t, watched, 1)
	physicalGPUs := []dcgm.GroupEntityPair{{EntityGroupId: dcgm.FE_GPU, EntityId: 9}, {EntityGroupId: dcgm.FE_GPU, EntityId: 7}}
	require.Equal(t, physicalGPUs, f.recorder.Members(watched[0].Group))
	require.Equal(t, []dcgm.Short{dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS}, f.recorder.Fields(watched[0].FieldGroup))
}

// runEmptySourceHistory runs one family over blank and failed samples, and
// optionally a failed history read.
func runEmptySourceHistory(t *testing.T, name string, failedRead bool) {
	t.Helper()
	f := newExporterCounterFixture(t, appconfig.DeviceOptions{MinorRange: []int{7}}, nil)
	// XIDs are sampled on the selected GPU instance, clock event reasons on its
	// parent GPU, where DCGM keeps them.
	field, entity := dcgm.DCGM_FI_DEV_XID_ERRORS, dcgm.FE_GPU_I
	clock := name == counters.DCGMExpClockEventsCount || name == counters.DCGMExpClockEventsTotal
	if clock {
		field, entity = dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS, dcgm.FE_GPU
	}
	blank := exporterCounterSample(entity, 7, field, dcgm.DCGM_FT_INT64_BLANK, 999)
	failed := exporterCounterSample(entity, 7, field, 99, 999)
	failed.Status = 1
	f.history = []dcgm.FieldValue_v2{blank, failed}
	if failedRead {
		f.failBinding = 0
		f.readError = fmt.Errorf("history unavailable")
	}
	counter := exporterCounterOf(name)
	config := &appconfig.Config{XIDCountWindowSize: 10000, ClockEventsCountWindowSize: 10000, CollectInterval: int(time.Hour / time.Millisecond)}
	var got Collector
	var err error
	switch name {
	case counters.DCGMExpXIDErrorsCount:
		got, err = newXIDCollectorWithClient(f.client, counters.CounterList{counter}, "host", config, f.list)
	case counters.DCGMExpXIDErrorsTotal:
		got, err = newXIDTotalCollectorWithClient(f.client, counters.CounterList{counter}, "host", config, f.list)
	case counters.DCGMExpClockEventsCount:
		got, err = newClockEventsCollectorWithClient(f.client, counters.CounterList{counter}, "host", config, f.list)
	case counters.DCGMExpClockEventsTotal:
		got, err = newClockEventsTotalCollectorWithClient(f.client, counters.CounterList{counter}, "host", config, f.list)
	}
	require.NoError(t, err)
	defer got.Cleanup()
	total := name == counters.DCGMExpXIDErrorsTotal || name == counters.DCGMExpClockEventsTotal
	switch c := got.(type) {
	case *xidCollector:
		c.now = func() time.Time { return time.Unix(1000, 0) }
	case *clockEventsCollector:
		c.now = func() time.Time { return time.Unix(1000, 0) }
	case *xidTotalCollector:
		c.initialSince = time.Unix(990, 0)
		err = c.collectNewEvents()
		if failedRead {
			require.Empty(t, c.cursors)
		}
		require.Empty(t, c.snapshotTotals())
	case *clockEventsTotalCollector:
		c.initialSince = time.Unix(990, 0)
		err = c.collectNewEvents()
		require.Empty(t, c.snapshotTotals())
	}
	if total {
		if failedRead {
			require.ErrorContains(t, err, "history unavailable")
		} else {
			require.NoError(t, err)
		}
		metrics, err := got.GetMetrics()
		require.NoError(t, err)
		require.Empty(t, metrics[counter])
		return
	}
	metrics, err := got.GetMetrics()
	if failedRead {
		require.ErrorContains(t, err, "history unavailable")
		require.ErrorIs(t, err, f.readError)
		require.Nil(t, metrics)
		return
	}
	require.NoError(t, err)
	count := 4
	if clock {
		count = 1
	}
	require.Len(t, metrics[counter], count)
	for _, metric := range metrics[counter] {
		require.Equal(t, "0", metric.Value)
		require.NotContains(t, metric.Labels, "xid")
		require.NotContains(t, metric.Labels, "clock_event")
	}
}

// assertXIDSourceMetric checks the identity and labels of one XID metric and
// records its value in actual by "GPU instance:compute instance:xid".
func assertXIDSourceMetric(t *testing.T, metric Metric, actual map[string]string, total, oldNamespace bool, labels []dcgm.Short) {
	t.Helper()
	key := metric.GPUInstanceID + ":" + metric.GPUComputeInstanceID + ":" + metric.Labels["xid"]
	require.NotContains(t, actual, key, "duplicate full metric identity")
	actual[key] = metric.Value
	require.Equal(t, "GPU-seven", metric.GPUUUID)
	require.Equal(t, "7", metric.GPU)
	require.Equal(t, "nvidia7", metric.GPUDevice)
	uuid := "UUID"
	if oldNamespace {
		uuid = "uuid"
	}
	require.Equal(t, uuid, metric.UUID)
	if metric.GPUInstanceID != "" {
		require.Equal(t, "selected-profile", metric.MigProfile)
	}
	for _, label := range labels {
		expectedLabel := "label-value"
		if label == dcgm.DCGM_FI_DEV_XID_ERRORS {
			expectedLabel = "45"
		}
		require.Equal(t, expectedLabel, metric.Labels[fmt.Sprintf("label_%d", label)])
	}
	if total {
		require.NotContains(t, metric.Labels, WindowSizeInMSLabel)
	} else {
		require.Equal(t, "10000", metric.Labels[WindowSizeInMSLabel])
	}
}

// TestClockCountReportsZeroForEntitiesWithOnlyZeroReasons checks that a
// window holding only clock bitmask 0 adds a zero series, like an empty
// window. GPU 9 has only bitmask 0; GPU 7, the parent of the selected GPU
// instance, has no samples.
func TestClockCountReportsZeroForEntitiesWithOnlyZeroReasons(t *testing.T) {
	f := newExporterCounterFixture(t, appconfig.DeviceOptions{MajorRange: []int{9}, MinorRange: []int{7}}, nil)
	f.history = append(f.history, exporterCounterSample(dcgm.FE_GPU, 9, dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS, 0, 999))
	counter := exporterCounterOf(counters.DCGMExpClockEventsCount)
	config := &appconfig.Config{ClockEventsCountWindowSize: 10000, CollectInterval: int(time.Hour / time.Millisecond)}
	got, err := newClockEventsCollectorWithClient(f.client, counters.CounterList{counter}, "host", config, f.list)
	require.NoError(t, err)
	defer got.Cleanup()
	got.(*clockEventsCollector).now = func() time.Time { return time.Unix(1000, 0) }

	metrics, err := got.GetMetrics()

	require.NoError(t, err)
	values := map[string]string{}
	for _, metric := range metrics[counter] {
		require.Empty(t, metric.GPUInstanceID)
		values[metric.GPU] = metric.Value
	}
	assert.Equal(t, map[string]string{"7": "0", "9": "0"}, values)
}
