/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *     http://www.apache.org/licenses/LICENSE-2.0
 */

package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatchlistmanager"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/registry"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/testutils"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/watcher"
)

// checkTestClient supplies native results without initializing DCGM or NVML.
type checkTestClient struct {
	count     func() (uint, error)
	hierarchy func() (dcgm.MigHierarchy_v2, error)
	attach    func() error
}

// GetAllDeviceCount returns the configured native count response.
func (c checkTestClient) GetAllDeviceCount() (uint, error) { return c.count() }

// GetGPUInstanceHierarchy returns the configured cached hierarchy response.
func (c checkTestClient) GetGPUInstanceHierarchy() (dcgm.MigHierarchy_v2, error) {
	return c.hierarchy()
}

// AttachDriver invokes only the supplied fake driver operation.
func (c checkTestClient) AttachDriver() error { return c.attach() }

// newCheckTestClient creates a complete fake whose unexpected attach fails the test.
func newCheckTestClient(t *testing.T, count uint, hierarchyErr error) checkTestClient {
	t.Helper()
	return checkTestClient{
		count:     func() (uint, error) { return count, nil },
		hierarchy: func() (dcgm.MigHierarchy_v2, error) { return dcgm.MigHierarchy_v2{}, hierarchyErr },
		attach:    func() error { t.Error("unexpected driver attach"); return nil },
	}
}

// acceptCurrentCheckResult delivers a controlled result from the current fake session.
func acceptCurrentCheckResult(check *dcgmCheck, result dcgmCheckResult, now time.Time) bool {
	check.mu.Lock()
	result.generation = check.generation
	check.mu.Unlock()
	return check.accept(result, now)
}

// TestDCGMCheckCachedCallBudgetAndCountChanges checks unchanged intervals are cheap
// and both late arrival and removal settle once before using the existing reset callback.
func TestDCGMCheckCachedCallBudgetAndCountChanges(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		config := appconfig.DefaultConfig()
		config.EnableMIGChangeWatch = enabled
		config.MIGChangePollInterval = 2 * time.Second
		var resets, calls, topologies atomic.Int32
		check := newDCGMCheck(config, func() { resets.Add(1) }, func(err error) { t.Error(err) })
		check.topology = func() { topologies.Add(1) }
		client := newCheckTestClient(t, 2, nil)
		client.count = func() (uint, error) { calls.Add(1); return 2, nil }
		client.hierarchy = func() (dcgm.MigHierarchy_v2, error) { calls.Add(1); return dcgm.MigHierarchy_v2{}, nil }
		check.client = func() dcgmCheckClient { return client }
		var clock atomic.Int64
		clock.Store(time.Unix(100, 0).UnixNano())
		check.now = func() time.Time { return time.Unix(0, clock.Load()) }
		check.Resume(2, true)
		ctx, cancel := context.WithCancel(context.Background())
		ticks, done := make(chan time.Time, 1), make(chan struct{})
		go func() { defer close(done); check.Run(ctx, ticks) }()
		callsPerCheck := 1
		if enabled {
			callsPerCheck = 2
		}

		for iteration := range 30 {
			clock.Add(int64(check.interval))
			ticks <- check.now()
			require.Eventually(t, func() bool {
				check.mu.Lock()
				defer check.mu.Unlock()
				return int(calls.Load()) == callsPerCheck*(iteration+1) && !check.resultPending && !check.busyLocked()
			}, time.Second, time.Millisecond)
		}
		cancel()
		<-done
		assert.EqualValues(t, 30*callsPerCheck, calls.Load())
		assert.Zero(t, topologies.Load())
		assert.Zero(t, resets.Load())
		for _, pair := range [][2]uint{{0, 2}, {2, 1}} {
			check.Resume(pair[0], true)
			for range 3 {
				acceptCurrentCheckResult(check, dcgmCheckResult{count: pair[1]}, time.Now())
			}
		}
		assert.Equal(t, int32(2), resets.Load())
	}
}

