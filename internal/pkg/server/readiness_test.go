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
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockcollector "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/collector"
	mockdeviceinfo "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/deviceinfo"
	mockmanager "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/devicewatchlistmanager"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/collector"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatchlistmanager"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/registry"
)

// newReadinessServer creates an HTTP server with a fixed clock and a fake GPU inventory.
func newReadinessServer(t *testing.T, count uint, installed time.Time, interval time.Duration) *MetricsServer {
	t.Helper()
	ctrl := gomock.NewController(t)
	info := mockdeviceinfo.NewMockProvider(ctrl)
	info.EXPECT().GPUCount().Return(count).AnyTimes()
	list := *devicewatchlistmanager.NewWatchList(info, nil, nil, nil, 1000)
	manager := mockmanager.NewMockManager(ctrl)
	manager.EXPECT().EntityWatchList(dcgm.FE_GPU).Return(list, true).AnyTimes()
	cfg := appconfig.DefaultConfig()
	cfg.CollectInterval = 10000
	cfg.ListenHealth = "127.0.0.1:0"
	current := registry.NewRegistry()
	current.MarkWatchesInstalled(installed, interval)
	srv, cleanup, err := NewMetricsServer(cfg, manager, current)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	srv.now = func() time.Time { return installed }
	srv.metricsServing.Store(true)
	return srv
}

// probeResponse exercises the real registered probe route without native calls.
func probeResponse(t *testing.T, srv *MetricsServer, path string) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	srv.healthServer.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	return response
}

// TestProbeConditionTable checks status-only liveness and readiness during
// publication, warm-up, and failure.
func TestProbeConditionTable(t *testing.T) {
	for _, tt := range []struct {
		name                string
		status              RuntimeStatus
		count               uint
		clear, beforeWarmup bool
		health, ready       int
	}{
		{name: "working", count: 1, health: 200, ready: 200},
		{name: "coordinator stopped", count: 1, status: RuntimeStatus{CoordinatorStopped: true}, health: 503, ready: 503},
		{name: "connection lost", count: 1, status: RuntimeStatus{DCGMConnectionLost: true}, health: 200, ready: 503},
		{name: "warm-up", count: 1, beforeWarmup: true, health: 200, ready: 503},
		{name: "no registry", count: 0, clear: true, health: 200, ready: 503},
		{name: "node without GPUs", count: 0, beforeWarmup: true, health: 200, ready: 200},
	} {
		t.Run(tt.name, func(t *testing.T) {
			installed := time.Unix(100, 0)
			srv := newReadinessServer(t, tt.count, installed, time.Second)
			if !tt.beforeWarmup {
				srv.now = func() time.Time { return installed.Add(time.Second) }
			}
			srv.SetRuntimeStatusReader(func() RuntimeStatus { return tt.status })
			if tt.clear {
				srv.ClearRegistry()
			}
			for path, code := range map[string]int{"/healthz": tt.health, "/readyz": tt.ready} {
				result := probeResponse(t, srv, path)
				assert.Equal(t, code, result.Code, path)
				assert.Empty(t, result.Body.String(), path)
				assert.Empty(t, result.Header(), path)
			}
		})
	}
}

// TestReadinessWarmupBoundary covers no-scrape readiness at exactly one interval
// from watch completion, including a delayed first publication.
func TestReadinessWarmupBoundary(t *testing.T) {
	installed := time.Unix(100, 0)
	srv := newReadinessServer(t, 1, installed, 5*time.Second)
	now := installed
	srv.now = func() time.Time { return now }
	assert.Equal(t, 503, probeResponse(t, srv, "/readyz").Code)
	now = installed.Add(5*time.Second - time.Nanosecond)
	assert.Equal(t, 503, probeResponse(t, srv, "/readyz").Code)
	now = installed.Add(5 * time.Second)
	assert.Equal(t, 200, probeResponse(t, srv, "/readyz").Code)
	delayed := newReadinessServer(t, 1, installed, 5*time.Second)
	delayed.now = func() time.Time { return installed.Add(10 * time.Second) }
	assert.Equal(t, 200, probeResponse(t, delayed, "/readyz").Code, "publication must not restart the installed-watch clock")
	zero := newReadinessServer(t, 0, installed, time.Hour)
	assert.Equal(t, 200, probeResponse(t, zero, "/readyz").Code, "zero-GPU nodes do not wait for GPU samples")
}

