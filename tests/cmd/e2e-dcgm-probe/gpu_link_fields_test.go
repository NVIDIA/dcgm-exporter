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
	"io"
	"strings"
	"testing"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/require"
)

// TestFirstActiveGPULinkKeepsPhysicalIndex verifies selection retains the GPU link's hardware index.
func TestFirstActiveGPULinkKeepsPhysicalIndex(t *testing.T) {
	links := []dcgm.NvLinkStatus{
		{ParentType: dcgm.FE_SWITCH, ParentId: 0, Index: 0, State: dcgm.LS_UP},
		{ParentType: dcgm.FE_GPU, ParentId: 1, Index: 35, State: dcgm.LS_UP},
		{ParentType: dcgm.FE_GPU, ParentId: 0, Index: 17, State: dcgm.LS_UP},
		{ParentType: dcgm.FE_GPU, ParentId: 0, Index: 0, State: dcgm.LS_UP},
	}
	selected, found := firstActiveGPULink(links)
	if !found || selected.ParentId != 0 || selected.Index != 0 {
		t.Fatalf("selected link = %+v, found=%t; want GPU 0 physical link 0", selected, found)
	}
}

// TestGPULinkCandidatesIncludeGPUParentFields checks that GPU-level NVLink counters are probe candidates.
func TestGPULinkCandidatesIncludeGPUParentFields(t *testing.T) {
	names := map[dcgm.Short]string{
		dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES: "DCGM_FI_PROF_NVLINK_TX_BYTES",
		dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES: "DCGM_FI_PROF_NVLINK_RX_BYTES",
	}
	metadata := map[dcgm.Short]dcgm.FieldMeta{
		dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES: {FieldType: byte(dcgm.DCGM_FT_INT64), EntityLevel: dcgm.FE_GPU},
		dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES: {FieldType: byte(dcgm.DCGM_FT_INT64), EntityLevel: dcgm.FE_GPU},
	}
	fields, unmapped := gpuLinkCandidates(names, metadata)
	if len(unmapped) != 0 || len(fields) != 2 || fields[0].Name != names[dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES] ||
		fields[1].Name != names[dcgm.DCGM_FI_PROF_NVLINK_RX_BYTES] {
		t.Fatalf("GPU-parent link fields = %+v, unmapped=%v; want both NVLink directions", fields, unmapped)
	}
}

// TestGPULinkCandidatesExcludeGlobalFields omits global counters and keeps GPU- and link-level candidates.
func TestGPULinkCandidatesExcludeGlobalFields(t *testing.T) {
	names := map[dcgm.Short]string{
		dcgm.DCGM_FI_CUDA_DRIVER_VERSION:    "DCGM_FI_CUDA_DRIVER_VERSION",
		dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES:   "DCGM_FI_PROF_NVLINK_TX_BYTES",
		dcgm.DCGM_FI_DEV_NVLINK_LINK_STATUS: "DCGM_FI_DEV_NVLINK_LINK_STATUS",
	}
	metadata := map[dcgm.Short]dcgm.FieldMeta{
		dcgm.DCGM_FI_CUDA_DRIVER_VERSION:    {FieldType: byte(dcgm.DCGM_FT_INT64), EntityLevel: dcgm.FE_NONE},
		dcgm.DCGM_FI_DEV_DIAG_MEMORY_RESULT: {FieldType: byte(dcgm.DCGM_FT_INT64), EntityLevel: dcgm.FE_NONE},
		dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES:   {FieldType: byte(dcgm.DCGM_FT_INT64), EntityLevel: dcgm.FE_GPU},
		dcgm.DCGM_FI_DEV_NVLINK_LINK_STATUS: {FieldType: byte(dcgm.DCGM_FT_INT64), EntityLevel: dcgm.FE_LINK},
	}

	fields, unmapped := gpuLinkCandidates(names, metadata)
	if len(unmapped) != 0 {
		t.Fatalf("global fields without names were reported as unmapped: %v", unmapped)
	}
	if len(fields) != 2 || fields[0].ID != dcgm.DCGM_FI_PROF_NVLINK_TX_BYTES ||
		fields[1].ID != dcgm.DCGM_FI_DEV_NVLINK_LINK_STATUS {
		t.Fatalf("GPU-link fields = %+v; want GPU-parent NVLink and declared link fields", fields)
	}
}

