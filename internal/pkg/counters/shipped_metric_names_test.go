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

package counters

import (
	"fmt"
	stdos "os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/require"
)

// deprecatedFieldsWithOwnID lists fields that dcgm_fields.h marks as deprecated
// but that keep their own field ID, so dcgm.IsLegacyField does not report
// them. Shipped files must use the replacement names instead. The list follows
// the DCGM 4.8 header's @deprecated comments; per-link families are in
// deprecatedPerLinkFields.
var deprecatedFieldsWithOwnID = []string{
	"DCGM_FI_DEV_BAR1_TOTAL",
	"DCGM_FI_DEV_BAR1_USED",
	"DCGM_FI_DEV_BAR1_FREE",
	"DCGM_FI_DEV_SM_CLOCK",
	"DCGM_FI_DEV_MEM_CLOCK",
	"DCGM_FI_DEV_VIDEO_CLOCK",
	"DCGM_FI_DEV_APP_SM_CLOCK",
	"DCGM_FI_DEV_APP_MEM_CLOCK",
	"DCGM_FI_DEV_MAX_SM_CLOCK",
	"DCGM_FI_DEV_MAX_MEM_CLOCK",
	"DCGM_FI_DEV_MAX_VIDEO_CLOCK",
	"DCGM_FI_DEV_TOTAL_ENERGY_CONSUMPTION",
	"DCGM_FI_DEV_FAN_SPEED",
	"DCGM_FI_DEV_PCIE_TX_THROUGHPUT",
	"DCGM_FI_DEV_PCIE_RX_THROUGHPUT",
	"DCGM_FI_DEV_MEM_COPY_UTIL",
	"DCGM_FI_DEV_ENC_UTIL",
	"DCGM_FI_DEV_DEC_UTIL",
	"DCGM_FI_DEV_POWER_VIOLATION",
	"DCGM_FI_DEV_THERMAL_VIOLATION",
	"DCGM_FI_DEV_SYNC_BOOST_VIOLATION",
	"DCGM_FI_DEV_BOARD_LIMIT_VIOLATION",
	"DCGM_FI_DEV_LOW_UTIL_VIOLATION",
	"DCGM_FI_DEV_RELIABILITY_VIOLATION",
	"DCGM_FI_DEV_TOTAL_APP_CLOCKS_VIOLATION",
	"DCGM_FI_DEV_TOTAL_BASE_CLOCKS_VIOLATION",
	"DCGM_FI_DEV_FB_TOTAL",
	"DCGM_FI_DEV_FB_FREE",
	"DCGM_FI_DEV_FB_USED",
	"DCGM_FI_DEV_FB_RESERVED",
	"DCGM_FI_DEV_C2C_MAX_BANDWIDTH",
	"DCGM_FI_DEV_NVLINK_THROUGHPUT_TOTAL",
	"DCGM_FI_DEV_VGPU_MEMORY_USAGE",
	"DCGM_FI_DEV_NVLINK_PPCNT_RECOVERY_TIME_BETWEEN_LAST_TWO",
	"DCGM_FI_DEV_NVSWITCH_VOLTAGE_MVOLT",
	"DCGM_FI_DEV_NVSWITCH_CURRENT_IDDQ",
	"DCGM_FI_DEV_NVSWITCH_CURRENT_IDDQ_REV",
	"DCGM_FI_DEV_NVSWITCH_CURRENT_IDDQ_DVDD",
	"DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX",
	"DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX",
	"DCGM_FI_DEV_NVLINK_TX_THROUGHPUT_TOTAL",
	"DCGM_FI_DEV_NVSWITCH_THROUGHPUT_TX",
	"DCGM_FI_DEV_NVSWITCH_THROUGHPUT_RX",
	"DCGM_FI_DEV_NVLINK_RX_THROUGHPUT_TOTAL",
	"DCGM_FI_PROF_HOSTMEM_CACHE_HIT",
	"DCGM_FI_PROF_HOSTMEM_CACHE_MISS",
	"DCGM_FI_PROF_PEERMEM_CACHE_HIT",
	"DCGM_FI_PROF_PEERMEM_CACHE_MISS",
	"DCGM_FI_DEV_CPU_CLOCK_CURRENT",
	"DCGM_FI_DEV_CONNECTX_ACTIVE_PCIE_LINK_SPEED",
	"DCGM_FI_DEV_CONNECTX_EXPECT_PCIE_LINK_SPEED",
	"DCGM_FI_DEV_CLOCKS_EVENT_REASON_SW_POWER_CAP_NS",
	"DCGM_FI_DEV_CLOCKS_EVENT_REASON_SYNC_BOOST_NS",
	"DCGM_FI_DEV_CLOCKS_EVENT_REASON_SW_THERM_SLOWDOWN_NS",
	"DCGM_FI_DEV_CLOCKS_EVENT_REASON_HW_THERM_SLOWDOWN_NS",
	"DCGM_FI_DEV_CLOCKS_EVENT_REASON_HW_POWER_BRAKE_SLOWDOWN_NS",
	"DCGM_FI_DEV_PWR_SMOOTHING_MAX_PERCENT_TMP_FLOOR_SETTING",
	"DCGM_FI_DEV_PWR_SMOOTHING_MIN_PERCENT_TMP_FLOOR_SETTING",
	"DCGM_FI_DEV_PWR_SMOOTHING_HW_CIRCUITRY_PERCENT_LIFETIME_REMAINING",
	"DCGM_FI_DEV_PWR_SMOOTHING_PROFILE_PERCENT_TMP_FLOOR",
	"DCGM_FI_DEV_PWR_SMOOTHING_PROFILE_RAMP_DOWN_HYST_VAL",
	"DCGM_FI_DEV_PWR_SMOOTHING_ADMIN_OVERRIDE_PERCENT_TMP_FLOOR",
	"DCGM_FI_DEV_PWR_SMOOTHING_ADMIN_OVERRIDE_RAMP_DOWN_HYST_VAL",
	"DCGM_FI_DEV_NVLINK_THROUGHPUT_PER_LINK",
	"DCGM_FI_DEV_NVLINK_TX_THROUGHPUT_PER_LINK",
	"DCGM_FI_DEV_NVLINK_RX_THROUGHPUT_PER_LINK",
	"DCGM_FI_SYSTEM_GPU_SYNC_BOOST",
	"DCGM_FI_PROF_NVLINK_TX_BYTES_PER_LINK",
	"DCGM_FI_PROF_NVLINK_RX_BYTES_PER_LINK",
}

