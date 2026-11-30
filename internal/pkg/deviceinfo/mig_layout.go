/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package deviceinfo

import (
	"fmt"
	"slices"
	"strings"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
)

// MIGLayoutFingerprint describes stable MIG identities and their DCGM watch
// bindings, independent of hierarchy enumeration order. A nil selection includes every GPU;
// an empty selection includes none. It makes no native calls.
func MIGLayoutFingerprint(hierarchy dcgm.MigHierarchy_v2, selected map[string]struct{}) string {
	return fingerprintMIGEntries(migLayoutEntries(hierarchy), selected)
}

// migLayoutEntries normalizes the already-discovered hierarchy once per use.
// Grouping by stable parent UUID lets a published candidate reuse this data.
func migLayoutEntries(hierarchy dcgm.MigHierarchy_v2) map[string][]string {
	entries := make(map[string][]string)
	for i := uint(0); i < min(hierarchy.Count, uint(len(hierarchy.EntityList))); i++ {
		entity := hierarchy.EntityList[i]
		if entity.Entity.EntityGroupId != dcgm.FE_GPU_I && entity.Entity.EntityGroupId != dcgm.FE_GPU_CI {
			continue
		}

		info := entity.Info
		computeID := uint(0)
		if entity.Entity.EntityGroupId == dcgm.FE_GPU_CI {
			computeID = info.NvmlComputeInstanceId
		}

		entries[info.GpuUuid] = append(entries[info.GpuUuid], fmt.Sprintf("%d:%q:%d:%d:%d:%d:%d", entity.Entity.EntityGroupId, info.GpuUuid, info.NvmlInstanceId, computeID, info.NvmlMigProfileId, entity.Entity.EntityId, entity.Parent.EntityId))
	}

	return entries
}

// fingerprintMIGEntries applies the published GPU selection to normalized
// identities. The selection and entries remain immutable after publication.
func fingerprintMIGEntries(byUUID map[string][]string, selected map[string]struct{}) string {
	var entries []string
	for uuid, gpuEntries := range byUUID {
		if selected != nil {
			if _, included := selected[uuid]; !included {
				continue
			}
		}

		entries = append(entries, gpuEntries...)
	}

	slices.Sort(entries)

	return strings.Join(entries, "\n")
}

// MIGLayout returns the candidate's cached layout for the published selection.
// An unavailable hierarchy builds no MIG watches and has an empty fingerprint;
// a later successful check can discover partitions absent from that candidate.
func (s *Info) MIGLayout(selected map[string]struct{}) string {
	return fingerprintMIGEntries(s.migLayout, selected)
}
