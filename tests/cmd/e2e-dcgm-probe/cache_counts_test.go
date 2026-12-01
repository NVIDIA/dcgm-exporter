/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 * http://www.apache.org/licenses/LICENSE-2.0
 */

package main

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"

	"github.com/NVIDIA/dcgm-exporter/tests/internal/dcgmprobe"
)

// cacheUUIDValue creates a decoded native string response without calling DCGM.
func cacheUUIDValue(gpuID uint, uuid string) dcgm.FieldValue_v2 {
	return dcgm.FieldValue_v2{
		EntityGroupId: dcgm.FE_GPU, EntityID: gpuID,
		FieldID: dcgm.DCGM_FI_DEV_GPU_UUID, FieldType: dcgm.DCGM_FT_STRING, StringValue: &uuid,
	}
}

// TestPopulateCacheEntityLabelsBatchesParents requires one static UUID query for whole GPUs and shared MIG parents.
func TestPopulateCacheEntityLabelsBatchesParents(t *testing.T) {
	gpu0 := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0}
	gpu3 := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 3}
	gi7 := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_I, EntityId: 7}
	gi8 := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_I, EntityId: 8}
	hierarchy := dcgm.MigHierarchy_v2{Count: 2}
	hierarchy.EntityList[0] = dcgm.MigHierarchyInfo_v2{Entity: gi7, Parent: gpu0, Info: dcgm.MigEntityInfo{NvmlInstanceId: 2}}
	hierarchy.EntityList[1] = dcgm.MigHierarchyInfo_v2{Entity: gi8, Parent: gpu0, Info: dcgm.MigEntityInfo{NvmlInstanceId: 9}}
	calls := 0
	query := func(entities []dcgm.GroupEntityPair, fields []dcgm.Short, flags uint) ([]dcgm.FieldValue_v2, error) {
		calls++
		if !reflect.DeepEqual(entities, []dcgm.GroupEntityPair{gpu3, gpu0}) ||
			!reflect.DeepEqual(fields, []dcgm.Short{dcgm.DCGM_FI_DEV_GPU_UUID}) || flags != dcgm.DCGM_FV_FLAG_LIVE_DATA {
			t.Fatalf("query entities=%v fields=%v flags=%d, want one live UUID batch for parent GPUs", entities, fields, flags)
		}
		// Deliberately return the opposite order to require response entity matching.
		return []dcgm.FieldValue_v2{cacheUUIDValue(0, "GPU-parent"), cacheUUIDValue(3, "GPU-other")}, nil
	}
	report := dcgmprobe.CacheCounts{}
	err := populateCacheEntityLabelsWithQuery(&report, []dcgm.GroupEntityPair{gpu3, gi7, gi8, gpu0}, &hierarchy, query)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("native query calls=%d, want 1", calls)
	}
	want := map[string]map[string]string{
		cacheEntityKey(gpu3): {"gpu": "3", "UUID": "GPU-other"},
		cacheEntityKey(gpu0): {"gpu": "0", "UUID": "GPU-parent"},
		cacheEntityKey(gi7):  {"gpu": "0", "UUID": "GPU-parent", "GPU_I_ID": "2"},
		cacheEntityKey(gi8):  {"gpu": "0", "UUID": "GPU-parent", "GPU_I_ID": "9"},
	}
	if !reflect.DeepEqual(report.EntityLabels, want) {
		t.Fatalf("labels=%v, want %v", report.EntityLabels, want)
	}
}

