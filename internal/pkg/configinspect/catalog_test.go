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

package configinspect

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCatalogLookupSourceOverrides accepts advertised source fields and their DCGM aliases.
func TestCatalogLookupSourceOverrides(t *testing.T) {
	for _, tt := range []struct {
		key, id string
	}{
		{"DCGM_FI_DEV_BOARD_POWER_RAW_WATTS", "gpu.power.usage"},
		{"DCGM_FI_DEV_POWER_USAGE_INSTANT", "gpu.power.usage"},
		{"DCGM_FI_DEV_NVLINK_THROUGHPUT_BYTES_PER_SECOND", "gpu.nvlink.throughput"},
		{"DCGM_FI_DEV_SM_CLOCK", "gpu.clock.sm"},
		{"DCGM_FI_DEV_MEM_CLOCK", "gpu.clock.memory"},
		{"DCGM_FI_DEV_TOTAL_ENERGY_CONSUMPTION", "gpu.energy.total"},
		{"DCGM_FI_DEV_GPU_UTIL", "gpu.utilization"},
		{"DCGM_FI_DEV_GPU_UTIL_RATIO_V2", "gpu.utilization"},
		{"DCGM_FI_DEV_MEM_COPY_UTIL", "gpu.memory_copy.utilization"},
		{"DCGM_FI_DEV_ENC_UTIL", "gpu.encoder.utilization"},
		{"DCGM_FI_DEV_DEC_UTIL", "gpu.decoder.utilization"},
		{"DCGM_FI_DEV_FB_USED", "gpu.memory.usage"},
		{"DCGM_FI_DEV_FB_FREE", "gpu.memory.free"},
		{"DCGM_FI_DEV_FB_RESERVED", "gpu.memory.reserved"},
	} {
		t.Run(tt.key, func(t *testing.T) {
			result, err := Catalog(t.Context(), "show", tt.key, FormatJSON, false)
			require.NoError(t, err)

			var envelope struct {
				Data struct {
					Entry struct{ ID string }
				}
			}
			require.NoError(t, json.Unmarshal(result.Stdout, &envelope))
			assert.Equal(t, tt.id, envelope.Data.Entry.ID)
		})
	}
}

// TestCatalogLabelsAreNotMetrics checks both catalog commands distinguish label fields from metrics.
func TestCatalogLabelsAreNotMetrics(t *testing.T) {
	for _, tt := range []struct {
		command string
		format  OutputFormat
	}{
		{"show", FormatJSON},
		{"list", FormatJSON},
		{"show", FormatText},
		{"list", FormatText},
	} {
		t.Run(tt.command+"/"+string(tt.format), func(t *testing.T) {
			result, err := Catalog(t.Context(), tt.command, "gpu.driver.version", tt.format, false)
			require.NoError(t, err)
			require.NoError(t, result.Failure)
			require.Empty(t, result.Stderr)

			if tt.format == FormatText {
				text := string(result.Stdout)
				_, text, found := strings.Cut(text, "\nid: gpu.driver.version\n")
				require.True(t, found)
				text, _, _ = strings.Cut(text, "\nid: ")
				assert.Contains(t, text, "prometheus label field: DCGM_FI_DRIVER_VERSION")
				assert.NotContains(t, text, "prometheus omitted:")
				assert.Contains(t, text, "otlp.default/v1alpha1: hw.driver_version")
				return
			}

			type entry struct {
				ID              string
				Prometheus      map[string]string `json:"prometheus_fields"`
				PrometheusKind  string            `json:"prometheus_kind"`
				OTLP, Omissions map[string]string
				Outputs         map[string]map[string]bool `json:"output_support"`
			}
			var envelope struct {
				Data struct {
					Entry   *entry
					Entries []entry
				}
			}
			require.NoError(t, json.Unmarshal(result.Stdout, &envelope))
			entries := envelope.Data.Entries
			if envelope.Data.Entry != nil {
				entries = append(entries, *envelope.Data.Entry)
			}
			byID := map[string]entry{}
			for _, e := range entries {
				byID[e.ID] = e
			}
			require.Contains(t, byID, "gpu.driver.version")
			driver := byID["gpu.driver.version"]
			assert.Equal(t, "DCGM_FI_DRIVER_VERSION", driver.Prometheus["dcgm/v1"])
			assert.Equal(t, "label", driver.PrometheusKind)
			require.Contains(t, driver.Outputs["prometheus"], "dcgm/v1")
			assert.True(t, driver.Outputs["prometheus"]["dcgm/v1"])
			assert.Empty(t, driver.Omissions["dcgm/v1"])
			assert.Equal(t, "hw.driver_version", driver.OTLP["default/v1alpha1"])
			assert.True(t, driver.Outputs["otlp"]["default/v1alpha1"])
		})
	}
}

