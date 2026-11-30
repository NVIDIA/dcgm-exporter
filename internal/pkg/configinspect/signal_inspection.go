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
	"bytes"
	"fmt"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/signalcatalog"
)

// inspectionReport lists selected outputs and the signals resolved from their metric definitions.
type inspectionReport struct {
	YAMLVersion          int                `json:"yaml_version,omitempty"`
	CatalogVersion       uint               `json:"catalog_version"`
	HardwareAvailability string             `json:"hardware_availability"`
	Outputs              []inspectionOutput `json:"outputs"`
	Signals              []inspectionSignal `json:"signals"`
}

// inspectionOutput identifies a selected output and its YAML schema.
type inspectionOutput struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Schema   string `json:"schema"`
	Selected bool   `json:"selected"`
}

// inspectionSource identifies a DCGM field or an exporter-owned source.
type inspectionSource struct {
	Kind    signalcatalog.SourceKind `json:"kind"`
	Name    string                   `json:"name"`
	FieldID uint16                   `json:"field_id,omitempty"`
}

// inspectionBinding gives an output name or the reason a signal has no metric name.
type inspectionBinding struct {
	Name     string `json:"name,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Omission string `json:"omission,omitempty"`
}

// inspectionSignal ties a configured field to its metrics entry, output and catalog signal.
type inspectionSignal struct {
	MetricsEntry string                 `json:"metrics_entry"`
	Output       string                 `json:"output"`
	CatalogID    signalcatalog.SignalID `json:"catalog_id,omitempty"`
	Source       inspectionSource       `json:"source"`
	Schema       string                 `json:"schema"`
	Prometheus   inspectionBinding      `json:"prometheus"`
	OTLP         inspectionBinding      `json:"otlp"`
}

// buildSignalPlan uses the counters already read by explain; dependencies stay in its fields list.
func buildSignalPlan(r *appconfig.Resolved, set *counters.CounterSet) inspectionReport {
	names := r.YAML.NamesOf()
	report := inspectionReport{
		CatalogVersion: signalcatalog.CatalogVersion, HardwareAvailability: "not evaluated",
		Outputs: []inspectionOutput{}, Signals: []inspectionSignal{},
	}
	if r.YAML != nil {
		report.YAMLVersion = r.YAML.Version
	}
	if r.Config.DisablePrometheus {
		return report
	}

	report.Outputs = append(report.Outputs, inspectionOutput{
		Name: names.Output, Type: "prometheus", Schema: appconfig.PrometheusSchema, Selected: true,
	})
	if set == nil {
		return report
	}

	catalog := make(map[signalcatalog.Source][]signalcatalog.Signal)
	for _, signal := range signalcatalog.Signals() {
		key := catalogSourceKey(signal.Source)
		catalog[key] = append(catalog[key], signal)
		override := catalogSourceKey(signal.Output.SourceOverride)
		if override.Kind != "" && override != key {
			catalog[override] = append(catalog[override], signal)
		}
	}

	for _, counter := range set.DCGMCounters {
		source := signalcatalog.Source{Kind: signalcatalog.SourceDCGM, Name: counter.FieldName, FieldID: uint16(counter.FieldID)}
		appendSignalBindings(&report, counter, source, names, catalog[catalogSourceKey(source)])
	}

	for _, counter := range set.ExporterCounters {
		source := signalcatalog.Source{Kind: signalcatalog.SourceExporter, Name: counter.FieldName}
		appendSignalBindings(&report, counter, source, names, catalog[catalogSourceKey(source)])
	}

	return report
}

// appendSignalBindings preserves selected fields even when the catalog has no matching signal.
func appendSignalBindings(
	report *inspectionReport, counter counters.Counter, source signalcatalog.Source,
	names appconfig.ConfigNames, matches []signalcatalog.Signal,
) {
	if len(matches) == 0 {
		matches = []signalcatalog.Signal{{}}
	}

	for _, signal := range matches {
		row := inspectionSignal{
			MetricsEntry: names.Metrics, Output: names.Output, CatalogID: signal.ID,
			Source: inspectSource(source), Schema: appconfig.PrometheusSchema,
			Prometheus: inspectionBinding{Name: counter.FieldName, Kind: "metric"},
			OTLP:       inspectionBinding{Omission: "not selected for this output"},
		}
		if signal.ID == "" {
			row.OTLP.Omission = "no matching catalog signal"
		}

		if counter.IsLabel() {
			row.Prometheus = inspectionBinding{Kind: "label", Omission: "configured as a label, not a metric"}
		}
		report.Signals = append(report.Signals, row)
	}
}

// inspectSource copies the source identity without exposing catalog implementation types.
func inspectSource(source signalcatalog.Source) inspectionSource {
	return inspectionSource{Kind: source.Kind, Name: source.Name, FieldID: source.FieldID}
}

// catalogSourceKey matches aliases by DCGM field ID and exporter fields by name.
func catalogSourceKey(source signalcatalog.Source) signalcatalog.Source {
	if source.Kind == signalcatalog.SourceDCGM {
		source.Name = ""
	}

	return source
}

// writeSignalPlan prints selected fields and explains any missing metric names.
func writeSignalPlan(out *bytes.Buffer, plan inspectionReport) {
	out.WriteString("\nSignal plan (hardware availability not evaluated)\n")
	for _, row := range plan.Signals {
		id := string(row.CatalogID)
		if id == "" {
			id = row.Source.Name
		}
		fmt.Fprintf(out, "  %s -> %s/%s (%s): %s\n",
			EscapeText(id), EscapeText(row.MetricsEntry), EscapeText(row.Output), row.Schema, EscapeText(row.Prometheus.Name))
		if row.Prometheus.Omission != "" {
			fmt.Fprintf(out, "    omitted: %s\n", row.Prometheus.Omission)
		}
		if row.CatalogID == "" {
			fmt.Fprintf(out, "    omitted: %s\n", row.OTLP.Omission)
		}
	}
}