// switchCoreProbeCase selects native availability or one fatal probe failure.
type switchCoreProbeCase struct {
	name, failure string
	noneAvailable bool
	refuseAt      int
	wantPorts     []uint
	wantError     string
}

// TestSwitchCoreProbeSelection checks real probe flow before exporter startup.
func TestSwitchCoreProbeSelection(t *testing.T) {
	for _, tc := range []switchCoreProbeCase{
		{name: "partial then complete", wantPorts: []uint{7, 11, 11}},
		{name: "no qualifying port", noneAvailable: true, wantPorts: []uint{7, 11}},
		{name: "admission refusal then complete", failure: "admission", refuseAt: 1, wantPorts: []uint{7, 11, 11}},
		{name: "admission refusal with cleanup error", failure: "admission-cleanup", refuseAt: 1, wantPorts: []uint{7}, wantError: "entity group destruction"},
		{name: "second admission refusal", failure: "second-admission", refuseAt: 3, wantPorts: []uint{7, 11, 11}, wantError: "add link"},
		{name: "creation BADPARAM", failure: "create", wantError: "entity group creation"},
		{name: "population error", failure: "populate", wantPorts: []uint{7}, wantError: "entity group population"},
		{name: "read BADPARAM", failure: "read", wantPorts: []uint{7}, wantError: "field read"},
		{name: "cleanup error", failure: "cleanup", wantPorts: []uint{7}, wantError: "entity group destruction"},
		{name: "classified watch error", failure: "watch", wantPorts: []uint{7}, wantError: "watch-failed"},
		{name: "permission status", failure: "permission", wantPorts: []uint{7}, wantError: "not-permissioned"},
		{name: "freshness error", failure: "freshness", wantPorts: []uint{7, 7}, wantError: "freshness refused"},
		{name: "both timestamps frozen", failure: "freshness-frozen", wantPorts: []uint{7, 7}, wantError: "freshness-frozen refused"},
		{name: "only TX advances", failure: "freshness-tx", wantPorts: []uint{7, 7}, wantError: "freshness-tx refused"},
		{name: "only RX advances", failure: "freshness-rx", wantPorts: []uint{7, 7}, wantError: "freshness-rx refused"},
	} {
		t.Run(tc.name, func(t *testing.T) { runSwitchCoreProbeCase(t, tc) })
	}
}