// TestDCGMCheckClassifiedFailures checks connection streaks, recovery, NVML waiting
// and the degraded hierarchy result when a remote host engine still reports GPUs.
func TestDCGMCheckClassifiedFailures(t *testing.T) {
	var terminal atomic.Int32
	check := newDCGMCheck(appconfig.DefaultConfig(), func() {}, func(error) { terminal.Add(1) })
	check.Resume(0, true)
	lost := &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID}
	acceptCurrentCheckResult(check, dcgmCheckResult{err: lost}, time.Now())
	assert.True(t, check.Status().ConnectionLost)
	acceptCurrentCheckResult(check, dcgmCheckResult{err: &dcgm.Error{Code: dcgm.DCGM_ST_TIMEOUT}}, time.Now())
	assert.True(t, check.Status().ConnectionLost, "connection loss remains unready until a successful check")
	acceptCurrentCheckResult(check, dcgmCheckResult{err: lost}, time.Now())
	assert.Zero(t, terminal.Load(), "a timeout breaks the consecutive connection-loss streak")
	acceptCurrentCheckResult(check, dcgmCheckResult{err: &dcgm.Error{Code: dcgm.DCGM_ST_UNINITIALIZED}}, time.Now())
	assert.Equal(t, int32(1), terminal.Load())
	nvml := &dcgm.Error{Code: dcgm.DCGM_ST_NVML_NOT_LOADED}
	acceptCurrentCheckResult(check, dcgmCheckResult{count: 0, err: nvml}, time.Now())
	assert.Equal(t, dcgmCheckStatus{}, check.Status())
	acceptCurrentCheckResult(check, dcgmCheckResult{count: 2, err: nvml}, time.Now())
	assert.Equal(t, "MIG change detection unavailable", check.Status().Detail)
	assert.False(t, check.Status().ConnectionLost)
	acceptCurrentCheckResult(check, dcgmCheckResult{count: 2}, time.Now())
	assert.Equal(t, dcgmCheckStatus{}, check.Status())
}

// TestDCGMCheckAttachBackoffAndPCIGuard covers a full day of zero-GPU polling,
// the one-hour backoff ceiling, the count re-read, and suppression of own attach events.
func TestDCGMCheckAttachBackoffAndPCIGuard(t *testing.T) {
	for _, hasPCI := range []bool{false, true} {
		t.Run(map[bool]string{false: "no NVIDIA PCI", true: "NVIDIA PCI"}[hasPCI], func(t *testing.T) {
			checkAttachBackoffAndPCIGuard(t, hasPCI)
		})
	}
}

// checkAttachBackoffAndPCIGuard runs a day of polling with one PCI visibility setting.
func checkAttachBackoffAndPCIGuard(t *testing.T, hasPCI bool) {
	t.Helper()

	config := appconfig.DefaultConfig()
	var calls, attaches, resets int
	now := time.Unix(100, 0)
	nvml := &dcgm.Error{Code: dcgm.DCGM_ST_NVML_NOT_LOADED}
	client := newCheckTestClient(t, 0, nvml)
	client.count = func() (uint, error) { calls++; return 0, nil }
	client.attach = func() error { attaches++; return nil }
	check := newDCGMCheck(config, func() { resets++ }, func(err error) { t.Error(err) })
	check.client = func() dcgmCheckClient { return client }
	check.hasNVIDIAPCI = func() (bool, error) { return hasPCI, nil }
	check.now = func() time.Time { return now }
	check.Resume(0, true)
	check.nextAttach = now.Add(check.interval)
	var previousAttach time.Time
	previousGap := time.Duration(0)
	for range int(24 * time.Hour / check.interval) {
		now = now.Add(check.interval)
		before := attaches
		result := check.query(!now.Before(check.nextAttach))
		acceptCurrentCheckResult(check, result, now)
		if attaches > before {
			if !previousAttach.IsZero() {
				gap := now.Sub(previousAttach)
				if previousGap > 0 {
					assert.Equal(t, min(2*previousGap, time.Hour), gap)
				}
				previousGap = gap
			}
			previousAttach = now
		}
	}
	assert.Zero(t, resets)
	assert.Equal(t, int(24*time.Hour/check.interval)+attaches, calls)
	if hasPCI {
		assert.Positive(t, attaches)
		assert.Equal(t, time.Hour, check.attachDelay)
		assert.True(t, check.suppressReinitialization.Load())
	} else {
		assert.Zero(t, attaches)
		assert.False(t, check.suppressReinitialization.Load())
	}
}

