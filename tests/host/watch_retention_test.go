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

package host

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/dcgm-exporter/tests/internal/dcgmprobe"
	"github.com/NVIDIA/dcgm-exporter/tests/internal/metriccontract"
)

// runNVLinkWatchRetention checks native sampling and group retirement through
// three reloads. Select it explicitly on a GPU with NVLink throughput fields.
func runNVLinkWatchRetention(t testing.TB) {
	config, _ := ginkgo.GinkgoConfiguration()
	if testing.Short() || !strings.Contains(config.LabelFilter, "nvlinkWatchRetention") {
		t.Skip("select nvlinkWatchRetention explicitly on an NVLink GPU")
	}

	engine := startTCPHostEngine(t)
	stopForeign := startForeignTemperatureWatch(t, engine)
	defer stopForeign()
	families := []string{"DCGM_FI_DEV_NVLINK_TX_THROUGHPUT_TOTAL", "DCGM_FI_DEV_NVLINK_RX_THROUGHPUT_TOTAL"}
	process, metricsURL := startFastExporterOnHostEngine(t, engine, []string{
		families[0] + ",gauge,NVLink transmit throughput.",
		families[1] + ",gauge,NVLink receive throughput.",
	}, families, "--devices", "f", "--switch-devices", "g")
	defer process.terminate(t)

	// Temperature belongs only to the independent client. Reading cached
	// history installs no watch and forces no update, so new timestamps matter.
	report := waitForNativeWatchProgress(t, engine, nil)
	before := nativeWatchTimestamps(report)
	expectedLabels := report.EntityLabels
	initial := scrapeGPUMetrics(t, metricsURL, process)
	require.NoError(t, metriccontract.ValidateDCGMSamples(initial))
	for _, name := range families {
		require.Len(t, initial[name].GetMetric(), len(expectedLabels))
	}
	for _, labels := range expectedLabels {
		require.NoError(t, metriccontract.ValidateExactlyOneLabelMatch(initial, families, labels))
	}
	groups := nativeGroupCounts(t, engine)

	for reload := 0; reload < 3; reload++ {
		completed := hotReloadsCompleted(process)
		process.signal(t, syscall.SIGHUP)
		waitForHotReload(t, process, completed)
		retirementDeadline := time.Now().Add(reloadWaitTimeout)
		for nativeGroupCounts(t, engine) != groups {
			require.True(t, time.Now().Before(retirementDeadline), "retired groups must be removed")
			time.Sleep(time.Second)
		}

		// Two advancing observations rule out a single leftover cache value.
		for interval := 0; interval < 2; interval++ {
			after := nativeWatchTimestamps(waitForNativeWatchProgress(t, engine, before))
			before = after
			scrape := scrapeGPUMetrics(t, metricsURL, process)
			require.NoError(t, metriccontract.ValidateDCGMSamples(scrape))
			for _, name := range families {
				require.Len(t, scrape[name].GetMetric(), len(expectedLabels))
			}
			for _, labels := range expectedLabels {
				require.NoError(t, metriccontract.ValidateExactlyOneLabelMatch(scrape, families, labels))
			}
			require.Equal(t, groups, nativeGroupCounts(t, engine))
			t.Logf("reload=%d interval=%d native timestamps=%v groups [entity field]=%v", reload+1, interval+1, after, groups)
		}
	}
}

// waitForNativeWatchProgress polls on the spec goroutine because the native
// reader can fail the test. Fatal assertions must not run in an async callback.
func waitForNativeWatchProgress(t testing.TB, engine privateHostEngine, before map[string]int64) dcgmprobe.CacheCounts {
	t.Helper()
	deadline := time.Now().Add(reloadWaitTimeout)
	for {
		report := engine.cacheCounts(t, 150, 843, 897)
		after := nativeWatchTimestamps(report)
		if len(after) > 0 && len(after) == 3*len(report.Entities) && (len(before) == 0 || watchTimestampsAdvance(before, after)) {
			return report
		}

		require.True(t, time.Now().Before(deadline), "native watches stopped sampling: before=%v after=%v", before, after)
		time.Sleep(time.Second)
	}
}

// startForeignTemperatureWatch keeps a separate native client's temperature
// watch alive until cleanup; its returned cancel stops it early. The exporter
// never requests that field.
func startForeignTemperatureWatch(t testing.TB, engine privateHostEngine) context.CancelFunc {
	t.Helper()
	dcgmi, err := exec.LookPath("dcgmi")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	// #nosec G204 -- dcgmi is resolved from PATH and all arguments belong to this private test.
	cmd := exec.CommandContext(ctx, dcgmi, "dmon", "--host", engine.uri(), "--field-id", "150", "--delay", "1000")
	cmd.Env = hostExporterEnv()
	cmd.Stdout = io.Discard
	var output lockedBuffer
	cmd.Stderr = &output
	cmd.WaitDelay = exporterKillTimeout
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start independent dcgmi client: %v", err)
	}

	t.Cleanup(func() {
		cancel()
		if err := cmd.Wait(); err != nil {
			t.Logf("independent dcgmi client stopped: %v; %s", err, output.String())
		}
		require.NotNil(t, cmd.ProcessState, "independent dcgmi client was not reaped")
	})
	return cancel
}