// TestReadinessSwapAndReset uses each replacement's recorded cadence after a
// reset, while a normal registry swap keeps an already-ready server ready.
func TestReadinessSwapAndReset(t *testing.T) {
	installed := time.Unix(100, 0)
	now := installed.Add(10 * time.Second)
	srv := newReadinessServer(t, 1, installed, 10*time.Second)
	srv.now = func() time.Time { return now }
	require.Equal(t, 200, probeResponse(t, srv, "/readyz").Code)
	ordinary := registry.NewRegistry()
	ordinary.MarkWatchesInstalled(now, time.Hour)
	srv.SwapMetricsRuntime(ordinary, srv.deviceWatchListManager)
	assert.Equal(t, 200, probeResponse(t, srv, "/readyz").Code)
	srv.ClearRegistry()
	assert.Equal(t, 503, probeResponse(t, srv, "/readyz").Code)
	replacement := registry.NewRegistry()
	replacement.MarkWatchesInstalled(now, 2*time.Second)
	srv.SwapMetricsRuntime(replacement, srv.deviceWatchListManager)
	assert.Equal(t, 503, probeResponse(t, srv, "/readyz").Code)
	now = now.Add(2*time.Second - time.Nanosecond)
	assert.Equal(t, 503, probeResponse(t, srv, "/readyz").Code)
	now = now.Add(time.Nanosecond)
	assert.Equal(t, 200, probeResponse(t, srv, "/readyz").Code, "new watch cadence must replace the startup cadence")
}

// TestReadinessNeedsRenderedDCGMSample distinguishes a native sample from an
// empty gather, an exporter-owned family, and an unsuccessful gather.
func TestReadinessNeedsRenderedDCGMSample(t *testing.T) {
	for _, tt := range []struct {
		name, field string
		err         error
		ready       int
	}{
		{name: "native sample", field: "DCGM_FI_DEV_GPU_TEMP", ready: 200},
		{name: "empty gather", ready: 503},
		{name: "exporter sample", field: counters.DCGMExpXIDErrorsTotal, ready: 503},
		{name: "failed gather", err: errors.New("gather failed"), ready: 503},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := newReadinessServer(t, 1, time.Unix(100, 0), time.Hour)
			ctrl := gomock.NewController(t)
			fake := mockcollector.NewMockCollector(ctrl)
			metrics := collector.MetricsByCounter{}
			if tt.field != "" {
				counter := counters.Counter{FieldName: tt.field, PromType: "gauge"}
				metrics[counter] = []collector.Metric{{Counter: counter, Value: "42", GPU: "0", UUIDLabelName: "UUID", GPUUUID: "GPU-0"}}
			}
			fake.EXPECT().GetMetrics().Return(metrics, tt.err)
			tuple := collector.EntityCollectorTuple{}
			tuple.SetEntity(dcgm.FE_GPU)
			tuple.SetCollector(fake)
			require.NoError(t, srv.registry.Load().Register(tuple))
			response := httptest.NewRecorder()
			srv.server.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			if tt.err == nil {
				require.Equal(t, 200, response.Code)
			} else {
				require.Equal(t, 500, response.Code)
			}
			assert.Equal(t, tt.ready, probeResponse(t, srv, "/readyz").Code)
		})
	}
}