// TestDCGMCheckAttachRequiresAllConditions ensures GPU presence, a healthy NVML
// hierarchy, or the PCI guard prevents attaching the driver.
func TestDCGMCheckAttachRequiresAllConditions(t *testing.T) {
	for _, tt := range []struct {
		count  uint
		err    error
		hasPCI bool
	}{
		{2, &dcgm.Error{Code: dcgm.DCGM_ST_NVML_NOT_LOADED}, true},
		{0, nil, true},
		{0, &dcgm.Error{Code: dcgm.DCGM_ST_NVML_NOT_LOADED}, false},
	} {
		check := newDCGMCheck(appconfig.DefaultConfig(), func() {}, func(error) {})
		client := newCheckTestClient(t, tt.count, tt.err)
		check.client = func() dcgmCheckClient { return client }
		check.hasNVIDIAPCI = func() (bool, error) { return tt.hasPCI, nil }
		check.query(true)
	}
}

// TestDCGMCheckStuckCallAndShutdown proves a timed-out native call retains its
// admission slot, reports slow, and lets the owner stop without unsafe cleanup.
func TestDCGMCheckStuckCallAndShutdown(t *testing.T) {
	check := newDCGMCheck(appconfig.DefaultConfig(), func() {}, func(error) {})
	var clock atomic.Int64
	clock.Store(time.Unix(100, 0).UnixNano())
	check.now = func() time.Time { return time.Unix(0, clock.Load()) }
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	var calls atomic.Int32
	client := newCheckTestClient(t, 0, nil)
	client.count = func() (uint, error) { calls.Add(1); close(entered); <-release; return 0, nil }
	check.client = func() dcgmCheckClient { return client }
	ticks := make(chan time.Time, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	coord := newTestCoordinator(t)
	done := make(chan struct{})
	go func() { defer close(done); coord.runDCGMCheck(ctx, check, ticks) }()
	clock.Add(int64(check.interval))
	ticks <- check.now()
	<-entered
	clock.Add(int64(check.interval))
	ticks <- check.now()
	require.Eventually(t, func() bool { return check.Status().Detail == "slow DCGM check" }, time.Second, time.Millisecond)
	clock.Add(int64(check.interval))
	ticks <- check.now()
	assert.Equal(t, int32(1), calls.Load())
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("shutdown waited for the native call")
	}
	assert.True(t, coord.nativeCleanupBlocked.Load())
}

// TestDCGMCheckSlowKeepsDegradationDetail verifies that a slow call keeps the
// reason reported by the previous completed check.
func TestDCGMCheckSlowKeepsDegradationDetail(t *testing.T) {
	check := newDCGMCheck(appconfig.DefaultConfig(), func() {}, func(err error) { t.Error(err) })
	now := time.Now()
	acceptCurrentCheckResult(check, dcgmCheckResult{count: 1, err: &dcgm.Error{Code: dcgm.DCGM_ST_NVML_NOT_LOADED}}, now)
	check.inFlight = make(chan struct{})
	check.callStarted = now

	check.markSlow(now.Add(check.interval))
	status := check.Status()
	require.Equal(t, "MIG change detection unavailable", status.Detail)
}

