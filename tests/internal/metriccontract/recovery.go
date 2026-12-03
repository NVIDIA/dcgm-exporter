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
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	dto "github.com/prometheus/client_model/go"
)

// TopologySnapshot records the DCGM family types and complete series labels in a scrape.
// Values are excluded so normal sampling does not appear to change topology.
type TopologySnapshot map[string][]string

// SnapshotTopology captures every DCGM family, entity and attribution label, rejecting empty output.
func SnapshotTopology(metrics []byte) (TopologySnapshot, error) {
	families, err := ParseText(metrics)
	if err != nil {
		return nil, err
	}
	return SnapshotTopologyFamilies(families)
}

// SnapshotTopologyFamilies captures topology from already parsed metric families.
func SnapshotTopologyFamilies(families map[string]*dto.MetricFamily) (TopologySnapshot, error) {
	snapshot := TopologySnapshot{}
	for name, family := range families {
		if !strings.HasPrefix(name, "DCGM_") {
			continue
		}
		series := []string{"type=" + family.GetType().String()}
		for _, sample := range family.GetMetric() {
			labels := metricLabels(sample)
			var parts []string
			for _, key := range slices.Sorted(maps.Keys(labels)) {
				parts = append(parts, key+"="+strconv.Quote(labels[key]))
			}
			series = append(series, strings.Join(parts, ","))
		}
		slices.Sort(series)
		snapshot[name] = series
	}
	if len(snapshot) == 0 {
		return nil, fmt.Errorf("scrape has no DCGM metric families")
	}
	return snapshot, nil
}

// CompareTopology names every missing, added or changed family and its series labels.
func CompareTopology(want TopologySnapshot, metrics []byte) error {
	if len(want) == 0 {
		return fmt.Errorf("expected topology is empty")
	}
	got, err := SnapshotTopology(metrics)
	if err != nil {
		return err
	}
	return CompareTopologySnapshots(want, got)
}

// CompareTopologySnapshots names every missing, added, or changed family in two parsed snapshots.
func CompareTopologySnapshots(want, got TopologySnapshot) error {
	if len(want) == 0 {
		return fmt.Errorf("expected topology is empty")
	}

	names := map[string]bool{}
	for name := range want {
		names[name] = true
	}
	for name := range got {
		names[name] = true
	}
	var differences []string
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if !slices.Equal(want[name], got[name]) {
			differences = append(differences, fmt.Sprintf("%s: want %v, got %v", name, want[name], got[name]))
		}
	}
	if len(differences) != 0 {
		return fmt.Errorf("recovery topology differs:\n%s", strings.Join(differences, "\n"))
	}
	return nil
}
