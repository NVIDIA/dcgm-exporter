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
	"encoding/csv"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/kubeclient"
)

// readCombinedCounters takes one complete API snapshot and validates it with the base source.
// Errors leave the caller's currently served registry available for subsequent reloads.
func readCombinedCounters(ctx context.Context, c *appconfig.Config, base [][]string, lines []int, dcp *DCPCapabilities) (*CounterSet, error) {
	selector, err := labels.Parse(c.ExtraConfigMapsSelector)
	if err != nil || selector.Empty() {
		return nil, fmt.Errorf("extra ConfigMaps require a nonempty valid label selector")
	}
	namespaces, err := kubeclient.ConfigMapNamespaces(c.ExtraConfigMapsNamespaces)
	if err != nil {
		return nil, err
	}
	client, err := getKubeClient()
	if err != nil {
		return nil, fmt.Errorf("create extra ConfigMap client: %w", err)
	}
	listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var configMaps []corev1.ConfigMap
	for _, namespace := range namespaces {
		list, err := client.CoreV1().ConfigMaps(namespace).List(listCtx, metav1.ListOptions{LabelSelector: selector.String()})
		if err != nil {
			readErr := &ExtraConfigMapReadError{Err: fmt.Errorf("list extra metric ConfigMaps in namespace %q: %w", namespace, err)}
			return nil, readErr
		}
		configMaps = append(configMaps, list.Items...)
	}
	sort.Slice(configMaps, func(i, j int) bool {
		return configMaps[i].Namespace+"/"+configMaps[i].Name < configMaps[j].Namespace+"/"+configMaps[j].Name
	})

	records := append([][]string(nil), base...)
	locations := make([]string, 0, len(base))
	for i := range base {
		locations = append(locations, metricRecordLocation(c.MetricSource, lines, i))
	}
	for _, cm := range configMaps {
		source := appconfig.MetricSource{
			Kind: appconfig.MetricSourceConfigMap,
			ConfigMap: appconfig.ConfigMapMetricSource{
				Namespace: cm.Namespace,
				Name:      cm.Name,
			},
		}
		data, ok := cm.Data[appconfig.DefaultConfigMapKey]
		if !ok {
			return nil, fmt.Errorf("extra ConfigMap %q is missing data.%s", cm.Namespace+"/"+cm.Name, appconfig.DefaultConfigMapKey)
		}
		reader := csv.NewReader(strings.NewReader(data))
		reader.Comment = '#'
		rows, err := reader.ReadAll()
		if err != nil {
			return nil, fmt.Errorf("extra ConfigMap %q key %q: %w", cm.Namespace+"/"+cm.Name, appconfig.DefaultConfigMapKey, err)
		}
		for i := range rows {
			locations = append(locations, metricRecordLocation(source, nil, i))
		}
		records = append(records, rows...)
	}

	set, err := parseCounterRecords(records, dcp)
	if err != nil {
		var conflict *duplicateDefinitionError
		if errors.As(err, &conflict) {
			return nil, conflict.at(func(index int) string { return locations[index] })
		}
		var record *RecordError
		if errors.As(err, &record) {
			return nil, fmt.Errorf("%s: %w", locations[record.Index], err)
		}
		return nil, err
	}
	set.ProfilingRequested = (!c.DisablePrometheus && set.ProfilingRequested) || otlpRequestsProfiling(c)
	return set, nil
}

// metricRecordLocation identifies a row without including its contents.
func metricRecordLocation(source appconfig.MetricSource, lines []int, index int) string {
	switch source.Kind {
	case appconfig.MetricSourceFile:
		if index < len(lines) {
			return fmt.Sprintf("%q line %d", source.File, lines[index])
		}
		return fmt.Sprintf("%q record %d", source.File, index+1)
	case appconfig.MetricSourceConfigMap:
		return fmt.Sprintf("ConfigMap %q key %q record %d", source.ConfigMap.Namespace+"/"+source.ConfigMap.Name, appconfig.DefaultConfigMapKey, index+1)
	default:
		return fmt.Sprintf("inline fields[%d]", index)
	}
}

// ExtraConfigMapReadError distinguishes API outages from invalid definitions.
type ExtraConfigMapReadError struct{ Err error }

// Error reports the failed namespaced API operation.
func (e *ExtraConfigMapReadError) Error() string { return e.Err.Error() }

// Unwrap retains the API error for callers.
func (e *ExtraConfigMapReadError) Unwrap() error { return e.Err }

// IsExtraConfigMapReadError identifies a candidate that can be retried after API recovery.
func IsExtraConfigMapReadError(err error) bool {
	var readErr *ExtraConfigMapReadError
	return errors.As(err, &readErr)
}
