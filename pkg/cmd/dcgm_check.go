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
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmerrors"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicemonitoring"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatchlistmanager"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/hostname"
)

// dcgmCheckClient is the native probe surface used by the runtime checker.
type dcgmCheckClient = dcgmprovider.HostengineProbeClient

// dcgmCheckStatus records connection loss for readiness and details for logs.
type dcgmCheckStatus struct {
	ConnectionLost bool
	Detail         string
}

// dcgmCheckResult carries one completed, serialized discovery attempt.
type dcgmCheckResult struct {
	count           uint
	layout          string
	layoutKnown     bool
	err             error
	attachAttempted bool
	detail          string
	generation      uint64
	completedAt     time.Time
}

// usable reports whether a check reached DCGM despite optional NVML discovery.
func (r dcgmCheckResult) usable() bool {
	return r.err == nil || dcgmerrors.ClassifyRuntimeError(r.err) == dcgmerrors.RuntimeNVMLUnavailable
}

// dcgmCheck owns one native discovery attempt at a time. Pause prevents new
// attempts and drains the existing one before its owner may replace DCGM.
type dcgmCheck struct {
	interval           time.Duration
	unreachableTimeout time.Duration
	now                func() time.Time
	client             func() dcgmCheckClient
	hasNVIDIAPCI       func() (bool, error)
	topology           func()
	migEnabled         bool
	recheck            chan struct{}
	reset              func()
	terminal           func(error)

	mu     sync.Mutex
	paused bool
	// generation invalidates results from a retired native session or a
	// superseded published topology and GPU selection.
	generation uint64
	// resultPending keeps the result channel empty before another cycle starts.
	resultPending      bool
	inFlight           chan struct{}
	status             dcgmCheckStatus
	selectedGPUUUIDs   map[string]struct{}
	publishedLayout    string
	layoutKnown        bool
	pendingLayout      string
	pendingLayoutKnown bool
	layoutSettled      bool
	topologyRequested  bool
	nextRecheck        time.Time
	publishedCount     uint
	countKnown         bool
	pendingCount       uint
	pendingCountKnown  bool
	resetRequested     bool
	lastSuccess        time.Time
	connectionFailures int
	nextAttach         time.Time
	attachDelay        time.Duration

	callStarted              time.Time
	progress                 chan struct{}
	suppressReinitialization atomic.Bool
}

// newDCGMCheck constructs the checker after the first registry is published.
// config must have passed the background-check duration checks.
func newDCGMCheck(config *appconfig.Config, reset func(), terminal func(error)) *dcgmCheck {
	return &dcgmCheck{
		interval:           config.MIGChangePollInterval,
		migEnabled:         config.EnableMIGChangeWatch,
		recheck:            make(chan struct{}, 1),
		unreachableTimeout: config.DCGMHostengineUnreachableTimeout,
		now:                time.Now,
		client:             func() dcgmCheckClient { return dcgmprovider.Client() },
		hasNVIDIAPCI: func() (bool, error) {
			if config.UseRemoteHE && !hostname.IsLocalHostengine(config.RemoteHEInfo) {
				return false, nil
			}

			return deviceinfo.HasNVIDIAPCI("/sys/bus/pci/devices")
		},
		reset:    reset,
		terminal: terminal,
	}
}

// Status returns a consistent snapshot for the readiness owner.
func (c *dcgmCheck) Status() dcgmCheckStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

// busyLocked reports whether the native attempt has not finished. mu must be held.
func (c *dcgmCheck) busyLocked() bool {
	if c.inFlight == nil {
		return false
	}
	select {
	case <-c.inFlight:
		return false
	default:
		return true
	}
}

// Pause closes admission before waiting for the native attempt to finish.
func (c *dcgmCheck) Pause(ctx context.Context) error {
	c.mu.Lock()
	c.paused = true
	done := c.inFlight
	c.mu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("pause DCGM check: %w", ctx.Err())
	}
}

// Resume records the published GPU count and starts a new session's grace period.
func (c *dcgmCheck) Resume(count uint, known bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resumeLocked(count, known)
}

