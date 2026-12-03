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
	"fmt"
	"slices"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
)

// ProfilingGPU is one GPU to ask for its profiling support.
type ProfilingGPU struct {
	ID    uint
	Model string
}

// GPUProfilingFields is one GPU's answer: the profiling fields it supports,
// once each and in ascending order.
type GPUProfilingFields struct {
	GPU      ProfilingGPU
	FieldIDs []uint
}

// ProfilingSupport is the result of asking every selected GPU which profiling
// fields it supports. Shared holds the fields all of them support, which are
// the only ones a watch on a group of these GPUs can hold.
type ProfilingSupport struct {
	Shared DCPCapabilities
	PerGPU []GPUProfilingFields
}

// QueryProfilingSupport asks query for each GPU's profiling groups and keeps
// the fields every GPU supports. It stops at the first failed query and
// returns an error naming that GPU's ID and model.
func QueryProfilingSupport(
	gpus []ProfilingGPU, query func(gpuID uint) ([]dcgm.MetricGroup, error),
) (ProfilingSupport, error) {
	answers := make([][]dcgm.MetricGroup, 0, len(gpus))
	perGPU := make([]GPUProfilingFields, 0, len(gpus))

	for _, gpu := range gpus {
		groups, err := query(gpu.ID)
		if err != nil {
			return ProfilingSupport{}, fmt.Errorf("query profiling support of GPU %d (%s): %w", gpu.ID, gpu.Model, err)
		}

		answers = append(answers, groups)
		perGPU = append(perGPU, GPUProfilingFields{GPU: gpu, FieldIDs: NewDCPCapabilities(groups).FieldIDs()})
	}

	return ProfilingSupport{Shared: NewSharedDCPCapabilities(answers), PerGPU: perGPU}, nil
}

// Union returns the profiling fields that at least one selected GPU supports.
// Watches keep each GPU to its own fields (see devicewatcher.SetDCPSupport), so
// counter parsing can accept every field that some GPU can report.
func (s ProfilingSupport) Union() DCPCapabilities {
	var fieldIDs []uint
	for _, gpu := range s.PerGPU {
		fieldIDs = append(fieldIDs, gpu.FieldIDs...)
	}
	if len(fieldIDs) == 0 {
		return DCPCapabilities{}
	}
	slices.Sort(fieldIDs)
	return NewDCPCapabilities([]dcgm.MetricGroup{{FieldIds: slices.Compact(fieldIDs)}})
}

// UnsharedFieldIDs returns the profiling fields that some GPU supports but not
// every GPU, once each and in ascending order. They are the fields that cannot
// be watched; nil means the GPUs agree.
func (s ProfilingSupport) UnsharedFieldIDs() []uint {
	var unshared []uint
	for _, gpu := range s.PerGPU {
		for _, fieldID := range gpu.FieldIDs {
			if !s.Shared.Supports(fieldID) {
				unshared = append(unshared, fieldID)
			}
		}
	}

	slices.Sort(unshared)
	return slices.Compact(unshared)
}