// TestCatalogSourceFieldIDs omits absent IDs in verbose text for exporter sources.
func TestCatalogSourceFieldIDs(t *testing.T) {
	for _, tt := range []struct{ key, source string }{
		{"gpu.temperature", "source: dcgm DCGM_FI_DEV_GPU_TEMP (field ID 150)"},
		{"gpu.xid.observations", "source: exporter DCGM_EXP_XID_ERRORS_COUNT\n"},
		{"exporter.otlp.log.records.dropped", "source: exporter exporter.otlp.log.records.dropped\n"},
	} {
		t.Run(tt.key, func(t *testing.T) {
			result, err := Catalog(t.Context(), "show", tt.key, FormatText, true)
			require.NoError(t, err)
			assert.Contains(t, string(result.Stdout), tt.source)
			assert.NotContains(t, string(result.Stdout), "field ID 0")
		})
	}
}

// TestCatalogSourceOverrides keeps the base field separate from profile-specific collection fields.
func TestCatalogSourceOverrides(t *testing.T) {
	for _, tt := range []struct {
		id, base, override, otlp string
		fieldID                  int
	}{
		{"gpu.power.usage", "DCGM_FI_DEV_POWER_USAGE", "DCGM_FI_DEV_BOARD_POWER_RAW_WATTS", "hw.power", 157},
		{"gpu.nvlink.throughput", "DCGM_FI_DEV_NVLINK_BANDWIDTH_TOTAL", "DCGM_FI_DEV_NVLINK_THROUGHPUT_BYTES_PER_SECOND", "com.nvidia.gpu.nvlink.throughput", 1648},
		{"gpu.temperature", "DCGM_FI_DEV_GPU_TEMP", "", "hw.temperature", 0},
	} {
		t.Run(tt.id, func(t *testing.T) {
			result, err := Catalog(t.Context(), "show", tt.id, FormatJSON, true)
			require.NoError(t, err)
			var envelope struct {
				Data struct {
					Entry struct {
						Source     struct{ Name string }
						Prometheus map[string]string `json:"prometheus_fields"`
						OTLP       map[string]string
						Overrides  map[string]struct {
							Kind, Name string
							FieldID    int `json:"field_id"`
						} `json:"source_overrides"`
					}
				}
			}
			require.NoError(t, json.Unmarshal(result.Stdout, &envelope))
			entry := envelope.Data.Entry
			assert.Equal(t, tt.base, entry.Source.Name)
			assert.Equal(t, tt.base, entry.Prometheus["dcgm/v1"])
			assert.Equal(t, tt.otlp, entry.OTLP["default/v1alpha1"])
			source := entry.Overrides["default/v1alpha1"]
			assert.Equal(t, tt.override, source.Name)
			assert.Equal(t, tt.fieldID, source.FieldID)

			text, err := Catalog(t.Context(), "show", tt.id, FormatText, true)
			require.NoError(t, err)
			assert.Contains(t, string(text.Stdout), "source: dcgm "+tt.base)
			if tt.override == "" {
				assert.Empty(t, entry.Overrides)
				assert.NotContains(t, string(text.Stdout), "otlp.default/v1alpha1 source:")
				return
			}

			assert.Equal(t, "dcgm", source.Kind)
			assert.Contains(t, string(text.Stdout), fmt.Sprintf("otlp.default/v1alpha1 source: dcgm %s (field ID %d)", tt.override, tt.fieldID))
		})
	}
}

// TestCatalogPrometheusOmissions explains OTLP-only signals without inventing Prometheus names.
func TestCatalogPrometheusOmissions(t *testing.T) {
	for _, tt := range []struct{ id, otlp string }{
		{"exporter.otlp.metric.send.failures", "com.nvidia.dcgm.exporter.otlp.metric.send.failures"},
		{"exporter.otlp.metric.intervals.skipped", "com.nvidia.dcgm.exporter.otlp.metric.intervals.skipped"},
		{"exporter.otlp.log.records.dropped", "com.nvidia.dcgm.exporter.otlp.log.records.dropped"},
	} {
		t.Run(tt.id, func(t *testing.T) {
			result, err := Catalog(t.Context(), "show", tt.id, FormatJSON, false)
			require.NoError(t, err)
			var envelope struct {
				Data struct {
					Entry struct {
						Prometheus      map[string]string `json:"prometheus_fields"`
						OTLP, Omissions map[string]string
						Outputs         map[string]map[string]bool `json:"output_support"`
					}
				}
			}
			require.NoError(t, json.Unmarshal(result.Stdout, &envelope))
			entry := envelope.Data.Entry
			assert.Empty(t, entry.Prometheus)
			assert.False(t, entry.Outputs["prometheus"]["dcgm/v1"])
			assert.Equal(t, "not selectable as a Prometheus metric", entry.Omissions["dcgm/v1"])
			assert.Equal(t, tt.otlp, entry.OTLP["default/v1alpha1"])
			assert.True(t, entry.Outputs["otlp"]["default/v1alpha1"])
		})
	}
}
