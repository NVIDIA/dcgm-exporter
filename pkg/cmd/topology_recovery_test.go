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
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatchlistmanager"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/registry"
)

// layoutDeviceInfo supplies an immutable discovery snapshot to publication tests.
type layoutDeviceInfo struct {
	topologyDeviceInfo
	layout string
}

// MIGLayout returns the fingerprint that this candidate was built from.
func (d layoutDeviceInfo) MIGLayout(map[string]struct{}) string { return d.layout }

// layoutManager constructs a manager carrying the same count and layout snapshot.
func layoutManager(layout string) devicewatchlistmanager.Manager {
	return staticWatchListManager{dcgm.FE_GPU: *devicewatchlistmanager.NewWatchList(layoutDeviceInfo{topologyDeviceInfo: topologyDeviceInfo{gpuCount: 2}, layout: layout}, nil, nil, nil, 0)}
}

// newTopologyCheck initializes the checker from a published candidate snapshot.
func newTopologyCheck(t *testing.T, enabled bool, changed func()) *dcgmCheck {
	t.Helper()
	cfg := appconfig.DefaultConfig()
	cfg.EnableMIGChangeWatch = enabled
	check := newDCGMCheck(cfg, func() { t.Error("unexpected physical reset") }, func(err error) { t.Error(err) })
	check.topology = changed
	check.Resume(2, true)
	check.publishTopology(layoutManager("initial"))
	return check
}

// observeLayout feeds a completed cached discovery through the normal result path.
func observeLayout(check *dcgmCheck, layout string) {
	acceptCurrentCheckResult(check, dcgmCheckResult{count: 2, layout: layout, layoutKnown: true}, time.Now())
}

// TestTopologyCheckSettlesLatestLayout covers creation, deletion, burst
// coalescing, repeat observations and publication by another reload source.
func TestTopologyCheckSettlesLatestLayout(t *testing.T) {
	changes := 0
	check := newTopologyCheck(t, true, func() { changes++ })
	observeLayout(check, "created one")
	assert.Zero(t, changes)
	observeLayout(check, "created two")
	assert.Zero(t, changes)
	observeLayout(check, "created two")
	assert.Equal(t, 1, changes)
	for range 30 {
		observeLayout(check, "created two")
	}
	assert.Equal(t, 1, changes)
	check.publishTopology(layoutManager("created two"))
	assert.False(t, check.needsTopologyRebuild())
	observeLayout(check, "deleted")
	observeLayout(check, "deleted")
	assert.Equal(t, 2, changes)
	check.publishTopology(layoutManager("deleted"))
	observeLayout(check, "deleted")
	assert.Equal(t, 2, changes)
	// An already-published DRA candidate absorbs a first change observation.
	observeLayout(check, "DRA candidate")
	check.publishTopology(layoutManager("DRA candidate"))
	observeLayout(check, "DRA candidate")
	assert.Equal(t, 2, changes)
	// A new burst invalidates a queued layout before the coordinator starts it.
	observeLayout(check, "old queued")
	observeLayout(check, "old queued")
	observeLayout(check, "still moving")
	assert.False(t, check.needsTopologyRebuild())
	observeLayout(check, "still moving")
	assert.True(t, check.needsTopologyRebuild())
	assert.Equal(t, 4, changes)
}

// TestTopologyCheckRequestsAnotherBuildAfterDifferentPublication covers a
// temporary layout seen by the registry builder between two settled checks.
func TestTopologyCheckRequestsAnotherBuildAfterDifferentPublication(t *testing.T) {
	requests := 0
	check := newTopologyCheck(t, true, func() { requests++ })
	check.publishTopology(layoutManager("initial"))
	observeLayout(check, "replacement")
	observeLayout(check, "replacement")
	require.Equal(t, 1, requests)

	require.True(t, check.publishTopology(layoutManager("temporary")))
	observeLayout(check, "replacement")
	require.Equal(t, 2, requests)
	require.True(t, check.needsTopologyRebuild())

	require.True(t, check.publishTopology(layoutManager("replacement")))
	observeLayout(check, "replacement")
	require.Equal(t, 2, requests)
	require.False(t, check.needsTopologyRebuild())
}

// TestTopologyCheckDisabledKeepsCountGuard proves the switch controls only MIG
// rebuilds and leaves the background physical-device guard active.
func TestTopologyCheckDisabledKeepsCountGuard(t *testing.T) {
	changes, resets := 0, 0
	check := newTopologyCheck(t, false, func() { changes++ })
	check.reset = func() { resets++ }
	for range 30 {
		observeLayout(check, "changed")
	}
	assert.Zero(t, changes)
	for range 2 {
		acceptCurrentCheckResult(check, dcgmCheckResult{count: 1, layout: "changed", layoutKnown: true}, time.Now())
	}
	assert.Equal(t, 1, resets)
}

