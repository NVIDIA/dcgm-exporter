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

package devicewatcher

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicemonitoring"
)

// DCGM refuses a watch on a group of GPUs when any of them lacks a watched
// profiling (DCGM_FI_PROF_*) field. Rather than watching only the fields every
// GPU supports, GPU watches with profiling fields split their entities into one
// DCGM group per distinct set of supported fields, so each GPU keeps the fields
// its own model supports.
//
// dcpSupport holds the per-GPU answers that both watch registration and
// scrape-time field selection read, so the two always agree. If they did not, a
// scrape would request a profiling field that was never watched for an entity,
// get DCGM_ST_NOT_WATCHED, and enter the profiling watch repair loop. client is
// the DCGM client that produced the answers; watches and scrapes through any
// other client keep a single group with unfiltered fields.
var dcpSupport = struct {
	sync.RWMutex
	client dcgmprovider.DCGM
	perGPU map[uint]map[dcgm.Short]bool
	shared map[dcgm.Short]bool
}{}

// SetDCPSupport records the profiling fields each GPU supports, as reported by
// client. A GPU missing from support.PerGPU (for example one DCGM could not
// reach) is treated as supporting only support.Shared.
func SetDCPSupport(client dcgmprovider.DCGM, support counters.ProfilingSupport) {
	perGPU := make(map[uint]map[dcgm.Short]bool, len(support.PerGPU))
	for _, gpu := range support.PerGPU {
		perGPU[gpu.GPU.ID] = dcpFieldSet(gpu.FieldIDs)
	}

	dcpSupport.Lock()
	defer dcpSupport.Unlock()
	dcpSupport.client = client
	dcpSupport.perGPU = perGPU
	dcpSupport.shared = dcpFieldSet(support.Shared.FieldIDs())
}

// ResetDCPSupport forgets all per-GPU profiling support, returning watches to
// a single group per scope until the next SetDCPSupport.
func ResetDCPSupport() {
	dcpSupport.Lock()
	defer dcpSupport.Unlock()
	dcpSupport.client = nil
	dcpSupport.perGPU = nil
	dcpSupport.shared = nil
}

// ReadFieldFilter narrows the fields a scrape reads on an entity to those its
// watches hold. Watch lists use it when their watcher implements it.
type ReadFieldFilter interface {
	// ReadFields returns fields without the ones not watched on entity. It
	// returns fields itself when nothing is dropped.
	ReadFields(entity devicemonitoring.Info, fields []dcgm.Short) []dcgm.Short
}

// ReadFields drops the profiling fields that were not watched for a GPU
// entity's GPU, because reading one returns DCGM_ST_NOT_WATCHED. Other
// entities and fields are returned unchanged.
func (d *DeviceWatcher) ReadFields(entity devicemonitoring.Info, fields []dcgm.Short) []dcgm.Short {
	switch entity.Entity.EntityGroupId {
	case dcgm.FE_GPU, dcgm.FE_GPU_I, dcgm.FE_GPU_CI:
		return filterUnwatchedDCPFields(d.dcgmClient(), entity.DeviceInfo, fields)
	default:
		return fields
	}
}

// filterUnwatchedDCPFields drops the profiling fields that were not watched
// for the device's GPU through client, leaving other fields untouched. It
// returns fields unchanged when client has no recorded support.
func filterUnwatchedDCPFields(client dcgmprovider.DCGM, device dcgm.Device, fields []dcgm.Short) []dcgm.Short {
	supported, ok := dcpSupportForGPU(client, device.GPU)
	if !ok {
		return fields
	}
	return filterFieldsForSupport(fields, supported)
}

// dcpSupportActive reports whether client has recorded per-GPU support.
func dcpSupportActive(client dcgmprovider.DCGM) bool {
	dcpSupport.RLock()
	defer dcpSupport.RUnlock()
	return client != nil && dcpSupport.client == client
}

// dcpSupportForGPU returns the profiling fields gpu supports through client.
func dcpSupportForGPU(client dcgmprovider.DCGM, gpu uint) (map[dcgm.Short]bool, bool) {
	dcpSupport.RLock()
	defer dcpSupport.RUnlock()
	if client == nil || dcpSupport.client != client {
		return nil, false
	}
	if supported, ok := dcpSupport.perGPU[gpu]; ok {
		return supported, true
	}
	return dcpSupport.shared, true
}

