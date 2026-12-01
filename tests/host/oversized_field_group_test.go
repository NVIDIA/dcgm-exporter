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

package host

import (
	"fmt"
	"strings"
	"testing"
	"time"

	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

const (
	oversizedFieldGroupLogMessage = "split oversized watch group into physical DCGM field groups"
	oversizedFieldGroupCapacity   = 127
)

// TestHasOversizedFieldGroupLog matches the expected first and second chunk records without accepting wrong sizes.
func TestHasOversizedFieldGroupLog(t *testing.T) {
	totalFields := len(readLatestValueBatchingFields(t))
	const record = `time=2026-07-27T12:00:00Z level=INFO msg="%s" logical_group=batching-1 total_fields=%d ` +
		`chunk_index=%d chunk_count=2 chunk_fields=%d capacity=127`
	secondFields := totalFields - oversizedFieldGroupCapacity
	first := fmt.Sprintf(record, oversizedFieldGroupLogMessage, totalFields, 1, oversizedFieldGroupCapacity)
	second := fmt.Sprintf(record, oversizedFieldGroupLogMessage, totalFields, 2, secondFields)
	output := first + "\n" + second

	require.True(t, hasOversizedFieldGroupLog(output, totalFields, 1, oversizedFieldGroupCapacity))
	require.True(t, hasOversizedFieldGroupLog(output, totalFields, 2, totalFields-oversizedFieldGroupCapacity))
	for _, change := range []struct{ from, to string }{
		{fmt.Sprintf("total_fields=%d", totalFields), "total_fields=131"},
		{"chunk_count=2", "chunk_count=3"},
		{"capacity=127", "capacity=128"},
		{fmt.Sprintf("total_fields=%d", totalFields), fmt.Sprintf("total_fields=%d0", totalFields)},
		{"chunk_index=2", "chunk_index=1"},
		{fmt.Sprintf("chunk_fields=%d", totalFields-oversizedFieldGroupCapacity), "chunk_fields=4"},
		{"logical_group=batching-1", "logical_group=batching-2"},
	} {
		t.Run(change.from, func(t *testing.T) {
			changed := strings.ReplaceAll(second, change.from, change.to)
			require.False(t, hasOversizedFieldGroupLog(changed, totalFields, 2, secondFields))
		})
	}
}

// runOversizedFieldGroup verifies one logical group remains above the physical
// DCGM limit for a selected plain GPU and is split into valid chunks.
func runOversizedFieldGroup(t testing.TB) {
	if testing.Short() {
		t.Skip("skipping test in short mode.")
	}

	totalFields := len(readLatestValueBatchingFields(t))
	require.Greater(t, totalFields, oversizedFieldGroupCapacity)
	require.LessOrEqual(t, totalFields, 2*oversizedFieldGroupCapacity)
	configPath := writeLatestValueBatchingConfig(t, totalFields)
	port := getRandomAvailablePort(t)
	metricsURL := fmt.Sprintf("http://localhost:%d/metrics", port)
	process, _ := startFastExporterAndWait(
		t,
		metricsURL,
		"--config-file", configPath,
		"--address", fmt.Sprintf(":%d", port),
	)

	require.NoError(t, process.running())
	output := process.output.String()
	require.Truef(t, hasOversizedFieldGroupLog(output, totalFields, 1, oversizedFieldGroupCapacity),
		"exporter logs should describe the 127-field first physical group; output:\n%s", output)
	require.Truef(t, hasOversizedFieldGroupLog(output, totalFields, 2, totalFields-oversizedFieldGroupCapacity),
		"exporter logs should describe the %d-field second physical group; output:\n%s", totalFields-oversizedFieldGroupCapacity, output)

	families := waitForMetricFamilies(
		t,
		metricsURL,
		60*time.Second,
		func(families map[string]*io_prometheus_client.MetricFamily) bool {
			return includesAllMetricFamilies(families, latestValueBoundaryFields[:])
		},
		"split physical groups should emit fixture rows 127, 128, and 129",
	)
	for _, name := range latestValueBoundaryFields {
		require.Contains(t, families, name)
	}
	require.NoError(t, process.running())
}

// hasOversizedFieldGroupLog reports whether output contains a complete record for the requested physical chunk.
func hasOversizedFieldGroupLog(output string, totalFields int, chunkIndex int, chunkFields int) bool {
	expected := []string{
		oversizedFieldGroupLogMessage,
		"logical_group=batching-1",
		fmt.Sprintf("total_fields=%d", totalFields),
		fmt.Sprintf("chunk_index=%d", chunkIndex),
		"chunk_count=2",
		fmt.Sprintf("chunk_fields=%d", chunkFields),
		"capacity=127",
	}

	for _, line := range strings.Split(output, "\n") {
		matches := true
		for _, token := range expected {
			if token == oversizedFieldGroupLogMessage {
				if strings.Contains(line, token) {
					continue
				}
			} else if strings.Contains(" "+line+" ", " "+token+" ") {
				continue
			}
			matches = false
			break
		}
		if matches {
			return true
		}
	}
	return false
}