// TestTopologyRecheckBudget verifies a burst of collector requests cannot
// enqueue unbounded work or exceed one additional cached discovery per interval.
func TestTopologyRecheckBudget(t *testing.T) {
	var changes atomic.Int32
	check := newTopologyCheck(t, true, func() { changes.Add(1) })
	var calls atomic.Int32
	client := newCheckTestClient(t, 2, nil)
	client.count = func() (uint, error) { calls.Add(1); return 2, nil }
	client.hierarchy = func() (dcgm.MigHierarchy_v2, error) { calls.Add(1); return dcgm.MigHierarchy_v2{}, nil }
	check.client = func() dcgmCheckClient { return client }
	var clock atomic.Int64
	clock.Store(time.Unix(100, 0).UnixNano())
	check.now = func() time.Time { return time.Unix(0, clock.Load()) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); check.Run(ctx, nil) }()
	t.Cleanup(func() { cancel(); <-done })
	check.RequestRecheck()
	require.Eventually(t, func() bool {
		check.mu.Lock()
		defer check.mu.Unlock()
		return calls.Load() == 2 && !check.resultPending && !check.busyLocked()
	}, time.Second, time.Millisecond)
	// Many scrape requests in the same interval drain without starting more work.
	for range 100 {
		check.RequestRecheck()
	}
	require.Eventually(t, func() bool { return len(check.recheck) == 0 }, time.Second, time.Millisecond)
	// The second send cannot finish until Run selects again, proving the
	// received recheck handler finished before the fake clock advances.
	for range 2 {
		select {
		case check.progress <- struct{}{}:
		case <-time.After(time.Second):
			t.Fatal("check loop did not pass the recheck barrier")
		}
	}
	check.mu.Lock()
	pending, busy := check.resultPending, check.busyLocked()
	check.mu.Unlock()
	assert.False(t, pending, "same-interval requests must not admit another attempt")
	assert.False(t, busy, "same-interval requests must not leave a native worker")
	assert.Zero(t, changes.Load(), "no additional observation was admitted")
	assert.Equal(t, int32(2), calls.Load())
	clock.Add(int64(check.interval))
	check.RequestRecheck()
	require.Eventually(t, func() bool { return changes.Load() == 1 }, time.Second, time.Millisecond)
	assert.Equal(t, int32(4), calls.Load())
}

// TestTopologyCoordinatorCoalescesPublishedCandidates ensures config, DRA and
// an overlapping topology notification share a successful candidate publication.
func TestTopologyCoordinatorCoalescesPublishedCandidates(t *testing.T) {
	for _, event := range []reloadEvent{evNone, evDRAResourceSliceChanged, evConfigChanged} {
		t.Run(fmt.Sprintf("event=%d", event), func(t *testing.T) {
			coord := newTestCoordinator(t)
			check := newTopologyCheck(t, true, func() { coord.Trigger(evTopologyChanged) })
			coord.dcgmCheck.Store(check)
			old := registry.NewRegistry()
			coord.server.SetRegistry(old)
			candidate := registry.NewRegistry()
			t.Cleanup(func() { old.Cleanup(); candidate.Cleanup() })
			builds := 0
			coord.buildRegistry = func(context.Context, *appconfig.Config, counters.DCPCapabilities, *deviceinfo.Info, *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
				builds++
				// The poller can enqueue while construction is in progress.
				observeLayout(check, "new")
				coord.Trigger(evTopologyChanged)
				return candidate, layoutManager("new"), nil
			}
			observeLayout(check, "new")
			observeLayout(check, "new")
			if event != evNone {
				coord.Trigger(event)
			}
			coord.handlePending(context.Background(), coord.takePending())
			coord.handlePending(context.Background(), coord.takePending())
			assert.Equal(t, 1, builds)
			assert.Same(t, candidate, coord.server.GetRegistry())
			assert.False(t, check.needsTopologyRebuild())
			assert.NoError(t, coord.server.TerminalError())
		})
	}
}

// TestTopologyCandidateFailureIsTerminal prevents an unsuccessful rebuild from
// leaving stale profiling watches published indefinitely, including panic paths.
func TestTopologyCandidateFailureIsTerminal(t *testing.T) {
	for _, panics := range []bool{false, true} {
		coord := newTestCoordinator(t)
		check := newTopologyCheck(t, true, func() { coord.Trigger(evTopologyChanged) })
		coord.dcgmCheck.Store(check)
		old := registry.NewRegistry()
		t.Cleanup(old.Cleanup)
		coord.server.SetRegistry(old)
		coord.buildRegistry = func(context.Context, *appconfig.Config, counters.DCPCapabilities, *deviceinfo.Info, *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
			if panics {
				panic("candidate failure")
			}
			return nil, nil, errors.New("candidate failure")
		}
		observeLayout(check, "changed")
		observeLayout(check, "changed")
		coord.handlePending(context.Background(), coord.takePending())
		require.ErrorContains(t, coord.server.TerminalError(), "MIG topology rebuild")
		assert.Same(t, old, coord.server.GetRegistry())
		assert.Equal(t, panics, coord.nativeCleanupBlocked.Load(), "a topology panic must preserve uncertain native state")
	}
}