// dcpSupportPartition is the entities of one scope that support the same
// profiling fields, and therefore can share a DCGM group.
type dcpSupportPartition struct {
	entities  []devicemonitoring.Info
	supported map[dcgm.Short]bool
}

// partitionEntitiesByDCPSupport groups entities by the profiling fields their
// GPU supports through client, in the order each set is first seen. MIG
// instances use their parent GPU's support.
func partitionEntitiesByDCPSupport(client dcgmprovider.DCGM, entities []devicemonitoring.Info) []dcpSupportPartition {
	var partitions []dcpSupportPartition
	index := make(map[string]int)
	for _, entity := range entities {
		supported, _ := dcpSupportForGPU(client, entity.DeviceInfo.GPU)
		key := dcpFieldSetKey(supported)
		i, ok := index[key]
		if !ok {
			i = len(partitions)
			index[key] = i
			partitions = append(partitions, dcpSupportPartition{supported: supported})
		}
		partitions[i].entities = append(partitions[i].entities, entity)
	}
	return partitions
}

// anyDCPField reports whether any field across the watch groups is a profiling field.
func anyDCPField(fieldWatchGroups []FieldWatchGroup) bool {
	for _, fieldWatchGroup := range fieldWatchGroups {
		for _, fieldID := range fieldWatchGroup.Fields {
			if counters.IsProfilingField(uint(fieldID)) {
				return true
			}
		}
	}
	return false
}

// filterWatchGroupsForSupport returns fieldWatchGroups with the profiling
// fields outside supported removed, and whether any field remains.
func filterWatchGroupsForSupport(
	fieldWatchGroups []FieldWatchGroup, supported map[dcgm.Short]bool,
) ([]FieldWatchGroup, bool) {
	filtered := make([]FieldWatchGroup, len(fieldWatchGroups))
	anyField := false
	for i, fieldWatchGroup := range fieldWatchGroups {
		fieldWatchGroup.Fields = filterFieldsForSupport(fieldWatchGroup.Fields, supported)
		anyField = anyField || len(fieldWatchGroup.Fields) > 0
		filtered[i] = fieldWatchGroup
	}
	return filtered, anyField
}

// filterFieldsForSupport drops profiling fields outside supported. Other fields
// always pass: DCGM reports an unsupported ordinary field as a per-entity blank
// value instead of refusing the watch. The input slice is returned as-is when
// nothing is dropped.
func filterFieldsForSupport(fields []dcgm.Short, supported map[dcgm.Short]bool) []dcgm.Short {
	keep := func(fieldID dcgm.Short) bool {
		return !counters.IsProfilingField(uint(fieldID)) || supported[fieldID]
	}

	firstDropped := slices.IndexFunc(fields, func(fieldID dcgm.Short) bool { return !keep(fieldID) })
	if firstDropped < 0 {
		return fields
	}

	filtered := append(make([]dcgm.Short, 0, len(fields)-1), fields[:firstDropped]...)
	for _, fieldID := range fields[firstDropped+1:] {
		if keep(fieldID) {
			filtered = append(filtered, fieldID)
		}
	}
	return filtered
}

func dcpFieldSet(fieldIDs []uint) map[dcgm.Short]bool {
	supported := make(map[dcgm.Short]bool, len(fieldIDs))
	for _, fieldID := range fieldIDs {
		if fieldID > math.MaxUint16 {
			continue
		}
		supported[dcgm.Short(fieldID)] = true //nolint:gosec // G115: bounds checked above
	}
	return supported
}

// dcpFieldSetKey returns a stable key identifying a set of profiling fields.
func dcpFieldSetKey(supported map[dcgm.Short]bool) string {
	fieldIDs := make([]int, 0, len(supported))
	for fieldID := range supported {
		fieldIDs = append(fieldIDs, int(fieldID))
	}
	slices.Sort(fieldIDs)
	var key strings.Builder
	for _, fieldID := range fieldIDs {
		fmt.Fprintf(&key, "%d,", fieldID)
	}
	return key.String()
}
