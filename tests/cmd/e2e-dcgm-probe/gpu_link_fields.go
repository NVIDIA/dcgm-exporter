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

package main

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/urfave/cli/v2"

	"github.com/NVIDIA/dcgm-exporter/tests/internal/metriccontract"
)

// newGPULinkFieldsCommand reports fields DCGM can read from a physical GPU link.
func newGPULinkFieldsCommand() *cli.Command {
	var address, fieldsSource, output string
	var requireMixed bool
	return &cli.Command{
		Name:  "gpu-link-fields",
		Usage: "Write the direct-DCGM field contract for one active GPU-owned link",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "require-mixed", Destination: &requireMixed, Usage: "require active GPU and switch links with the fixed TX/RX core"},
			&cli.StringFlag{Name: "address", Destination: &address, Usage: "private standalone DCGM hostengine address"},
			&cli.StringFlag{Name: "field-names", Destination: &fieldsSource, Usage: "path to go-dcgm const_fields.go"},
			&cli.StringFlag{Name: "output", Destination: &output, Usage: "private path for the temporary JSON contract"},
		},
		Action: func(c *cli.Context) error {
			if c.NArg() != 0 {
				return fmt.Errorf("unexpected arguments: %s", strings.Join(c.Args().Slice(), " "))
			}
			if strings.TrimSpace(address) == "" || strings.TrimSpace(fieldsSource) == "" || strings.TrimSpace(output) == "" {
				return errors.New("gpu-link-fields requires --address, --field-names, and --output")
			}
			previous := stageWriter
			stageWriter = c.App.ErrWriter
			defer func() { stageWriter = previous }()
			return runGPULinkFieldsProbe(address, fieldsSource, output, requireMixed)
		},
	}
}

// runGPULinkFieldsProbe uses DCGM field metadata and live samples to choose
// fields that the exporter can reasonably be expected to expose on one link.
func runGPULinkFieldsProbe(address, fieldsSource, output string, requireMixed bool) error {
	names, err := fieldNames(fieldsSource)
	if err != nil {
		return err
	}
	startStage("DCGM initialization")
	shutdown, err := dcgm.Init(dcgm.Standalone, address, "0")
	if err != nil {
		return probeStage("DCGM initialization", err)
	}
	defer func() {
		startStage("DCGM shutdown")
		shutdown()
	}()

	startStage("entity discovery")
	links, err := dcgm.GetNvLinkLinkStatus()
	if err != nil {
		return probeStage("entity discovery", err)
	}
	link, found := firstActiveGPULink(links)
	if !found {
		return errors.New("DCGM has no active GPU-owned link")
	}
	device, err := dcgm.GetDeviceInfo(link.ParentId)
	if err != nil {
		return probeStage("entity discovery", err)
	}
	fields, err := gpuLinkProbeFields(names, requireMixed)
	if err != nil {
		return err
	}
	entity := monitoredEntity{
		Pair:       dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_LINK, EntityId: link.Index},
		ParentID:   link.ParentId,
		ParentType: dcgm.FE_GPU,
	}
	startStage("field availability discovery")
	available, _, err := probeNumericFields(fields, []monitoredEntity{entity})
	if err != nil {
		return probeStage("field availability discovery", err)
	}
	contract := metriccontract.GPULinkContract{GPU: link.ParentId, GPUUUID: device.UUID, Link: link.Index, RequireMixed: requireMixed}
	contract.Fields = gpuLinkContractFields(available)
	if requireMixed {
		contract.Switch, err = probeSwitchLinkCore(links, names)
		if err != nil {
			return err
		}
	}
	if err := contract.Validate(); err != nil {
		return probeStage("field contract validation", err)
	}

	return writePrivateJSON(output, contract)
}

// firstActiveGPULink chooses the lowest physical index on the lowest GPU.
func firstActiveGPULink(links []dcgm.NvLinkStatus) (dcgm.NvLinkStatus, bool) {
	var selected dcgm.NvLinkStatus
	found := false
	for _, link := range links {
		if link.ParentType != dcgm.FE_GPU || link.State != dcgm.LS_UP {
			continue
		}
		if !found || link.ParentId < selected.ParentId || (link.ParentId == selected.ParentId && link.Index < selected.Index) {
			selected = link
			found = true
		}
	}
	return selected, found
}