// deprecatedPerLinkFields returns the deprecated per-link NVLink field names
// that only differ by link number.
func deprecatedPerLinkFields() []string {
	var names []string
	for link := 0; link <= 17; link++ {
		names = append(names,
			fmt.Sprintf("DCGM_FI_DEV_NVLINK_THROUGHPUT_L%d", link),
			fmt.Sprintf("DCGM_FI_DEV_NVLINK_TX_THROUGHPUT_L%d", link),
			fmt.Sprintf("DCGM_FI_DEV_NVLINK_RX_THROUGHPUT_L%d", link),
			fmt.Sprintf("DCGM_FI_PROF_NVLINK_L%d_TX_BYTES", link),
			fmt.Sprintf("DCGM_FI_PROF_NVLINK_L%d_RX_BYTES", link),
		)
	}

	return names
}

var shippedFieldNamePattern = regexp.MustCompile(`^#?\s*(DCGM_(?:FI|EXP)_[A-Z0-9_]+)\s*,`)

// shippedFieldNames returns every field name in the file, active or commented.
func shippedFieldNames(t *testing.T, path string) []string {
	t.Helper()

	data, err := stdos.ReadFile(path)
	require.NoError(t, err)

	var names []string
	for _, line := range strings.Split(string(data), "\n") {
		if match := shippedFieldNamePattern.FindStringSubmatch(strings.TrimSpace(line)); match != nil {
			names = append(names, match[1])
		}
	}
	require.NotEmpty(t, names, "%s: no field names found", path)

	return names
}

func TestDeprecatedFieldListIsAccurate(t *testing.T) {
	names := append(append([]string{}, deprecatedFieldsWithOwnID...), deprecatedPerLinkFields()...)
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			_, known := dcgm.GetFieldID(name)
			require.True(t, known, "%s is not a go-dcgm field; remove it from the deprecated list", name)
			require.False(t, dcgm.IsLegacyField(name),
				"%s is a legacy alias already rejected by IsLegacyField; remove it from the deprecated list", name)
		})
	}
}

