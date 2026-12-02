/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package deviceinfo

import (
	"testing"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
)

// TestMIGLayoutFingerprint checks that hierarchy order leaves the fingerprint
// unchanged and that changes to native identities or DCGM watch bindings change it.
func TestMIGLayoutFingerprint(t *testing.T) {
	original := dcgm.MigHierarchy_v2{Count: 2}
	original.EntityList[0] = dcgm.MigHierarchyInfo_v2{
		Entity: dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_I, EntityId: 7},
		Parent: dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0},
		Info:   dcgm.MigEntityInfo{GpuUuid: "GPU-a", NvmlInstanceId: 3, NvmlMigProfileId: 4},
	}
	original.EntityList[1] = dcgm.MigHierarchyInfo_v2{
		Entity: dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_CI, EntityId: 9},
		Parent: original.EntityList[0].Entity,
		Info:   dcgm.MigEntityInfo{GpuUuid: "GPU-a", NvmlInstanceId: 3, NvmlComputeInstanceId: 2, NvmlMigProfileId: 5},
	}
	fingerprint := MIGLayoutFingerprint(original, nil)
	renumbered := original
	renumbered.EntityList[0].Entity.EntityId = 100
	renumbered.EntityList[0].Parent.EntityId = 11
	renumbered.EntityList[1].Parent.EntityId = 100
	renumbered.EntityList[1].Entity.EntityId = 101
	renumbered.EntityList[0].Info.NvmlGpuIndex = 11
	renumbered.EntityList[0], renumbered.EntityList[1] = renumbered.EntityList[1], renumbered.EntityList[0]
	assert.NotEqual(t, fingerprint, MIGLayoutFingerprint(renumbered, nil))

	reordered := original
	reordered.EntityList[0], reordered.EntityList[1] = reordered.EntityList[1], reordered.EntityList[0]
	assert.Equal(t, fingerprint, MIGLayoutFingerprint(reordered, nil))
	for _, tt := range []struct {
		name   string
		change func(*dcgm.MigHierarchy_v2)
	}{
		{"UUID", func(h *dcgm.MigHierarchy_v2) { h.EntityList[0].Info.GpuUuid = "GPU-b" }},
		{"GI identity", func(h *dcgm.MigHierarchy_v2) { h.EntityList[0].Info.NvmlInstanceId++ }},
		{"CI identity", func(h *dcgm.MigHierarchy_v2) { h.EntityList[1].Info.NvmlComputeInstanceId++ }},
		{"GI profile", func(h *dcgm.MigHierarchy_v2) { h.EntityList[0].Info.NvmlMigProfileId++ }},
		{"CI profile", func(h *dcgm.MigHierarchy_v2) { h.EntityList[1].Info.NvmlMigProfileId++ }},
		{"delete", func(h *dcgm.MigHierarchy_v2) { h.Count = 0 }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			changed := original
			tt.change(&changed)
			assert.NotEqual(t, fingerprint, MIGLayoutFingerprint(changed, nil))
		})
	}
}
