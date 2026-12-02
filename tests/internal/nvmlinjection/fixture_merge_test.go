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

package nvmlinjection

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// testFixtureGPU is one GPU of a test NVML injection fixture.
type testFixtureGPU struct {
	uuid, busID, name string
}

// writeTestFixture writes, in a test directory, an NVML injection fixture
// named name and returns its path. Each GPU gets a Device entry keyed by its
// UUID with Index and MinorNumber set to its position, Name and
// PciInfo.ReturnValue.busId; Global lists the UUIDs in DeviceOrder, their
// number in Count.ReturnValue, and driver in DriverVersion.ReturnValue.
func writeTestFixture(t *testing.T, name, driver string, gpus ...testFixtureGPU) string {
	t.Helper()
	var devices, order strings.Builder
	for i, gpu := range gpus {
		fmt.Fprintf(&devices, `  %s:
    Index:
      FunctionReturn: 0
      ReturnValue: %d
    MinorNumber:
      FunctionReturn: 0
      ReturnValue: %d
    Name:
      FunctionReturn: 0
      ReturnValue: %s
    PciInfo:
      FunctionReturn: 0
      ReturnValue:
        busId: '%s'
`, gpu.uuid, i, i, gpu.name, gpu.busID)
		fmt.Fprintf(&order, "  - %s\n", gpu.uuid)
	}

	contents := fmt.Sprintf("ComputeInstance: {}\nDevice:\n"+`%sGlobal:
  Count:
    FunctionReturn: 0
    ReturnValue: %d
  DeviceOrder:
%s  DriverVersion:
    FunctionReturn: 0
    ReturnValue: '%s'
`, devices.String(), len(gpus), order.String(), driver)
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// fixtureValue is one NVML call result in a fixture.
type fixtureValue[T any] struct {
	ReturnValue T `yaml:"ReturnValue"`
}

// mergedFixture is the part of a merged fixture the tests check.
type mergedFixture struct {
	Device map[string]struct {
		Index       fixtureValue[int]    `yaml:"Index"`
		MinorNumber fixtureValue[int]    `yaml:"MinorNumber"`
		Name        fixtureValue[string] `yaml:"Name"`
	} `yaml:"Device"`
	Global struct {
		Count         fixtureValue[int]    `yaml:"Count"`
		DeviceOrder   []string             `yaml:"DeviceOrder"`
		DriverVersion fixtureValue[string] `yaml:"DriverVersion"`
	} `yaml:"Global"`
}

// TestMergeFixtures checks the merged GPU list, numbering and
// Global values, and the refusal of a repeated UUID or PCI bus ID.
func TestMergeFixtures(t *testing.T) {
	h200a := testFixtureGPU{"GPU-a", "00000000:1B:00.0", "NVIDIA H200"}
	h200b := testFixtureGPU{"GPU-b", "00000000:43:00.0", "NVIDIA H200"}
	t400 := testFixtureGPU{"GPU-c", "00000000:01:00.0", "NVIDIA T400"}
	l4 := testFixtureGPU{"GPU-d", "00000000:02:00.0", "NVIDIA L4"}

	tests := []struct {
		name      string
		base      []testFixtureGPU
		extras    [][]testFixtureGPU
		wantOrder []string
		wantErr   string
	}{
		{
			name:      "one extra GPU",
			base:      []testFixtureGPU{h200a, h200b},
			extras:    [][]testFixtureGPU{{t400}},
			wantOrder: []string{"GPU-a", "GPU-b", "GPU-c"},
		},
		{
			name:      "two extra fixtures",
			base:      []testFixtureGPU{h200a},
			extras:    [][]testFixtureGPU{{t400}, {l4}},
			wantOrder: []string{"GPU-a", "GPU-c", "GPU-d"},
		},
		{
			name:    "repeated UUID",
			base:    []testFixtureGPU{h200a},
			extras:  [][]testFixtureGPU{{{"GPU-a", "00000000:99:00.0", "NVIDIA T400"}}},
			wantErr: "both hold GPU GPU-a",
		},
		{
			name:    "repeated PCI bus ID",
			base:    []testFixtureGPU{h200a},
			extras:  [][]testFixtureGPU{{{"GPU-z", h200a.busID, "NVIDIA T400"}}},
			wantErr: "PCI bus ID 00000000:1B:00.0, which GPU GPU-a already has",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := writeTestFixture(t, "base.yaml", "550.52", tt.base...)
			var extras []string
			for i, gpus := range tt.extras {
				extras = append(extras, writeTestFixture(t, fmt.Sprintf("extra%d.yaml", i), "545.29.06", gpus...))
			}
			out := filepath.Join(t.TempDir(), "merged.yaml")

			err := MergeFixtures(out, base, extras...)

			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("merge error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			checkMergedFixture(t, out, tt.wantOrder)
		})
	}
}

// checkMergedFixture reads the merged fixture at path and fails the test
// unless Global.DeviceOrder equals wantOrder, Global.Count.ReturnValue and the
// number of Device entries equal its length, each GPU's Index and MinorNumber
// equal its position, and Global.DriverVersion is the base fixture's "550.52".
func checkMergedFixture(t *testing.T, path string, wantOrder []string) {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var merged mergedFixture
	if err := yaml.Unmarshal(contents, &merged); err != nil {
		t.Fatal(err)
	}

	if strings.Join(merged.Global.DeviceOrder, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("DeviceOrder = %v, want %v", merged.Global.DeviceOrder, wantOrder)
	}
	if merged.Global.Count.ReturnValue != len(wantOrder) || len(merged.Device) != len(wantOrder) {
		t.Fatalf("Count = %d with %d devices, want %d", merged.Global.Count.ReturnValue, len(merged.Device), len(wantOrder))
	}
	if merged.Global.DriverVersion.ReturnValue != "550.52" {
		t.Fatalf("DriverVersion = %q, want the base fixture's", merged.Global.DriverVersion.ReturnValue)
	}
	for position, uuid := range wantOrder {
		device := merged.Device[uuid]
		if device.Index.ReturnValue != position || device.MinorNumber.ReturnValue != position {
			t.Fatalf("GPU %s Index %d MinorNumber %d, want %d", uuid, device.Index.ReturnValue, device.MinorNumber.ReturnValue, position)
		}
	}
}

// TestMergeFixturesRejectsBadFixtures checks that a Device that is not a
// mapping, a DeviceOrder that is not a list of UUIDs, and two GPUs of the base
// fixture with one PCI bus ID are errors rather than a merge that silently
// drops GPUs.
func TestMergeFixturesRejectsBadFixtures(t *testing.T) {
	gpu := testFixtureGPU{"GPU-a", "00000000:1B:00.0", "NVIDIA H200"}
	valid := writeTestFixture(t, "valid.yaml", "550.52", gpu)

	tests := []struct {
		name     string
		base     string
		contents string
		wantErr  string
	}{
		{
			name:     "null Device in an extra fixture",
			contents: "Device:\nGlobal:\n  Count:\n    ReturnValue: 0\n  DeviceOrder: []\n",
			wantErr:  "Device must be a mapping of GPU UUIDs",
		},
		{
			name:     "null DeviceOrder in an extra fixture",
			contents: "Device: {}\nGlobal:\n  Count:\n    ReturnValue: 0\n  DeviceOrder:\n",
			wantErr:  "Global.DeviceOrder must be a list of GPU UUIDs",
		},
		{
			name:     "scalar DeviceOrder in an extra fixture",
			contents: "Device: {}\nGlobal:\n  Count:\n    ReturnValue: 1\n  DeviceOrder: GPU-c\n",
			wantErr:  "Global.DeviceOrder must be a list of GPU UUIDs",
		},
		{
			name:     "DeviceOrder entry that is not a UUID",
			contents: "Device: {}\nGlobal:\n  Count:\n    ReturnValue: 1\n  DeviceOrder:\n  - {uuid: GPU-c}\n",
			wantErr:  "Global.DeviceOrder entry 0 must be a GPU UUID",
		},
		{
			name: "two base GPUs with one PCI bus ID",
			base: writeTestFixture(t, "shared-bus.yaml", "550.52",
				gpu, testFixtureGPU{"GPU-b", gpu.busID, "NVIDIA H200"}),
			wantErr: "GPUs GPU-a and GPU-b of",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, extras := tt.base, []string(nil)
			if base == "" {
				base = valid
				extra := filepath.Join(t.TempDir(), "extra.yaml")
				if err := os.WriteFile(extra, []byte(tt.contents), 0o600); err != nil {
					t.Fatal(err)
				}
				extras = append(extras, extra)
			}

			err := MergeFixtures(filepath.Join(t.TempDir(), "merged.yaml"), base, extras...)

			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("merge error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}
