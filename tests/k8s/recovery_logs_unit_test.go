/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 * http://www.apache.org/licenses/LICENSE-2.0
 */

package k8s

import (
	"strings"
	"testing"

	resourcev1 "k8s.io/api/resource/v1"
)

// TestDRARegistryRecoveryEvidence rejects removal and stale-build completions for a recreated pool.
func TestDRARegistryRecoveryEvidence(t *testing.T) {
	want := draPoolIdentity{pool: "node-a", generation: 2, uids: "uid-a,uid-b"}
	observation := `level=INFO msg="DRA ResourceSlice pool observed" pool=node-a generation=2 slice_uids=uid-a,uid-b present=true initial_sync=false`
	initial := strings.Replace(observation, "initial_sync=false", "initial_sync=true", 1)
	removal := `level=INFO msg="DRA ResourceSlice pool observed" pool=node-a generation=1 slice_uids="" present=false initial_sync=false`
	start := `level=INFO msg="Hot reload triggered - building new registry" reload_id=12`
	complete := `level=INFO msg="Hot reload complete" reload_id=12`
	for _, tt := range []struct {
		name          string
		lines         []string
		restarted, ok bool
	}{
		{name: "recreated pool and completed build", lines: []string{observation, start, complete}, ok: true},
		{name: "old removal completion", lines: []string{removal, start, observation, complete}},
		{name: "build started before marker", lines: []string{start, observation, complete}},
		{name: "unrelated completion", lines: []string{observation, start, strings.Replace(complete, "12", "13", 1)}},
		{name: "coalesced removal and recreation", lines: []string{removal, observation, start, complete}, ok: true},
		{name: "wrong pool", lines: []string{strings.Replace(observation, "node-a", "node-b", 1), start, complete}},
		{name: "wrong generation", lines: []string{strings.Replace(observation, "generation=2", "generation=1", 1), start, complete}},
		{name: "old UIDs", lines: []string{strings.Replace(observation, "uid-a,uid-b", "old-a,old-b", 1), start, complete}},
		{name: "pool removed after build", lines: []string{observation, start, complete, removal}},
		{name: "new process initial cache", lines: []string{`msg="HTTP server started - ready to serve metrics"`, initial}, restarted: true, ok: true},
		{name: "unchanged process initial cache cannot replace reload", lines: []string{initial}},
		{name: "restarted process ready only", lines: []string{`msg="HTTP server started - ready to serve metrics"`}, restarted: true},
		{name: "restarted process wrong initial identity", lines: []string{strings.Replace(initial, "uid-a,uid-b", "old-a,old-b", 1)}, restarted: true},
		{name: "restarted process later completed rebuild", lines: []string{observation, start, complete}, restarted: true, ok: true},
		{name: "JSON correlated completion", lines: []string{
			`{"msg":"DRA ResourceSlice pool observed","pool":"node-a","generation":2,"slice_uids":"uid-a,uid-b","present":true,"initial_sync":false}`,
			`{"msg":"Hot reload triggered - building new registry","reload_id":12}`,
			`{"msg":"Hot reload complete","reload_id":12}`,
		}, ok: true},
		{name: "missing reload ID", lines: []string{observation, `msg="Hot reload triggered - building new registry"`, `msg="Hot reload complete"`}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := draRegistryRecoveryEvidence(strings.Join(tt.lines, "\n"), want, tt.restarted)
			if (err == nil) != tt.ok {
				t.Fatalf("evidence=%v, want success %t", err, tt.ok)
			}
		})
	}
}

// TestDRAPoolRecoveryIdentity uses exact sorted object UIDs rather than only a possibly repeated generation.
func TestDRAPoolRecoveryIdentity(t *testing.T) {
	first, second := gpuSlice("slice-b", "node-a"), gpuSlice("slice-a", "node-a")
	first.Spec.Pool.ResourceSliceCount = 2
	second.Spec.Pool.ResourceSliceCount = 2
	got, err := draPoolIdentityFromSlices([]resourcev1.ResourceSlice{first, second})
	if err != nil {
		t.Fatal(err)
	}
	if got.pool != "pool" || got.generation != 1 || got.uids != "slice-a,slice-b" {
		t.Fatalf("unexpected pool identity: %+v", got)
	}
	second.UID = ""
	if _, err := draPoolIdentityFromSlices([]resourcev1.ResourceSlice{first, second}); err == nil {
		t.Fatal("missing recreated object UID accepted")
	}
}
