/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0
 */

package collector

import (
	"testing"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
)

// derivedCollectionMeasurement retains fixed history and the four actual event-family collectors.
type derivedCollectionMeasurement struct {
	fixture    *exporterCounterFixture
	collectors []Collector
}

// newDerivedCollectionMeasurement installs source-only views on the existing independently checked MIG history fixture.
func newDerivedCollectionMeasurement(tb testing.TB) derivedCollectionMeasurement {
	tb.Helper()

	labels := []dcgm.Short{dcgm.DCGM_FI_DRIVER_VERSION, dcgm.DCGM_FI_DEV_XID_ERRORS}
	f := newExporterCounterFixture(tb, appconfig.DeviceOptions{MajorRange: []int{9}, MinorRange: []int{7}}, labels)

	for _, sample := range []struct {
		kind  dcgm.Field_Entity_Group
		id    uint
		value int64
	}{{dcgm.FE_GPU, 7, 31}, {dcgm.FE_GPU_I, 7, 32}, {dcgm.FE_GPU_CI, 7, 45}, {dcgm.FE_GPU_CI, 7, 45}, {dcgm.FE_GPU_CI, 22, 45}, {dcgm.FE_GPU, 9, 46}} {
		f.history = append(f.history, exporterCounterSample(sample.kind, sample.id, dcgm.DCGM_FI_DEV_XID_ERRORS, sample.value, 999))
	}

	for _, id := range []uint{7, 9} {
		for _, sample := range []struct{ second, value int64 }{{995, 0}, {996, 4}, {997, 4}} {
			f.history = append(f.history, exporterCounterSample(dcgm.FE_GPU, id, dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS, sample.value, sample.second))
		}
	}

	cfg := &appconfig.Config{XIDCountWindowSize: 10000, ClockEventsCountWindowSize: 10000, CollectInterval: int(time.Hour / time.Millisecond)}
	result := derivedCollectionMeasurement{fixture: f}
	for _, name := range []string{counters.DCGMExpXIDErrorsCount, counters.DCGMExpXIDErrorsTotal, counters.DCGMExpClockEventsCount, counters.DCGMExpClockEventsTotal} {
		selected := counters.CounterList{exporterCounterOf(name), {FieldID: labels[0], FieldName: "driver", PromType: "label"}, {FieldID: labels[1], FieldName: "xid_label", PromType: "label"}}
		c, err := newDerivedMeasurementCollector(f, selected, cfg, name)
		require.NoError(tb, err)
		result.collectors = append(result.collectors, c)
	}
	tb.Cleanup(func() {
		for _, c := range result.collectors {
			c.Cleanup()
		}
		for _, c := range result.collectors {
			if waiter, ok := c.(CleanupCompleter); ok {
				<-waiter.CleanupComplete()
			}
		}
		require.True(tb, f.recorder.ReleasedOnce())
	})

	return result
}

// newDerivedMeasurementCollector constructs one source and sets its fixed history time before use.
func newDerivedMeasurementCollector(f *exporterCounterFixture, selected counters.CounterList, cfg *appconfig.Config, name string) (Collector, error) {
	var c Collector
	var err error
	now := func() time.Time { return time.Unix(1000, 0) }
	switch name {
	case counters.DCGMExpXIDErrorsCount:
		c, err = newXIDCollectorWithClient(f.client, selected, "measurement", cfg, f.list)
		if err == nil {
			c.(*xidCollector).now = now
		}
	case counters.DCGMExpXIDErrorsTotal:
		c, err = newXIDTotalCollectorWithClient(f.client, selected, "measurement", cfg, f.list)
		if err == nil {
			total := c.(*xidTotalCollector)
			total.now = now
			total.initialSince = time.Unix(990, 0)
		}
	case counters.DCGMExpClockEventsCount:
		c, err = newClockEventsCollectorWithClient(f.client, selected, "measurement", cfg, f.list)
		if err == nil {
			c.(*clockEventsCollector).now = now
		}
	case counters.DCGMExpClockEventsTotal:
		c, err = newClockEventsTotalCollectorWithClient(f.client, selected, "measurement", cfg, f.list)
		if err == nil {
			total := c.(*clockEventsTotalCollector)
			total.now = now
			total.initialSince = time.Unix(990, 0)
		}
	}

	return c, err
}