// gpuLinkCandidates finds numeric fields DCGM says can be read through FE_LINK.
func gpuLinkCandidates(names map[dcgm.Short]string, metadata map[dcgm.Short]dcgm.FieldMeta) ([]candidateField, []int) {
	var fields []candidateField
	var unmapped []int
	for id, field := range metadata {
		if uint(field.FieldType) != dcgm.DCGM_FT_INT64 && uint(field.FieldType) != dcgm.DCGM_FT_DOUBLE {
			continue
		}
		// Global fields can be read from any group, but have no link identity.
		if field.EntityLevel == dcgm.FE_NONE {
			continue
		}
		if !dcgm.FieldSupportsEntityGroupWithParent(id, field.EntityLevel, dcgm.FE_LINK, dcgm.FE_GPU) {
			continue
		}
		name := names[id]
		if name == "" {
			unmapped = append(unmapped, int(id))
			continue
		}
		fields = append(fields, candidateField{ID: id, Name: name, Profiling: strings.HasPrefix(name, "DCGM_FI_PROF_")})
	}
	sort.Slice(fields, func(i, j int) bool { return fields[i].ID < fields[j].ID })
	sort.Ints(unmapped)
	return fields, unmapped
}

// probeFreshSwitchCore requires both switch throughput fields to advance their native timestamps.
func probeFreshSwitchCore(entity monitoredEntity, fields []candidateField) (resultErr error) {
	startStage("switch throughput freshness")
	group, err := probeCreateEntityGroup("dcgm-exporter-e2e-switch-freshness")
	if err != nil {
		return err
	}

	defer func() { resultErr = errors.Join(resultErr, probeDestroyEntityGroup(group)) }()
	if err := probeAddEntity(group, entity); err != nil {
		return err
	}

	ids := []dcgm.Short{fields[0].ID, fields[1].ID}
	fieldGroup, err := probeCreateFieldGroup("dcgm-exporter-e2e-switch-freshness", ids)
	if err != nil {
		return err
	}

	defer func() { resultErr = errors.Join(resultErr, probeDestroyFieldGroup(fieldGroup)) }()
	if err := probeWatchFields(fieldGroup, group, watchFrequencyUsec, 60, 0); err != nil {
		// go-dcgm prefixes registration errors with "error watching fields: ".
		// A refresh failure leaves the watch registered and requires an unwatch.
		if !strings.HasPrefix(err.Error(), "error watching fields: ") {
			return errors.Join(probeStage("switch field update", err), probeStage("switch field unwatch", probeUnwatchFields(fieldGroup, group)))
		}

		return probeStage("switch field watch", err)
	}

	defer func() {
		resultErr = errors.Join(resultErr, probeStage("switch field unwatch", probeUnwatchFields(fieldGroup, group)))
	}()

	first := map[dcgm.Short]int64{}
	advanced := map[dcgm.Short]bool{}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		values, err := latestValues(entity, ids)
		if err != nil {
			return probeStage("field read", fmt.Errorf("read freshness for switch %d link %d: %w", entity.ParentID, entity.Pair.EntityId, err))
		}

		recordSwitchCoreTimestamps(entity, ids, values, first, advanced)
		if advanced[ids[0]] && advanced[ids[1]] {
			return nil
		}

		time.Sleep(100 * time.Millisecond)
	}

	return fmt.Errorf("switch %d link %d required throughput timestamps did not advance within 20s", entity.ParentID, entity.Pair.EntityId)
}

// gpuLinkProbeFields keeps ordinary discovery or selects the fixed mixed-mode GPU core.
func gpuLinkProbeFields(names map[dcgm.Short]string, requireMixed bool) ([]candidateField, error) {
	fields, unmapped := gpuLinkCandidates(names, dcgm.GetAllSupportedFieldsMetadata())
	if len(unmapped) != 0 {
		return nil, fmt.Errorf("GPU-link field IDs missing from go-dcgm field names: %v", unmapped)
	}
	fields, _ = scalarExportableFields(fields)
	if requireMixed {
		var core []candidateField
		for _, field := range fields {
			if field.ID == dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES || field.ID == dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES {
				core = append(core, field)
			}
		}
		fields = core
	}
	return fields, nil
}

