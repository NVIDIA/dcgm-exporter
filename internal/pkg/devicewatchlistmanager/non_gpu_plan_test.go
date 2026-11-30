/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at http://www.apache.org/licenses/LICENSE-2.0
 */

package devicewatchlistmanager

import (
	"testing"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockdcgm "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatcher"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/testutils"
)

// TestNonGPUPlanMembership checks real resolution, reads, watches and source views against selected native IDs.
func TestNonGPUPlanMembership(t *testing.T) {
	for _, kind := range []dcgm.Field_Entity_Group{dcgm.FE_CPU, dcgm.FE_CPU_CORE, dcgm.FE_SWITCH} {
		t.Run(kind.String(), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			client := mockdcgm.NewMockDCGM(ctrl)
			recorder := testutils.NewWatchRecorder(client)
			field, level := dcgm.DCGM_FI_DEV_CPU_UTIL_RATIO, dcgm.FE_CPU_CORE
			var info deviceinfo.Provider
			if kind == dcgm.FE_SWITCH {
				field, level = dcgm.DCGM_FI_DEV_NVSWITCH_TEMPERATURE_CURRENT, dcgm.FE_SWITCH
				info = testutils.MockSwitchDeviceInfo(ctrl, 2, nil, map[uint]bool{0: true}, nil, kind)
			} else {
				info = testutils.MockCPUDeviceInfo(ctrl, 2, map[int][]uint{0: {0, 1}, 1: {2}}, map[uint]bool{0: true}, map[testutils.WatchedEntityKey]bool{{ParentID: 0, ChildID: 0}: true}, kind)
			}
			client.EXPECT().FieldGetByID(gomock.Any()).DoAndReturn(func(id dcgm.Short) (dcgm.FieldMeta, error) {
				if id == dcgm.DCGM_FI_DRIVER_VERSION {
					return dcgm.FieldMeta{FieldID: id, EntityLevel: dcgm.FE_NONE}, nil
				}
				require.Equal(t, field, id)
				return dcgm.FieldMeta{FieldID: id, Scope: 1, EntityLevel: level}, nil
			}).AnyTimes()
			cfg := appconfig.DefaultConfig()
			selected := counters.CounterList{{FieldID: field, PromType: "gauge"}, {FieldID: dcgm.DCGM_FI_DRIVER_VERSION, PromType: "label"}}
			manager := NewWatchListManager(selected, cfg)
			list, err := manager.WatchListFor(kind, info, devicewatcher.NewDeviceWatcherWithClient(client), 1000)
			require.NoError(t, err)
			reads, err := list.Reads()
			require.NoError(t, err)
			require.Len(t, reads, 1)
			require.Equal(t, dcgm.GroupEntityPair{EntityGroupId: kind, EntityId: 0}, reads[0].Entity.Entity)
			require.ElementsMatch(t, []dcgm.Short{field, dcgm.DCGM_FI_DRIVER_VERSION}, reads[0].Fields)
			watched, err := list.Watch()
			require.NoError(t, err)
			require.Len(t, recorder.Watched(), 1)
			pair := recorder.Watched()[0]
			require.Equal(t, []dcgm.GroupEntityPair{{EntityGroupId: kind, EntityId: 0}}, recorder.Members(pair.Group))
			require.ElementsMatch(t, reads[0].Fields, recorder.Fields(pair.FieldGroup))
			view, err := list.SourceView([]dcgm.Short{field})
			require.NoError(t, err)
			sourceReads, err := view.Reads()
			require.NoError(t, err)
			require.Len(t, sourceReads, 1)
			require.Equal(t, reads[0].Entity.Entity, sourceReads[0].Entity.Entity)
			require.Equal(t, []dcgm.Short{field}, sourceReads[0].Fields)
			require.Equal(t, []dcgm.Short{dcgm.DCGM_FI_DRIVER_VERSION}, view.LabelDeviceFields())
			originalReads, err := list.Reads()
			require.NoError(t, err)
			require.Equal(t, reads, originalReads)
			watched.Close()
			watched.Close()
			require.True(t, recorder.ReleasedOnce())
		})
	}
}
