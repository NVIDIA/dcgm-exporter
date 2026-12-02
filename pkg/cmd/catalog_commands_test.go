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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
)

// catalogTestSource holds the field identity shared by catalog and config reports.
type catalogTestSource struct {
	Name    string
	FieldID uint16 `json:"field_id"`
}

// catalogTestEntry holds the catalog fields checked against selected metrics.
type catalogTestEntry struct {
	ID              string
	Source          catalogTestSource
	SourceOverrides map[string]catalogTestSource `json:"source_overrides"`
}

// catalogTestSignal holds a selected metric's catalog identity and output status.
type catalogTestSignal struct {
	CatalogID string `json:"catalog_id"`
	Source    catalogTestSource
	OTLP      struct{ Omission string }
}

// TestShippedMetricsCatalogInspection checks catalog lookups and explain against every shipped metric row.
func TestShippedMetricsCatalogInspection(t *testing.T) {
	unsetFlagEnvVars(t, NewApp().Flags)
	shipped, err := os.ReadFile(shippedDefaultConfig)
	require.NoError(t, err)
	metricFile, err := filepath.Abs("../../etc/default-counters.csv")
	require.NoError(t, err)
	config := writeConfigFile(t, strings.Replace(string(shipped), "/etc/dcgm-exporter/default-counters.csv", metricFile, 1))
	records, _, err := counters.ReadCSVFileWithLines(metricFile)
	require.NoError(t, err)
	require.NotEmpty(t, records)

	stdout, stderr, err := inspectionRun(t, "config", "explain", config, "--output", "json")
	require.NoError(t, err)
	require.Empty(t, stderr)
	var report struct {
		Data struct {
			SignalPlan struct{ Signals []catalogTestSignal } `json:"signal_plan"`
		}
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &report))
	require.Len(t, report.Data.SignalPlan.Signals, len(records))

	for i, record := range records {
		t.Run(record[0], func(t *testing.T) {
			row := report.Data.SignalPlan.Signals[i]
			assert.Equal(t, record[0], row.Source.Name)
			fieldID, ok := dcgm.GetFieldID(record[0])
			require.True(t, ok)
			assert.Equal(t, uint16(fieldID), row.Source.FieldID)
			stdout, stderr, err := inspectionRun(t, "catalog", "show", record[0], "--output", "json")

			// Capacity and GPU-level NVLink health/speed metrics are selectable in
			// Prometheus but have no signal in the compiled OTLP default/v1alpha1 profile.
			// Judgement call: Follow DCGM_FI_DEV_FB_CAPACITY_BYTES rather than inventing
			// unapproved OTLP metric names in signalcatalog.
			switch record[0] {
			case "DCGM_FI_DEV_FB_CAPACITY_BYTES",
				"DCGM_FI_DEV_NVLINK_ACTIVE_COUNT",
				"DCGM_FI_DEV_NVLINK_INACTIVE_COUNT",
				"DCGM_FI_DEV_NVLINK_TOTAL_COUNT",
				"DCGM_FI_DEV_NVLINK_LINK_SPEED_BYTES_PER_SECOND":
				require.ErrorContains(t, err, "unknown catalog key")
				assert.Empty(t, stdout)
				assert.Empty(t, row.CatalogID)
				assert.Equal(t, "no matching catalog signal", row.OTLP.Omission)
				return
			}

			require.NoError(t, err)
			require.Empty(t, stderr)
			var catalog struct {
				Data struct{ Entry catalogTestEntry }
			}
			require.NoError(t, json.Unmarshal([]byte(stdout), &catalog))
			require.NotEmpty(t, row.CatalogID)
			assert.Equal(t, catalog.Data.Entry.ID, row.CatalogID)
			sourceIDs := []uint16{catalog.Data.Entry.Source.FieldID}
			for _, source := range catalog.Data.Entry.SourceOverrides {
				sourceIDs = append(sourceIDs, source.FieldID)
			}
			assert.Contains(t, sourceIDs, row.Source.FieldID)
			assert.Equal(t, "not selected for this output", row.OTLP.Omission)
		})
	}
}

