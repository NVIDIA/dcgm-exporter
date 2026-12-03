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
	"errors"
	"testing"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestQueryProfilingSupport checks the shared fields, each GPU's fields, the
// unshared fields and the union built from every GPU's answer.
func TestQueryProfilingSupport(t *testing.T) {
	newer := ProfilingGPU{ID: 0, Model: "NVIDIA H100"}
	older := ProfilingGPU{ID: 1, Model: "NVIDIA T4"}
	answers := map[uint][]dcgm.MetricGroup{
		0: {{FieldIds: []uint{1001, 1005, 1009}}},
		1: {{FieldIds: []uint{1009, 1001}}},
		2: {{FieldIds: []uint{1001, 1005, 1009}}},
	}

	tests := []struct {
		name         string
		gpus         []ProfilingGPU
		wantShared   []uint
		wantPerGPU   [][]uint
		wantUnshared []uint
		wantUnion    []uint
	}{
		{
			name:         "two models",
			gpus:         []ProfilingGPU{newer, older},
			wantShared:   []uint{1001, 1009},
			wantPerGPU:   [][]uint{{1001, 1005, 1009}, {1001, 1009}},
			wantUnshared: []uint{1005},
			wantUnion:    []uint{1001, 1005, 1009},
		},
		{
			name:       "one model",
			gpus:       []ProfilingGPU{newer, {ID: 2, Model: "NVIDIA H100"}},
			wantShared: []uint{1001, 1005, 1009},
			wantPerGPU: [][]uint{{1001, 1005, 1009}, {1001, 1005, 1009}},
			wantUnion:  []uint{1001, 1005, 1009},
		},
		{
			name: "no GPUs",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var asked []uint
			query := func(id uint) ([]dcgm.MetricGroup, error) {
				asked = append(asked, id)
				return answers[id], nil
			}

			got, err := QueryProfilingSupport(tt.gpus, query)

			require.NoError(t, err)
			assert.Equal(t, tt.wantShared, got.Shared.FieldIDs())
			assert.Equal(t, tt.wantUnshared, got.UnsharedFieldIDs())
			assert.Equal(t, tt.wantUnion, got.Union().FieldIDs())
			require.Len(t, got.PerGPU, len(tt.gpus))
			for i, gpu := range tt.gpus {
				assert.Equal(t, gpu, got.PerGPU[i].GPU)
				assert.Equal(t, tt.wantPerGPU[i], got.PerGPU[i].FieldIDs)
				assert.Equal(t, gpu.ID, asked[i])
			}
		})
	}
}

// TestQueryProfilingSupportFailedQuery checks that a failed query stops the
// work and names the GPU's ID and model.
func TestQueryProfilingSupportFailedQuery(t *testing.T) {
	failure := errors.New("profiling is not supported")
	var asked []uint
	query := func(id uint) ([]dcgm.MetricGroup, error) {
		asked = append(asked, id)
		if id == 1 {
			return nil, failure
		}
		return []dcgm.MetricGroup{{FieldIds: []uint{1001}}}, nil
	}

	gpus := []ProfilingGPU{{ID: 0, Model: "NVIDIA H200"}, {ID: 1, Model: "NVIDIA T400"}, {ID: 2, Model: "NVIDIA H200"}}
	got, err := QueryProfilingSupport(gpus, query)

	require.ErrorIs(t, err, failure)
	assert.EqualError(t, err, "query profiling support of GPU 1 (NVIDIA T400): profiling is not supported")
	assert.Equal(t, []uint{0, 1}, asked)
	assert.Nil(t, got.Shared.FieldIDs())
}
