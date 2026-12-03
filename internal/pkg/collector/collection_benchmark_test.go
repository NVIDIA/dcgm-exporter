/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0
 */

package collector

import (
	"fmt"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatcher"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatchlistmanager"
)

// collectionWorkload holds the discovered topology and inputs shared by construction and collection measurements.
type collectionWorkload struct {
	client   dcgmprovider.DCGM
	config   *appconfig.Config
	counters counters.CounterList
	kinds    []dcgm.Field_Entity_Group
	infos    []deviceinfo.Provider
}

// plans constructs and eagerly resolves normal reads and historical source views without installing watches.
func (w collectionWorkload) plans(tb testing.TB) []devicewatchlistmanager.WatchList {
	tb.Helper()
	manager := devicewatchlistmanager.NewWatchListManager(w.counters, w.config)
	lists := make([]devicewatchlistmanager.WatchList, 0, len(w.kinds))
	for i, kind := range w.kinds {
		list, err := manager.WatchListFor(kind, w.infos[i], devicewatcher.NewDeviceWatcherWithClient(w.client), int64(w.config.CollectInterval))
		require.NoError(tb, err)
		reads, err := list.Reads()
		require.NoError(tb, err)
		require.NotEmpty(tb, reads, "required entity kind %v", kind)
		lists = append(lists, *list)
		if kind == dcgm.FE_GPU {
			for _, field := range []dcgm.Short{dcgm.DCGM_FI_DEV_XID_ERRORS, dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS} {
				if !containsCollectionField(list.DeviceFields(), field) {
					continue
				}
				view, err := list.SourceView([]dcgm.Short{field})
				require.NoError(tb, err)
				sourceReads, err := view.Reads()
				require.NoError(tb, err)
				require.NotEmpty(tb, sourceReads)
			}
		}
	}
	return lists
}

// containsCollectionField checks a source ID without changing the workload's field order.
func containsCollectionField(fields []dcgm.Short, field dcgm.Short) bool {
	for _, candidate := range fields {
		if candidate == field {
			return true
		}
	}
	return false
}

// collectors installs the same plans for mock and native backends; the caller owns cleanup.
func (w collectionWorkload) collectors(tb testing.TB) []*DCGMCollector {
	tb.Helper()
	lists := w.plans(tb)
	result := make([]*DCGMCollector, 0, len(lists))
	for _, list := range lists {
		c, err := newDCGMCollectorWithClient(w.client, w.counters, "measurement", w.config, list)
		if err != nil {
			closeCollectionCollectors(result)
		}
		require.NoError(tb, err)
		result = append(result, c)
	}
	return result
}

// closeCollectionCollectors releases each measured collector before its backend is shut down.
func closeCollectionCollectors(collectors []*DCGMCollector) {
	for i := len(collectors) - 1; i >= 0; i-- {
		collectors[i].Cleanup()
	}
}

// collectWorkload calls actual collectors without HTTP serving or response rendering.
func collectWorkload(tb testing.TB, collectors []*DCGMCollector) int {
	tb.Helper()
	samples := 0
	for _, c := range collectors {
		metrics, err := c.GetMetrics()
		require.NoError(tb, err)
		for _, rows := range metrics {
			samples += len(rows)
		}
	}
	return samples
}

// BenchmarkNativeDCGMCollection measures actual cached native collection after discovery, installation and warmup.
func BenchmarkNativeDCGMCollection(b *testing.B) {
	for _, profile := range []string{"GPUFabric", "GraceCPU"} {
		b.Run(profile, func(b *testing.B) {
			w := nativeCollectionWorkload(b, profile)
			collectors := w.collectors(b)
			b.Cleanup(func() { closeCollectionCollectors(collectors) })
			warmNativeCollection(b, collectors, nativeCollectionExpected(b, w, profile))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				collectWorkload(b, collectors)
			}
		})
	}
}