// resumeLocked starts a new check generation with the checker mutex held.
func (c *dcgmCheck) resumeLocked(count uint, known bool) {
	c.generation++
	c.publishedCount, c.countKnown = count, known
	c.pendingCountKnown, c.resetRequested = false, false
	c.pendingLayoutKnown, c.layoutSettled, c.topologyRequested = false, false, false
	c.connectionFailures = 0
	c.lastSuccess = c.now()
	c.paused = false
	c.status = dcgmCheckStatus{}
	if known && count > 0 {
		c.suppressReinitialization.Store(false)
	}
}

// resumeIfPaused restarts checks using the last provider session's baseline
// when a reset returned without replacing that session.
func (c *dcgmCheck) resumeIfPaused() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paused {
		c.resumeLocked(c.publishedCount, c.countKnown)
	}
}

// closeAdmission prevents further checks and reports outstanding native work.
func (c *dcgmCheck) closeAdmission() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.paused = true
	return c.busyLocked()
}

// start admits one attempt; a stuck C call retains its slot until it returns.
func (c *dcgmCheck) start(results chan<- dcgmCheckResult, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paused || c.resultPending || c.busyLocked() {
		return
	}

	done := make(chan struct{})
	c.inFlight = done
	c.resultPending = true
	generation := c.generation
	attachAllowed := !now.Before(c.nextAttach)
	c.callStarted = now
	go func() {
		defer close(done)
		result := c.query(attachAllowed)
		result.generation = generation
		result.completedAt = c.now()
		c.mu.Lock()
		currentSession := !c.paused && c.generation == generation
		if currentSession && result.usable() && result.completedAt.After(c.lastSuccess) {
			c.lastSuccess = result.completedAt
		}
		c.mu.Unlock()
		results <- result
	}()
}

// query reads the two cached discovery APIs in sequence, optionally attaching
// a driver on an NVIDIA node where DCGM still reports no GPUs and no NVML.
func (c *dcgmCheck) query(attachAllowed bool) dcgmCheckResult {
	c.mu.Lock()
	selected := c.selectedGPUUUIDs
	c.mu.Unlock()

	probe := dcgmprovider.HostengineProbe{
		Client:              c.client(),
		WatchMIG:            c.migEnabled,
		HasNVIDIAPCI:        c.hasNVIDIAPCI,
		BeforeCall:          c.markCallStarted,
		SuppressAttachEvent: c.suppressReinitialization.Store,
	}
	observed := probe.Check(attachAllowed)
	result := dcgmCheckResult{
		count:           observed.Count,
		err:             observed.Err,
		detail:          observed.Detail,
		attachAttempted: observed.AttachAttempted,
	}
	if observed.Hierarchy != nil {
		result.layout = deviceinfo.MIGLayoutFingerprint(*observed.Hierarchy, selected)
		result.layoutKnown = true
	}

	return result
}

// accept applies a completed check and settles a changed GPU count before reset.
func (c *dcgmCheck) accept(result dcgmCheckResult, now time.Time) bool {
	c.mu.Lock()
	c.resultPending = false
	if c.paused || result.generation != c.generation {
		c.mu.Unlock()
		return false
	}

	oldStatus := c.status
	class := dcgmerrors.ClassifyRuntimeError(result.err)
	c.status = dcgmCheckStatus{}

	if result.attachAttempted {
		if c.attachDelay == 0 {
			c.attachDelay = 2 * c.interval
		} else {
			c.attachDelay = min(2*c.attachDelay, time.Hour)
		}
		c.nextAttach = now.Add(c.attachDelay)
	}

	if result.err != nil && class != dcgmerrors.RuntimeNVMLUnavailable {
		terminal := c.recordFailureLocked(result.err, class, oldStatus)
		c.mu.Unlock()
		if oldStatus.Detail == "" {
			slog.Warn("DCGM check failed", "error", result.err)
		}
		if terminal {
			c.terminal(fmt.Errorf("DCGM connection lost on two consecutive checks: %w", result.err))
		}
		return terminal
	}

	c.recordSuccessLocked(result, now, class)
	reset := c.observeCountLocked(result.count)
	topology := c.observeLayoutLocked(result, reset)
	detail := c.status.Detail
	c.mu.Unlock()

	logDCGMCheckDetail(oldStatus.Detail, detail)

	if reset {
		c.reset()
	} else if topology && c.topology != nil {
		c.topology()
	}

	return false
}

