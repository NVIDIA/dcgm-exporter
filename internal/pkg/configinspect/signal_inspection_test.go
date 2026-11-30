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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
)

// TestSignalPlanMappings checks selected fields, catalog matches and explicit omissions.
func TestSignalPlanMappings(t *testing.T) {
	for _, tt := range []struct {
		name, field, kind, id string
	}{
		{"DCGM field", "DCGM_FI_DEV_GPU_TEMP", "gauge", "gpu.temperature"},
		{"DCGM alias", "DCGM_FI_DEV_GPU_TEMP_CELSIUS", "gauge", "gpu.temperature"},
		{"OTLP source override", "DCGM_FI_DEV_BOARD_POWER_RAW_WATTS", "gauge", "gpu.power.usage"},
		{"label", "DCGM_FI_DRIVER_VERSION", "label", "gpu.driver.version"},
		{"profiling without hardware filtering", "DCGM_FI_PROF_GR_ENGINE_ACTIVE", "gauge", "gpu.graphics_engine.utilization"},
		{"exporter counter", "DCGM_EXP_XID_ERRORS_COUNT", "gauge", "gpu.xid.observations"},
		{"field outside catalog", "DCGM_FI_DEV_ECC_CURRENT", "gauge", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := resolvedDefaults()
			r.Config.MetricSource = appconfig.MetricSource{Kind: appconfig.MetricSourceInline, Fields: []appconfig.MetricField{
				{Name: tt.field, PrometheusType: tt.kind, Help: "Description"},
			}}
			data, result := explainJSON(t, r)
			require.NoError(t, result.Failure)
			plan := data.SignalPlan
			assert.Equal(t, uint(1), plan.CatalogVersion)
			assert.Equal(t, "not evaluated", plan.HardwareAvailability)
			require.Len(t, plan.Outputs, 1)
			assert.Equal(t, inspectionOutput{Name: "prometheus", Type: "prometheus", Schema: "dcgm/v1", Selected: true}, plan.Outputs[0])
			require.Len(t, plan.Signals, 1, "backing DCGM watches must not become selected output metrics")
			row := plan.Signals[0]
			assert.Equal(t, tt.id, string(row.CatalogID))
			assert.Equal(t, tt.field, row.Source.Name)
			assert.Equal(t, "default", row.MetricsEntry)
			assert.Equal(t, "prometheus", row.Output)
			assert.Empty(t, row.OTLP.Name)
			wantOmission := "not selected for this output"
			if tt.id == "" {
				wantOmission = "no matching catalog signal"
			}
			assert.Equal(t, wantOmission, row.OTLP.Omission)

			text, err := Explain(t.Context(), r, nil, FormatText, true)
			require.NoError(t, err)
			if tt.id == "" {
				assert.Contains(t, string(text.Stdout), "    omitted: no matching catalog signal\n")
			} else {
				assert.NotContains(t, string(text.Stdout), "no matching catalog signal")
			}

			assert.NotContains(t, string(text.Stdout), "not selected for this output")
			if tt.kind == "label" {
				assert.Empty(t, row.Prometheus.Name)
				assert.Equal(t, "label", row.Prometheus.Kind)
				assert.Equal(t, "configured as a label, not a metric", row.Prometheus.Omission)
				assert.Contains(t, string(text.Stdout), "    omitted: configured as a label, not a metric\n")
			} else {
				assert.Equal(t, tt.field, row.Prometheus.Name)
			}
			if tt.name == "exporter counter" {
				assert.Equal(t, "exporter", string(row.Source.Kind))
				assert.Zero(t, row.Source.FieldID)
				assert.Len(t, data.Fields, 2, "the separate watch report must still include the dependency")
			}
		})
	}
}

// TestSignalPlanUsesMetricAndOutputNames preserves user-defined metrics and output names.
func TestSignalPlanUsesMetricAndOutputNames(t *testing.T) {
	r := resolvedFrom(t, `version: 2
metrics:
  - name: default
    fields:
      - {name: DCGM_FI_DEV_GPU_TEMP, prometheus_type: gauge, help: Temperature}
      - {name: DCGM_FI_DEV_POWER_USAGE, prometheus_type: gauge, help: Power}
    overrides:
      - name: default
        match: [DCGM_FI_DEV_GPU_TEMP]
        every: 2s
outputs:
  scrape: {type: prometheus, schema: dcgm/v1}
`)
	data, result := explainJSON(t, r)
	require.NoError(t, result.Failure)
	var rows [][3]string
	for _, row := range data.SignalPlan.Signals {
		rows = append(rows, [3]string{row.Prometheus.Name, row.MetricsEntry, row.Output})
	}
	assert.ElementsMatch(t, [][3]string{
		{"DCGM_FI_DEV_GPU_TEMP", "default", "scrape"},
		{"DCGM_FI_DEV_POWER_USAGE", "default", "scrape"},
	}, rows)
}
