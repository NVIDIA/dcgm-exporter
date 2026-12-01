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
	"errors"
	"fmt"
	"strings"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
)

// counterIdentity keeps native and exporter-owned numeric IDs in separate namespaces.
type counterIdentity struct {
	fieldID  dcgm.Short
	exporter bool
}

// counterDefinition remembers the first declaration for a measurement.
type counterDefinition struct {
	counter Counter
	index   int
}

// duplicateDefinitionError identifies both declarations without retaining raw input.
type duplicateDefinitionError struct {
	first, second     int
	locations         [2]string
	previous, current Counter
	exporter          bool
}

// Error reports record positions when source locations are unavailable.
func (e *duplicateDefinitionError) Error() string {
	locations := e.locations
	if locations[0] == "" {
		locations = [2]string{fmt.Sprintf("record %d", e.first+1), fmt.Sprintf("record %d", e.second+1)}
	}
	return e.describe(locations)
}

// at reports conflicting attributes without exposing HELP text or raw configuration.
func (e *duplicateDefinitionError) at(location func(int) string) error {
	located := *e
	located.locations = [2]string{location(e.first), location(e.second)}
	return &located
}

// describe names both declarations and the attributes that disagree.
func (e *duplicateDefinitionError) describe(locations [2]string) string {
	var attributes []string
	if e.previous.FieldName != e.current.FieldName {
		attributes = append(attributes, "output name")
	}
	if e.previous.PromType != e.current.PromType {
		attributes = append(attributes, "TYPE")
	}
	if e.previous.Help != e.current.Help {
		attributes = append(attributes, "HELP")
	}
	if e.previous.IsLabel() != e.current.IsLabel() {
		attributes = append(attributes, "scalar/label role")
	}

	namespace := "DCGM"
	if e.exporter {
		namespace = "exporter"
	}

	return fmt.Sprintf("conflicting definitions for %s field ID %d: %s (%q) and %s (%q) differ in %s",
		namespace, e.current.FieldID, locations[0], e.previous.FieldName,
		locations[1], e.current.FieldName, strings.Join(attributes, ", "))
}

// AtSource gives duplicate errors both source locations; other row errors keep
// their existing line context. The original error remains available to callers.
func AtSource(err error, source appconfig.MetricSource, lines []int) error {
	var conflict *duplicateDefinitionError
	if !errors.As(err, &conflict) {
		return AtLines(err, lines)
	}

	location := func(index int) string {
		switch source.Kind {
		case appconfig.MetricSourceFile:
			if index < len(lines) {
				return fmt.Sprintf("%q line %d", source.File, lines[index])
			}
			return fmt.Sprintf("%q record %d", source.File, index+1)
		case appconfig.MetricSourceConfigMap:
			return fmt.Sprintf("ConfigMap %q key %q record %d", source.ConfigMap.Namespace+":"+source.ConfigMap.Name, appconfig.DefaultConfigMapKey, index+1)
		default:
			return fmt.Sprintf("inline fields[%d]", index)
		}
	}

	return conflict.at(location)
}