// logDCGMCheckDetail reports entered and cleared degraded states.
func logDCGMCheckDetail(previous, detail string) {
	if previous == "" && detail != "" {
		slog.Warn("DCGM check degraded", "condition", detail)
	}
	if previous != "" && detail == "" {
		slog.Info("DCGM check recovered")
	}
}

// recordFailureLocked updates readiness and counts consecutive connection failures.
func (c *dcgmCheck) recordFailureLocked(err error, class dcgmerrors.RuntimeClass, oldStatus dcgmCheckStatus) bool {
	c.pendingCountKnown = false
	c.pendingLayoutKnown, c.layoutSettled = false, false
	c.status.Detail = err.Error()
	c.status.ConnectionLost = oldStatus.ConnectionLost || class == dcgmerrors.RuntimeConnectionLost
	if class == dcgmerrors.RuntimeConnectionLost {
		c.connectionFailures++
	} else {
		c.connectionFailures = 0
	}
	return c.connectionFailures >= 2
}

// recordSuccessLocked updates readiness, the last success time and attach backoff.
func (c *dcgmCheck) recordSuccessLocked(result dcgmCheckResult, now time.Time, class dcgmerrors.RuntimeClass) {
	if now.After(c.lastSuccess) {
		c.lastSuccess = now
	}
	c.connectionFailures = 0

	if class == dcgmerrors.RuntimeNVMLUnavailable && result.count > 0 {
		c.status.Detail = "MIG change detection unavailable"
	}
	if result.detail != "" {
		c.status.Detail = result.detail
	}

	if result.count > 0 {
		c.suppressReinitialization.Store(false)
		c.attachDelay = 0
		c.nextAttach = time.Time{}
	}
}

// observeCountLocked reports whether two checks observed the same changed GPU count.
func (c *dcgmCheck) observeCountLocked(count uint) bool {
	// Require two matching observations before rebuilding a changed inventory.
	if !c.countKnown {
		c.publishedCount, c.countKnown = count, true
	}
	if count == c.publishedCount {
		c.pendingCountKnown = false
		return false
	}

	if c.resetRequested {
		return false
	}

	if c.pendingCountKnown && c.pendingCount == count {
		c.resetRequested = true
		return true
	}

	c.pendingCount, c.pendingCountKnown = count, true
	return false
}

// observeLayoutLocked reports whether a stable changed MIG layout needs a rebuild.
func (c *dcgmCheck) observeLayoutLocked(result dcgmCheckResult, reset bool) bool {
	if !c.migEnabled || !result.layoutKnown || reset || result.count != c.publishedCount {
		c.pendingLayoutKnown, c.layoutSettled = false, false
		return false
	}

	if !c.layoutKnown {
		c.publishedLayout, c.layoutKnown = result.layout, true
	}
	switch {
	case result.layout == c.publishedLayout:
		c.pendingLayoutKnown, c.layoutSettled, c.topologyRequested = false, false, false
	case !c.pendingLayoutKnown || c.pendingLayout != result.layout:
		c.pendingLayout, c.pendingLayoutKnown = result.layout, true
		c.layoutSettled, c.topologyRequested = false, false
	default:
		c.layoutSettled = true
		if !c.topologyRequested {
			c.topologyRequested = true
			return true
		}
	}
	return false
}