// nativeGroupCounts reads entity- and field-group counts from the private hostengine without
// installing a watch or updating its samples.
func nativeGroupCounts(t testing.TB, engine privateHostEngine) [2]int {
	t.Helper()
	output, ok := engine.dcgmi(t, "group", "--list", "--json")
	require.True(t, ok, "native group inventory: %s", output)
	var inventory struct {
		Body struct {
			Groups map[string]json.RawMessage `json:"Groups"`
		} `json:"body"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &inventory))
	require.NotEmpty(t, inventory.Body.Groups)

	fields, ok := engine.dcgmi(t, "fieldgroup", "--list")
	require.True(t, ok, "native field-group inventory: %s", fields)
	header := strings.Fields(strings.SplitN(fields, "\n", 2)[0])
	require.GreaterOrEqual(t, len(header), 4, "native field-group count: %s", fields)
	require.Equal(t, "field", header[1])
	require.True(t, strings.HasPrefix(header[2], "group"))
	fieldCount, err := strconv.Atoi(header[0])
	require.NoError(t, err)
	require.Positive(t, fieldCount)
	return [2]int{len(inventory.Body.Groups), fieldCount}
}

// nativeWatchTimestamps retains the latest valid integer observations on GPU
// entities. The paired DCGM ABI uses 'i' and reserves values from INT64_BLANK upward.
func nativeWatchTimestamps(report dcgmprobe.CacheCounts) map[string]int64 {
	latest := make(map[string]int64)
	for _, sample := range report.History {
		if sample.Entity.Group != 1 || sample.Status != 0 || sample.FieldType != 'i' ||
			sample.Value < 0 || sample.Value >= 0x7ffffffffffffff0 || sample.TimestampUsec <= 0 {
			continue
		}

		key := fmt.Sprintf("%d:%d", sample.Entity.ID, sample.FieldID)
		latest[key] = max(latest[key], sample.TimestampUsec)
	}
	return latest
}

// watchTimestampsAdvance requires every previously observed field to have a
// strictly newer native sample; an empty baseline cannot prove progress.
func watchTimestampsAdvance(before, after map[string]int64) bool {
	if len(before) == 0 {
		return false
	}
	for field, timestamp := range before {
		if after[field] <= timestamp {
			return false
		}
	}
	return true
}

// TestWatchTimestampsAdvance rejects cached, missing and empty observations.
func TestWatchTimestampsAdvance(t *testing.T) {
	before := map[string]int64{"0:150": 10, "0:843": 20, "0:897": 30}
	for _, after := range []map[string]int64{nil, before, {"0:150": 11, "0:843": 21}, {"0:150": 10, "0:843": 21, "0:897": 31}} {
		require.False(t, watchTimestampsAdvance(before, after))
	}
	require.False(t, watchTimestampsAdvance(nil, before))
	require.True(t, watchTimestampsAdvance(before, map[string]int64{"0:150": 11, "0:843": 21, "0:897": 31}))
}

// TestNativeWatchTimestampsRejectsInvalidSamples prevents newer errors, blanks
// and other entities from appearing to advance valid GPU samples.
func TestNativeWatchTimestampsRejectsInvalidSamples(t *testing.T) {
	valid := dcgmprobe.HistorySample{Entity: dcgmprobe.Entity{Group: 1}, FieldID: 150, FieldType: 'i', TimestampUsec: 10, Value: 42}
	report := dcgmprobe.CacheCounts{History: []dcgmprobe.HistorySample{valid}}
	for _, change := range []func(*dcgmprobe.HistorySample){
		func(s *dcgmprobe.HistorySample) { s.Status = 1 },
		func(s *dcgmprobe.HistorySample) { s.FieldType = 'd' },
		func(s *dcgmprobe.HistorySample) { s.Entity.Group = 4 },
		func(s *dcgmprobe.HistorySample) { s.Value = 0x7ffffffffffffff0 },
		func(s *dcgmprobe.HistorySample) { s.Value = -1 },
		func(s *dcgmprobe.HistorySample) { s.TimestampUsec = 0 },
	} {
		sample := valid
		sample.TimestampUsec = 20
		change(&sample)
		report.History = append(report.History, sample)
	}
	otherGPU := valid
	otherGPU.Entity.ID = 1
	otherGPU.TimestampUsec = 20
	report.History = append(report.History, otherGPU)
	require.Equal(t, map[string]int64{"0:150": 10, "1:150": 20}, nativeWatchTimestamps(report))
}