// TestDCGMCheckUnreachableTimeout checks the timeout is measured from the last
// success even when a native call never returns and no scrape arrives.
func TestDCGMCheckUnreachableTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		check := newDCGMCheck(appconfig.DefaultConfig(), func() {}, func(error) {})
		terminal := make(chan error, 1)
		check.terminal = func(err error) { terminal <- err }
		entered, release := make(chan struct{}), make(chan struct{})
		defer close(release)

		client := newCheckTestClient(t, 0, nil)
		client.count = func() (uint, error) { close(entered); <-release; return 0, nil }
		check.client = func() dcgmCheckClient { return client }
		ticks := make(chan time.Time, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); check.Run(ctx, ticks) }()

		ticks <- time.Now()
		<-entered
		time.Sleep(check.unreachableTimeout)
		synctest.Wait()
		select {
		case err := <-terminal:
			require.ErrorContains(t, err, "5m0s")
		default:
			t.Fatal("deadline required another tick to interrupt a blocked call")
		}
		<-done
	})
}

// TestDCGMCheckUnsupportedHierarchyUsesGPUCount preserves valid inventory
// observations when the hostengine does not support MIG discovery.
func TestDCGMCheckUnsupportedHierarchyUsesGPUCount(t *testing.T) {
	resets := 0
	check := newDCGMCheck(appconfig.DefaultConfig(), func() { resets++ }, func(err error) { t.Error(err) })
	check.Resume(1, true)
	client := newCheckTestClient(t, 2, &dcgm.Error{Code: dcgm.DCGM_ST_NOT_SUPPORTED})
	check.client = func() dcgmCheckClient { return client }

	for range 2 {
		result := check.query(false)
		require.NoError(t, result.err)
		acceptCurrentCheckResult(check, result, time.Now())
	}

	assert.Equal(t, 1, resets)
	assert.Contains(t, check.Status().Detail, "not supported")
}

// TestDCGMCheckResetDrainSafety blocks provider cleanup if the native check
// cannot drain within cleanup_timeout and preserves the published registry.
func TestDCGMCheckResetDrainSafety(t *testing.T) {
	coord := newTestCoordinator(t)
	coord.reloadConfig.DCGMCleanupTimeout = 10 * time.Millisecond
	check := newDCGMCheck(appconfig.DefaultConfig(), func() {}, func(error) {})
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	client := newCheckTestClient(t, 0, nil)
	client.count = func() (uint, error) { close(entered); <-release; return 0, nil }
	check.client = func() dcgmCheckClient { return client }
	results := make(chan dcgmCheckResult, 1)
	check.start(results, time.Now())
	<-entered
	coord.dcgmCheck.Store(check)
	published := registry.NewRegistry()
	coord.server.SetRegistry(published)
	var cleanups int
	coord.cleanupDCGM = func() { cleanups++ }
	coord.cleanupNVML = func() { cleanups++ }
	coord.doGPULifecycleReset(context.Background(), 1)
	assert.True(t, coord.nativeCleanupBlocked.Load())
	require.ErrorContains(t, coord.server.TerminalError(), "finish the background check before a GPU reset within 10ms")
	assert.Zero(t, cleanups)
	assert.Same(t, published, coord.server.GetRegistry())
}