// runSwitchCoreProbeCase uses the existing native hooks and verifies the actual selected ports.
func runSwitchCoreProbeCase(t *testing.T, tc switchCoreProbeCase) {
	t.Helper()
	create, destroy, add := probeCreateEntityGroup, probeDestroyEntityGroup, probeAddEntity
	createFields, destroyFields, watch := probeCreateFieldGroup, probeDestroyFieldGroup, probeWatchFields
	unwatch, update, read, writer := probeUnwatchFields, probeUpdateFields, probeLinkValues, stageWriter
	t.Cleanup(func() {
		probeCreateEntityGroup, probeDestroyEntityGroup, probeAddEntity = create, destroy, add
		probeCreateFieldGroup, probeDestroyFieldGroup, probeWatchFields = createFields, destroyFields, watch
		probeUnwatchFields, probeUpdateFields, probeLinkValues, stageWriter = unwatch, update, read, writer
	})
	stageWriter = io.Discard
	operationErr := errors.New(tc.failure + " refused")
	if tc.failure == "create" || tc.failure == "read" {
		operationErr = fmt.Errorf("native operation: %w", &dcgm.Error{Code: dcgm.DCGM_ST_BADPARAM})
	}
	failure := func(operation string) error {
		if tc.failure == operation {
			return operationErr
		}
		return nil
	}
	var ports []uint
	var destroyedGroups, destroyedFields, unwatched int
	reads := map[uint]int{}
	probeCreateEntityGroup = func(string) (dcgm.GroupHandle, error) { return dcgm.GroupHandle{}, failure("create") }
	probeDestroyEntityGroup = func(dcgm.GroupHandle) error {
		destroyedGroups++
		if tc.failure == "admission-cleanup" {
			return operationErr
		}
		return failure("cleanup")
	}
	probeAddEntity = func(_ dcgm.GroupHandle, entity monitoredEntity) error {
		require.Equal(t, dcgm.FE_SWITCH, entity.ParentType)
		require.Equal(t, uint(4), entity.ParentID)
		ports = append(ports, entity.Pair.EntityId)
		if len(ports) == tc.refuseAt {
			return fmt.Errorf("add link: %w", &dcgm.Error{Code: dcgm.DCGM_ST_BADPARAM})
		}
		return failure("populate")
	}
	probeCreateFieldGroup = func(string, []dcgm.Short) (dcgm.FieldHandle, error) { return dcgm.FieldHandle{}, nil }
	probeDestroyFieldGroup = func(dcgm.FieldHandle) error { destroyedFields++; return nil }
	probeWatchFields = func(dcgm.FieldHandle, dcgm.GroupHandle, int64, float64, int32) error {
		if err := failure("watch"); err != nil {
			return fmt.Errorf("error watching fields: %w", err)
		}
		return nil
	}
	probeUnwatchFields = func(dcgm.FieldHandle, dcgm.GroupHandle) error { unwatched++; return nil }
	probeUpdateFields = func() error { return nil }
	probeLinkValues = func(index uint, parent dcgm.Field_Entity_Group, owner uint, ids []dcgm.Short) ([]dcgm.FieldValue_v1, error) {
		require.Equal(t, dcgm.FE_SWITCH, parent)
		require.Equal(t, uint(4), owner)
		reads[index]++
		return switchCoreProbeValues(tc, index, reads[index], ids, operationErr)
	}
	links := []dcgm.NvLinkStatus{
		{ParentType: dcgm.FE_GPU, State: dcgm.LS_UP, Index: 1},
		{ParentType: dcgm.FE_SWITCH, ParentId: 4, State: dcgm.LS_DOWN, Index: 1},
		{ParentType: dcgm.FE_SWITCH, ParentId: 4, State: dcgm.LS_UP, Index: 7},
		{ParentType: dcgm.FE_SWITCH, ParentId: 4, State: dcgm.LS_UP, Index: 11},
	}
	names := map[dcgm.Short]string{dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX: "DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX", dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX: "DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX"}
	contract, err := probeSwitchLinkCore(links, names)
	require.Equal(t, tc.wantPorts, ports)
	if tc.wantError != "" {
		checkSwitchCoreProbeError(t, tc, err, operationErr)
		require.Nil(t, contract)
		if strings.HasPrefix(tc.failure, "freshness-") {
			require.Equal(t, 4, reads[7], "the probe must keep reading after one or both timestamps fail to advance")
			require.Equal(t, 2, destroyedGroups)
			require.Equal(t, 2, destroyedFields)
			require.Equal(t, 2, unwatched)
		}
		return
	}
	require.NoError(t, err)
	if tc.noneAvailable {
		require.Nil(t, contract)
		return
	}
	require.NotNil(t, contract)
	require.Equal(t, uint(4), contract.Switch)
	require.Equal(t, uint(11), contract.Link)
	require.Len(t, contract.Fields, 2)
	require.Equal(t, []int{780, 781}, []int{contract.Fields[0].ID, contract.Fields[1].ID})
}

