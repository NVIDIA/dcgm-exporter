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

package metriccontract

import (
	"strings"
	"testing"
)

// TestTopologyRecovery checks entity, family, attribution and duplicate-series differences.
func TestTopologyRecovery(t *testing.T) {
	baseline := "# TYPE DCGM_FI_TEST gauge\nDCGM_FI_TEST{UUID=\"GPU-a\",gpu=\"0\",dra_claim_name=\"claim-a\",pod=\"work\"} 2\n"
	want, err := SnapshotTopology([]byte(baseline))
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, text string
		ok         bool
	}{
		{"new value", strings.ReplaceAll(baseline, " 2", " 9"), true},
		{"label order", "# TYPE DCGM_FI_TEST gauge\nDCGM_FI_TEST{pod=\"work\",dra_claim_name=\"claim-a\",gpu=\"0\",UUID=\"GPU-a\"} 2\n", true},
		{"unrelated process sample", baseline + "go_goroutines 30\n", true},
		{"empty 200", "", false},
		{"wrong GPU", strings.ReplaceAll(baseline, "GPU-a", "GPU-b"), false},
		{"missing DRA label", strings.ReplaceAll(baseline, ",dra_claim_name=\"claim-a\"", ""), false},
		{"stale claim", strings.ReplaceAll(baseline, "claim-a", "claim-old"), false},
		{"lost family", "DCGM_FI_OTHER 1\n", false},
		{"extra family", baseline + "DCGM_FI_OTHER 1\n", false},
		{"duplicate series", baseline + strings.SplitN(baseline, "\n", 2)[1], false},
		{"extra GPU", baseline + "DCGM_FI_TEST{UUID=\"GPU-b\"} 2\n", false},
		{"wrong type", strings.ReplaceAll(baseline, "gauge", "counter"), false},
		{"missing series", "# TYPE DCGM_FI_TEST gauge\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := CompareTopology(want, []byte(tt.text))
			if (err == nil) != tt.ok {
				t.Fatalf("CompareTopology() = %v, want success %v", err, tt.ok)
			}
			if !tt.ok && err != nil && strings.Contains(tt.text, "DCGM_FI_TEST{") && !strings.Contains(err.Error(), "DCGM_FI_") {
				t.Fatalf("difference lacks family identity: %v", err)
			}
		})
	}
}

// TestTopologyRecoveryAcrossGPUAndMIGEntities catches partial recovery while each family still exists.
func TestTopologyRecoveryAcrossGPUAndMIGEntities(t *testing.T) {
	// Reuse the MIG scrape identities used by the other metric contracts.
	const wholeGPUProfiling = `DCGM_FI_PROF_PCIE_TX_BYTES{gpu="0",UUID="GPU-0"} 352000`
	baseline := strings.Join([]string{
		wholeGPUPower, migGPUPower, instance1Power, instance2Power,
		wholeGPUFB, migGPUFB, instance1FB, instance2FB,
		wholeGPUProfiling, migGPUPCIeTX, instance1PCIeTX,
	}, "\n") + "\n"
	want, err := SnapshotTopology([]byte(baseline))
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name    string
		remove  string
		replace string
		family  string
		labels  []string
	}{
		{name: "complete multi-GPU and MIG topology"},
		{name: "missing second GPU ordinary series", remove: migGPUPower, family: "DCGM_FI_DEV_BOARD_POWER_WATTS", labels: []string{`UUID="GPU-1"`, `gpu="1"`}},
		{name: "profiling missing only on second GPU", remove: migGPUPCIeTX, family: "DCGM_FI_PROF_PCIE_TX_BYTES", labels: []string{`UUID="GPU-1"`, `gpu="1"`}},
		{name: "missing GPU instance series", remove: instance2Power, family: "DCGM_FI_DEV_BOARD_POWER_WATTS", labels: []string{`UUID="GPU-1"`, `GPU_I_ID="2"`}},
		{name: "missing compute instance series", remove: instance2FB, family: "DCGM_FI_DEV_FB_USED_BYTES", labels: []string{`UUID="GPU-1"`, `GPU_I_ID="2"`, `GPU_CI_ID="0"`}},
		{name: "stale GPU instance identity", remove: instance2Power, replace: strings.Replace(instance2Power, `GPU_I_ID="2"`, `GPU_I_ID="9"`, 1), family: "DCGM_FI_DEV_BOARD_POWER_WATTS", labels: []string{`UUID="GPU-1"`, `GPU_I_ID="2"`, `GPU_I_ID="9"`}},
		{name: "stale compute instance identity", remove: instance2FB, replace: strings.Replace(instance2FB, `GPU_CI_ID="0"`, `GPU_CI_ID="5"`, 1), family: "DCGM_FI_DEV_FB_USED_BYTES", labels: []string{`UUID="GPU-1"`, `GPU_I_ID="2"`, `GPU_CI_ID="0"`, `GPU_CI_ID="5"`}},
		{name: "missing GPU instance label", remove: instance1Power, replace: strings.Replace(instance1Power, `,GPU_I_ID="1"`, "", 1), family: "DCGM_FI_DEV_BOARD_POWER_WATTS", labels: []string{`UUID="GPU-1"`, `GPU_I_ID="1"`}},
		{name: "missing compute instance label", remove: instance1FB, replace: strings.Replace(instance1FB, `,GPU_CI_ID="0"`, "", 1), family: "DCGM_FI_DEV_FB_USED_BYTES", labels: []string{`UUID="GPU-1"`, `GPU_I_ID="1"`, `GPU_CI_ID="0"`}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			metrics := baseline
			if tt.remove != "" {
				replacement := ""
				if tt.replace != "" {
					replacement = tt.replace + "\n"
				}
				metrics = strings.Replace(metrics, tt.remove+"\n", replacement, 1)
			}

			assertPartialTopologyRecovery(t, want, metrics, tt.family, tt.labels)
		})
	}
}

// assertPartialTopologyRecovery verifies recovery or a detailed entity-level rejection while the family remains.
func assertPartialTopologyRecovery(t *testing.T, want TopologySnapshot, metrics, family string, labels []string) {
	t.Helper()

	err := CompareTopology(want, []byte(metrics))
	if family == "" {
		if err != nil {
			t.Fatal(err)
		}
		return
	}

	// The failure must describe a missing entity, not merely a missing family.
	families, parseErr := ParseText([]byte(metrics))
	if parseErr != nil || families[family] == nil || len(families[family].GetMetric()) == 0 {
		t.Fatalf("fixture lost the whole family %s: %v", family, parseErr)
	}

	if err == nil {
		t.Fatal("partial GPU/MIG topology was accepted")
	}

	for _, detail := range append([]string{family}, labels...) {
		if !strings.Contains(err.Error(), detail) {
			t.Fatalf("topology difference %q does not name %q", err, detail)
		}
	}
}