// probeSwitchLinkCore selects the first native-readable core and requires fresh timestamps.
// A nil result means no active switch port qualified with the complete core.
func probeSwitchLinkCore(links []dcgm.NvLinkStatus, names map[dcgm.Short]string) (*metriccontract.SwitchLinkContract, error) {
	for _, sw := range links {
		if sw.ParentType != dcgm.FE_SWITCH || sw.State != dcgm.LS_UP {
			continue
		}
		selected := monitoredEntity{Pair: dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_LINK, EntityId: sw.Index}, ParentID: sw.ParentId, ParentType: dcgm.FE_SWITCH}
		core := []candidateField{
			{ID: dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX, Name: names[dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX]},
			{ID: dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX, Name: names[dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX]},
		}
		available, unavailable, admitted, probeErr := probeSwitchCoreFields(core, selected)
		if probeErr != nil {
			return nil, probeErr
		}
		if !admitted {
			continue
		}
		if err := switchCoreAvailabilityError(unavailable); err != nil {
			return nil, err
		}
		if len(available) != len(core) {
			reportIncompleteSwitchCore(sw, unavailable)
			continue
		}

		contract := &metriccontract.SwitchLinkContract{Switch: sw.ParentId, Link: sw.Index, Fields: gpuLinkContractFields(available)}
		if err := probeFreshSwitchCore(selected, core); err != nil {
			return nil, err
		}
		return contract, nil
	}
	return nil, nil
}

// gpuLinkContractFields preserves sampled field order in the native link contract.
func gpuLinkContractFields(available []probedMetric) []metriccontract.GPULinkField {
	var fields []metriccontract.GPULinkField
	for _, field := range available {
		fields = append(fields, metriccontract.GPULinkField{ID: int(field.Field.ID), Name: field.Field.Name})
	}
	return fields
}

// reportIncompleteSwitchCore identifies each missing core sample using safe availability reasons.
func reportIncompleteSwitchCore(sw dcgm.NvLinkStatus, unavailable []probedUnavailable) {
	for _, field := range unavailable {
		fmt.Fprintf(stageWriter, "switch=%d link=%d field=%d eligibility=%s\n", sw.ParentId, sw.Index, field.Field.ID, field.Reason)
	}
}

// probeSwitchCoreFields tests initial admission and samples the complete core on one port.
// Only typed BADPARAM during population permits another port; cleanup failures remain fatal.
func probeSwitchCoreFields(core []candidateField, selected monitoredEntity) ([]probedMetric, []probedUnavailable, bool, error) {
	availability, metrics := newProbeResults(core)
	operationErr, cleanupErr := probeEntityGroupFields(core, []monitoredEntity{selected}, metrics, availability)
	if cleanupErr != nil {
		return nil, nil, false, errors.Join(operationErr, cleanupErr)
	}
	if operationErr != nil {
		var staged probeStageError
		var native *dcgm.Error
		if errors.As(operationErr, &staged) && staged.stage == "entity group population" &&
			errors.As(operationErr, &native) && int(native.Code) == dcgm.DCGM_ST_BADPARAM {
			fmt.Fprintf(stageWriter, "switch=%d link=%d eligibility=admission-refused status=%d\n", selected.ParentID, selected.Pair.EntityId, native.Code)
			return nil, nil, false, nil
		}
		return nil, nil, false, operationErr
	}

	available, unavailable := collectProbeResults(core, metrics, availability)
	return available, unavailable, true, nil
}

// recordSwitchCoreTimestamps retains the first valid sample and marks each advancing core field.
// ids must contain the two required switch core field IDs.
func recordSwitchCoreTimestamps(entity monitoredEntity, ids []dcgm.Short, values []dcgm.FieldValue_v1, first map[dcgm.Short]int64, advanced map[dcgm.Short]bool) {
	for _, value := range values {
		if value.FieldID != ids[0] && value.FieldID != ids[1] {
			continue
		}
		if availabilityReason(value) != "available" || value.TS <= 0 {
			continue
		}
		if before := first[value.FieldID]; before > 0 {
			if value.TS > before {
				advanced[value.FieldID] = true
			}
		} else {
			first[value.FieldID] = value.TS
		}
		fmt.Fprintf(stageWriter, "switch=%d link=%d field=%d status=%d timestamp=%d\n", entity.ParentID, entity.Pair.EntityId, value.FieldID, value.Status, value.TS)
	}
}

// switchCoreAvailabilityError permits only missing or unsupported samples as eligibility misses.
// Generic discovery reports some operation failures as unavailable fields; those remain fatal.
func switchCoreAvailabilityError(unavailable []probedUnavailable) error {
	for _, field := range unavailable {
		for _, reason := range strings.Split(field.Reason, "+") {
			switch reason {
			case "no-data", "not-supported", "blank", "not-found":
			default:
				return fmt.Errorf("switch throughput field %d unavailable: %s", field.Field.ID, field.Reason)
			}
		}
	}
	return nil
}