// TestMIGDeletionPreservesHealthyGPUProfiling checks that samples advance
// while a later watch scope fails to prepare and through topology publication.
func TestMIGDeletionPreservesHealthyGPUProfiling(t *testing.T) {
	migGPU := newerGPU()
	migGPU.instances = 1
	node, coord, cfg := startMixedModelNode(t, []fakeGPU{newerGPU(), migGPU}, FlexKey)
	dcgmprovider.SetClient(dcgmprovider.NewWatchClient(dcgmprovider.Client()))
	cfg.EnableMIGChangeWatch = true
	cfg.MIGChangePollInterval = appconfig.DefaultConfig().MIGChangePollInterval
	cfg.DCGMHostengineUnreachableTimeout = time.Minute
	coord.reloadConfig = cfg.Clone()

	base := time.Now()
	var elapsed atomic.Int64
	now := func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
	removedGI := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_I, EntityId: 0}
	removedCI := dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU_CI, EntityId: 100}
	var published atomic.Bool
	node.latestValues = func(kind dcgm.Field_Entity_Group, id uint, fields []dcgm.Short) ([]dcgm.FieldValue_v1, error) {
		node.mu.Lock()
		defer node.mu.Unlock()

		entity := dcgm.GroupEntityPair{EntityGroupId: kind, EntityId: id}
		if published.Load() && node.removedEntities[entity] {
			t.Errorf("replacement read retired MIG entity %v", entity)
			return nil, &dcgm.Error{Code: dcgm.DCGM_ST_INSTANCE_NOT_FOUND}
		}

		var values []dcgm.FieldValue_v1
		for _, field := range fields {
			value := dcgm.FieldValue_v1{FieldID: field, FieldType: dcgm.DCGM_FT_INT64, TS: now().UnixMicro()}
			value.Value[0] = 1
			if isTestProfilingField(field) && (node.removedEntities[entity] || !node.activeWatches[entity][field]) {
				value.Status = dcgm.DCGM_ST_NOT_WATCHED
			}
			values = append(values, value)
		}

		return values, nil
	}

	initial, manager, err := buildRegistryPrepared(context.Background(), cfg, coord.dcp, coord.dcpGPUInfo, nil, coord.requestTopologyRecheck)
	require.NoError(t, err)
	coord.server.SwapMetricsRuntime(initial, manager)
	t.Cleanup(func() {
		if current := coord.server.ClearRegistry(); current != nil {
			current.Cleanup()
			<-current.Retire()
		}
		initial.Cleanup()
	})

	check := newDCGMCheck(cfg, func() { t.Error("MIG change must not reset providers") }, coord.server.ReportTerminalError)
	check.now = now
	check.topology = func() { coord.Trigger(evTopologyChanged) }
	check.Resume(publishedGPUCount(manager))
	check.publishTopology(manager)
	coord.dcgmCheck.Store(check)
	require.True(t, assertFreshGPUProfiling(t, initial, now(), true), "baseline must include a MIG series")

	node.mu.Lock()
	node.gpus[1].instances = 0
	node.removedEntities[removedGI], node.removedEntities[removedCI] = true, true
	initialWatchCalls := node.watchCalls
	node.mu.Unlock()

	elapsed.Store(int64(time.Second))
	assertFreshGPUProfiling(t, initial, now(), true)
	node.mu.Lock()
	repairWatchCalls, rejected := node.watchCalls-initialWatchCalls, node.rejectedEntities
	node.mu.Unlock()
	require.Positive(t, rejected, "repair must reach the deleted MIG entity")
	require.Zero(t, repairWatchCalls, "group preparation failure must not install or replay watches")

	ticks := make(chan time.Time, 1)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); check.Run(ctx, ticks) }()
	defer func() { cancel(); <-stopped }()

	// The repair request makes the first observation. The next ordinary poll
	// settles the change while one-second scrapes continue using the old registry.
	require.Eventually(t, func() bool {
		check.mu.Lock()
		defer check.mu.Unlock()
		return check.pendingLayoutKnown && !check.resultPending && !check.busyLocked()
	}, time.Second, time.Millisecond)
	for step := 2 * time.Second; step <= cfg.MIGChangePollInterval; step += time.Second {
		elapsed.Store(int64(step))
		assertFreshGPUProfiling(t, initial, now(), true)
	}

	ticks <- now()
	select {
	case <-coord.wake:
	case <-time.After(time.Second):
		t.Fatal("checker did not settle the changed layout")
	}

	coord.handlePending(ctx, coord.takePending())
	require.NoError(t, coord.server.TerminalError())
	current := coord.server.GetRegistry()
	require.NotSame(t, initial, current)
	published.Store(true)
	elapsed.Add(int64(time.Second))
	assertFreshGPUProfiling(t, current, now(), false)
	assert.False(t, check.needsTopologyRebuild())
}

