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
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// GPULinkContract records the fields DCGM could read from one physical GPU link.
// A host test uses the field names and link identity to check exporter output.
type GPULinkContract struct {
	GPU          uint                `json:"gpu"`
	GPUUUID      string              `json:"gpu_uuid"`
	Link         uint                `json:"link"`
	Fields       []GPULinkField      `json:"fields"`
	RequireMixed bool                `json:"require_mixed,omitempty"`
	Switch       *SwitchLinkContract `json:"switch,omitempty"`
}

// SwitchLinkContract identifies the selected switch port and its required fields.
type SwitchLinkContract struct {
	Switch uint           `json:"switch"`
	Link   uint           `json:"link"`
	Fields []GPULinkField `json:"fields"`
}

// GPULinkField identifies one numeric field with a direct DCGM sample.
type GPULinkField struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// Validate rejects an empty or ambiguous direct-DCGM link contract.
func (c GPULinkContract) Validate() error {
	var errs []error
	if strings.TrimSpace(c.GPUUUID) == "" {
		errs = append(errs, errors.New("GPU UUID is empty"))
	}

	gpuIDs, fieldErrors := validateLinkFields(c.Fields, "GPU")
	errs = append(errs, fieldErrors...)
	var switchIDs map[int]bool
	if c.Switch != nil {
		switchIDs, fieldErrors = validateLinkFields(c.Switch.Fields, "switch")
		errs = append(errs, fieldErrors...)
	}

	errs = append(errs, c.mixedCoreErrors(gpuIDs, switchIDs)...)
	return errors.Join(errs...)
}

var linkFieldName = regexp.MustCompile(`^DCGM_FI_[A-Z0-9_]+$`)

// validateLinkFields checks each parent's nonempty, unambiguous native field identities and output names.
func validateLinkFields(fields []GPULinkField, parent string) (map[int]bool, []error) {
	var errs []error
	if len(fields) == 0 {
		errs = append(errs, fmt.Errorf("DCGM returned no numeric fields for the %s link", parent))
	}

	ids := map[int]bool{}
	names := map[string]bool{}
	for _, field := range fields {
		if field.ID <= 0 || !linkFieldName.MatchString(field.Name) {
			errs = append(errs, fmt.Errorf("invalid %s-link DCGM field %d %q", parent, field.ID, field.Name))
		}
		if ids[field.ID] || names[field.Name] {
			errs = append(errs, fmt.Errorf("duplicate %s-link DCGM field %d %q", parent, field.ID, field.Name))
		}
		ids[field.ID] = true
		names[field.Name] = true
	}

	return ids, errs
}

// mixedCoreErrors requires stable native field IDs while preserving SDK names for CSV and output checks.
func (c GPULinkContract) mixedCoreErrors(gpuIDs, switchIDs map[int]bool) []error {
	if !c.RequireMixed {
		return nil
	}

	var errs []error
	for _, id := range []int{1011, 1012} {
		if !gpuIDs[id] {
			errs = append(errs, fmt.Errorf("required GPU-link core field ID %d is missing", id))
		}
	}
	if c.Switch == nil {
		errs = append(errs, errors.New("required mixed topology has no active switch link"))
	} else {
		for _, id := range []int{780, 781} {
			if !switchIDs[id] {
				errs = append(errs, fmt.Errorf("required switch-link core field ID %d is missing", id))
			}
		}
	}

	return errs
}
