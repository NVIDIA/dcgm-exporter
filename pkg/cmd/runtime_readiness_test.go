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

package cmd

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/registry"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/server"
)

// TestCoordinatorProbeStatus reports DCGM connectivity and the coordinator
// lifetime to the probe listener without querying native clients.
func TestCoordinatorProbeStatus(t *testing.T) {
	coord := newTestCoordinator(t)
	cfg := appconfig.DefaultConfig()
	probeURL := startCoordinatorProbeListener(t, coord, cfg)
	check := newDCGMCheck(cfg, func() {}, func(error) {})
	coord.dcgmCheck.Store(check)

	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		assertCoordinatorProbe(collect, t.Context(), client, probeURL+"/readyz", http.StatusOK)
	}, 5*time.Second, 20*time.Millisecond)

	acceptCurrentCheckResult(check, dcgmCheckResult{err: &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID}}, time.Now())
	assertCoordinatorProbe(t, t.Context(), client, probeURL+"/readyz", http.StatusServiceUnavailable)
	assertCoordinatorProbe(t, t.Context(), client, probeURL+"/healthz", http.StatusOK)

	acceptCurrentCheckResult(check, dcgmCheckResult{count: 0}, time.Now())
	assertCoordinatorProbe(t, t.Context(), client, probeURL+"/readyz", http.StatusOK)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	coord.Run(ctx)
	assertCoordinatorProbe(t, t.Context(), client, probeURL+"/healthz", http.StatusServiceUnavailable)
	assertCoordinatorProbe(t, t.Context(), client, probeURL+"/readyz", http.StatusServiceUnavailable)
}

// startCoordinatorProbeListener installs a warmed server through the coordinator
// so the test exercises the callback that startup registers.
func startCoordinatorProbeListener(t *testing.T, coord *reloadCoordinator, cfg *appconfig.Config) string {
	t.Helper()
	cfg.ListenHealth = "127.0.0.1:0"
	cfg.Address = "127.0.0.1:0"

	current := registry.NewRegistry()
	current.MarkWatchesInstalled(time.Now().Add(-time.Second), time.Millisecond)
	srv, cleanup, err := server.NewMetricsServer(cfg, nil, current)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	coord.setServer(srv)

	stop := make(chan struct{})
	result := make(chan error, 1)
	go func() { result <- srv.Run(context.Background(), stop) }()
	t.Cleanup(func() {
		close(stop)
		require.NoError(t, <-result)
	})

	require.Eventually(t, func() bool {
		return srv.HealthAddress() != ""
	}, 5*time.Second, 10*time.Millisecond, "health listener did not bind")

	return "http://" + srv.HealthAddress()
}

// assertCoordinatorProbe checks the HTTP status reported by the probe listener.
func assertCoordinatorProbe(t assert.TestingT, ctx context.Context, client *http.Client, url string, want int) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if !assert.NoError(t, err) {
		return
	}

	response, err := client.Do(request)
	if !assert.NoError(t, err) {
		return
	}

	defer response.Body.Close()
	assert.Equal(t, want, response.StatusCode)
}

// TestCoordinatorPanicReportsUnhealthy reports a terminal loop failure while
// probes fail and uncertain native state is left intact.
func TestCoordinatorPanicReportsUnhealthy(t *testing.T) {
	coord := newTestCoordinator(t)
	coord.Run(panicContext{Context: context.Background()})
	assert.True(t, coord.runtimeStatus().CoordinatorStopped)
	assert.True(t, coord.nativeCleanupBlocked.Load())
	require.ErrorContains(t, coord.server.TerminalError(), "context failure")
}

// panicContext simulates a failure in the coordinator's outer select loop.
type panicContext struct {
	context.Context
}

// Done panics before the coordinator can wait for another event.
func (panicContext) Done() <-chan struct{} {
	panic("context failure")
}

// TestBuildRegistryWarmupUsesInstalledCollections proves a faster configured
// cadence has no effect unless a collector actually installs a watch at it.
func TestBuildRegistryWarmupUsesInstalledCollections(t *testing.T) {
	for _, tc := range []struct {
		name          string
		metricGroup   bool
		supportedOTLP bool
		want          time.Duration
	}{
		{name: "unmatched base interval", metricGroup: true, want: time.Minute},
		{name: "no watch groups", want: time.Second},
		{name: "installed OTLP collection", metricGroup: true, supportedOTLP: true, want: 100 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, coord, cfg := startMixedModelNode(t, []fakeGPU{newerGPU()}, FlexKey)
			cfg.MetricSource.Fields = mixedModelMetrics[:1]
			if tc.metricGroup {
				cfg.WatchGroups = []appconfig.WatchGroup{{Name: "power", Interval: 60000, Fields: []string{"DCGM_FI_DEV_POWER_USAGE"}}}
			}

			cfg.EnableOTLP = true
			cfg.OTLPWatchCollections = []appconfig.OTLPWatchCollection{{Interval: 100, Sources: []appconfig.WatchSource{{
				Source: appconfig.Source{Kind: appconfig.SourceDCGM, Name: "DCGM_FI_PROF_GR_ENGINE_ACTIVE", FieldID: uint16(dcgm.DCGM_FI_PROF_GR_ENGINE_ACTIVE)},
			}}}}
			capabilities := counters.DCPCapabilities{}
			if tc.supportedOTLP {
				capabilities = coord.dcp
			}

			started := time.Now()
			current, _, err := buildRegistry(context.Background(), cfg, capabilities, coord.dcpGPUInfo)
			require.NoError(t, err)
			t.Cleanup(current.Cleanup)

			installed, interval := current.WatchesInstalled()
			assert.False(t, installed.Before(started))
			assert.False(t, installed.After(time.Now()))
			assert.Equal(t, tc.want, interval)
			assert.Len(t, cfg.OTLPWatchCollections, 1, "build must not mutate resolved configuration")
		})
	}
}
