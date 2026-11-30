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

package devicewatcher

import (
	"testing"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockdcgm "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
)

// TestFieldSelectionReportingScopes keeps native aliases from introducing new output scopes.
func TestFieldSelectionReportingScopes(t *testing.T) {
	for _, tt := range []struct {
		name             string
		id               dcgm.Short
		declared, target dcgm.Field_Entity_Group
		want             bool
	}{
		{"CPU temperature at CPU", dcgm.DCGM_FI_DEV_CPU_TEMP_CELSIUS, dcgm.FE_CPU, dcgm.FE_CPU, true},
		{"CPU temperature not core output", dcgm.DCGM_FI_DEV_CPU_TEMP_CELSIUS, dcgm.FE_CPU, dcgm.FE_CPU_CORE, false},
		{"CPU power not core output", dcgm.DCGM_FI_DEV_CPU_POWER_WATTS, dcgm.FE_CPU, dcgm.FE_CPU_CORE, false},
		{"aggregate core utilization", dcgm.DCGM_FI_DEV_CPU_UTIL_RATIO, dcgm.FE_CPU_CORE, dcgm.FE_CPU, true},
		{"aggregate core clock unsupported", dcgm.DCGM_FI_DEV_CPU_CLOCK_CURRENT, dcgm.FE_CPU_CORE, dcgm.FE_CPU, false},
		{"core clock at core", dcgm.DCGM_FI_DEV_CPU_CLOCK_CURRENT, dcgm.FE_CPU_CORE, dcgm.FE_CPU_CORE, true},
		{"switch throughput not switch output", dcgm.DCGM_FI_DEV_NVSWITCH_LINK_THROUGHPUT_TX, dcgm.FE_LINK, dcgm.FE_SWITCH, false},
		{"switch temperature not link output", dcgm.DCGM_FI_DEV_NVSWITCH_TEMPERATURE_CURRENT, dcgm.FE_SWITCH, dcgm.FE_LINK, false},
		{"vGPU license remains GPU eligible", dcgm.DCGM_FI_DEV_VGPU_LICENSE_STATUS, dcgm.FE_VGPU, dcgm.FE_GPU, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			native := mockdcgm.NewMockDCGM(gomock.NewController(t))
			native.EXPECT().FieldGetByID(tt.id).Return(dcgm.FieldMeta{FieldID: tt.id, Scope: 1, EntityLevel: tt.declared}, nil)
			got, err := NewDeviceWatcherWithClient(native).GetDeviceFields([]counters.Counter{{FieldID: tt.id}}, tt.target)
			require.NoError(t, err)
			if tt.want {
				require.Equal(t, []dcgm.Short{tt.id}, got.Fields)
			} else {
				require.Empty(t, got.Fields)
			}
		})
	}
}

// TestFieldSelectionRejectsInvalidMetadata validates metadata even outside the reporting policy.
func TestFieldSelectionRejectsInvalidMetadata(t *testing.T) {
	for _, tt := range []struct {
		name   string
		meta   dcgm.FieldMeta
		target dcgm.Field_Entity_Group
	}{
		{"mismatched identity", dcgm.FieldMeta{FieldID: 151, Scope: 1, EntityLevel: dcgm.FE_GPU}, dcgm.FE_CPU_CORE},
		{"inconsistent global scope", dcgm.FieldMeta{FieldID: 150, Scope: 0, EntityLevel: dcgm.FE_GPU}, dcgm.FE_CPU_CORE},
		{"unknown declared group", dcgm.FieldMeta{FieldID: 150, Scope: 1, EntityLevel: dcgm.FE_COUNT}, dcgm.FE_CPU},
		{"unclassified link field", dcgm.FieldMeta{FieldID: 150, Scope: 1, EntityLevel: dcgm.FE_LINK}, dcgm.FE_LINK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			native := mockdcgm.NewMockDCGM(gomock.NewController(t))
			native.EXPECT().FieldGetByID(dcgm.Short(150)).Return(tt.meta, nil)
			got, err := NewDeviceWatcherWithClient(native).GetDeviceFields([]counters.Counter{{FieldID: 150}}, tt.target)
			require.Error(t, err)
			require.Empty(t, got.Fields)
		})
	}
}