// TestDCGMCheckPauseDrains waits for existing work and admits no new call until resumed.
func TestDCGMCheckPauseDrains(t *testing.T) {
	check := newDCGMCheck(appconfig.DefaultConfig(), func() {}, func(error) {})
	entered, release := make(chan struct{}), make(chan struct{})
	client := newCheckTestClient(t, 0, nil)
	client.count = func() (uint, error) { close(entered); <-release; return 0, nil }
	check.client = func() dcgmCheckClient { return client }
	results := make(chan dcgmCheckResult, 1)
	check.start(results, time.Now())
	<-entered
	paused := make(chan error, 1)
	go func() { paused <- check.Pause(context.Background()) }()
	select {
	case err := <-paused:
		t.Fatalf("pause did not drain: %v", err)
	case <-time.After(10 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-paused)
	result := <-results
	check.mu.Lock()
	retiredAttempt := check.inFlight
	check.mu.Unlock()
	<-retiredAttempt
	check.accept(result, time.Now())
	client.count = func() (uint, error) { return 0, errors.New("resumed") }
	check.start(results, time.Now())
	// start records admission synchronously, before its goroutine can run.
	check.mu.Lock()
	admittedWhilePaused, attemptWhilePaused := check.resultPending, check.inFlight
	check.mu.Unlock()
	assert.False(t, admittedWhilePaused, "pause must reject admission before worker scheduling")
	assert.Equal(t, retiredAttempt, attemptWhilePaused, "pause must not allocate a new native attempt")

	check.Resume(0, true)
	check.mu.Lock()
	resumedGeneration := check.generation
	check.mu.Unlock()
	check.start(results, time.Now())
	resumed := <-results
	require.ErrorContains(t, resumed.err, "resumed")
	assert.Equal(t, resumedGeneration, resumed.generation, "a forbidden pre-resume result must not satisfy this receive")
	check.mu.Lock()
	done := check.inFlight
	check.mu.Unlock()
	<-done
}

// TestHasNVIDIAPCI distinguishes an NVIDIA node from unrelated PCI devices.
func TestHasNVIDIAPCI(t *testing.T) {
	root := t.TempDir()
	device := filepath.Join(root, "0000:01:00.0")
	require.NoError(t, os.Mkdir(device, 0o700))
	vendor := filepath.Join(device, "vendor")
	require.NoError(t, os.WriteFile(vendor, []byte("0x8086\n"), 0o600))
	got, err := deviceinfo.HasNVIDIAPCI(root)
	require.NoError(t, err)
	assert.False(t, got)
	require.NoError(t, os.WriteFile(vendor, []byte("0x10de\n"), 0o600))
	got, err = deviceinfo.HasNVIDIAPCI(root)
	require.NoError(t, err)
	assert.True(t, got)
}

// TestDCGMCheckPCIFailureKeepsZeroGPUConnectionHealthy distinguishes a local
// PCI discovery problem from an unreachable hostengine.
func TestDCGMCheckPCIFailureKeepsZeroGPUConnectionHealthy(t *testing.T) {
	check := newDCGMCheck(appconfig.DefaultConfig(), func() { t.Error("unexpected reset") }, func(error) { t.Error("unexpected terminal error") })
	client := newCheckTestClient(t, 0, &dcgm.Error{Code: dcgm.DCGM_ST_NVML_NOT_LOADED})
	check.client = func() dcgmCheckClient { return client }
	check.hasNVIDIAPCI = func() (bool, error) { return false, errors.New("PCI vendor files are unreadable") }
	now := time.Unix(100, 0)
	check.now = func() time.Time { return now }
	check.Resume(0, true)
	acceptCurrentCheckResult(check, check.query(true), now)
	assert.Equal(t, now, check.lastSuccess)
	assert.False(t, check.Status().ConnectionLost)
	assert.Contains(t, check.Status().Detail, "PCI vendor files")
}

// TestDCGMCheckTransientFailureRecoversBeforeDeadline verifies four minutes of
// failed checks do not exit when the next check succeeds before the five-minute limit.
func TestDCGMCheckTransientFailureRecoversBeforeDeadline(t *testing.T) {
	var clock atomic.Int64
	clock.Store(time.Unix(100, 0).UnixNano())
	var failing atomic.Bool
	failing.Store(true)
	terminal := make(chan error, 1)
	check := newDCGMCheck(appconfig.DefaultConfig(), func() {}, func(err error) { terminal <- err })
	check.now = func() time.Time { return time.Unix(0, clock.Load()) }
	client := newCheckTestClient(t, 2, nil)
	client.count = func() (uint, error) {
		if failing.Load() {
			return 0, errors.New("hostengine busy")
		}
		return 2, nil
	}
	check.client = func() dcgmCheckClient { return client }
	check.Resume(2, true)
	ticks := make(chan time.Time, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); check.Run(ctx, ticks) }()
	ticks <- check.now()
	require.Eventually(t, func() bool { return check.Status().Detail == "hostengine busy" }, time.Second, time.Millisecond)
	clock.Add(int64(4 * time.Minute))
	failing.Store(false)
	ticks <- check.now()
	require.Eventually(t, func() bool { return check.Status().Detail == "" }, time.Second, time.Millisecond)
	clock.Add(int64(2 * time.Minute))
	ticks <- check.now()
	require.Eventually(t, func() bool {
		check.mu.Lock()
		defer check.mu.Unlock()
		return check.lastSuccess.Equal(check.now())
	}, time.Second, time.Millisecond)
	select {
	case err := <-terminal:
		t.Fatalf("recovery still timed out: %v", err)
	default:
	}
	cancel()
	<-done
}

