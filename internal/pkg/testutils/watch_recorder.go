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
	"slices"
	"sync"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"go.uber.org/mock/gomock"

	mockdcgm "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/dcgmprovider"
)

// WatchPair is one entity group watched with one field group.
type WatchPair struct {
	Group      dcgm.GroupHandle
	FieldGroup dcgm.FieldHandle
}

// WatchPolicy is the update interval and retention passed to one watch call.
type WatchPolicy struct {
	IntervalUsec   int64
	MaxKeepAge     float64
	MaxKeepSamples int32
}

// WatchRecorder fakes the DCGM calls that set up and release watches. It
// hands out handles, remembers what each group and field group holds and
// records every watch, so tests can check what was really installed instead
// of what the code under test meant to install.
type WatchRecorder struct {
	// CheckWatch, when set, can reject a watch call; its error is returned
	// to the caller and the watch is not recorded. It gets the entities of the
	// watched group, the fields of the field group and the policy.
	CheckWatch func(members []dcgm.GroupEntityPair, fields []dcgm.Short, policy WatchPolicy) error

	mu              sync.Mutex
	groups          map[uintptr][]dcgm.GroupEntityPair
	fieldGroups     map[uintptr][]dcgm.Short
	watched         []WatchPair
	policies        map[WatchPair]WatchPolicy
	active          map[WatchPair]bool
	unwatched       map[WatchPair]int
	destroyedGroups map[uintptr]int
	destroyedFields map[uintptr]int
}

// NewWatchRecorder sets client up to record group, field-group and watch
// calls. Handles start at 1 and count up in creation order.
func NewWatchRecorder(client *mockdcgm.MockDCGM) *WatchRecorder {
	r := &WatchRecorder{
		groups:          map[uintptr][]dcgm.GroupEntityPair{},
		fieldGroups:     map[uintptr][]dcgm.Short{},
		policies:        map[WatchPair]WatchPolicy{},
		active:          map[WatchPair]bool{},
		unwatched:       map[WatchPair]int{},
		destroyedGroups: map[uintptr]int{},
		destroyedFields: map[uintptr]int{},
	}
	client.EXPECT().CreateGroup(gomock.Any()).DoAndReturn(func(string) (dcgm.GroupHandle, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		var group dcgm.GroupHandle
		group.SetHandle(uintptr(len(r.groups) + 1))
		r.groups[group.GetHandle()] = nil
		return group, nil
	}).AnyTimes()
	client.EXPECT().AddEntityToGroup(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(group dcgm.GroupHandle, kind dcgm.Field_Entity_Group, id uint) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.groups[group.GetHandle()] = append(r.groups[group.GetHandle()], dcgm.GroupEntityPair{EntityGroupId: kind, EntityId: id})
			return nil
		}).AnyTimes()
	client.EXPECT().FieldGroupCreate(gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, fields []dcgm.Short) (dcgm.FieldHandle, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		var handle dcgm.FieldHandle
		handle.SetHandle(uintptr(len(r.fieldGroups) + 1))
		r.fieldGroups[handle.GetHandle()] = slices.Clone(fields)
		return handle, nil
	}).AnyTimes()
	client.EXPECT().WatchFieldsWithGroupExNoRefresh(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(r.watch).AnyTimes()
	client.EXPECT().UnwatchFields(gomock.Any(), gomock.Any()).DoAndReturn(func(fields dcgm.FieldHandle, group dcgm.GroupHandle) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		pair := WatchPair{Group: group, FieldGroup: fields}
		r.unwatched[pair]++
		delete(r.active, pair)
		return nil
	}).AnyTimes()
	client.EXPECT().FieldGroupDestroy(gomock.Any()).DoAndReturn(func(fields dcgm.FieldHandle) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.destroyedFields[fields.GetHandle()]++
		return nil
	}).AnyTimes()
	client.EXPECT().DestroyGroup(gomock.Any()).DoAndReturn(func(group dcgm.GroupHandle) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.destroyedGroups[group.GetHandle()]++
		return nil
	}).AnyTimes()
	return r
}

// watch records one WatchFieldsWithGroupEx call after CheckWatch accepts it.
func (r *WatchRecorder) watch(fields dcgm.FieldHandle, group dcgm.GroupHandle, interval int64, age float64, samples int32) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	policy := WatchPolicy{interval, age, samples}
	if r.CheckWatch != nil {
		members := slices.Clone(r.groups[group.GetHandle()])
		if err := r.CheckWatch(members, slices.Clone(r.fieldGroups[fields.GetHandle()]), policy); err != nil {
			return err
		}
	}

	pair := WatchPair{Group: group, FieldGroup: fields}
	r.watched = append(r.watched, pair)
	r.policies[pair] = policy
	r.active[pair] = true
	return nil
}

// Members returns the entities added to group.
func (r *WatchRecorder) Members(group dcgm.GroupHandle) []dcgm.GroupEntityPair {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.groups[group.GetHandle()])
}

// Fields returns the fields in fieldGroup.
func (r *WatchRecorder) Fields(fieldGroup dcgm.FieldHandle) []dcgm.Short {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.fieldGroups[fieldGroup.GetHandle()])
}

// Watched returns every pair that was watched, in the order of the calls.
func (r *WatchRecorder) Watched() []WatchPair {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.watched)
}

// IsWatched reports whether pair is watched and not yet unwatched.
func (r *WatchRecorder) IsWatched(pair WatchPair) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active[pair]
}

// Policy returns the update interval and retention pair was watched with.
func (r *WatchRecorder) Policy(pair WatchPair) WatchPolicy {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.policies[pair]
}

// WatchesField reports whether a watch that is still active covers field on
// entity. Fakes use it to return values only for what DCGM really watches.
func (r *WatchRecorder) WatchesField(entity dcgm.GroupEntityPair, field dcgm.Short) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for pair := range r.active {
		if slices.Contains(r.groups[pair.Group.GetHandle()], entity) &&
			slices.Contains(r.fieldGroups[pair.FieldGroup.GetHandle()], field) {
			return true
		}
	}
	return false
}

// Covers reports whether a sample's entity and field belong to pair.
func (r *WatchRecorder) Covers(pair WatchPair, value dcgm.FieldValue_v2) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	entity := dcgm.GroupEntityPair{EntityGroupId: value.EntityGroupId, EntityId: value.EntityID}
	return slices.Contains(r.groups[pair.Group.GetHandle()], entity) &&
		slices.Contains(r.fieldGroups[pair.FieldGroup.GetHandle()], value.FieldID)
}

// ReleasedOnce reports whether every watched pair was unwatched once and
// every created group and field group was destroyed once.
func (r *WatchRecorder) ReleasedOnce() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.active) != 0 || len(r.destroyedGroups) != len(r.groups) || len(r.destroyedFields) != len(r.fieldGroups) {
		return false
	}
	for _, counts := range []map[uintptr]int{r.destroyedGroups, r.destroyedFields} {
		for _, count := range counts {
			if count != 1 {
				return false
			}
		}
	}
	for _, count := range r.unwatched {
		if count != 1 {
			return false
		}
	}
	return true
}