// nativeCollectionWorkload connects to the existing private hostengine and uses the normal YAML selector/policy configuration.
func nativeCollectionWorkload(tb testing.TB, profile string) collectionWorkload {
	tb.Helper()
	address := strings.TrimSpace(os.Getenv("E2E_DCGM_HOSTENGINE_ADDRESS"))
	require.NotEmpty(tb, address, "E2E_DCGM_HOSTENGINE_ADDRESS must identify an owned hostengine")
	path := strings.TrimSpace(os.Getenv("DCGM_EXPORTER_CONFIG_FILE"))
	require.NotEmpty(tb, path, "DCGM_EXPORTER_CONFIG_FILE must pin the benchmark selectors and watch policies")
	config := appconfig.DefaultConfig()
	file, err := appconfig.LoadYAMLConfigFile(path)
	require.NoError(tb, err)
	require.NoError(tb, file.ApplyTo(config))
	config.UseRemoteHE, config.RemoteHEInfo = true, address
	require.Nil(tb, dcgmprovider.Client(), "benchmark must own its DCGM client")
	require.NoError(tb, dcgmprovider.Initialize(config))
	client := dcgmprovider.Client()
	tb.Cleanup(client.Cleanup)
	w := collectionWorkload{client: client, config: config}
	fields := []dcgm.Short{dcgm.DCGM_FI_DEV_CPU_UTIL_RATIO}
	w.kinds = []dcgm.Field_Entity_Group{dcgm.FE_CPU, dcgm.FE_CPU_CORE}
	if profile == "GPUFabric" {
		fields = []dcgm.Short{dcgm.DCGM_FI_DEV_GPU_TEMP, dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES, dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES, dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES_PER_LINK, dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES_PER_LINK, dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX, dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX}
		w.kinds = []dcgm.Field_Entity_Group{dcgm.FE_GPU, dcgm.FE_LINK}
	}
	names := map[dcgm.Short]string{
		dcgm.DCGM_FI_DEV_GPU_TEMP:                    "DCGM_FI_DEV_GPU_TEMP",
		dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES:            "DCGM_FI_PROF_NVLINK_TX_BYTES",
		dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES:            "DCGM_FI_PROF_NVLINK_RX_BYTES",
		dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES_PER_LINK:   "DCGM_FI_PROF_NVLINK_TX_BYTES_PER_LINK",
		dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES_PER_LINK:   "DCGM_FI_PROF_NVLINK_RX_BYTES_PER_LINK",
		dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX: "DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX",
		dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX: "DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX",
		dcgm.DCGM_FI_DEV_CPU_UTIL_RATIO:              "DCGM_FI_DEV_CPU_UTIL_RATIO",
	}
	for _, field := range fields {
		w.counters = append(w.counters, counters.Counter{FieldID: field, FieldName: names[field], PromType: "gauge"})
	}
	w.counters = append(w.counters, counters.Counter{FieldID: dcgm.DCGM_FI_DRIVER_VERSION, FieldName: "driver_version", PromType: "label"})
	for _, kind := range w.kinds {
		info, err := deviceinfo.Initialize(config.GPUDeviceOptions, config.SwitchDeviceOptions, config.CPUDeviceOptions, false, kind)
		require.NoError(tb, err)
		w.infos = append(w.infos, info)
	}
	return w
}

// collectionSample identifies one output family at its physical native identity.
type collectionSample struct {
	field                                  dcgm.Short
	gpu, uuid, link, sw, cpu, core, gi, ci string
}

// nativeCollectionExpected derives allowed identities from discovery and selectors.
// The value indicates whether the sample must be present before timing starts.
func nativeCollectionExpected(tb testing.TB, w collectionWorkload, profile string) map[collectionSample]bool {
	tb.Helper()

	want := map[collectionSample]bool{}

	if profile == "GraceCPU" {
		requireExplicitCollectionSelection(tb, w.config.CPUDeviceOptions.MajorRange)
		requireExplicitCollectionSelection(tb, w.config.CPUDeviceOptions.MinorRange)
		addGraceCPUExpectations(want, w)
	} else {
		requireExplicitCollectionSelection(tb, w.config.GPUDeviceOptions.MajorRange)
		require.Empty(tb, w.config.GPUDeviceOptions.MinorRange, "GPUFabric measures whole-GPU aggregate cardinality")
		requireExplicitCollectionSelection(tb, w.config.SwitchDeviceOptions.MajorRange)
		requireExplicitCollectionSelection(tb, w.config.SwitchDeviceOptions.MinorRange)
		addGPUAggregateExpectations(want, w)
		addGPULinkExpectations(want, w.infos[1].GPUs())
		addSwitchLinkExpectations(want, w)
	}

	requireNativeCollectionFamilies(tb, want, profile)

	return want
}