// TestCatalogCommands checks lookup keys, output formats and operand exit statuses.
func TestCatalogCommands(t *testing.T) {
	for _, tt := range []struct {
		name       string
		args       []string
		id         string
		wantErr    string
		wantStatus int
	}{
		{name: "list", args: []string{"list", "--output", "json"}},
		{name: "generic ID", args: []string{"show", "gpu.temperature", "--output", "json"}, id: "gpu.temperature"},
		{name: "standard option terminator", args: []string{"show", "--output", "json", "--", "gpu.temperature"}, id: "gpu.temperature"},
		{name: "Prometheus name", args: []string{"show", "DCGM_FI_DEV_GPU_TEMP", "--output", "json"}, id: "gpu.temperature"},
		{name: "Prometheus alias", args: []string{"show", "DCGM_FI_DEV_GPU_TEMP_CELSIUS", "--output", "json"}, id: "gpu.temperature"},
		{name: "OTLP name", args: []string{"show", "com.nvidia.gpu.sm.clock", "--output", "json"}, id: "gpu.clock.sm"},
		{name: "omitted profile", args: []string{"show", "gpu.vgpu.license.status", "--output", "json"}, id: "gpu.vgpu.license.status"},
		{name: "unknown key", args: []string{"show", "unknown"}, wantErr: "unknown catalog key", wantStatus: 1},
		{name: "ambiguous output name", args: []string{"show", "hw.temperature"}, wantErr: "multiple signals", wantStatus: 1},
		{name: "empty key", args: []string{"show", ""}, wantErr: "invalid catalog key", wantStatus: 2},
		{name: "dash key", args: []string{"show", "-"}, wantErr: "invalid catalog key", wantStatus: 2},
		{name: "empty key after terminator", args: []string{"show", "--", ""}, wantErr: "invalid catalog key", wantStatus: 2},
		{name: "dash key after terminator", args: []string{"show", "--", "-"}, wantErr: "invalid catalog key", wantStatus: 2},
		{name: "missing key", args: []string{"show"}, wantErr: "requires exactly one key", wantStatus: 2},
		{name: "unknown command", args: []string{"unknown"}, wantErr: "unknown catalog command", wantStatus: 2},
		{name: "dash-prefixed key after terminator", args: []string{"show", "--", "-x"}, wantErr: "unknown catalog key", wantStatus: 1},
		{name: "dash key with extra operands after terminator", args: []string{"show", "--", "-x", "--output", "json"}, wantErr: "extra operands", wantStatus: 2},
		{name: "known key with extra operands after terminator", args: []string{"show", "--", "gpu.temperature", "--output", "json"}, wantErr: "extra operands", wantStatus: 2},
		{name: "verbose after terminator", args: []string{"show", "--", "gpu.temperature", "--verbose"}, wantErr: "extra operands", wantStatus: 2},
		{name: "terminator after key", args: []string{"show", "gpu.temperature", "--", "--verbose"}, wantErr: "extra operands", wantStatus: 2},
		{name: "list operand after terminator", args: []string{"list", "--", "--x"}, wantErr: "extra operands", wantStatus: 2},
		{name: "extra key", args: []string{"show", "gpu.temperature", "gpu.clock.sm"}, wantErr: "extra operands", wantStatus: 2},
		{name: "extra list operand", args: []string{"list", "gpu.temperature"}, wantErr: "extra operands", wantStatus: 2},
		{name: "duplicate list output", args: []string{"list", "--output", "json", "--output", "text"}, wantErr: "duplicate --output", wantStatus: 2},
		{name: "duplicate show output", args: []string{"show", "--output", "json", "gpu.temperature", "--output", "text"}, wantErr: "duplicate --output", wantStatus: 2},
		{name: "invalid output", args: []string{"list", "--output", "yaml"}, wantErr: "invalid --output", wantStatus: 2},
		{
			name: "config file on group", args: []string{"--config-file", "metrics.yaml"},
			wantErr: "unknown option --config-file", wantStatus: 2,
		},
		{
			name: "config file on list", args: []string{"list", "--config-file", "metrics.yaml"},
			wantErr: "unknown option --config-file", wantStatus: 2,
		},
		{
			name: "config file before key", args: []string{"show", "--config-file", "metrics.yaml", "gpu.temperature"},
			wantErr: "unknown option --config-file", wantStatus: 2,
		},
		{
			name: "config file after key", args: []string{"show", "gpu.temperature", "--config-file", "metrics.yaml"},
			wantErr: "unknown option --config-file", wantStatus: 2,
		},
		{name: "help", args: []string{"show", "--help"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			unsetFlagEnvVars(t, NewApp("test").Flags)
			stdout, _, err := inspectionRun(t, append([]string{"catalog"}, tt.args...)...)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Empty(t, stdout)
				assert.Equal(t, tt.wantStatus, ExitStatus(err))
				return
			}
			require.NoError(t, err)
			if tt.name == "help" {
				assert.Contains(t, stdout, "catalog show")
				return
			}
			checkCatalogJSON(t, stdout, tt.name, tt.id)
		})
	}
}

