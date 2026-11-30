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

package k8s

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/NVIDIA/dcgm-exporter/tests/internal/dcgmprobe"
	"github.com/NVIDIA/dcgm-exporter/tests/internal/metriccontract"
)

const restartEnergyFieldID = 1611 // DCGM_FI_DEV_GPU_ENERGY_JOULES_TOTAL

// dcgmInt64FieldType is the DCGM_FT_INT64 character code in native cache reports.
const dcgmInt64FieldType = uint('i')

// restartEnergySamples retains one energy value per native identity, allowing equal pod-attributed copies.
func restartEnergySamples(metrics []byte) (map[string]float64, error) {
	families, err := metriccontract.ParseText(metrics)
	if err != nil {
		return nil, err
	}

	family := families["DCGM_FI_DEV_GPU_ENERGY_JOULES_TOTAL"]
	if family == nil || len(family.GetMetric()) == 0 {
		return nil, fmt.Errorf("energy metric family is missing or empty")
	}

	samples := make(map[string]float64, len(family.GetMetric()))
	series := make(map[string]bool, len(family.GetMetric()))
	for _, sample := range family.GetMetric() {
		labels, seriesKey, err := restartEnergySeries(sample)
		if err != nil {
			return nil, err
		}
		if series[seriesKey] {
			return nil, fmt.Errorf("duplicate energy series %s", seriesKey)
		}
		series[seriesKey] = true

		key := restartEnergyIdentity(labels)
		value := sample.GetCounter().GetValue()
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value >= 1<<53 {
			return nil, fmt.Errorf("energy sample %s is invalid or exceeds exact integer precision", key)
		}
		if previous, exists := samples[key]; exists && previous != value {
			return nil, fmt.Errorf("conflicting energy values for %s: %g and %g", key, previous, value)
		}
		samples[key] = value
	}

	return samples, nil
}

// restartEnergyIdentity names the GPU and optional GPU instance in native labels.
func restartEnergyIdentity(labels map[string]string) string {
	return fmt.Sprintf("gpu=%s UUID=%s GPU_I_ID=%s", labels["gpu"], labels["UUID"], labels["GPU_I_ID"])
}

// recoveryEnergyInventoryError requires every native GPU and GPU instance in the baseline energy family.
func recoveryEnergyInventoryError(samples map[string]float64, report dcgmprobe.CacheCounts) error {
	if report.Version != dcgmprobe.CurrentCacheCountsVersion || len(report.EntityLabels) == 0 {
		return fmt.Errorf("native GPU inventory is missing or invalid")
	}

	for _, entity := range slices.Sorted(maps.Keys(report.EntityLabels)) {
		identity := restartEnergyIdentity(report.EntityLabels[entity])
		if _, found := samples[identity]; !found {
			return fmt.Errorf("baseline is missing native energy identity %s", identity)
		}
	}

	if len(samples) != len(report.EntityLabels) {
		return fmt.Errorf("baseline has %d energy identities, want %d native identities", len(samples), len(report.EntityLabels))
	}

	return nil
}

// energyFreshnessError matches each advanced energy value to native history newer than boundary.
func energyFreshnessError(metrics []byte, baseline map[string]float64, report dcgmprobe.CacheCounts, boundary time.Time) error {
	if report.Version != dcgmprobe.CurrentCacheCountsVersion {
		return fmt.Errorf("cache report version %d, want %d", report.Version, dcgmprobe.CurrentCacheCountsVersion)
	}
	samples, err := restartEnergySamples(metrics)
	if err != nil {
		return err
	}
	if len(samples) != len(baseline) {
		return fmt.Errorf("energy identity count changed from %d to %d", len(baseline), len(samples))
	}
	for identity, value := range samples {
		previous, exists := baseline[identity]
		if !exists {
			return fmt.Errorf("energy sample %s = %g has no baseline counterpart", identity, value)
		}

		if value <= previous {
			return fmt.Errorf("energy sample %s = %g has not advanced from baseline %g", identity, value, previous)
		}

		matched := slices.ContainsFunc(report.History, func(native dcgmprobe.HistorySample) bool {
			entityKey := strconv.FormatUint(uint64(native.Entity.Group), 10) + ":" + strconv.FormatUint(uint64(native.Entity.ID), 10)
			labels := report.EntityLabels[entityKey]
			return native.FieldID == restartEnergyFieldID && native.FieldType == dcgmInt64FieldType && native.Status == 0 &&
				native.TimestampUsec > boundary.UnixMicro() && native.Value >= 0 && native.Value < 1<<53 &&
				restartEnergyIdentity(labels) == identity && float64(native.Value) == value
		})
		if !matched {
			return fmt.Errorf("energy sample %s = %g has no matching native observation newer than %s", identity, value, boundary.UTC().Format(time.RFC3339Nano))
		}
	}
	return nil
}

// freshNativeEnergyError waits for independently sampled energy newer than the event boundary.
func freshNativeEnergyError(report dcgmprobe.CacheCounts, baseline map[string]float64, boundary time.Time) error {
	if report.Version != dcgmprobe.CurrentCacheCountsVersion {
		return fmt.Errorf("native energy report version %d, want %d", report.Version, dcgmprobe.CurrentCacheCountsVersion)
	}
	if len(baseline) == 0 {
		return fmt.Errorf("energy baseline is empty")
	}
	for identity, previous := range baseline {
		found := false
		for _, sample := range report.History {
			key := strconv.FormatUint(uint64(sample.Entity.Group), 10) + ":" + strconv.FormatUint(uint64(sample.Entity.ID), 10)
			if sample.FieldID == restartEnergyFieldID && sample.FieldType == dcgmInt64FieldType && sample.Status == 0 &&
				sample.TimestampUsec > boundary.UnixMicro() && sample.Value >= 0 && sample.Value < 1<<53 &&
				restartEnergyIdentity(report.EntityLabels[key]) == identity && float64(sample.Value) > previous {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("no fresh native energy sample after event for %s", identity)
		}
	}
	return nil
}

// restartEnergySeries validates the sample identity and returns its complete series key.
func restartEnergySeries(sample *dto.Metric) (map[string]string, string, error) {
	labels := make(map[string]string, len(sample.GetLabel()))
	for _, label := range sample.GetLabel() {
		labels[label.GetName()] = label.GetValue()
	}
	if labels["gpu"] == "" || labels["UUID"] == "" || labels["GPU_CI_ID"] != "" || sample.Counter == nil {
		return nil, "", fmt.Errorf("energy sample lacks GPU identity or counter value")
	}

	var parts []string
	for _, name := range slices.Sorted(maps.Keys(labels)) {
		parts = append(parts, name+"="+strconv.Quote(labels[name]))
	}
	seriesKey := strings.Join(parts, ",")
	return labels, seriesKey, nil
}