// TestDCGMCheckDropsRetiredSessionResult prevents a queued old connection failure
// from changing readiness after the coordinator has published a replacement session.
func TestDCGMCheckDropsRetiredSessionResult(t *testing.T) {
	check := newDCGMCheck(appconfig.DefaultConfig(), func() { t.Error("unexpected reset") }, func(error) { t.Error("unexpected terminal error") })
	check.Resume(2, true)
	client := newCheckTestClient(t, 2, nil)
	client.count = func() (uint, error) { return 0, errors.New("Host engine connection invalid/disconnected") }
	check.client = func() dcgmCheckClient { return client }
	results := make(chan dcgmCheckResult, 1)
	check.start(results, time.Now())
	require.Eventually(t, func() bool {
		check.mu.Lock()
		defer check.mu.Unlock()
		return !check.busyLocked()
	}, time.Second, time.Millisecond)
	require.NoError(t, check.Pause(context.Background()))
	check.Resume(2, true)
	old := <-results
	assert.False(t, check.accept(old, old.completedAt))
	assert.Equal(t, dcgmCheckStatus{}, check.Status())
	assert.True(t, check.countKnown)
	assert.Equal(t, uint(2), check.publishedCount)
}

// TestDCGMCheckPauseRetainsUnreachableDeadline keeps the success deadline active
// while a reset is waiting for a stuck native call to drain.
func TestDCGMCheckPauseRetainsUnreachableDeadline(t *testing.T) {
	check := newDCGMCheck(appconfig.DefaultConfig(), func() {}, func(error) {})
	var clock atomic.Int64
	clock.Store(time.Unix(100, 0).UnixNano())
	check.now = func() time.Time { return time.Unix(0, clock.Load()) }
	terminal := make(chan error, 1)
	check.terminal = func(err error) { terminal <- err }
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	client := newCheckTestClient(t, 0, nil)
	client.count = func() (uint, error) { close(entered); <-release; return 0, nil }
	check.client = func() dcgmCheckClient { return client }
	ticks := make(chan time.Time, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); check.Run(ctx, ticks) }()
	ticks <- check.now()
	<-entered
	pauseCtx, cancelPause := context.WithCancel(context.Background())
	defer cancelPause()
	pauseDone := make(chan error, 1)
	go func() { pauseDone <- check.Pause(pauseCtx) }()
	require.Eventually(t, func() bool {
		check.mu.Lock()
		defer check.mu.Unlock()
		return check.paused
	}, time.Second, time.Millisecond)
	clock.Add(int64(check.unreachableTimeout))
	ticks <- check.now()
	select {
	case err := <-terminal:
		require.ErrorContains(t, err, "5m0s")
	case <-time.After(time.Second):
		t.Fatal("pausing hid the unreachable deadline")
	}
	cancelPause()
	require.ErrorIs(t, <-pauseDone, context.Canceled)
	<-done
}

// TestDCGMCheckLifecycleResumeAfterPublication checks reset excludes checker
// admission until publication and resumes a fresh session after retry or abort.
func TestDCGMCheckLifecycleResumeAfterPublication(t *testing.T) {
	for _, mode := range []string{"success", "build retry", "interrupted reset"} {
		t.Run(mode, func(t *testing.T) {
			checkLifecycleResumeAfterPublication(t, mode)
		})
	}
}

