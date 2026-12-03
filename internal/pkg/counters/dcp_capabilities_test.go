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

package counters

import (
	"slices"
	"testing"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
)

// TestNewSharedDCPCapabilities checks that the shared snapshot keeps only the
// profiling fields found in every GPU's answer.
func TestNewSharedDCPCapabilities(t *testing.T) {
	newerModel := []dcgm.MetricGroup{
		{Major: 0, Minor: 0, FieldIds: []uint{1001, 1002, 1003}},
		{Major: 1, Minor: 0, FieldIds: []uint{1004, 1005}},
	}
	olderModel := []dcgm.MetricGroup{
		{Major: 0, Minor: 0, FieldIds: []uint{1001, 1002}},
		{Major: 2, Minor: 0, FieldIds: []uint{1005, 1009}},
	}

	tests := []struct {
		name   string
		perGPU [][]dcgm.MetricGroup
		want   []uint
	}{
		{
			name:   "two models keep the fields both support",
			perGPU: [][]dcgm.MetricGroup{newerModel, olderModel},
			want:   []uint{1001, 1002, 1005},
		},
		{
			name:   "answer order does not matter",
			perGPU: [][]dcgm.MetricGroup{olderModel, newerModel},
			want:   []uint{1001, 1002, 1005},
		},
		{
			name:   "one model keeps its whole answer",
			perGPU: [][]dcgm.MetricGroup{newerModel, newerModel},
			want:   []uint{1001, 1002, 1003, 1004, 1005},
		},
		{
			name:   "one GPU keeps its whole answer",
			perGPU: [][]dcgm.MetricGroup{olderModel},
			want:   []uint{1001, 1002, 1005, 1009},
		},
		{
			name:   "a GPU with an empty answer leaves no profiling fields",
			perGPU: [][]dcgm.MetricGroup{newerModel, nil},
			want:   nil,
		},
		{
			name:   "nil input leaves no profiling fields",
			perGPU: nil,
			want:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewSharedDCPCapabilities(tt.perGPU)

			assert.Equal(t, tt.want, got.FieldIDs())
			for _, field := range []uint{1001, 1002, 1003, 1004, 1005, 1009} {
				assert.Equal(t, slices.Contains(tt.want, field), got.Supports(field), "field %d", field)
			}
		})
	}
}

// TestNewSharedDCPCapabilitiesCopiesAnswers checks that changing a DCGM answer
// after the snapshot is built does not change the snapshot.
func TestNewSharedDCPCapabilitiesCopiesAnswers(t *testing.T) {
	answer := []dcgm.MetricGroup{{FieldIds: []uint{1001, 1002}}}

	got := NewSharedDCPCapabilities([][]dcgm.MetricGroup{answer, answer})
	answer[0].FieldIds[0] = 1009

	assert.Equal(t, []uint{1001, 1002}, got.FieldIDs())
}

// TestDCPCapabilitiesFieldIDs checks that FieldIDs lists each supported field
// once, in ascending order, even when DCGM repeats a field across groups.
func TestDCPCapabilitiesFieldIDs(t *testing.T) {
	got := NewDCPCapabilities([]dcgm.MetricGroup{
		{FieldIds: []uint{1005, 1001}},
		{FieldIds: []uint{1001, 1003}},
	})

	assert.Equal(t, []uint{1001, 1003, 1005}, got.FieldIDs())
	assert.Nil(t, DCPCapabilities{}.FieldIDs())
}