// assertFreshGPUProfiling checks the untouched GPU's sample times and reports
// whether the scrape includes any series with a MIG instance label.
func assertFreshGPUProfiling(t *testing.T, current *registry.Registry, now time.Time, oldLayout bool) bool {
	t.Helper()

	metrics, err := current.Gather()
	require.NoError(t, err)
	healthy := map[dcgm.Short]bool{}
	hasMIG := false
	for counter, samples := range metrics[dcgm.FE_GPU] {
		for _, sample := range samples {
			hasMIG = hasMIG || sample.GPUInstanceID != ""
			if !oldLayout && sample.GPU == "1" {
				assert.Empty(t, sample.GPUInstanceID, "removed MIG series")
			}

			if sample.GPU == "0" && isTestProfilingField(counter.FieldID) {
				assert.Equal(t, now.UnixMicro(), sample.Timestamp, "untouched GPU field %d", counter.FieldID)
				healthy[counter.FieldID] = true
			}
		}
	}
	for _, field := range newerModelProfiling {
		assert.True(t, healthy[field], "missing untouched GPU profiling field %d", field)
	}

	return hasMIG
}

// TestTopologyAppearsAfterUnavailableStartup verifies a candidate with no MIG
// watches can recover when a later hierarchy query first becomes available.
func TestTopologyAppearsAfterUnavailableStartup(t *testing.T) {
	changes := 0
	check := newTopologyCheck(t, true, func() { changes++ })
	check.publishTopology(layoutManager(""))
	observeLayout(check, "available partitions")
	observeLayout(check, "available partitions")
	assert.Equal(t, 1, changes)
}

// TestTopologyResetPublicationAbsorbsQueuedChange runs the physical recovery
// path against the fake host engine and verifies its candidate covers MIG work.
func TestTopologyResetPublicationAbsorbsQueuedChange(t *testing.T) {
	gpu := newerGPU()
	gpu.instances = 1
	node, coord, cfg := startMixedModelNode(t, []fakeGPU{gpu, gpu}, FlexKey)
	cfg.EnableMIGChangeWatch = true
	coord.reloadConfig = cfg.Clone()
	initial, manager, err := buildRegistry(context.Background(), cfg, coord.dcp, coord.dcpGPUInfo)
	require.NoError(t, err)
	coord.server.SwapMetricsRuntime(initial, manager)
	t.Cleanup(func() {
		if current := coord.server.ClearRegistry(); current != nil {
			current.Cleanup()
			<-current.Retire()
		}
		initial.Cleanup()
	})
	check := newDCGMCheck(cfg, func() { coord.Trigger(evGPUReinitialized) }, coord.server.ReportTerminalError)
	check.topology = func() { coord.Trigger(evTopologyChanged) }
	check.Resume(publishedGPUCount(manager))
	check.publishTopology(manager)
	coord.dcgmCheck.Store(check)
	node.mu.Lock()
	node.gpus[0].instances = 0
	node.mu.Unlock()
	for range 2 {
		acceptCurrentCheckResult(check, check.query(false), time.Now())
	}
	coord.Trigger(evGPUReinitialized)
	builds := 0
	coord.buildRegistry = func(ctx context.Context, cfg *appconfig.Config, capabilities counters.DCPCapabilities, info *deviceinfo.Info, _ *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
		builds++
		return buildRegistry(ctx, cfg, capabilities, info)
	}
	coord.handlePending(context.Background(), coord.takePending())
	// A delayed notification for the same completed layout is harmless too.
	coord.Trigger(evTopologyChanged)
	coord.handlePending(context.Background(), coord.takePending())
	assert.Equal(t, 1, builds)
	assert.False(t, check.needsTopologyRebuild())
	require.NoError(t, coord.server.TerminalError())
}

// TestTopologyCapabilityFailureCannotSettleRequestedProfiling covers topology
// work coalesced with config or DRA and sources that do not request profiling.
func TestTopologyCapabilityFailureCannotSettleRequestedProfiling(t *testing.T) {
	for _, event := range []reloadEvent{evNone, evConfigChanged, evDRAResourceSliceChanged} {
		for _, requested := range []bool{true, false} {
			t.Run(fmt.Sprintf("event=%d profiling=%t", event, requested), func(t *testing.T) {
				checkTopologyCapabilityFailure(t, event, requested)
			})
		}
	}
}