// collect polls actual total sources and renders every COUNT/TOTAL family; read-log capacity is reused.
func (w derivedCollectionMeasurement) collect(tb testing.TB) map[string][]Metric {
	tb.Helper()
	w.fixture.reads = w.fixture.reads[:0]
	result := map[string][]Metric{}
	for _, c := range w.collectors {
		switch total := c.(type) {
		case *xidTotalCollector:
			require.NoError(tb, total.collectNewEvents())
		case *clockEventsTotalCollector:
			require.NoError(tb, total.collectNewEvents())
		}
		metrics, err := c.GetMetrics()
		require.NoError(tb, err)
		for counter, rows := range metrics {
			result[counter.FieldName] = rows
		}
	}
	return result
}

// BenchmarkDerivedCollection measures history calls, reductions, label reads and output for all four existing event families.
func BenchmarkDerivedCollection(b *testing.B) {
	w := newDerivedCollectionMeasurement(b)
	w.collect(b)
	updatesBefore, labelsBefore := w.fixture.updateCalls, w.fixture.labelReadCalls
	w.collect(b)
	historyCalls := len(w.fixture.reads)
	updateCalls := w.fixture.updateCalls - updatesBefore
	labelCalls := w.fixture.labelReadCalls - labelsBefore
	watches := len(w.fixture.recorder.Watched())
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		w.collect(b)
	}
	b.StopTimer()
	b.ReportMetric(float64(historyCalls), "native-history-calls/op")
	b.ReportMetric(float64(updateCalls), "native-update-calls/op")
	b.ReportMetric(float64(labelCalls), "native-label-calls/op")
	b.ReportMetric(float64(watches), "native-watches")
}

// TestDerivedCollectionMeasurement checks values and independent GPU/GI/CI identities before a timed comparison.
func TestDerivedCollectionMeasurement(t *testing.T) {
	w := newDerivedCollectionMeasurement(t)
	got := w.collect(t)
	require.Len(t, got, 4)
	for _, name := range []string{counters.DCGMExpXIDErrorsCount, counters.DCGMExpXIDErrorsTotal} {
		expected := map[string]string{"7//": "1", "7/3/": "1", "7/3/0": "2", "7/3/1": "1", "9//": "1"}
		actual := map[string]string{}
		for _, row := range got[name] {
			key := row.GPU + "/" + row.GPUInstanceID + "/" + row.GPUComputeInstanceID
			require.NotContains(t, actual, key)
			actual[key] = row.Value
		}
		require.Equal(t, expected, actual)
	}
	for _, name := range []string{counters.DCGMExpClockEventsCount, counters.DCGMExpClockEventsTotal} {
		require.Len(t, got[name], 2)
		for _, row := range got[name] {
			require.Empty(t, row.GPUInstanceID)
			require.Empty(t, row.GPUComputeInstanceID)
			require.Equal(t, "power_cap", row.Labels["clock_event"])
			value := "2"
			if name == counters.DCGMExpClockEventsTotal {
				value = "1"
			}
			require.Equal(t, value, row.Value)
		}
	}
	require.Len(t, w.fixture.reads, 4)
	for _, pair := range w.fixture.reads {
		require.Len(t, w.fixture.recorder.Fields(pair.FieldGroup), 1)
	}
	updatesBefore, labelsBefore := w.fixture.updateCalls, w.fixture.labelReadCalls
	require.Equal(t, got, w.collect(t), "a steady poll must retain totals without replaying history")
	require.Equal(t, 4, w.fixture.updateCalls-updatesBefore)
	require.Equal(t, 14, w.fixture.labelReadCalls-labelsBefore)
	require.Len(t, w.fixture.reads, 4)
}