// Run checks cached DCGM state independently of scrapes. It returns on shutdown
// without joining a native call; its owner then blocks native cleanup if needed.
func (c *dcgmCheck) Run(ctx context.Context, ticks <-chan time.Time) {
	results := make(chan dcgmCheckResult, 1)
	c.progress = make(chan struct{}, 1)
	c.mu.Lock()
	c.lastSuccess = c.now()
	c.nextAttach = c.lastSuccess.Add(c.interval)
	c.mu.Unlock()
	var slowDeadline <-chan time.Time
	for {
		c.mu.Lock()
		remaining := max(time.Duration(0), c.unreachableTimeout-c.now().Sub(c.lastSuccess))
		monitor := !c.paused || c.busyLocked()
		c.mu.Unlock()
		unreachableTimer := time.NewTimer(remaining)
		var unreachable <-chan time.Time
		if monitor {
			unreachable = unreachableTimer.C
		}
		var stop, expired bool
		select {
		case <-ctx.Done():
			unreachableTimer.Stop()
			return
		case <-unreachable:
			c.mu.Lock()
			expired = (!c.paused || c.busyLocked()) && c.now().Sub(c.lastSuccess) >= c.unreachableTimeout
			c.mu.Unlock()
		case <-c.progress:
			slowDeadline = time.After(c.interval)
		case <-slowDeadline:
			c.markSlow(c.now())
			slowDeadline = nil
		case result := <-results:
			stop = c.accept(result, result.completedAt)
		case <-c.recheck:
			c.startRecheck(results, c.now())
		case now := <-ticks:
			expired = c.checkTick(results, now)
		}
		unreachableTimer.Stop()
		if expired {
			c.terminal(fmt.Errorf("DCGM check has not succeeded for %s", c.unreachableTimeout))
			return
		}
		if stop {
			return
		}
	}
}

// checkTick reports deadline expiration or starts a probe if native admission is open.
func (c *dcgmCheck) checkTick(results chan<- dcgmCheckResult, now time.Time) bool {
	c.mu.Lock()
	active := !c.paused
	expired := (active || c.busyLocked()) && now.Sub(c.lastSuccess) >= c.unreachableTimeout
	c.mu.Unlock()
	c.markSlow(now)
	if expired {
		return true
	}
	if active {
		c.start(results, now)
	}
	return false
}

// markSlow reports a call past its deadline once while keeping native admission closed.
func (c *dcgmCheck) markSlow(now time.Time) {
	c.mu.Lock()
	if c.paused || !c.busyLocked() || now.Sub(c.callStarted) < c.interval {
		c.mu.Unlock()
		return
	}
	warn := c.status.Detail == ""
	if warn {
		c.status.Detail = "slow DCGM check"
	}
	c.mu.Unlock()
	if warn {
		slog.Warn("DCGM check is slow; waiting for its native call to finish")
	}
}

// markCallStarted records the deadline of each native call without canceling it.
func (c *dcgmCheck) markCallStarted() {
	c.mu.Lock()
	c.callStarted = c.now()
	c.mu.Unlock()
	select {
	case c.progress <- struct{}{}:
	default:
	}
}

// publishedGPUCount reads the discovery count before selectors filtered the GPU list.
func publishedGPUCount(manager devicewatchlistmanager.Manager) (uint, bool) {
	if manager == nil {
		return 0, false
	}
	list, ok := manager.EntityWatchList(dcgm.FE_GPU)
	if !ok || list.DeviceInfo() == nil {
		return 0, false
	}
	return list.DeviceInfo().GPUCount(), true
}

// startDCGMCheck starts the checker with the existing watcher lifetime and cleanup guard.
func (r *reloadCoordinator) startDCGMCheck(ctx context.Context, config *appconfig.Config, manager devicewatchlistmanager.Manager, wg *sync.WaitGroup) {
	check := newDCGMCheck(config, func() { r.Trigger(evGPUReinitialized) }, r.server.ReportTerminalError)
	check.topology = func() { r.Trigger(evTopologyChanged) }
	check.Resume(publishedGPUCount(manager))
	check.publishTopology(manager)
	r.dcgmCheck.Store(check)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(check.interval)
		defer ticker.Stop()
		r.runDCGMCheck(ctx, check, ticker.C)
	}()
}

// runDCGMCheck blocks native cleanup whenever its bounded loop leaves a C call behind.
func (r *reloadCoordinator) runDCGMCheck(ctx context.Context, check *dcgmCheck, ticks <-chan time.Time) {
	check.Run(ctx, ticks)
	if check.closeAdmission() {
		r.blockNativeCleanup(fmt.Errorf("DCGM check is still in flight at shutdown"))
	}
}