// checkTopologyCapabilityFailure checks recovery across one reload event and profiling setting.
func checkTopologyCapabilityFailure(t *testing.T, event reloadEvent, requested bool) {
	t.Helper()

	gpu := newerGPU()
	gpu.instances = 1
	node, coord, cfg := startMixedModelNode(t, []fakeGPU{gpu, gpu}, FlexKey)
	cfg.EnableMIGChangeWatch = true
	if !requested {
		cfg.MetricSource.Fields = []appconfig.MetricField{{Name: counters.DCGMExpFieldPolicyEnabled, PrometheusType: "gauge", Help: "Policy"}}
	}
	coord.reloadConfig = cfg.Clone()
	initial, manager, err := buildRegistry(context.Background(), cfg, coord.dcp, coord.dcpGPUInfo)
	require.NoError(t, err)
	coord.server.SwapMetricsRuntime(initial, manager)
	t.Cleanup(func() {
		if current := coord.server.ClearRegistry(); current != nil {
			current.Cleanup()
			<-current.Retire()
		}
		initial.Cleanup()
	})
	check := newDCGMCheck(cfg, func() { t.Error("unexpected provider reset") }, coord.server.ReportTerminalError)
	check.topology = func() { coord.Trigger(evTopologyChanged) }
	check.Resume(2, true)
	// Exporter-only managers need no GPU watches; use the paired startup inventory.
	check.publishTopology(staticWatchListManager{dcgm.FE_GPU: *devicewatchlistmanager.NewWatchList(coord.dcpGPUInfo, nil, nil, nil, 0)})
	coord.dcgmCheck.Store(check)
	node.mu.Lock()
	node.gpus[0].instances = 0
	node.gpus[0].queryErr = errors.New("temporary profiling query failure")
	node.mu.Unlock()
	for range 2 {
		acceptCurrentCheckResult(check, check.query(false), time.Now())
	}
	if event != evNone {
		coord.Trigger(event)
	}
	coord.handlePending(context.Background(), coord.takePending())
	current := coord.server.GetRegistry()
	if requested {
		assert.Same(t, initial, current, "incomplete candidate must never be published")
		require.ErrorContains(t, coord.server.TerminalError(), "without requested profiling")
	} else {
		require.NotSame(t, initial, current)
		assert.NoError(t, coord.server.TerminalError())
	}
}

// newSelectedTopologyNode publishes a real registry over the existing two-GPU
// fake so tests observe rebuilds and the selected inventory together.
func newSelectedTopologyNode(t *testing.T, selector string) (*mixedModelNode, *reloadCoordinator, *dcgmCheck, *appconfig.Config) {
	t.Helper()
	gpu := newerGPU()
	gpu.instances = 1
	node, coord, cfg := startMixedModelNode(t, []fakeGPU{gpu, gpu}, selector)
	cfg.EnableMIGChangeWatch = true
	coord.reloadConfig = cfg.Clone()
	initial, manager, err := buildRegistry(context.Background(), cfg, coord.dcp, coord.dcpGPUInfo)
	require.NoError(t, err)
	coord.server.SwapMetricsRuntime(initial, manager)
	check := newDCGMCheck(cfg, func() { t.Error("unexpected physical reset") }, coord.server.ReportTerminalError)
	check.topology = func() { coord.Trigger(evTopologyChanged) }
	check.Resume(publishedGPUCount(manager))
	check.publishTopology(manager)
	coord.dcgmCheck.Store(check)
	t.Cleanup(func() {
		if current := coord.server.ClearRegistry(); current != nil {
			current.Cleanup()
			<-current.Retire()
		}
		initial.Cleanup()
	})
	return node, coord, check, cfg
}

// observeNativeTopology completes the usual two cached APIs without sleeping.
func observeNativeTopology(t *testing.T, check *dcgmCheck) {
	t.Helper()
	result := check.query(false)
	require.NoError(t, result.err)
	acceptCurrentCheckResult(check, result, time.Now())
}

// TestTopologyIgnoresExcludedGPUChanges checks whole-GPU and instance-only
// selectors when the selected watch bindings stay the same.
func TestTopologyIgnoresExcludedGPUChanges(t *testing.T) {
	for _, tt := range []struct {
		selector           string
		selected, excluded int
	}{
		{selector: "g:0", selected: 0, excluded: 1},
		{selector: "i:1", selected: 1, excluded: 0},
	} {
		t.Run(tt.selector, func(t *testing.T) {
			node, coord, check, _ := newSelectedTopologyNode(t, tt.selector)
			builds := 0
			coord.buildRegistry = func(ctx context.Context, cfg *appconfig.Config, support counters.DCPCapabilities, info *deviceinfo.Info, _ *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
				builds++
				return buildRegistry(ctx, cfg, support, info)
			}
			queries := node.deviceInfoQueries
			client := dcgmprovider.Client()
			calls := 0
			cached := newCheckTestClient(t, 2, nil)
			cached.count = func() (uint, error) { calls++; return client.GetAllDeviceCount() }
			cached.hierarchy = func() (dcgm.MigHierarchy_v2, error) { calls++; return client.GetGPUInstanceHierarchy() }
			check.client = func() dcgmCheckClient { return cached }
			for interval := range 30 {
				node.mu.Lock()
				node.gpus[tt.excluded].instances = interval%2 + 1
				node.mu.Unlock()
				observeNativeTopology(t, check)
				coord.handlePending(context.Background(), coord.takePending())
			}
			assert.Equal(t, 60, calls)
			assert.Zero(t, builds)
			assert.Equal(t, queries, node.deviceInfoQueries, "polling adds no device-attributes discovery")
			node.mu.Lock()
			node.gpus[tt.selected].instances = 2
			node.mu.Unlock()
			for range 2 {
				observeNativeTopology(t, check)
			}
			coord.handlePending(context.Background(), coord.takePending())
			assert.Equal(t, 1, builds)
			require.NoError(t, coord.server.TerminalError())
		})
	}
}

