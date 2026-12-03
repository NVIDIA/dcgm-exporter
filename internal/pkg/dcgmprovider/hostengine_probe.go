/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package dcgmprovider

import (
	"errors"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmerrors"
)

// HostengineProbeClient supplies the cached queries and attach command used by
// a hostengine check.
type HostengineProbeClient interface {
	GetAllDeviceCount() (uint, error)
	GetGPUInstanceHierarchy() (dcgm.MigHierarchy_v2, error)
	AttachDriver() error
}

// HostengineProbe reads cached discovery data from one native session.
// The caller owns serialization, deadlines, and recovery decisions.
type HostengineProbe struct {
	Client              HostengineProbeClient
	WatchMIG            bool
	HasNVIDIAPCI        func() (bool, error)
	BeforeCall          func()
	SuppressAttachEvent func(bool)
}

// HostengineObservation carries the GPU count, optional hierarchy, and
// diagnostic from one native check.
type HostengineObservation struct {
	Count           uint
	Hierarchy       *dcgm.MigHierarchy_v2
	Err             error
	Detail          string
	AttachAttempted bool
}

// Check reads GPU count and optional MIG layout. A zero-GPU hostengine can
// use the hierarchy response to detect late driver availability.
func (p HostengineProbe) Check(attachAllowed bool) HostengineObservation {
	if p.Client == nil {
		return HostengineObservation{Err: errors.New("DCGM check has no initialized client")}
	}

	p.BeforeCall()
	count, err := p.Client.GetAllDeviceCount()
	observed := HostengineObservation{Count: count, Err: err}
	if err != nil || (!p.WatchMIG && count != 0) {
		return observed
	}

	p.BeforeCall()
	hierarchy, hierarchyErr := p.Client.GetGPUInstanceHierarchy()
	observed.Err = hierarchyErr
	switch dcgmerrors.ClassifyRuntimeError(hierarchyErr) {
	case dcgmerrors.RuntimeUnsupported:
		observed.Err = nil
		observed.Detail = "DCGM MIG hierarchy query not supported"
	case dcgmerrors.RuntimeNVMLUnavailable:
		if count == 0 && attachAllowed {
			p.attachDriver(&observed)
		}
	default:
		if hierarchyErr == nil && p.WatchMIG {
			observed.Hierarchy = &hierarchy
		}
	}

	return observed
}

// attachDriver uses local PCI evidence and suppresses the callback caused by
// its own attach until the caller observes a positive GPU count.
func (p HostengineProbe) attachDriver(observed *HostengineObservation) {
	present, err := p.HasNVIDIAPCI()
	if err != nil {
		observed.Detail = err.Error()
		return
	}
	if !present {
		return
	}

	p.SuppressAttachEvent(true)
	p.BeforeCall()
	attachErr := p.Client.AttachDriver()
	if attachErr != nil {
		p.SuppressAttachEvent(false)
	}

	observed.AttachAttempted = true
	p.BeforeCall()
	observed.Count, observed.Err = p.Client.GetAllDeviceCount()
	if observed.Err == nil {
		observed.Err = attachErr
	}
}
