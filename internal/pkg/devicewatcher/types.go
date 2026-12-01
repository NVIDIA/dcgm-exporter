/*
 * Copyright (c) 2024, NVIDIA CORPORATION.  All rights reserved.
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

//go:generate go run -v go.uber.org/mock/mockgen  -destination=../../mocks/pkg/devicewatcher/mock_device_watcher.go -package=devicewatcher -copyright_file=../../../hack/header.txt . Watcher

package devicewatcher

import (
	"fmt"
	"strings"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
)

// WatchScope identifies the entities covered by one watch request. A watch
// plan gives each scope the fields DCGM keeps on its entities. The four
// disjoint GPU scopes are WatchSelectedGPUs, WatchUnselectedParentGPUs,
// WatchGPUInstances and WatchOnlyComputeInstances; the other GPU scopes each
// cover several of them, so scopes that hold the same fields share one DCGM
// group.
type WatchScope uint8

const (
	// WatchConfiguredEntities watches the entities selected in the device
	// options: selected GPUs and selected GPU instances.
	WatchConfiguredEntities WatchScope = iota
	// WatchComputeInstanceEntities watches selected GPUs and the compute
	// instances of selected GPU instances.
	WatchComputeInstanceEntities
	// WatchUnselectedParentGPUs watches the parent GPUs of selected GPU
	// instances that are not selected themselves.
	WatchUnselectedParentGPUs
	// WatchAllGPUEntities watches selected GPUs, selected GPU instances, their
	// compute instances, and the unselected parent GPUs of selected GPU
	// instances.
	WatchAllGPUEntities
	// WatchSelectedGPUs watches selected GPUs only.
	WatchSelectedGPUs
	// WatchGPUInstances watches selected GPU instances only.
	WatchGPUInstances
	// WatchOnlyComputeInstances watches the compute instances of selected GPU
	// instances only.
	WatchOnlyComputeInstances
	// WatchPhysicalGPUs watches selected GPUs and the parent GPUs of selected
	// GPU instances, never the instances themselves.
	WatchPhysicalGPUs
	// WatchGPULinks watches supported links whose parent is a GPU.
	WatchGPULinks
	// WatchSwitchLinks watches selected, up links whose parent is an NVSwitch.
	WatchSwitchLinks
)

// FieldWatchGroup contains the DCGM field IDs that should share one watch interval and retention policy.
// A zero-valued retention pair selects the legacy 10-minute age and unlimited-sample policy.
type FieldWatchGroup struct {
	Name         string
	Fields       []dcgm.Short
	IntervalMSec int64
	// IntervalSources name the settings IntervalMSec came from, for the error
	// when DCGM rejects the interval. Empty means the group's own name.
	IntervalSources []string
	MaxKeepAge      float64 // Seconds; 0 disables the age limit when MaxKeepSamples is positive.
	MaxKeepSamples  int32   // 0 disables the sample limit when MaxKeepAge is positive.
}

// CollectIntervalSource is the interval source of fields watched at the
// default collection interval.
const CollectIntervalSource = "--collect-interval (or every on the config file's metrics entry)"

// intervalSource returns where the group's interval came from.
func (g FieldWatchGroup) intervalSource() string {
	if len(g.IntervalSources) > 0 {
		return strings.Join(g.IntervalSources, " and ")
	}

	return fmt.Sprintf("watch group %q", g.Name)
}

// ResolvedFields contains fields accepted for an entity and the subsets that
// need GPU-level, compute-instance or multiple-entity collection.
type ResolvedFields struct {
	// Fields contains every counter field supported by the requested entity type.
	Fields []dcgm.Short
	// GPULinkFields contains fields supported on GPU-owned links.
	GPULinkFields []dcgm.Short
	// SwitchLinkFields contains fields supported on NVSwitch-owned links.
	SwitchLinkFields []dcgm.Short
	// ComputeInstanceFields contains the fields that require GPU compute-instance reads.
	ComputeInstanceFields []dcgm.Short
	// FieldsAtMultipleScopes contains compute-instance fields that must also be read from parent GPUs.
	FieldsAtMultipleScopes []dcgm.Short
	// GPULevelFields contains the fields DCGM declares at GPU level. DCGM keeps
	// their values on the physical GPU, so they are never watched or read on
	// MIG instances.
	GPULevelFields []dcgm.Short
}

// Watcher resolves counter fields for a device entity. Production watchers
// also implement ResultWatcher; keeping field resolution separate lets tests
// provide a small fake without taking ownership of native resources.
type Watcher interface {
	// GetDeviceFields resolves supported counter fields and records their required collection scopes.
	GetDeviceFields([]counters.Counter, dcgm.Field_Entity_Group) (ResolvedFields, error)
}

// ScopeWatch identifies the field policies to install for an entity scope.
type ScopeWatch struct {
	Scope            WatchScope
	FieldWatchGroups []FieldWatchGroup
}

// ResultWatcher creates one owned DCGM watch result for a complete watch list.
type ResultWatcher interface {
	// WatchScopes prepares all groups before installing watches. On failure it
	// closes every candidate resource, leaving no partial result for the caller.
	WatchScopes(deviceinfo.Provider, []ScopeWatch) (*WatchResult, error)
	// ExplainWatchFailure adds a plain explanation to a failed watch of groups
	// when the hostengine refused some of their fields, and otherwise returns the
	// error unchanged.
	ExplainWatchFailure([]FieldWatchGroup, error) error
}

// WatchInstaller combines field resolution with creating owned watch results.
// Watch-list construction needs both capabilities: it resolves supported fields
// before it installs the corresponding native DCGM watches.
type WatchInstaller interface {
	Watcher
	ResultWatcher
}
