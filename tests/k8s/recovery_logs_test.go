/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 * http://www.apache.org/licenses/LICENSE-2.0
 */

package k8s

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	resourcev1 "k8s.io/api/resource/v1"
)

// draPoolIdentity names the complete ResourceSlice objects recreated by the test.
type draPoolIdentity struct {
	pool       string
	generation int64
	uids       string
}

// draPoolIdentityFromSlices rejects incomplete identities before comparing them with exporter observations.
func draPoolIdentityFromSlices(slices []resourcev1.ResourceSlice) (draPoolIdentity, error) {
	if len(slices) == 0 {
		return draPoolIdentity{}, fmt.Errorf("recreated DRA pool is empty")
	}
	want := draPoolIdentity{pool: slices[0].Spec.Pool.Name, generation: slices[0].Spec.Pool.Generation}
	if want.pool == "" {
		return draPoolIdentity{}, fmt.Errorf("recreated DRA pool name is missing")
	}
	uids := make([]string, 0, len(slices))
	for _, slice := range slices {
		if slice.Spec.Pool.Name != want.pool || slice.Spec.Pool.Generation != want.generation ||
			slice.Spec.Pool.ResourceSliceCount != int64(len(slices)) || slice.UID == "" {
			return draPoolIdentity{}, fmt.Errorf("recreated DRA pool identity is incomplete or inconsistent")
		}
		uids = append(uids, string(slice.UID))
	}
	sort.Strings(uids)
	want.uids = strings.Join(uids, ",")
	return want, nil
}

// draRegistryRecoveryEvidence correlates a complete recreated cache observation with a later installed registry.
// A build begun before that observation cannot qualify, even if it completes afterward.
func draRegistryRecoveryEvidence(logs string, want draPoolIdentity, restarted bool) error {
	state := draRegistryRecoveryState{builds: map[string]bool{}}
	for _, line := range strings.Split(logs, "\n") {
		state.observe(recoveryLogFields(line), want)
	}

	if state.observed && (state.completed || (restarted && state.initial)) {
		return nil
	}
	return fmt.Errorf("no installed registry observed after recreated DRA pool %s generation %d slice UIDs %s", want.pool, want.generation, want.uids)
}

// validRecoveryReloadID rejects missing or malformed identifiers in completion evidence.
func validRecoveryReloadID(value string) bool {
	id, err := strconv.ParseUint(value, 10, 64)
	return err == nil && id != 0
}

// recoveryLogFieldPattern matches only the structured fields needed by the recovery contract.
var recoveryLogFieldPattern = regexp.MustCompile(`(?:^|\s)(msg|pool|generation|slice_uids|present|initial_sync|reload_id)=("(?:\\.|[^"\\])*"|[^\s]+)`)

// recoveryLogFields reads slog JSON or text without depending on timestamp or severity formatting.
func recoveryLogFields(line string) map[string]string {
	fields := map[string]string{}
	if strings.HasPrefix(strings.TrimSpace(line), "{") {
		var record map[string]json.RawMessage
		if json.Unmarshal([]byte(line), &record) != nil {
			return fields
		}
		for key, raw := range record {
			var value string
			if json.Unmarshal(raw, &value) == nil {
				fields[key] = value
			} else {
				fields[key] = string(raw)
			}
		}
		return fields
	}
	for _, match := range recoveryLogFieldPattern.FindAllStringSubmatch(line, -1) {
		value := match[2]
		if strings.HasPrefix(value, `"`) {
			decoded, err := strconv.Unquote(value)
			if err != nil {
				continue
			}
			value = decoded
		}
		fields[match[1]] = value
	}
	return fields
}

// draRegistryRecoveryState tracks builds started after a complete matching pool observation.
type draRegistryRecoveryState struct {
	observed, initial, completed bool
	builds                       map[string]bool
}

// observe advances recovery evidence in log order and discards it when the pool changes.
func (s *draRegistryRecoveryState) observe(fields map[string]string, want draPoolIdentity) {
	switch fields["msg"] {
	case "DRA ResourceSlice pool observed":
		if fields["pool"] != want.pool {
			return
		}

		matching := fields["present"] == "true" && fields["generation"] == strconv.FormatInt(want.generation, 10) && fields["slice_uids"] == want.uids
		if !matching {
			s.observed, s.initial, s.completed = false, false, false
			clear(s.builds)
			return
		}

		s.observed = true
		s.initial = s.initial || fields["initial_sync"] == "true"
	case "Hot reload triggered - building new registry":
		if s.observed && validRecoveryReloadID(fields["reload_id"]) {
			s.builds[fields["reload_id"]] = true
		}
	case "Hot reload complete":
		if s.builds[fields["reload_id"]] {
			s.completed = true
		}
	}
}