// TestTopologyTracksAllInstancesWithExplicitGPUSelection checks that the
// unrestricted instance selector includes parents outside the whole-GPU range.
func TestTopologyTracksAllInstancesWithExplicitGPUSelection(t *testing.T) {
	node, coord, check, _ := newSelectedTopologyNode(t, "g:0+i")
	node.mu.Lock()
	node.gpus[1].instances = 2
	node.mu.Unlock()

	observeNativeTopology(t, check)
	observeNativeTopology(t, check)
	require.True(t, check.needsTopologyRebuild())
	require.True(t, coord.takePending().topologyChanged)
}

// TestTopologyPublicationRefreshesSelection ensures a replacement's cached
// selector supersedes pending and in-flight observations from its predecessor.
func TestTopologyPublicationRefreshesSelection(t *testing.T) {
	node, coord, check, cfg := newSelectedTopologyNode(t, "g:0")
	node.mu.Lock()
	node.gpus[0].instances = 2
	node.mu.Unlock()
	for range 2 {
		observeNativeTopology(t, check)
	}
	retired := check.query(false)
	retired.err = &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID}
	check.mu.Lock()
	retired.generation = check.generation
	check.mu.Unlock()
	next := cfg.Clone()
	var err error
	next.GPUDeviceOptions, err = parseDeviceOptions("g:1")
	require.NoError(t, err)
	coord.reloadConfig = next.Clone()
	builds := 0
	coord.buildRegistry = func(ctx context.Context, cfg *appconfig.Config, support counters.DCPCapabilities, info *deviceinfo.Info, _ *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
		builds++
		return buildRegistry(ctx, cfg, support, info)
	}
	require.True(t, coord.doConfigReload(context.Background(), next, 1))
	check.accept(retired, time.Now())
	assert.False(t, check.Status().ConnectionLost, "old selection results cannot degrade the replacement")
	assert.False(t, check.needsTopologyRebuild())
	coord.handlePending(context.Background(), coord.takePending())
	assert.Equal(t, 1, builds, "already-published layout absorbs the old notification")
	node.mu.Lock()
	node.gpus[0].instances = 3
	node.mu.Unlock()
	for range 2 {
		observeNativeTopology(t, check)
	}
	coord.handlePending(context.Background(), coord.takePending())
	assert.Equal(t, 2, builds, "excluded GPU renumbered the selected watch bindings")
	node.mu.Lock()
	node.gpus[1].instances = 2
	node.mu.Unlock()
	for range 2 {
		observeNativeTopology(t, check)
	}
	coord.handlePending(context.Background(), coord.takePending())
	assert.Equal(t, 3, builds)
	require.NoError(t, coord.server.TerminalError())
}

// TestTopologyDelayedResetRejectsMissingProfiling preserves the topology guard
// when provider initialization delays the coalesced physical recovery.
func TestTopologyDelayedResetRejectsMissingProfiling(t *testing.T) {
	node, coord, check, _ := newSelectedTopologyNode(t, FlexKey)
	node.mu.Lock()
	node.gpus[0].instances = 0
	node.mu.Unlock()
	for range 2 {
		observeNativeTopology(t, check)
	}
	starts := 0
	coord.initializeDCGM = func(*appconfig.Config) error {
		starts++
		if starts == 1 {
			return errors.New("temporary initialization failure")
		}
		return nil
	}
	var retry func()
	coord.scheduleRetry = func(_ context.Context, _ time.Duration, callback func()) context.CancelFunc {
		retry = callback
		return func() {}
	}
	var rejected *registry.Registry
	coord.buildRegistry = func(ctx context.Context, cfg *appconfig.Config, support counters.DCPCapabilities, info *deviceinfo.Info, _ *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
		candidate, manager, err := buildRegistry(ctx, cfg, support, info)
		rejected = candidate
		return candidate, manager, err
	}
	coord.Trigger(evGPUReinitialized)
	coord.handlePending(context.Background(), coord.takePending())
	require.NotNil(t, retry)
	require.NoError(t, coord.server.TerminalError())
	assertRegistryUnpublished(t, coord)
	node.mu.Lock()
	node.gpus[0].queryErr = errors.New("temporary profiling discovery failure")
	node.mu.Unlock()
	retry()
	coord.handlePending(context.Background(), coord.takePending())
	require.ErrorContains(t, coord.server.TerminalError(), "without requested profiling")
	require.NotNil(t, rejected)
	require.ErrorIs(t, rejected.BeginUse(), registry.ErrRegistryShuttingDown)
	assertRegistryUnpublished(t, coord)
}

// TestTopologyLateGPUsRequireRequestedProfiling covers missing support after
// late GPU arrival, exporter-only recovery and a genuinely empty healthy node.
func TestTopologyLateGPUsRequireRequestedProfiling(t *testing.T) {
	for _, tt := range []struct {
		name                        string
		arrive, requested, terminal bool
	}{
		{name: "late GPUs with profiling failure", arrive: true, requested: true, terminal: true},
		{name: "late GPUs exporter only", arrive: true},
		{name: "zero GPU node with profiling requested", requested: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checkLateGPUTopology(t, tt.arrive, tt.requested, tt.terminal)
		})
	}
}

