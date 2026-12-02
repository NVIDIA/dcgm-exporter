/*
 * Copyright (c) 2024, NVIDIA CORPORATION.  All rights reserved.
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

package counters

import (
	"context"
	"fmt"
	stdos "os"
	"path/filepath"
	"testing"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
)

// TestDuplicateDefinitions checks parsed equality, conflicts in both orders and
// validation before topology filtering without changing caller-owned records.
func TestDuplicateDefinitions(t *testing.T) {
	for _, name := range []string{"DCGM_FI_DEV_GPU_TEMP", DCGMExpXIDErrorsCount, "DCGM_FI_PROF_GR_ENGINE_ACTIVE", "DCGM_FI_SYSTEM_GPU_SYNC_BOOST", "DCGM_FI_SYNC_BOOST"} {
		t.Run(name, func(t *testing.T) {
			base := []string{name, "gauge", "private help text"}
			checkDuplicateConflicts(t, base)
			rows := [][]string{base, {" " + name + " ", " gauge ", " private help text "}}
			set, err := ValidateRecords(rows)
			require.NoError(t, err)
			assert.Equal(t, 1, len(set.DCGMCounters)+len(set.ExporterCounters))
			_, err = ExtractCounters(rows, DCPCapabilities{})
			require.NoError(t, err)
			assert.Equal(t, " gauge ", rows[1][1])
		})
	}
}

// checkDuplicateConflicts checks each conflicting attribute in both orders and admission paths.
func checkDuplicateConflicts(t *testing.T, base []string) {
	t.Helper()
	for _, changed := range []struct {
		attr string
		row  []string
	}{
		{"TYPE", []string{base[0], "counter", base[2]}},
		{"HELP", []string{base[0], base[1], "another private help"}},
		{"scalar/label role", []string{base[0], "label", base[2]}},
	} {
		for _, rows := range [][][]string{{base, changed.row}, {changed.row, base}} {
			rows = append(rows, []string{DCGMExpClockEventsTotal, "counter", "clock transitions"})

			for _, runtime := range []bool{false, true} {
				var err error
				if runtime {
					_, err = ExtractCounters(rows, DCPCapabilities{})
				} else {
					_, err = ValidateRecords(rows)
				}
				require.Error(t, err)
				assert.Contains(t, err.Error(), changed.attr)
				assert.Contains(t, err.Error(), "record 1")
				assert.Contains(t, err.Error(), "record 2")
				assert.NotContains(t, err.Error(), base[2])
				assert.NotContains(t, err.Error(), changed.row[2])
			}
		}
	}
}

// TestDuplicateAliases checks native identity resolution preserves requested output names.
func TestDuplicateAliases(t *testing.T) {
	for _, tt := range []struct {
		fieldID dcgm.Short
		names   []string
	}{
		{fieldID: 150, names: []string{"DCGM_FI_DEV_GPU_TEMP", "DCGM_FI_DEV_GPU_TEMP_CELSIUS"}},
		{fieldID: 91, names: []string{"DCGM_FI_SYSTEM_GPU_SYNC_BOOST", "DCGM_FI_SYNC_BOOST"}},
	} {
		t.Run(tt.names[0], func(t *testing.T) {
			for _, name := range tt.names {
				id, ok := dcgm.GetFieldID(name)
				require.True(t, ok)
				require.Equal(t, tt.fieldID, id)
			}
			for _, order := range [][]string{tt.names, {tt.names[1], tt.names[0]}} {
				_, err := ValidateRecords([][]string{{order[0], "gauge", "help"}, {order[1], "gauge", "help"}})
				require.Error(t, err)
				for _, name := range tt.names {
					assert.Contains(t, err.Error(), name)
				}
				assert.Contains(t, err.Error(), fmt.Sprintf("field ID %d", tt.fieldID))
				assert.Contains(t, err.Error(), "output name")
			}
		})
	}
}

// TestDuplicateNamespaces checks exporter counters and their native dependencies stay independent.
func TestDuplicateNamespaces(t *testing.T) {
	set, err := ValidateRecords([][]string{{"DCGM_FI_DEV_XID_ERRORS", "label", "xid"}, {DCGMExpXIDErrorsCount, "gauge", "count"}})
	require.NoError(t, err)
	require.Len(t, set.DCGMCounters, 1)
	require.Len(t, set.ExporterCounters, 1)
}

// TestDuplicateSourceLocations checks source errors identify both declarations without HELP text.
func TestDuplicateSourceLocations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.csv")
	require.NoError(t, stdos.WriteFile(path, []byte("# comment\nDCGM_FI_DEV_GPU_TEMP,gauge,secret one\n\nDCGM_FI_DEV_GPU_TEMP,counter,secret two\n"), 0o600))
	for _, source := range []appconfig.MetricSource{
		{Kind: appconfig.MetricSourceFile, File: path},
		{Kind: appconfig.MetricSourceInline, Fields: []appconfig.MetricField{{Name: "DCGM_FI_DEV_GPU_TEMP", PrometheusType: "gauge", Help: "secret one"}, {Name: "DCGM_FI_DEV_GPU_TEMP", PrometheusType: "counter", Help: "secret two"}}},
	} {
		config := appconfig.DefaultConfig()
		config.MetricSource = source
		_, err := PrepareCounters(context.Background(), config)
		require.Error(t, err)
		if source.Kind == appconfig.MetricSourceFile {
			assert.Contains(t, err.Error(), path)
			assert.Contains(t, err.Error(), "line 2")
			assert.Contains(t, err.Error(), "line 4")
		} else {
			assert.Contains(t, err.Error(), "fields[0]")
			assert.Contains(t, err.Error(), "fields[1]")
		}
		assert.NotContains(t, err.Error(), "secret")
	}
}

// TestEquivalentCSVQuoting checks equality uses parsed fields rather than raw CSV bytes.
func TestEquivalentCSVQuoting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metrics.csv")
	require.NoError(t, stdos.WriteFile(path, []byte("DCGM_FI_DEV_GPU_TEMP,gauge,temperature\n\"DCGM_FI_DEV_GPU_TEMP\",\"gauge\",\"temperature\"\n"), 0o600))
	cfg := appconfig.DefaultConfig()
	cfg.MetricSource = appconfig.MetricSource{Kind: appconfig.MetricSourceFile, File: path}
	set, err := GetCounterSet(context.Background(), cfg, DCPCapabilities{})
	require.NoError(t, err)
	require.Len(t, set.DCGMCounters, 1)
}