// TestPopulateCacheEntityLabelsRejectsInvalidUUIDs prevents bad native metadata from becoming exporter identities.
func TestPopulateCacheEntityLabelsRejectsInvalidUUIDs(t *testing.T) {
	gpu0 := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 0}
	gpu1 := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: 1}
	for _, tt := range []struct {
		name string
		edit func([]dcgm.FieldValue_v2) []dcgm.FieldValue_v2
		want string
	}{
		{"missing response", func(v []dcgm.FieldValue_v2) []dcgm.FieldValue_v2 { return v[:1] }, "got 1 UUID values for 2 GPUs"},
		{"wrong group", func(v []dcgm.FieldValue_v2) []dcgm.FieldValue_v2 { v[0].EntityGroupId = dcgm.FE_GPU_I; return v }, "unexpected UUID response"},
		{"unrequested GPU", func(v []dcgm.FieldValue_v2) []dcgm.FieldValue_v2 { v[0].EntityID = 99; return v }, "unexpected UUID response"},
		{"wrong field", func(v []dcgm.FieldValue_v2) []dcgm.FieldValue_v2 {
			v[0].FieldID = dcgm.DCGM_FI_DEV_GPU_TEMP_CELSIUS
			return v
		}, "unexpected UUID response"},
		{"native status", func(v []dcgm.FieldValue_v2) []dcgm.FieldValue_v2 { v[0].Status = dcgm.DCGM_ST_NO_DATA; return v }, "invalid UUID for GPU 0"},
		{"wrong type", func(v []dcgm.FieldValue_v2) []dcgm.FieldValue_v2 { v[0].FieldType = dcgm.DCGM_FT_INT64; return v }, "invalid UUID for GPU 0"},
		{"missing UUID", func(v []dcgm.FieldValue_v2) []dcgm.FieldValue_v2 { v[0].StringValue = nil; return v }, "invalid UUID for GPU 0"},
		{"empty UUID", func(v []dcgm.FieldValue_v2) []dcgm.FieldValue_v2 { v[0] = cacheUUIDValue(0, ""); return v }, "invalid UUID for GPU 0"},
		{"whitespace UUID", func(v []dcgm.FieldValue_v2) []dcgm.FieldValue_v2 { v[0] = cacheUUIDValue(0, "  "); return v }, "invalid UUID for GPU 0"},
		{"duplicate GPU", func(v []dcgm.FieldValue_v2) []dcgm.FieldValue_v2 { v[1] = v[0]; return v }, "duplicate UUID for GPU 0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			report := dcgmprobe.CacheCounts{}
			calls := 0
			err := populateCacheEntityLabelsWithQuery(&report, []dcgm.GroupEntityPair{gpu0, gpu1}, nil,
				func([]dcgm.GroupEntityPair, []dcgm.Short, uint) ([]dcgm.FieldValue_v2, error) {
					calls++
					return tt.edit([]dcgm.FieldValue_v2{cacheUUIDValue(0, "GPU-0"), cacheUUIDValue(1, "GPU-1")}), nil
				})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error=%v, want %q", err, tt.want)
			}
			if calls != 1 || len(report.EntityLabels) != 0 {
				t.Fatalf("calls=%d labels=%v, want one query and no invalid identities", calls, report.EntityLabels)
			}
		})
	}
	sentinel := errors.New("native UUID query failed")
	report := dcgmprobe.CacheCounts{}
	err := populateCacheEntityLabelsWithQuery(&report, []dcgm.GroupEntityPair{gpu0}, nil,
		func([]dcgm.GroupEntityPair, []dcgm.Short, uint) ([]dcgm.FieldValue_v2, error) { return nil, sentinel })
	if !errors.Is(err, sentinel) {
		t.Fatalf("error=%v, want wrapped native failure", err)
	}
}

// TestPopulateCacheEntityLabelsRejectsUnresolvedInstances prevents a MIG ID being queried as a GPU ID.
func TestPopulateCacheEntityLabelsRejectsUnresolvedInstances(t *testing.T) {
	invalidHierarchy := &dcgm.MigHierarchy_v2{}
	invalidHierarchy.Count = uint(len(invalidHierarchy.EntityList)) + 1
	for _, tt := range []struct {
		name      string
		entities  []dcgm.GroupEntityPair
		hierarchy *dcgm.MigHierarchy_v2
		want      string
	}{
		{name: "missing GI parent", entities: []dcgm.GroupEntityPair{{EntityGroupId: dcgm.FE_GPU_I, EntityId: 7}}, hierarchy: &dcgm.MigHierarchy_v2{}, want: "no parent GPU"},
		{name: "unsupported compute instance", entities: []dcgm.GroupEntityPair{{EntityGroupId: dcgm.FE_GPU_CI, EntityId: 9}}, want: "unsupported entity"},
		{name: "invalid hierarchy count", entities: []dcgm.GroupEntityPair{{EntityGroupId: dcgm.FE_GPU, EntityId: 0}}, hierarchy: invalidHierarchy, want: "invalid MIG hierarchy count"},
		{name: "empty selection"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			report := dcgmprobe.CacheCounts{}
			err := populateCacheEntityLabelsWithQuery(&report, tt.entities, tt.hierarchy,
				func([]dcgm.GroupEntityPair, []dcgm.Short, uint) ([]dcgm.FieldValue_v2, error) {
					t.Fatal("unresolved or empty selection must not make a native UUID query")
					return nil, nil
				})
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error=%v, want %q", err, tt.want)
			}
		})
	}
}