// checkLateGPUTopology checks one startup inventory and profiling expectation.
func checkLateGPUTopology(t *testing.T, arrive, requested, terminal bool) {
	t.Helper()

	node, coord, cfg := startMixedModelNode(t, nil, FlexKey)
	cfg.EnableMIGChangeWatch = true
	if !requested {
		cfg.MetricSource.Fields = []appconfig.MetricField{{Name: counters.DCGMExpFieldPolicyEnabled, PrometheusType: "gauge", Help: "Policy"}}
	}
	coord.reloadConfig = cfg.Clone()
	initial, manager, err := buildRegistry(context.Background(), cfg, coord.dcp, coord.dcpGPUInfo)
	require.NoError(t, err)
	coord.server.SwapMetricsRuntime(initial, manager)
	t.Cleanup(func() {
		if current := coord.server.ClearRegistry(); current != nil {
			current.Cleanup()
			<-current.Retire()
		}
		initial.Cleanup()
	})
	check := newDCGMCheck(cfg, func() { coord.Trigger(evGPUReinitialized) }, coord.server.ReportTerminalError)
	check.Resume(0, true)
	check.publishTopology(manager)
	coord.dcgmCheck.Store(check)
	var candidate *registry.Registry
	coord.buildRegistry = func(ctx context.Context, cfg *appconfig.Config, support counters.DCPCapabilities, info *deviceinfo.Info, _ *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
		current, manager, err := buildRegistry(ctx, cfg, support, info)
		candidate = current
		return current, manager, err
	}
	if arrive {
		gpu := newerGPU()
		gpu.queryErr = errors.New("profiling discovery temporarily unavailable")
		node.mu.Lock()
		node.gpus = []fakeGPU{gpu}
		node.mu.Unlock()
		for range 2 {
			observeNativeTopology(t, check)
		}
	} else {
		coord.Trigger(evGPUReinitialized)
	}
	coord.handlePending(context.Background(), coord.takePending())
	require.NotNil(t, candidate)
	if terminal {
		require.ErrorContains(t, coord.server.TerminalError(), "without requested profiling")
		assertRegistryUnpublished(t, coord)
		require.ErrorIs(t, candidate.BeginUse(), registry.ErrRegistryShuttingDown)
	} else {
		require.NoError(t, coord.server.TerminalError())
		assert.Same(t, candidate, coord.server.GetRegistry())
		assert.Equal(t, gpuRecoveryIdle, coord.gpuRecoveryStage)
	}
}

// TestTopologyRejectedCandidateKeepsPublishedRegistry checks the guard retires
// only its unpublished candidate and permits reusable capability snapshots.
func TestTopologyRejectedCandidateKeepsPublishedRegistry(t *testing.T) {
	for _, reusable := range []bool{false, true} {
		t.Run(fmt.Sprintf("reusable=%t", reusable), func(t *testing.T) {
			coord := newTestCoordinator(t)
			current, candidate := registry.NewRegistry(), registry.NewRegistry()
			candidate.MarkProfilingRequested(true)
			t.Cleanup(func() { current.Cleanup(); candidate.Cleanup() })
			coord.server.SetRegistry(current)
			coord.dcpRetry, coord.dcpReusable = true, reusable
			coord.gpuRecoveryConfig = appconfig.DefaultConfig()
			coord.gpuRecoveryStage = gpuRecoveryBuildRegistry
			coord.buildRegistry = func(context.Context, *appconfig.Config, counters.DCPCapabilities, *deviceinfo.Info, *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
				return candidate, topologyManager(), nil
			}
			coord.buildAndPublishRecoveredRegistry(context.Background(), 1)
			if reusable {
				assert.NoError(t, coord.server.TerminalError())
				assert.Same(t, candidate, coord.server.GetRegistry())
			} else {
				require.ErrorContains(t, coord.server.TerminalError(), "without requested profiling")
				assert.Same(t, current, coord.server.GetRegistry())
				require.NoError(t, current.BeginUse())
				current.EndUse()
				require.ErrorIs(t, candidate.BeginUse(), registry.ErrRegistryShuttingDown)
			}
		})
	}
}

// assertRegistryUnpublished detects the fresh empty registry each read returns
// while there is no published registry.
func assertRegistryUnpublished(t *testing.T, coord *reloadCoordinator) {
	t.Helper()
	assert.NotSame(t, coord.server.GetRegistry(), coord.server.GetRegistry())
}

// TestTopologyQueuedDuringReloadStillValidatesProfiling settles a change after
// the coordinator drains its batch, while a config or DRA candidate is built.
func TestTopologyQueuedDuringReloadStillValidatesProfiling(t *testing.T) {
	for _, event := range []reloadEvent{evConfigChanged, evDRAResourceSliceChanged} {
		for _, notify := range []bool{false, true} {
			for _, requested := range []bool{false, true} {
				t.Run(fmt.Sprintf("event=%d notify=%t profiling=%t", event, notify, requested), func(t *testing.T) {
					checkTopologyQueuedDuringReload(t, event, notify, requested)
				})
			}
		}
	}
}

