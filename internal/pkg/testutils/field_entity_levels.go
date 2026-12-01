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

package testutils

import (
	"fmt"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"go.uber.org/mock/gomock"

	mockdcgm "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/dcgmprovider"
)

// dcgmFieldEntityLevels holds the entity level that DCGM 4.7.1 returns from
// FieldGetByID for the fields tests resolve. DCGM keeps a field's values on
// entities of this level and above: FE_GPU_CI fields also on GPU instances and
// GPUs, FE_GPU_I fields also on GPUs, FE_GPU fields on GPUs only, and FE_NONE
// fields are not tied to an entity.
var dcgmFieldEntityLevels = map[dcgm.Short]dcgm.Field_Entity_Group{
	dcgm.DCGM_FI_DRIVER_VERSION:           dcgm.FE_NONE,
	dcgm.DCGM_FI_DEV_NAME:                 dcgm.FE_GPU_CI,
	dcgm.DCGM_FI_DEV_BRAND:                dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_SERIAL:               dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_UUID:                 dcgm.FE_GPU_CI,
	dcgm.DCGM_FI_DEV_MINOR_NUMBER:         dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_PCI_BUSID:            dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_PCI_COMBINED_ID:      dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_MIG_MODE:             dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_SM_CLOCK:             dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_MEM_CLOCK:            dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_CLOCKS_EVENT_REASONS: dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_MEMORY_TEMP:          dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_GPU_TEMP:             dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_POWER_USAGE:          dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_POWER_USAGE_INSTANT:  dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_GPU_UTIL:             dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_MEM_COPY_UTIL:        dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_ENC_UTIL:             dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_DEC_UTIL:             dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_XID_ERRORS:           dcgm.FE_GPU_CI,
	dcgm.DCGM_FI_DEV_PCIE_MAX_LINK_GEN:    dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_PCIE_MAX_LINK_WIDTH:  dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_PCIE_LINK_GEN:        dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_PCIE_LINK_WIDTH:      dcgm.FE_GPU,
	dcgm.DCGM_FI_DEV_FB_TOTAL:             dcgm.FE_GPU_CI,
	dcgm.DCGM_FI_DEV_FB_FREE:              dcgm.FE_GPU_CI,
	dcgm.DCGM_FI_DEV_FB_USED:              dcgm.FE_GPU_CI,
	dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE:    dcgm.FE_GPU_CI,
	dcgm.DCGM_FI_PROF_SM_ACTIVE:           dcgm.FE_GPU_CI,
	dcgm.DCGM_FI_PROF_PIPE_TENSOR_ACTIVE:  dcgm.FE_GPU_CI,
	dcgm.DCGM_FI_PROF_DRAM_ACTIVE:         dcgm.FE_GPU_I,
	dcgm.DCGM_FI_PROF_PCIE_TX_BYTES:       dcgm.FE_GPU,
	dcgm.DCGM_FI_PROF_PCIE_RX_BYTES:       dcgm.FE_GPU,
}

// FieldEntityLevel returns the metadata DCGM returns from FieldGetByID for
// field, with the entity level DCGM declares for it. It returns an error for a
// field whose level is not recorded, the way DCGM fails for an unknown field.
func FieldEntityLevel(field dcgm.Short) (dcgm.FieldMeta, error) {
	level, ok := dcgmFieldEntityLevels[field]
	if !ok {
		return dcgm.FieldMeta{}, fmt.Errorf("no recorded DCGM entity level for field %d", field)
	}

	// Scope 1 identifies entity fields; scope 0 identifies global fields and
	// is valid only with FE_NONE, matching native field metadata.
	scope := 1
	if level == dcgm.FE_NONE {
		scope = 0
	}
	return dcgm.FieldMeta{FieldID: field, Scope: scope, EntityLevel: level}, nil
}

// ExpectFieldEntityLevels makes client answer every FieldGetByID call with
// FieldEntityLevel, so field resolution in tests uses the entity levels DCGM
// declares instead of levels chosen by each test.
func ExpectFieldEntityLevels(client *mockdcgm.MockDCGM) {
	client.EXPECT().FieldGetByID(gomock.Any()).DoAndReturn(FieldEntityLevel).AnyTimes()
}
