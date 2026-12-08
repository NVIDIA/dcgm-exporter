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
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
)

// TestEmptyMetricFileWarnings checks that a metric file with no definitions
// gets one warning that names the file and points at the setting, and that a
// file with definitions or any other source gets none.
func TestEmptyMetricFileWarnings(t *testing.T) {
	const path = "/etc/dcgm-exporter/empty.csv"
	fileOrigin := appconfig.SettingOrigin{Kind: appconfig.OriginFile, Key: "metrics[0].file"}

	tests := []struct {
		name   string
		source appconfig.MetricSource
		set    *counters.CounterSet
		want   bool
	}{
		{
			name:   "file with no definitions",
			source: appconfig.MetricSource{Kind: appconfig.MetricSourceFile, File: path},
			set:    &counters.CounterSet{},
			want:   true,
		},
		{
			name:   "file with a DCGM field",
			source: appconfig.MetricSource{Kind: appconfig.MetricSourceFile, File: path},
			set:    &counters.CounterSet{DCGMCounters: counters.CounterList{{FieldName: "DCGM_FI_DEV_GPU_TEMP"}}},
		},
		{
			name:   "file with only an exporter counter",
			source: appconfig.MetricSource{Kind: appconfig.MetricSourceFile, File: path},
			set:    &counters.CounterSet{ExporterCounters: counters.CounterList{{FieldName: counters.DCGMExpXIDErrorsCount}}},
		},
		{
			name:   "inline source",
			source: appconfig.MetricSource{Kind: appconfig.MetricSourceInline},
			set:    &counters.CounterSet{},
		},
		{
			name:   "ConfigMap source",
			source: appconfig.MetricSource{Kind: appconfig.MetricSourceConfigMap},
			set:    &counters.CounterSet{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := appconfig.DefaultConfig()
			config.MetricSource = tt.source
			r := &appconfig.Resolved{Config: config, Origins: map[string]appconfig.SettingOrigin{"MetricSource": fileOrigin}}

			warnings := EmptyMetricFileWarnings(r, tt.set)
			if !tt.want {
				assert.Empty(t, warnings)

				return
			}

			require.Len(t, warnings, 1)
			assert.Equal(t, path+": the metric file defines no metrics, so the exporter serves none from it", warnings[0].Message)
			assert.Equal(t, []any{slog.String("file", path)}, warnings[0].Attrs)
			assert.Equal(t, fileOrigin, warnings[0].Origin)
		})
	}
}