// checkTopologyQueuedDuringReload checks a topology notification during one config or DRA reload.
func checkTopologyQueuedDuringReload(t *testing.T, event reloadEvent, notify, requested bool) {
	t.Helper()

	node, coord, check, cfg := newSelectedTopologyNode(t, FlexKey)
	if !requested {
		cfg.MetricSource.Fields = []appconfig.MetricField{{Name: counters.DCGMExpFieldPolicyEnabled, PrometheusType: "gauge", Help: "Policy"}}
	}
	coord.reloadConfig = cfg.Clone()
	node.mu.Lock()
	node.gpus[0].instances = 0
	node.gpus[0].queryErr = errors.New("temporary profiling discovery failure")
	node.mu.Unlock()
	coord.buildRegistry = func(ctx context.Context, cfg *appconfig.Config, support counters.DCPCapabilities, info *deviceinfo.Info, _ *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
		if notify {
			for range 2 {
				observeNativeTopology(t, check)
			}
		}
		return buildRegistry(ctx, cfg, support, info)
	}
	coord.Trigger(event)
	batch := coord.takePending()
	require.False(t, batch.topologyChanged, "the layout has not settled when work is drained")
	coord.handlePending(context.Background(), batch)
	queued := coord.takePending()
	assert.Equal(t, notify, queued.topologyChanged, "the build hook queues a later batch")
	if notify {
		coord.handlePending(context.Background(), queued)
	}
	assert.Equal(t, requested, coord.server.GetRegistry().ProfilingRequested())
	assert.False(t, check.needsTopologyRebuild(), "publication already consumed the layout notification")
	if notify && requested {
		require.ErrorContains(t, coord.server.TerminalError(), "without requested profiling")
	} else {
		require.NoError(t, coord.server.TerminalError(), "ordinary reload fallback and exporter-only sources remain available")
	}
}

// TestOrdinaryReloadPreservesPendingGPURecovery proves only a provider
// lifecycle publication can consume a settled change in GPU count.
func TestOrdinaryReloadPreservesPendingGPURecovery(t *testing.T) {
	coordinator := newTestCoordinator(t)
	cfg := coordinator.reloadConfig
	resets := 0
	check := newDCGMCheck(cfg, func() { resets++ }, func(err error) { t.Error(err) })
	check.Resume(1, true)
	coordinator.dcgmCheck.Store(check)
	coordinator.buildRegistry = func(context.Context, *appconfig.Config, counters.DCPCapabilities, *deviceinfo.Info, *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
		return registry.NewRegistry(), layoutManager("replacement"), nil
	}

	acceptCurrentCheckResult(check, dcgmCheckResult{count: 2}, time.Now())
	require.True(t, coordinator.doConfigReload(context.Background(), cfg, 1))
	acceptCurrentCheckResult(check, dcgmCheckResult{count: 2}, time.Now())

	assert.Equal(t, 1, resets)
}

// TestTopologyRebuildsRenumberedWatchBindings verifies that unchanged NVML
// identities still publish new DCGM IDs for subsequent metric reads.
func TestTopologyRebuildsRenumberedWatchBindings(t *testing.T) {
	node, coord, check, _ := newSelectedTopologyNode(t, FlexKey)
	initial := coord.server.GetRegistry()
	var remappedReads atomic.Int32
	node.mu.Lock()
	node.instanceIDBase = 1000
	node.latestValues = func(entity dcgm.Field_Entity_Group, id uint, fields []dcgm.Short) ([]dcgm.FieldValue_v1, error) {
		switch {
		case entity == dcgm.FE_GPU_I && (id == 1000 || id == 1001):
			remappedReads.Add(1)
		case entity == dcgm.FE_GPU_CI && (id == 1100 || id == 1101):
			remappedReads.Add(1)
		case entity == dcgm.FE_GPU_I || entity == dcgm.FE_GPU_CI:
			t.Error("registry read a retired or unknown DCGM entity ID")
			return nil, &dcgm.Error{Code: dcgm.DCGM_ST_INSTANCE_NOT_FOUND}
		}

		values := make([]dcgm.FieldValue_v1, 0, len(fields))
		for _, field := range fields {
			value := dcgm.FieldValue_v1{FieldID: field, FieldType: dcgm.DCGM_FT_INT64, TS: time.Now().UnixMicro()}
			value.Value[0] = 1
			values = append(values, value)
		}

		return values, nil
	}
	node.mu.Unlock()

	for range 2 {
		observeNativeTopology(t, check)
	}
	coord.handlePending(context.Background(), coord.takePending())

	current := coord.server.GetRegistry()
	require.NotSame(t, initial, current)
	require.NoError(t, coord.server.TerminalError())
	metrics, err := current.Gather()
	require.NoError(t, err)
	assert.NotEmpty(t, metrics[dcgm.FE_GPU])
	assert.Positive(t, remappedReads.Load(), "scrape must read remapped MIG instances")

	for range 2 {
		observeNativeTopology(t, check)
	}
	assert.False(t, check.needsTopologyRebuild(), "the new DCGM IDs have settled")
}