// checkLifecycleResumeAfterPublication verifies probe admission after one provider reset outcome.
func checkLifecycleResumeAfterPublication(t *testing.T, mode string) {
	t.Helper()

	mock := withMockDCGMClient(t)
	mock.EXPECT().GetSupportedMetricGroups(uint(0)).Return(nil, errors.New("profiling unavailable")).AnyTimes()
	coord := newTestCoordinator(t)
	check := newDCGMCheck(appconfig.DefaultConfig(), func() { t.Error("unexpected reset request") }, func(err error) { t.Error(err) })
	var calls atomic.Int32
	count := uint(2)
	if mode == "interrupted reset" {
		count = 1
	}
	client := newCheckTestClient(t, count, nil)
	client.count = func() (uint, error) { calls.Add(1); return count, nil }
	check.client = func() dcgmCheckClient { return client }
	check.Resume(1, true)
	generation := check.generation
	coord.dcgmCheck.Store(check)
	old := registry.NewRegistry()
	coord.server.SetRegistry(old)
	results := make(chan dcgmCheckResult, 1)

	// Admission is tested at each destructive or construction boundary.
	assertPaused := func(step string) {
		t.Helper()
		check.start(results, time.Now())
		check.mu.Lock()
		paused, pending := check.paused, check.resultPending
		check.mu.Unlock()
		assert.True(t, paused, step)
		assert.False(t, pending, step)
		assert.Zero(t, calls.Load(), step)
	}
	var cleanups, starts, builds int
	coord.cleanupNVML = func() { assertPaused("NVML teardown"); cleanups++ }
	coord.cleanupDCGM = func() { assertPaused("DCGM teardown"); cleanups++ }
	coord.initializeDCGM = func(*appconfig.Config) error { assertPaused("DCGM initialize"); starts++; return nil }
	candidate := registry.NewRegistry()
	t.Cleanup(func() { candidate.Cleanup(); old.Cleanup() })
	coord.buildRegistry = func(context.Context, *appconfig.Config, counters.DCPCapabilities, *deviceinfo.Info, *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
		assertPaused("candidate construction")
		assert.Nil(t, coord.server.ClearRegistry(), "candidate is unpublished during construction")
		builds++
		if mode == "build retry" && builds == 1 {
			return nil, nil, errors.New("temporary build failure")
		}
		return candidate, topologyManager(), nil
	}
	var retry func()
	coord.scheduleRetry = func(_ context.Context, _ time.Duration, callback func()) context.CancelFunc {
		retry = callback
		return func() {}
	}
	if mode == "interrupted reset" {
		coord.reloadConfig = nil
	}

	coord.doGPULifecycleReset(context.Background(), 1)
	if mode == "build retry" {
		assertPaused("waiting for registry retry")
		assert.Nil(t, coord.server.ClearRegistry())
		assert.Equal(t, generation, check.generation)
		require.NotNil(t, retry)
		retry()
		coord.handlePending(context.Background(), coord.takePending())
		assert.Equal(t, 2, builds)
	}
	if mode == "interrupted reset" {
		assert.Zero(t, cleanups)
		assert.Zero(t, starts)
		assert.Zero(t, builds)
		assert.Same(t, old, coord.server.GetRegistry())
	} else {
		assert.Equal(t, 2, cleanups, "retry must not repeat provider teardown")
		assert.Equal(t, 1, starts)
		assert.Same(t, candidate, coord.server.GetRegistry())
	}
	assert.Equal(t, gpuRecoveryIdle, coord.gpuRecoveryStage)
	check.mu.Lock()
	paused, published, known, resumedGeneration := check.paused, check.publishedCount, check.countKnown, check.generation
	check.mu.Unlock()
	assert.False(t, paused)
	assert.True(t, known)
	assert.Equal(t, count, published)
	assert.Equal(t, generation+1, resumedGeneration)

	// A real admitted check proves resumption beyond the internal state.
	check.start(results, time.Now())
	select {
	case result := <-results:
		require.NoError(t, result.err)
		assert.Equal(t, resumedGeneration, result.generation)
		check.mu.Lock()
		done := check.inFlight
		check.mu.Unlock()
		<-done
		check.accept(result, time.Now())
	case <-time.After(time.Second):
		t.Fatal("published runtime did not admit a background check")
	}
	assert.Equal(t, int32(1), calls.Load())
}

