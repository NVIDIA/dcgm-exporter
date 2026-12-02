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
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/exporter-toolkit/web"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/debug"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatchlistmanager"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/registry"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/transformation"
)

// MetricsServer serves one published registry and reports terminal serving
// failures to the command layer. buildRegistry and reload code update its
// registry/topology pair while Run owns the HTTP server lifetime.
type MetricsServer struct {
	sync.RWMutex

	server                 *http.Server
	healthServer           *http.Server
	healthAddress          atomic.Pointer[string]
	metricsServing         atomic.Bool
	webConfig              *web.FlagConfig
	metrics                string
	registry               atomic.Pointer[registry.Registry]
	config                 *appconfig.Config
	transformations        []transformation.Transform
	deviceWatchListManager devicewatchlistmanager.Manager
	fileDumper             *debug.FileDumper
	scrapes                *scrapeCoordinator
	exporterMetrics        *exporterMetrics
	terminalErrors         chan error
	terminalErrorOnce      sync.Once
	terminalErrorMu        sync.Mutex
	terminalError          error

	// Probe state is protected by the server lock; the reader itself returns cached runtime state.
	runtimeStatusReader func() RuntimeStatus
	now                 func() time.Time
	watchesInstalledAt  time.Time
	readinessInterval   time.Duration
	registryWarmed      bool
}