// shippedFieldNameProblem returns why a shipped file must not use name, or an
// empty string when the name is allowed. Exporter-owned names are always
// allowed; DCGM names must be current, neither legacy nor deprecated.
func shippedFieldNameProblem(name string, deprecated map[string]bool) string {
	switch {
	case strings.HasPrefix(name, "DCGM_EXP_"):
		return ""
	case dcgm.IsLegacyField(name):
		return "legacy field name " + name
	case deprecated[name]:
		return "deprecated field name " + name
	}

	if _, known := dcgm.GetFieldID(name); !known {
		return name + ", which go-dcgm does not know"
	}

	return ""
}

// deprecatedFieldSet returns every deprecated name that keeps its own field ID.
func deprecatedFieldSet() map[string]bool {
	deprecated := make(map[string]bool)
	for _, name := range deprecatedFieldsWithOwnID {
		deprecated[name] = true
	}
	for _, name := range deprecatedPerLinkFields() {
		deprecated[name] = true
	}

	return deprecated
}

// TestShippedProfilesUseOnlyCurrentFieldNames checks that the default profiles
// use only current DCGM field names or exporter-owned names.
func TestShippedProfilesUseOnlyCurrentFieldNames(t *testing.T) {
	deprecated := deprecatedFieldSet()

	for _, source := range []string{"etc/default-counters.csv", "etc/dcp-metrics-included.csv"} {
		t.Run(source, func(t *testing.T) {
			path := filepath.Join(repoRootFromThisTest(t), source)
			for _, name := range shippedFieldNames(t, path) {
				if problem := shippedFieldNameProblem(name, deprecated); problem != "" {
					t.Errorf("%s uses %s", source, problem)
				}
			}
		})
	}
}

// helmFieldNamePattern matches a DCGM or exporter field name anywhere in a
// line, but not a prefix followed by a wildcard such as DCGM_FI_PROF_*.
var helmFieldNamePattern = regexp.MustCompile(`\b(DCGM_(?:FI|EXP)_[A-Z0-9_]+)\b(?:[^*]|$)`)

// TestHelmValuesUseOnlyCurrentFieldNames checks every field name in the Helm
// values, including commented examples, with the same rules.
func TestHelmValuesUseOnlyCurrentFieldNames(t *testing.T) {
	deprecated := deprecatedFieldSet()

	data, err := stdos.ReadFile(filepath.Join(repoRootFromThisTest(t), "deployment/values.yaml"))
	require.NoError(t, err)

	// Commented examples count: users copy them into their own values.
	var names []string
	for _, match := range helmFieldNamePattern.FindAllStringSubmatch(string(data), -1) {
		names = append(names, match[1])
	}
	require.NotEmpty(t, names, "deployment/values.yaml: no field names found")

	for _, name := range names {
		if problem := shippedFieldNameProblem(name, deprecated); problem != "" {
			t.Errorf("deployment/values.yaml uses %s", problem)
		}
	}
}

// TestShippedFieldNameProblem checks which names the shipped-profile rules
// accept and reject.
func TestShippedFieldNameProblem(t *testing.T) {
	deprecated := deprecatedFieldSet()

	tests := []struct {
		name        string
		field       string
		wantProblem bool
	}{
		{name: "current field", field: "DCGM_FI_PROF_PCIE_TX_BYTES_PER_SECOND"},
		{name: "legacy byte name", field: "DCGM_FI_PROF_NVLINK_RX_BYTES", wantProblem: true},
		{name: "exporter-owned name", field: "DCGM_EXP_XID_ERRORS_COUNT"},
		{name: "legacy name not kept", field: "DCGM_FI_PROF_DRAM_ACTIVE", wantProblem: true},
		{name: "deprecated name with own ID", field: "DCGM_FI_DEV_FB_USED", wantProblem: true},
		{name: "unknown name", field: "DCGM_FI_NOT_A_FIELD", wantProblem: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			problem := shippedFieldNameProblem(tt.field, deprecated)
			require.Equal(t, tt.wantProblem, problem != "", "problem: %q", problem)
		})
	}
}

func TestShippedProfilesAreIdentical(t *testing.T) {
	root := repoRootFromThisTest(t)

	defaults, err := stdos.ReadFile(filepath.Join(root, "etc/default-counters.csv"))
	require.NoError(t, err)
	dcp, err := stdos.ReadFile(filepath.Join(root, "etc/dcp-metrics-included.csv"))
	require.NoError(t, err)

	require.Equal(t, string(defaults), string(dcp),
		"etc/dcp-metrics-included.csv must stay byte-identical to etc/default-counters.csv")
}