// addGraceCPUExpectations records selected native CPU aggregates and cores independently of collector plans.
func addGraceCPUExpectations(want map[collectionSample]bool, w collectionWorkload) {
	for _, cpu := range w.infos[0].CPUs() {
		if !slices.Contains(w.config.CPUDeviceOptions.MajorRange, int(cpu.EntityId)) {
			continue
		}

		want[collectionSample{field: dcgm.DCGM_FI_DEV_CPU_UTIL_RATIO, cpu: fmt.Sprint(cpu.EntityId)}] = true

		for _, core := range cpu.Cores {
			if slices.Contains(w.config.CPUDeviceOptions.MinorRange, int(core)) {
				want[collectionSample{field: dcgm.DCGM_FI_DEV_CPU_UTIL_RATIO, cpu: fmt.Sprint(cpu.EntityId), core: fmt.Sprint(core)}] = true
			}
		}
	}
}

// addGPUAggregateExpectations records the fixed aggregate families for selected whole GPUs.
func addGPUAggregateExpectations(want map[collectionSample]bool, w collectionWorkload) {
	for _, gpu := range w.infos[0].GPUs() {
		if gpu.Status == dcgm.EntityStatusDetached || !slices.Contains(w.config.GPUDeviceOptions.MajorRange, int(gpu.DeviceInfo.GPU)) {
			continue
		}

		for _, field := range []dcgm.Short{dcgm.DCGM_FI_DEV_GPU_TEMP, dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES, dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES} {
			want[collectionSample{field: field, gpu: fmt.Sprint(gpu.DeviceInfo.GPU), uuid: gpu.DeviceInfo.UUID}] = true
		}
	}
}

// addGPULinkExpectations allows supported links and requires samples only from links that are up.
func addGPULinkExpectations(want map[collectionSample]bool, gpus []deviceinfo.GPUInfo) {
	for _, gpu := range gpus {
		if gpu.Status == dcgm.EntityStatusDetached {
			continue
		}

		for _, link := range gpu.NvLinks {
			if link.State == dcgm.LS_NOT_SUPPORTED {
				continue
			}

			for _, field := range []dcgm.Short{dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES, dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES, dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES_PER_LINK, dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES_PER_LINK} {
				want[collectionSample{field: field, gpu: fmt.Sprint(gpu.DeviceInfo.GPU), uuid: gpu.DeviceInfo.UUID, link: fmt.Sprint(link.Index)}] = link.State == dcgm.LS_UP
			}
		}
	}
}

// TestGPULinkBenchmarkExpectations checks required, optional and unsupported links.
func TestGPULinkBenchmarkExpectations(t *testing.T) {
	gpu := deviceinfo.GPUInfo{
		DeviceInfo: dcgm.Device{GPU: 1, UUID: "GPU-example"},
		NvLinks: []dcgm.NvLinkStatus{
			{Index: 7, State: dcgm.LS_UP},
			{Index: 8, State: dcgm.LS_DOWN},
			{Index: 9, State: dcgm.LS_NOT_SUPPORTED},
		},
	}

	want := map[collectionSample]bool{}
	addGPULinkExpectations(want, []deviceinfo.GPUInfo{gpu})
	require.Len(t, want, 8)

	for key, required := range want {
		require.Contains(t, []string{"7", "8"}, key.link)
		require.Equal(t, key.link == "7", required)
	}
}