// checkSwitchCoreProbeError verifies the expected failure phase and preserved native cause.
func checkSwitchCoreProbeError(t *testing.T, tc switchCoreProbeCase, err, operationErr error) {
	t.Helper()
	if strings.HasPrefix(tc.failure, "freshness") {
		var staged probeStageError
		require.ErrorAs(t, err, &staged)
		require.Equal(t, "field read", staged.stage)
		require.ErrorContains(t, staged.err, "switch 4 link 7")
		require.ErrorContains(t, staged.err, tc.wantError)
	} else {
		require.ErrorContains(t, err, tc.wantError)
	}

	if tc.failure == "second-admission" {
		var native *dcgm.Error
		require.ErrorAs(t, err, &native)
		require.Equal(t, dcgm.DCGM_ST_BADPARAM, int(native.Code))
	} else if tc.failure != "watch" && tc.failure != "permission" {
		require.ErrorIs(t, err, operationErr)
	}
}

// switchCoreProbeValues returns zero-valued native samples or the selected read/status failure.
func switchCoreProbeValues(tc switchCoreProbeCase, index uint, read int, ids []dcgm.Short, operationErr error) ([]dcgm.FieldValue_v1, error) {
	if tc.failure == "read" {
		return nil, operationErr
	}
	if tc.failure == "freshness" && read > 1 {
		return nil, operationErr
	}
	if strings.HasPrefix(tc.failure, "freshness-") && read == 4 {
		return nil, operationErr
	}
	partial := index == 7 || tc.noneAvailable
	if strings.HasPrefix(tc.failure, "freshness") {
		partial = false
	}
	var values []dcgm.FieldValue_v1
	for _, id := range ids {
		values = append(values, switchCoreProbeSample(tc, id, read, partial))
	}
	return values, nil
}

// switchCoreProbeSample keeps each field's timestamp and availability controls independent.
func switchCoreProbeSample(tc switchCoreProbeCase, id dcgm.Short, read int, partial bool) dcgm.FieldValue_v1 {
	value := dcgm.FieldValue_v1{FieldID: id, FieldType: dcgm.DCGM_FT_INT64, TS: int64(read)}

	if strings.HasPrefix(tc.failure, "freshness-") && read >= 2 {
		value.TS = 2
		if (tc.failure == "freshness-tx" && id == dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX) || (tc.failure == "freshness-rx" && id == dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX) {
			value.TS = int64(read)
		}
	}

	if id == dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX && partial {
		value.Status = dcgm.DCGM_ST_NOT_SUPPORTED
	}
	if id == dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_RX && tc.failure == "permission" {
		value.Status = dcgm.DCGM_ST_NO_PERMISSION
	}

	return value
}

// TestSwitchCoreAvailabilityErrors checks the complete allowlist of eligibility misses.
func TestSwitchCoreAvailabilityErrors(t *testing.T) {
	for _, tc := range []struct {
		reason string
		fatal  bool
	}{
		{"no-data", false},
		{"not-supported", false},
		{"blank", false},
		{"not-found", false},
		{"no-data+blank", false},
		{"watch-failed", true},
		{"module-not-loaded", true},
		{"profiling-not-supported", true},
		{"not-permissioned", true},
		{"dcgm-status-17", true},
		{"no-data+watch-failed", true},
		{"", true},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			err := switchCoreAvailabilityError([]probedUnavailable{{Field: candidateField{ID: 781}, Reason: tc.reason}})
			if tc.fatal {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestFieldContractProbeStage preserves the cause while reporting only the qualification phase.
func TestFieldContractProbeStage(t *testing.T) {
	failure := errors.New("private field detail")
	for _, cause := range []error{nil, failure} {
		staged := probeStage("field contract validation", cause)
		if cause == nil {
			require.NoError(t, staged)
			continue
		}

		require.ErrorIs(t, staged, failure)
		require.EqualError(t, staged, "DCGM probe failed during field contract validation")
		require.NotContains(t, staged.Error(), "private field detail")
	}
}