// TestReadinessIgnoresRetiredProducer prevents an old scrape finishing after
// a reset from warming the newly published registry.
func TestReadinessIgnoresRetiredProducer(t *testing.T) {
	srv := newReadinessServer(t, 1, time.Unix(100, 0), time.Hour)
	ctrl := gomock.NewController(t)
	fake := mockcollector.NewMockCollector(ctrl)
	entered, release := make(chan struct{}), make(chan struct{})
	counter := counters.Counter{FieldName: "DCGM_FI_DEV_GPU_TEMP", PromType: "gauge"}
	fake.EXPECT().GetMetrics().DoAndReturn(func() (collector.MetricsByCounter, error) {
		close(entered)
		<-release
		return collector.MetricsByCounter{counter: {{Counter: counter, Value: "42", GPU: "0", UUIDLabelName: "UUID"}}}, nil
	})
	tuple := collector.EntityCollectorTuple{}
	tuple.SetEntity(dcgm.FE_GPU)
	tuple.SetCollector(fake)
	require.NoError(t, srv.registry.Load().Register(tuple))
	finished := make(chan struct{})
	response := httptest.NewRecorder()
	go func() {
		defer close(finished)
		srv.Metrics(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	}()
	waitForSignal(t, entered)
	srv.ClearRegistry()
	next := registry.NewRegistry()
	next.MarkWatchesInstalled(time.Unix(100, 0), time.Hour)
	srv.SwapMetricsRuntime(next, srv.deviceWatchListManager)
	close(release)
	waitForSignal(t, finished)
	require.Equal(t, 200, response.Code)
	require.Contains(t, response.Body.String(), "DCGM_FI_DEV_GPU_TEMP{")
	assert.Equal(t, 503, probeResponse(t, srv, "/readyz").Code)
}

// TestProbeConcurrentPublicationAndStatus exercises the published-state reads
// during registry swaps and synchronized runtime-condition changes.
func TestProbeConcurrentPublicationAndStatus(t *testing.T) {
	srv := newReadinessServer(t, 1, time.Unix(100, 0), time.Second)
	var state atomic.Pointer[RuntimeStatus]
	state.Store(&RuntimeStatus{})
	srv.SetRuntimeStatusReader(func() RuntimeStatus { return *state.Load() })
	var requests sync.WaitGroup
	for range 4 {
		requests.Go(func() {
			for range 50 {
				response := probeResponse(t, srv, "/readyz")
				assert.Contains(t, []int{200, 503}, response.Code)
				response = probeResponse(t, srv, "/healthz")
				assert.Equal(t, 200, response.Code)
			}
		})
	}
	for range 50 {
		state.Store(&RuntimeStatus{DCGMConnectionLost: true})
		srv.ClearRegistry()
		srv.SwapMetricsRuntime(registry.NewRegistry(), srv.deviceWatchListManager)
		state.Store(&RuntimeStatus{})
	}
	requests.Wait()
}

// TestRuntimeStatusReaderRunsOutsideServerLock prevents callbacks from
// deadlocking when they inspect another cached server property.
func TestRuntimeStatusReaderRunsOutsideServerLock(t *testing.T) {
	srv := newReadinessServer(t, 1, time.Unix(100, 0), time.Second)
	srv.SetRuntimeStatusReader(func() RuntimeStatus { srv.GetRegistry(); return RuntimeStatus{} })
	done := make(chan struct{})
	go func() { defer close(done); probeResponse(t, srv, "/healthz") }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("probe held the server lock while reading runtime state")
	}
}

// TestReadinessLegacyRegistryFallback starts a direct caller's warm-up at publication.
func TestReadinessLegacyRegistryFallback(t *testing.T) {
	srv := newReadinessServer(t, 1, time.Unix(100, 0), time.Hour)
	srv.ClearRegistry()
	srv.SetRegistry(registry.NewRegistry())
	now := time.Unix(100, 0)
	srv.now = func() time.Time { return now }
	assert.Equal(t, 503, probeResponse(t, srv, "/readyz").Code)
	now = now.Add(10 * time.Second)
	assert.Equal(t, 200, probeResponse(t, srv, "/readyz").Code)
}

// TestReadinessSwapDuringWarmup waits for the active generation to collect.
func TestReadinessSwapDuringWarmup(t *testing.T) {
	installed := time.Unix(100, 0)
	srv := newReadinessServer(t, 1, installed, 30*time.Second)
	now := installed.Add(29 * time.Second)
	srv.now = func() time.Time { return now }
	require.Equal(t, 503, probeResponse(t, srv, "/readyz").Code)
	replacement := registry.NewRegistry()
	replacement.MarkWatchesInstalled(now, 30*time.Second)
	srv.SwapMetricsRuntime(replacement, srv.deviceWatchListManager)
	now = now.Add(time.Second)
	assert.Equal(t, 503, probeResponse(t, srv, "/readyz").Code)
}
