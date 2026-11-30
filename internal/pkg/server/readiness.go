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

package server

import (
	"bytes"
	"net/http"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/registry"
)

// RuntimeStatus holds only the coordinator and DCGM state needed by HTTP probes.
// Registry publication and sample warm-up remain owned by MetricsServer.
type RuntimeStatus struct {
	CoordinatorStopped bool
	DCGMConnectionLost bool
}

// SetRuntimeStatusReader installs a reader of synchronized cached runtime state.
// The reader must not call native APIs; probes invoke it outside the server lock.
func (s *MetricsServer) SetRuntimeStatusReader(reader func() RuntimeStatus) {
	s.Lock()
	defer s.Unlock()
	s.runtimeStatusReader = reader
}

// runtimeStatus reads the optional lifecycle callback without holding the server lock.
func (s *MetricsServer) runtimeStatus() RuntimeStatus {
	s.RLock()
	reader := s.runtimeStatusReader
	s.RUnlock()
	if reader == nil {
		return RuntimeStatus{}
	}
	return reader()
}

// currentTime returns the clock used for readiness deadline checks.
func (s *MetricsServer) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// resetReadinessLocked starts the first-publication or post-reset warm-up window.
// Its caller holds the server lock or has not published the server yet.
func (s *MetricsServer) resetReadinessLocked(current *registry.Registry) {
	s.registryWarmed = false
	s.watchesInstalledAt = time.Time{}
	s.readinessInterval = s.config.SmallestCollectionInterval()
	if current == nil {
		return
	}

	installed, interval := current.WatchesInstalled()
	if installed.IsZero() {
		s.watchesInstalledAt = s.currentTime()
		return
	}

	s.watchesInstalledAt = installed
	s.readinessInterval = interval
}

// warmupCompleteLocked checks the existing window without probing DCGM.
func (s *MetricsServer) warmupCompleteLocked() bool {
	return s.registryWarmed || (!s.watchesInstalledAt.IsZero() && s.currentTime().Sub(s.watchesInstalledAt) >= s.readinessInterval)
}

// recordDCGMSample marks only the currently published generation after a rendered
// native sample. A retired producer cannot warm a replacement registry.
func (s *MetricsServer) recordDCGMSample(current *registry.Registry, body []byte) {
	s.RLock()
	needed := s.registry.Load() == current && !s.warmupCompleteLocked()
	s.RUnlock()
	if !needed || (!bytes.HasPrefix(body, []byte("DCGM_FI_")) && !bytes.Contains(body, []byte("\nDCGM_FI_"))) {
		return
	}

	s.Lock()
	defer s.Unlock()
	if s.registry.Load() == current {
		s.registryWarmed = true
	}
}

// readinessStatus reads cached state and records completed warm-up for this registry.
func (s *MetricsServer) readinessStatus() int {
	status := s.runtimeStatus()
	s.Lock()
	published := s.registry.Load() != nil
	warmed := s.warmupCompleteLocked()
	if published && !warmed && s.deviceWatchListManager != nil {
		list, found := s.deviceWatchListManager.EntityWatchList(dcgm.FE_GPU)
		warmed = !found || (list.DeviceInfo() != nil && list.DeviceInfo().GPUCount() == 0)
	}
	if warmed && published {
		s.registryWarmed = true
	}
	s.Unlock()

	if status.CoordinatorStopped || status.DCGMConnectionLost || !published || !warmed {
		return http.StatusServiceUnavailable
	}

	return http.StatusOK
}