// RequestRecheck queues one nonblocking collector request; Run applies the
// additional-check budget and the same native admission as periodic checks.
func (c *dcgmCheck) RequestRecheck() {
	select {
	case c.recheck <- struct{}{}:
	default:
	}
}

// startRecheck admits at most one additional cached check per interval. A
// periodic check already in flight covers the request without a second call.
func (c *dcgmCheck) startRecheck(results chan<- dcgmCheckResult, now time.Time) {
	c.mu.Lock()
	if c.paused || c.resultPending || c.busyLocked() || now.Before(c.nextRecheck) {
		c.mu.Unlock()
		return
	}

	c.nextRecheck = now.Add(c.interval)
	c.mu.Unlock()

	c.start(results, now)
}

// needsTopologyRebuild reads only settled checker state. A registry already
// published by config, DRA or GPU recovery supersedes the queued notification.
func (c *dcgmCheck) needsTopologyRebuild() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.paused && c.migEnabled && c.layoutKnown && c.pendingLayoutKnown && c.layoutSettled && c.pendingLayout != c.publishedLayout
}

// publishTopology records the actual candidate's hierarchy without a native
// query. It returns whether a settled notification requires profiling validation
// before publication consumes it. Discovery supplies the immutable snapshot.
func (c *dcgmCheck) publishTopology(manager devicewatchlistmanager.Manager) bool {
	if manager == nil {
		return c.hasTopologyRequest()
	}

	list, ok := manager.EntityWatchList(dcgm.FE_GPU)
	if !ok {
		return c.hasTopologyRequest()
	}

	snapshot, ok := list.DeviceInfo().(interface {
		MIGLayout(map[string]struct{}) string
	})
	if !ok {
		return c.hasTopologyRequest()
	}

	selected := selectedMIGGPUUUIDs(list.DeviceInfo())
	layout := snapshot.MIGLayout(selected)

	c.mu.Lock()
	defer c.mu.Unlock()
	validateProfiling := c.topologyRequested
	if (c.selectedGPUUUIDs == nil) != (selected == nil) || !maps.Equal(c.selectedGPUUUIDs, selected) {
		c.pendingLayoutKnown, c.layoutSettled, c.topologyRequested = false, false, false
	}

	c.generation++
	c.selectedGPUUUIDs = selected
	c.publishedLayout, c.layoutKnown = layout, true
	// Publication consumes the queued request. If the build saw another
	// layout, the next check can request a rebuild for the pending one.
	c.topologyRequested = false
	if c.pendingLayoutKnown && c.pendingLayout == layout {
		c.pendingLayoutKnown, c.layoutSettled = false, false
	}

	return validateProfiling
}

// hasTopologyRequest reports settled topology work even when a candidate
// has no GPU watch list from which to record a replacement fingerprint.
func (c *dcgmCheck) hasTopologyRequest() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.topologyRequested
}

// requestTopologyRecheck is safe before the checker starts and after it stops;
// collectors use it only to enqueue a bounded background discovery request.
func (r *reloadCoordinator) requestTopologyRecheck() {
	if check := r.dcgmCheck.Load(); check != nil {
		check.RequestRecheck()
	}
}

// selectedMIGGPUUUIDs captures configured parent GPUs using the same selection
// as watches. All-GPU modes include new partitions and GPUs; subsets retain
// stable UUIDs even if DCGM renumbers entities between polls.
func selectedMIGGPUUUIDs(info deviceinfo.Provider) map[string]struct{} {
	options := info.GOpts()
	// Whole-GPU and instance selectors are independent. An unrestricted
	// instance selector can add a parent outside an explicit GPU range.
	if options.Flex || (len(options.MajorRange) > 0 && options.MajorRange[0] == -1) || (len(options.MinorRange) > 0 && options.MinorRange[0] == -1) {
		return nil
	}

	selected := make(map[string]struct{})
	for _, gpu := range devicemonitoring.GetPhysicalGPUs(info) {
		selected[gpu.DeviceInfo.UUID] = struct{}{}
	}

	return selected
}
