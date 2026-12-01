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
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/signalcatalog"
)

// catalogEntry describes compiled DCGM fields and OTLP names, independent of user configuration.
type catalogEntry struct {
	ID             signalcatalog.SignalID     `json:"id"`
	Source         inspectionSource           `json:"source"`
	Prometheus     map[string]string          `json:"prometheus_fields"`
	PrometheusKind string                     `json:"prometheus_kind,omitempty"`
	OTLP           map[string]string          `json:"otlp"`
	Outputs        map[string]map[string]bool `json:"output_support"`
	Omissions      map[string]string          `json:"omissions,omitempty"`
	// SourceOverrides replaces Source only for the named output profile.
	SourceOverrides map[string]inspectionSource `json:"source_overrides,omitempty"`
}

// Catalog looks up compiled signal mappings without reading configuration or starting services.
func Catalog(ctx context.Context, command, key string, format OutputFormat, verbose bool) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	if err := signalcatalog.Validate(); err != nil {
		return Result{}, err
	}

	data := struct {
		Entry   *catalogEntry  `json:"entry,omitempty"`
		Entries []catalogEntry `json:"entries,omitempty"`
	}{}
	switch command {
	case "show":
		signal, err := lookupCatalogSignal(key)
		if err != nil {
			return Result{}, err
		}

		entry := catalogEntryFor(signal)
		data.Entry = &entry
	case "list":
		for _, signal := range signalcatalog.Signals() {
			if err := ctx.Err(); err != nil {
				return Result{}, err
			}

			data.Entries = append(data.Entries, catalogEntryFor(signal))
		}
		slices.SortFunc(data.Entries, func(a, b catalogEntry) int { return cmp.Compare(a.ID, b.ID) })
	default:
		return Result{}, fmt.Errorf("unknown catalog command; expected list or show")
	}

	if format == FormatJSON {
		output, err := jsonText(inspectionEnvelope{FormatVersion: 1, Command: "catalog." + command, Data: data})
		return Result{Stdout: output}, err
	}

	if format != FormatText {
		return Result{}, fmt.Errorf("catalog output must be text or json")
	}

	entries := data.Entries
	if data.Entry != nil {
		entries = []catalogEntry{*data.Entry}
	}

	return Result{Stdout: catalogText(command, entries, verbose)}, nil
}

// catalogText writes profile mappings and optional source details.
func catalogText(command string, entries []catalogEntry, verbose bool) []byte {
	var out bytes.Buffer
	fmt.Fprintf(&out, "catalog.%s (format version 1)\n", command)
	for _, entry := range entries {
		fmt.Fprintf(&out, "\nid: %s\n", entry.ID)
		if name := entry.Prometheus[appconfig.PrometheusSchema]; name != "" {
			fmt.Fprintf(&out, "  prometheus %s field: %s\n", entry.PrometheusKind, name)
		}
		if omission := entry.Omissions[appconfig.PrometheusSchema]; omission != "" {
			fmt.Fprintf(&out, "  prometheus omitted: %s\n", omission)
		}

		profile := string(signalcatalog.ProfileDefaultV1Alpha1)
		if name := entry.OTLP[profile]; name != "" {
			fmt.Fprintf(&out, "  otlp.%s: %s\n", profile, name)
		}
		if omission := entry.Omissions[profile]; omission != "" {
			fmt.Fprintf(&out, "  otlp.%s omitted: %s\n", profile, omission)
		}
		if !verbose {
			continue
		}

		writeCatalogSource(&out, "source", entry.Source)
		if source, ok := entry.SourceOverrides[profile]; ok {
			writeCatalogSource(&out, "otlp."+profile+" source", source)
		}
	}

	return out.Bytes()
}

// writeCatalogSource includes a DCGM field ID only when the source supplies one.
func writeCatalogSource(out *bytes.Buffer, label string, source inspectionSource) {
	fmt.Fprintf(out, "  %s: %s %s", label, source.Kind, source.Name)
	if source.FieldID != 0 {
		fmt.Fprintf(out, " (field ID %d)", source.FieldID)
	}

	out.WriteByte('\n')
}

// lookupCatalogSignal rejects ambiguous native names instead of selecting an arbitrary signal.
func lookupCatalogSignal(key string) (signalcatalog.Signal, error) {
	if signal, ok := signalcatalog.Lookup(signalcatalog.SignalID(key)); ok {
		return signal, nil
	}

	nativeFieldID, knownField := dcgm.GetFieldID(key)
	fieldID := uint16(nativeFieldID)
	var matches []signalcatalog.Signal
	for _, signal := range signalcatalog.Signals() {
		override := signal.Output.SourceOverride
		matchesField := knownField &&
			((signal.Source.Kind == signalcatalog.SourceDCGM && signal.Source.FieldID == fieldID) ||
				(override.Kind == signalcatalog.SourceDCGM && override.FieldID == fieldID))
		if signal.Source.Name == key || signal.Output.Name == key || override.Name == key || matchesField {
			matches = append(matches, signal)
		}
	}
	if len(matches) == 0 {
		return signalcatalog.Signal{}, fmt.Errorf("unknown catalog key; use catalog list")
	}

	if len(matches) > 1 {
		return signalcatalog.Signal{}, fmt.Errorf("catalog key matches multiple signals; use a generic signal ID")
	}

	return matches[0], nil
}

// catalogEntryFor reports profile compatibility using the same field rules as local inspection.
func catalogEntryFor(signal signalcatalog.Signal) catalogEntry {
	entry := catalogEntry{
		ID: signal.ID, Source: inspectSource(signal.Source),
		Prometheus: map[string]string{}, OTLP: map[string]string{},
		Outputs: map[string]map[string]bool{}, Omissions: map[string]string{},
	}
	metricType := "gauge"
	if signal.ValueType == signalcatalog.ValueString {
		metricType = "label"
	}

	_, err := counters.ValidateRecords([][]string{{signal.Source.Name, metricType, "Catalog field"}})
	entry.Outputs["prometheus"] = map[string]bool{appconfig.PrometheusSchema: err == nil}
	if err == nil {
		entry.Prometheus[appconfig.PrometheusSchema] = signal.Source.Name
		entry.PrometheusKind = "metric"
		if metricType == "label" {
			entry.PrometheusKind = "label"
		}
	} else {
		entry.Omissions[appconfig.PrometheusSchema] = "not selectable as a Prometheus metric"
	}

	profile := string(signalcatalog.ProfileDefaultV1Alpha1)
	if signal.Output.SourceOverride != (signalcatalog.Source{}) {
		entry.SourceOverrides = map[string]inspectionSource{profile: inspectSource(signal.Output.SourceOverride)}
	}

	entry.Outputs["otlp"] = map[string]bool{profile: signal.Output.Name != ""}
	if signal.Output.Name != "" {
		entry.OTLP[profile] = signal.Output.Name
	}
	if signal.Output.OmitReason != "" {
		entry.Omissions[profile] = signal.Output.OmitReason
	}

	return entry
}