// checkCatalogJSON verifies the public JSON envelope independently of the report types.
func checkCatalogJSON(t *testing.T, stdout, name, id string) {
	t.Helper()
	var envelope struct {
		FormatVersion int    `json:"format_version"`
		Command       string `json:"command"`
		Data          struct {
			Entry struct {
				ID         string                     `json:"id"`
				Prometheus map[string]string          `json:"prometheus_fields"`
				OTLP       map[string]string          `json:"otlp"`
				Omissions  map[string]string          `json:"omissions"`
				Outputs    map[string]map[string]bool `json:"output_support"`
			} `json:"entry"`
			Entries []struct {
				ID string `json:"id"`
			} `json:"entries"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &envelope))
	assert.Equal(t, 1, envelope.FormatVersion)
	if name == "list" {
		assert.Equal(t, "catalog.list", envelope.Command)
		require.NotEmpty(t, envelope.Data.Entries)
		var ids []string
		for _, entry := range envelope.Data.Entries {
			ids = append(ids, entry.ID)
		}
		assert.True(t, slices.IsSorted(ids))
		assert.Contains(t, ids, "gpu.temperature")
		return
	}
	assert.Equal(t, "catalog.show", envelope.Command)
	assert.Equal(t, id, envelope.Data.Entry.ID)
	if id == "gpu.temperature" {
		assert.Equal(t, "DCGM_FI_DEV_GPU_TEMP", envelope.Data.Entry.Prometheus["dcgm/v1"])
		assert.Equal(t, "hw.temperature", envelope.Data.Entry.OTLP["default/v1alpha1"])
		assert.True(t, envelope.Data.Entry.Outputs["prometheus"]["dcgm/v1"])
		assert.True(t, envelope.Data.Entry.Outputs["otlp"]["default/v1alpha1"])
	}
	if name == "omitted profile" {
		assert.Empty(t, envelope.Data.Entry.OTLP["default/v1alpha1"])
		assert.False(t, envelope.Data.Entry.Outputs["otlp"]["default/v1alpha1"])
		assert.Equal(t, "field 526 entity scope is unresolved for default/v1alpha1", envelope.Data.Entry.Omissions["default/v1alpha1"])
	}
}

// TestCatalogCancellation checks cancellation independently of exporter environment settings.
func TestCatalogCancellation(t *testing.T) {
	unsetFlagEnvVars(t, NewApp().Flags)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	app := NewApp()
	require.ErrorIs(t, app.RunContext(ctx, []string{"dcgm-exporter", "catalog", "list"}), context.Canceled)
}

// TestCatalogIgnoresExporterEnvironment keeps compiled lookups usable with invalid startup settings.
func TestCatalogIgnoresExporterEnvironment(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{name: "list", args: []string{"catalog", "list"}, want: "gpu.temperature"},
		{name: "show", args: []string{"catalog", "show", "gpu.temperature"}, want: "DCGM_FI_DEV_GPU_TEMP"},
		{name: "group help", args: []string{"catalog"}, want: "USAGE"},
		{name: "leaf help", args: []string{"catalog", "show", "--help"}, want: "USAGE"},
		{name: "help topic", args: []string{"help", "catalog", "show"}, want: "catalog show"},
		{name: "help alias", args: []string{"h", "catalog"}, want: "USAGE"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			unsetFlagEnvVars(t, NewApp().Flags)
			t.Setenv("DCGM_EXPORTER_INTERVAL", "abc")
			stdout, stderr, err := inspectionRun(t, tt.args...)
			require.NoError(t, err)
			assert.Empty(t, stderr)
			assert.Contains(t, stdout, tt.want)
		})
	}
}

// TestCatalogIgnoresConfigDelimiterState checks reuse after config's exporter-option tail.
func TestCatalogIgnoresConfigDelimiterState(t *testing.T) {
	unsetFlagEnvVars(t, NewApp().Flags)
	app := NewApp()
	app.Writer, app.ErrWriter = io.Discard, io.Discard
	require.NoError(t, app.Run([]string{"dcgm-exporter", "config", "show", "--", "--collect-interval", "1000"}))

	var stdout bytes.Buffer
	app.Writer = &stdout
	require.NoError(t, app.Run([]string{"dcgm-exporter", "catalog", "show", "gpu.temperature"}))
	assert.Contains(t, stdout.String(), "id: gpu.temperature")
}