// TestDCGMCheckAttachSuppressesInstalledLifecycleCallback exercises the actual
// callback installed at startup while attach emits its own zero-GPU event.
func TestDCGMCheckAttachSuppressesInstalledLifecycleCallback(t *testing.T) {
	restoreStartupSeams(t)
	mock := withMockDCGMClient(t)
	cfg := appconfig.DefaultConfig()
	cfg.EnableGPUBindUnbindWatch = true
	cfg.GPUBindUnbindPollInterval = time.Hour
	mock.EXPECT().WatchFieldValue(uint(0), dcgm.DCGM_FI_SYSTEM_GPU_BIND_EVENT, time.Hour, time.Duration(0), 2).Return(nil)
	mock.EXPECT().GetMultipleValuesForField(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	newGPUBindUnbindWatcherFunc = func(opts ...watcher.GPUBindUnbindWatcherOption) *watcher.GPUBindUnbindWatcher {
		return watcher.NewGPUBindUnbindWatcherWithClient(mock, opts...)
	}
	coord := newTestCoordinator(t)
	require.NoError(t, startGPULifecycleWatcher(context.Background(), cfg, coord))
	t.Cleanup(func() { require.NoError(t, coord.stopGPUWatcher()) })
	callback := testutils.GetStructPrivateFieldValue[watcher.GPUBindUnbindEventHandler](t, coord.gpuWatcher, "onEvent")
	require.NotNil(t, callback)
	check := newDCGMCheck(cfg, func() { t.Error("unexpected settled GPU-count change") }, func(err error) { t.Error(err) })
	check.Resume(0, true)
	coord.dcgmCheck.Store(check)
	var count atomic.Uint32
	var attaches int
	client := newCheckTestClient(t, 0, &dcgm.Error{Code: dcgm.DCGM_ST_NVML_NOT_LOADED})
	client.count = func() (uint, error) { return uint(count.Load()), nil }
	client.hierarchy = func() (dcgm.MigHierarchy_v2, error) {
		if count.Load() == 0 {
			return dcgm.MigHierarchy_v2{}, &dcgm.Error{Code: dcgm.DCGM_ST_NVML_NOT_LOADED}
		}
		return dcgm.MigHierarchy_v2{}, nil
	}
	client.attach = func() error {
		attaches++
		callback(dcgm.DcgmBUEventStateSystemReinitializationCompleted)
		return nil
	}
	check.client = func() dcgmCheckClient { return client }
	check.hasNVIDIAPCI = func() (bool, error) { return true, nil }

	result := check.query(true)
	acceptCurrentCheckResult(check, result, time.Now())
	assert.Equal(t, 1, attaches)
	assert.True(t, check.suppressReinitialization.Load())
	assert.True(t, coord.takePending().empty(), "attach's event must not queue another reset")
	callback(dcgm.DcgmBUEventStateSystemReinitializationCompleted)
	assert.True(t, coord.takePending().empty(), "events stay suppressed while no GPU is reported")

	count.Store(2)
	acceptCurrentCheckResult(check, check.query(false), time.Now())
	assert.False(t, check.suppressReinitialization.Load())
	assert.True(t, coord.takePending().empty(), "one new count observation has not settled")
	callback(dcgm.DcgmBUEventStateSystemReinitializationCompleted)
	assert.Equal(t, evGPUReinitialized, coord.takePending().latestGPUEvent)

	count.Store(0)
	client.attach = func() error {
		callback(dcgm.DcgmBUEventStateSystemReinitializationCompleted)
		return errors.New("driver still loading")
	}
	acceptCurrentCheckResult(check, check.query(true), time.Now())
	assert.True(t, coord.takePending().empty(), "events during the attach call remain suppressed")
	callback(dcgm.DcgmBUEventStateSystemReinitializationCompleted)
	assert.Equal(t, evGPUReinitialized, coord.takePending().latestGPUEvent, "failed attach must not suppress events during backoff")
}