// addSwitchLinkExpectations records the fixed throughput families for selected active switch ports.
func addSwitchLinkExpectations(want map[collectionSample]bool, w collectionWorkload) {
	for _, sw := range w.infos[1].Switches() {
		if !slices.Contains(w.config.SwitchDeviceOptions.MajorRange, int(sw.EntityId)) {
			continue
		}

		for _, link := range sw.NvLinks {
			if link.State != dcgm.LS_UP || !slices.Contains(w.config.SwitchDeviceOptions.MinorRange, int(link.Index)) {
				continue
			}

			for _, field := range []dcgm.Short{dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX, dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX} {
				want[collectionSample{field: field, sw: fmt.Sprintf("nvswitch%d", sw.EntityId), link: fmt.Sprint(link.Index)}] = true
			}
		}
	}
}

// requireNativeCollectionFamilies rejects discovery that omits a required family or CPU identity scope.
func requireNativeCollectionFamilies(tb testing.TB, want map[collectionSample]bool, profile string) {
	tb.Helper()

	require.NotEmpty(tb, want)

	required := []dcgm.Short{dcgm.DCGM_FI_DEV_CPU_UTIL_RATIO}
	if profile == "GPUFabric" {
		required = []dcgm.Short{dcgm.DCGM_FI_DEV_GPU_TEMP, dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES, dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES, dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES_PER_LINK, dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES_PER_LINK, dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX, dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX}
	}

	for _, field := range required {
		require.True(tb, collectionHasField(want, field), "required native family %d has no selected topology", field)
	}

	if profile == "GraceCPU" {
		parent, core := false, false
		for key := range want {
			parent = parent || key.core == ""
			core = core || key.core != ""
		}

		require.True(tb, parent && core, "both CPU aggregate and core identities are required")
	}
}

// collectionHasField checks whether any identity requires this native field.
func collectionHasField(want map[collectionSample]bool, field dcgm.Short) bool {
	for key, required := range want {
		if required && key.field == field {
			return true
		}
	}

	return false
}

// requireExplicitCollectionSelection prevents native timing runs from silently changing their selected identities.
func requireExplicitCollectionSelection(tb testing.TB, ids []int) {
	tb.Helper()
	require.NotEmpty(tb, ids, "native benchmark selectors must list explicit IDs")
	for _, id := range ids {
		require.GreaterOrEqual(tb, id, 0)
	}
}

// warmNativeCollection requires the independent complete family and identity set before timing starts.
func warmNativeCollection(tb testing.TB, collectors []*DCGMCollector, want map[collectionSample]bool) {
	tb.Helper()

	required := 0
	for _, mustAppear := range want {
		if mustAppear {
			required++
		}
	}

	deadline := time.Now().Add(60 * time.Second)
	for {
		got := nativeCollectionSamples(tb, collectors, want)
		if got == required {
			return
		}

		require.True(tb, time.Now().Before(deadline), "required native families or identities missing: got %d of %d", got, required)
		time.Sleep(100 * time.Millisecond)
	}
}

// nativeCollectionSamples rejects unexpected or duplicate samples and counts finite required samples.
func nativeCollectionSamples(tb testing.TB, collectors []*DCGMCollector, want map[collectionSample]bool) int {
	tb.Helper()

	got := 0
	seen := map[collectionSample]bool{}

	for _, c := range collectors {
		metrics, err := c.GetMetrics()
		require.NoError(tb, err)

		for counter, rows := range metrics {
			for _, row := range rows {
				key := collectionSample{counter.FieldID, row.GPU, row.GPUUUID, row.NvLink, row.NvSwitch, row.CPU, row.CPUCore, row.GPUInstanceID, row.GPUComputeInstanceID}
				required, allowed := want[key]
				require.True(tb, allowed, "unexpected native sample: %+v", key)
				require.False(tb, seen[key], "duplicate native sample: %+v", key)
				seen[key] = true

				value, err := strconv.ParseFloat(row.Value, 64)
				if required && err == nil && !math.IsNaN(value) && !math.IsInf(value, 0) {
					got++
				}
			}
		}
	}

	return got
}
