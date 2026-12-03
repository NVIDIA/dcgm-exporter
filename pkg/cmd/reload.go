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
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmerrors"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatcher"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatchlistmanager"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/registry"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/server"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/watcher"
)

// reloadEvent identifies one kind of reload work.
type reloadEvent int

const (
	evNone reloadEvent = iota
	evConfigChanged
	// evDRAResourceSliceChanged rebuilds the registry after a complete DRA pool topology changes.
	evDRAResourceSliceChanged
	// evDRAResourceSliceRetry is the one bounded replay for a failed
	// ResourceSlice-triggered registry build. A retry never schedules another retry.
	evDRAResourceSliceRetry
	evGPUReinitialized
	evGPURecoveryRetry
	evTopologyChanged
)

// gpuRecoveryStage records the next unfinished step after a GPU lifecycle
// reset. The reload coordinator retries this step without repeating completed
// provider cleanup or registry work.
type gpuRecoveryStage int

const (
	gpuRecoveryIdle gpuRecoveryStage = iota
	// gpuRecoveryInitializeDCGM retries provider creation before work touches it.
	gpuRecoveryInitializeDCGM
	// gpuRecoveryRestartWatcher restarts the watcher after DCGM is usable.
	gpuRecoveryRestartWatcher
	// gpuRecoveryInitializeNVML attempts optional NVML initialization once per reset.
	gpuRecoveryInitializeNVML
	// gpuRecoveryQueryProfiling retries discovery after the providers are ready.
	gpuRecoveryQueryProfiling
	// gpuRecoveryBuildRegistry retries registry construction after providers work.
	gpuRecoveryBuildRegistry
)

// pendingReload stores one pending change of each kind for the reload loop.
// Trigger combines repeated notifications under a lock; Run processes the
// saved events in the order required for safe GPU recovery.
type pendingReload struct {
	configChanged   bool
	topologyChanged bool
	// draResourceSliceEvent retains one DRA-triggered registry rebuild while other reload work is coalesced.
	draResourceSliceEvent reloadEvent
	latestGPUEvent        reloadEvent
}

// empty reports whether the snapshot contains no work for Run to process.
func (p pendingReload) empty() bool {
	return !p.topologyChanged && !p.configChanged && p.draResourceSliceEvent == evNone && p.latestGPUEvent == evNone
}

// gpuWatcherLifecycle lets the reload coordinator stop and restart the GPU
// watcher. Start and Stop return watcher.ErrGPUWatchTimeout when native work
// may still be running.
type gpuWatcherLifecycle interface {
	Start(context.Context) error
	Stop() error
}

// reloadCoordinator handles metric-file, Kubernetes resource, and GPU lifecycle
// changes one at a time. The application queues events through Trigger; Run
// rebuilds collectors and waits for old native work to finish before GPU resets.
type reloadCoordinator struct {
	server       *server.MetricsServer
	dcgmCheck    atomic.Pointer[dcgmCheck]
	reloadConfig *appconfig.Config
	readConfig   func() (*appconfig.Config, error)

	pendingMu sync.Mutex
	pending   pendingReload
	wake      chan struct{}

	// Owned by the Run goroutine.
	dcp          counters.DCPCapabilities
	dcpInventory string
	dcpReusable  bool
	dcpRetry     bool
	dcpQueriedAt time.Time
	dcpGPUInfo   *deviceinfo.Info

	// Operations used during reload and GPU recovery. Tests replace these
	// callbacks to check ordering and failures without GPU hardware.
	applyConfigReload       func(ctx context.Context, cfg *appconfig.Config, reloadID uint64)
	buildRegistry           func(context.Context, *appconfig.Config, counters.DCPCapabilities, *deviceinfo.Info, *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error)
	cleanupDCGM             func()
	initializeDCGM          func(cfg *appconfig.Config) error
	cleanupNVML             func()
	initializeNVML          func() error
	gpuWatcher              gpuWatcherLifecycle
	scheduleRetry           func(context.Context, time.Duration, func()) context.CancelFunc
	awaitRegistryRetirement func(context.Context, *registry.Registry, cleanupWait) error
	// cleanupSource is the input that set the DCGM cleanup timeout, as startup
	// resolved it. A reload cannot change the timeout, so this stays accurate
	// for the whole run.
	cleanupSource string
	// gpuWatchWait is the time limit the GPU watcher was built with, so a
	// watcher timeout can be reported with it.
	gpuWatchWait cleanupWait
	// gpuWatchErr is the reported GPU watcher timeout. The watcher keeps
	// returning its first timeout, so later calls report the same error value.
	gpuWatchErr atomic.Pointer[dcgmCleanupTimeoutError]
	// gpuWatchErrLogged is set once gpuWatchErr has been logged.
	gpuWatchErrLogged atomic.Bool

	// nativeCleanupBlocked is set after a registry cannot prove every native
	// user has finished. The run-level defers then leave DCGM and NVML intact
	// and return a terminal error for the process supervisor to restart safely.
	nativeCleanupBlocked atomic.Bool
	coordinatorStopped   atomic.Bool

	// Owned by the Run goroutine. Recovery retries resume at the failed stage
	// so DCGM and NVML are not repeatedly torn down while the coordinator
	// remains free to process config reloads and shutdown.
	gpuRecoveryStage           gpuRecoveryStage
	gpuRecoveryConfig          *appconfig.Config
	gpuRecoveryStartedAt       time.Time
	gpuRecoveryRetryDelay      time.Duration
	gpuRecoveryRetries         int
	cancelGPURecoveryRetry     context.CancelFunc
	reloadYAMLAfterGPURecovery bool
}

const (
	lifecycleRetryInitial = time.Second
	lifecycleRetryMax     = 30 * time.Second
	maxGPURecoveryRetries = 6
)

// newReloadCoordinator creates the serialized lifecycle owner with production
// dependencies. Startup installs its configuration and server before Run
// begins processing events.
func newReloadCoordinator() *reloadCoordinator {
	r := &reloadCoordinator{
		wake: make(chan struct{}, 1),
	}
	r.applyConfigReload = func(ctx context.Context, cfg *appconfig.Config, reloadID uint64) {
		r.doConfigReload(ctx, cfg, reloadID)
	}
	build := buildRegistryFunc
	r.buildRegistry = func(ctx context.Context, cfg *appconfig.Config, dcp counters.DCPCapabilities, info *deviceinfo.Info, prepared *counters.CounterSet) (*registry.Registry, devicewatchlistmanager.Manager, error) {
		return build(ctx, cfg, dcp, info, prepared, r.requestTopologyRecheck)
	}

	r.cleanupDCGM = func() {
		if dcgmClient := dcgmprovider.Client(); dcgmClient != nil {
			dcgmClient.Cleanup()
		}
	}
	r.initializeDCGM = initializeDCGMProviderFunc
	r.cleanupNVML = cleanupNVMLProviderFunc
	r.initializeNVML = initializeNVMLProviderFunc

	r.scheduleRetry = scheduleAfter
	r.awaitRegistryRetirement = waitForRegistryRetirement
	r.gpuRecoveryRetryDelay = lifecycleRetryInitial

	return r
}

// scheduleAfter invokes callback after delay unless ctx is canceled first.
// GPU lifecycle recovery uses the returned cancel function to replace a stale
// retry whenever new work completes or the exporter shuts down.
func scheduleAfter(ctx context.Context, delay time.Duration, callback func()) context.CancelFunc {
	retryCtx, cancel := context.WithCancel(ctx)
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-retryCtx.Done():
		case <-timer.C:
			callback()
		}
	}()
	return cancel
}

// nextLifecycleRetryDelay doubles a retry delay without exceeding the
// lifecycle retry ceiling. Recovery calls it after scheduling each retry.
func nextLifecycleRetryDelay(delay time.Duration) time.Duration {
	delay *= 2
	if delay > lifecycleRetryMax {
		return lifecycleRetryMax
	}
	return delay
}

// setServer installs the metrics server before Run starts.
func (r *reloadCoordinator) setServer(s *server.MetricsServer) {
	r.server = s
	s.SetRuntimeStatusReader(r.runtimeStatus)
}

// setGPUWatcher gives lifecycle resets control of the GPU watcher. wait is the
// time limit the watcher was built with, which a watcher timeout reports.
func (r *reloadCoordinator) setGPUWatcher(w gpuWatcherLifecycle, wait cleanupWait) {
	r.gpuWatcher = w
	r.gpuWatchWait = wait
}

// cleanupWait is the wait for one step, with the cleanup timeout from config
// and the input that startup recorded for it.
func (r *reloadCoordinator) cleanupWait(config *appconfig.Config, step cleanupStep) cleanupWait {
	return newCleanupWait(config, r.cleanupSource, step)
}

// blockNativeCleanup records that native work may still be running, after an
// unsafe registry retirement or a GPU watcher timeout, and asks the HTTP server
// to end the process with an error. It is idempotent because shutdown defers
// may observe the same failure later.
func (r *reloadCoordinator) blockNativeCleanup(err error) {
	if err == nil {
		return
	}
	r.nativeCleanupBlocked.Store(true)
	if r.server != nil {
		r.server.ReportTerminalError(fmt.Errorf("native work did not finish safely: %w", err))
	}
}

// startGPUWatcher starts the GPU watcher. A setup timeout blocks native
// cleanup, because the setup call may still be using DCGM, and is returned as a
// *dcgmCleanupTimeoutError.
func (r *reloadCoordinator) startGPUWatcher(ctx context.Context) error {
	err := r.gpuWatchTimeoutError(r.gpuWatcher.Start(ctx), cleanupGPUWatchStart)
	if errors.Is(err, watcher.ErrGPUWatchTimeout) {
		r.blockNativeCleanup(err)
	}
	return err
}

// stopGPUWatcher stops the GPU watcher, if there is one. A stop timeout blocks
// native cleanup, because the watch may still be using DCGM.
func (r *reloadCoordinator) stopGPUWatcher() error {
	if r.gpuWatcher == nil {
		return nil
	}

	err := r.gpuWatchTimeoutError(r.gpuWatcher.Stop(), cleanupGPUWatchStop)
	if errors.Is(err, watcher.ErrGPUWatchTimeout) {
		r.blockNativeCleanup(err)
	}
	return err
}

// gpuWatchTimeoutError turns a GPU watcher timeout during step into a
// *dcgmCleanupTimeoutError that names the time limit the watcher was built
// with. The first timeout is kept and returned again, so start and stop
// report one error. Other errors are returned as they are.
func (r *reloadCoordinator) gpuWatchTimeoutError(err error, step cleanupStep) error {
	if !errors.Is(err, watcher.ErrGPUWatchTimeout) {
		return err
	}

	wait := r.gpuWatchWait
	wait.step = step
	r.gpuWatchErr.CompareAndSwap(nil, wait.expired(err))

	return r.gpuWatchErr.Load()
}

// logGPUWatchFailure logs a failed start or stop of the GPU watcher under msg.
// A watcher timeout is logged only the first time, because the watcher keeps
// returning it and every later start or stop would report it again.
func (r *reloadCoordinator) logGPUWatchFailure(ctx context.Context, msg string, err error, attrs ...any) {
	var timeout *dcgmCleanupTimeoutError
	if errors.As(err, &timeout) && r.gpuWatchErrLogged.Swap(true) {
		return
	}

	logCleanupFailure(ctx, msg, err, attrs...)
}

// retireRegistry waits for a registry that was removed from serving or never
// published; step says which, for a timeout message. The DCGM cleanup timeout
// bounds the complete gather, collector stop, and watch-release path; an error
// switches the application to terminal safe mode.
func (r *reloadCoordinator) retireRegistry(
	ctx context.Context,
	reg *registry.Registry,
	config *appconfig.Config,
	step cleanupStep,
) error {
	err := r.awaitRegistryRetirement(ctx, reg, r.cleanupWait(config, step))
	if err != nil {
		r.blockNativeCleanup(err)
	}
	return err
}

// initReloadCoordinator saves the startup configuration used by file-only
// reloads. DRA and DCP runtime state stay on the coordinator rather than in
// that configuration snapshot.
func initReloadCoordinator(config *appconfig.Config) *reloadCoordinator {
	coord := newReloadCoordinator()
	coord.reloadConfig = config.Clone()
	return coord
}

// Trigger coalesces work into the bounded pending snapshot unless a failed
// retirement already put the application into terminal safe mode.
func (r *reloadCoordinator) Trigger(ev reloadEvent) {
	if r.nativeCleanupBlocked.Load() {
		return
	}
	r.pendingMu.Lock()
	switch ev {
	case evTopologyChanged:
		r.pending.topologyChanged = true
	case evConfigChanged:
		r.pending.configChanged = true
	case evDRAResourceSliceChanged:
		r.pending.draResourceSliceEvent = evDRAResourceSliceChanged
	case evDRAResourceSliceRetry:
		if r.pending.draResourceSliceEvent == evNone {
			r.pending.draResourceSliceEvent = evDRAResourceSliceRetry
		}
	case evGPUReinitialized:
		r.pending.latestGPUEvent = evGPUReinitialized
	case evGPURecoveryRetry:
		if r.pending.latestGPUEvent == evNone {
			r.pending.latestGPUEvent = evGPURecoveryRetry
		}
	}
	r.pendingMu.Unlock()

	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// takePending returns and clears the coalesced event snapshot under its lock.
// Run owns processing after this handoff, so it can work without the lock held.
func (r *reloadCoordinator) takePending() pendingReload {
	r.pendingMu.Lock()
	defer r.pendingMu.Unlock()

	pending := r.pending
	r.pending = pendingReload{}
	return pending
}

// handlePending orders coalesced config, DRA, and GPU events safely. Run calls
// it after takePending so a completed GPU reset supersedes ordinary reload work.
func (r *reloadCoordinator) handlePending(ctx context.Context, pending pendingReload) {
	reloadYAML := pending.configChanged && r.reloadConfig != nil && r.reloadConfig.EnableOTLP
	// A completed physical lifecycle is safe to reset. The watcher deliberately
	// suppresses the earlier reinitializing state because its topology is not
	// ready for exporter reinitialization yet.
	if pending.latestGPUEvent == evGPUReinitialized {
		if reloadYAML {
			r.reloadYAMLAfterGPURecovery = true
		}
		r.handle(ctx, pending.latestGPUEvent)
	} else if pending.draResourceSliceEvent != evNone {
		r.handle(ctx, pending.draResourceSliceEvent)
	}
	if pending.configChanged && pending.latestGPUEvent != evGPUReinitialized &&
		(pending.draResourceSliceEvent == evNone || reloadYAML) {
		r.handle(ctx, evConfigChanged)
	}
	if pending.topologyChanged && pending.latestGPUEvent != evGPUReinitialized {
		r.handle(ctx, evTopologyChanged)
	}
	if pending.latestGPUEvent == evGPURecoveryRetry {
		r.handle(ctx, pending.latestGPUEvent)
	}
}

// Run drains pending work while preserving the latest GPU lifecycle state.
// A stopped or panicked loop remains visible to probes until the process restarts.
func (r *reloadCoordinator) Run(ctx context.Context) {
	defer func() {
		r.coordinatorStopped.Store(true)
		if failure := recover(); failure != nil {
			r.nativeCleanupBlocked.Store(true)
			slog.Error("Reload coordinator stopped after a panic", "error", fmt.Sprint(failure))
			r.server.ReportTerminalError(fmt.Errorf("reload coordinator stopped after a panic: %v", failure))
		}
	}()
	defer r.cancelRecoveryRetry()
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
			pending := r.takePending()
			if pending.empty() {
				continue
			}
			r.handlePendingWithinDeadline(ctx, pending)
		}
	}
}

// handlePendingWithinDeadline reports a stuck reload independently of the
// coordinator goroutine, which may still be inside a non-cancelable native call.
func (r *reloadCoordinator) handlePendingWithinDeadline(ctx context.Context, pending pendingReload) {
	timeout := appconfig.DefaultConfig().DCGMHostengineUnreachableTimeout
	if r.reloadConfig != nil && r.reloadConfig.DCGMHostengineUnreachableTimeout > 0 {
		timeout = r.reloadConfig.DCGMHostengineUnreachableTimeout
	}

	// Recovery retries and restarted GPU watchers keep the coordinator's
	// context after this synchronous batch returns.
	reported := make(chan struct{})
	timer := time.AfterFunc(timeout, func() {
		defer close(reported)
		if ctx.Err() == nil {
			r.blockNativeCleanup(fmt.Errorf("runtime recovery did not finish within %s: %w", timeout, context.DeadlineExceeded))
		}
	})
	defer func() {
		if !timer.Stop() {
			<-reported
		}
	}()

	r.handlePending(ctx, pending)
}

// runtimeActive reports whether the coordinator can start another runtime
// step after a potentially blocking native operation.
func (r *reloadCoordinator) runtimeActive(ctx context.Context) bool {
	return ctx.Err() == nil && !r.nativeCleanupBlocked.Load()
}

// handle runs one event with panic recovery so later pending work can still run.
func (r *reloadCoordinator) handle(ctx context.Context, ev reloadEvent) {
	if !r.runtimeActive(ctx) || r.server.TerminalError() != nil {
		return
	}
	reloadID := hotReloadCounter.Add(1)

	defer func() {
		if panicValue := recover(); panicValue != nil {
			r.recoverReloadPanic(ctx, ev, reloadID, panicValue)
		}
	}()

	switch ev {
	case evTopologyChanged:
		r.handleTopologyChange(ctx, reloadID)
	case evConfigChanged, evDRAResourceSliceChanged, evDRAResourceSliceRetry:
		r.handleConfigEvent(ctx, ev, reloadID)
	case evGPUReinitialized:
		r.doGPULifecycleReset(ctx, reloadID)
	case evGPURecoveryRetry:
		r.retryGPULifecycleRecovery(ctx, reloadID)
	}
}

// handleConfigEvent applies file and DRA reloads or defers them to GPU recovery.
func (r *reloadCoordinator) handleConfigEvent(ctx context.Context, ev reloadEvent, reloadID uint64) {
	if ev == evConfigChanged && r.gpuRecoveryStage != gpuRecoveryIdle &&
		r.reloadConfig != nil && r.reloadConfig.EnableOTLP {
		r.reloadYAMLAfterGPURecovery = true
		return
	}
	var cfg *appconfig.Config
	var err error
	if ev == evConfigChanged {
		cfg, err = r.buildConfigReload()
	} else {
		cfg, err = r.buildReloadConfig()
	}
	if err != nil {
		slog.ErrorContext(ctx, "Failed to build reload config",
			slog.Uint64("reload_id", reloadID),
			slog.String("error", err.Error()))
		return
	}

	if r.gpuRecoveryStage != gpuRecoveryIdle {
		if ev == evConfigChanged {
			// A later recovery retry must use the latest config.
			r.gpuRecoveryConfig = cfg.Clone()
		}
		// Recovery publishes one registry after DCGM and profiling support are ready.
		return
	}

	if ev == evConfigChanged {
		r.applyConfigReload(ctx, cfg, reloadID)
		return
	}

	if !r.doConfigReload(ctx, cfg, reloadID) && ev == evDRAResourceSliceChanged {
		// One immediate, coalesced retry covers a transient registry build
		// failure without creating an unbounded or tight retry loop.
		r.Trigger(evDRAResourceSliceRetry)
	}
}

// recoverReloadPanic records a reload panic and applies the event-specific
// recovery policy. GPU reset panics either retry the unfinished stage or stop
// native cleanup; DRA rebuild panics receive one bounded replay.
func (r *reloadCoordinator) recoverReloadPanic(ctx context.Context, ev reloadEvent, reloadID uint64, panicValue any) {
	stackBuf := make([]byte, 8192)
	n := runtime.Stack(stackBuf, false)
	slog.ErrorContext(ctx, "PANIC RECOVERED in reload",
		slog.String("panic_value", fmt.Sprintf("%v", panicValue)),
		slog.String("panic_type", fmt.Sprintf("%T", panicValue)),
		slog.Uint64("reload_id", reloadID),
		slog.String("stack_trace", string(stackBuf[:n])))

	switch {
	case ev == evTopologyChanged:
		r.nativeCleanupBlocked.Store(true)
		r.server.ReportTerminalError(fmt.Errorf("panic during MIG topology rebuild: %v", panicValue))
	case (ev == evGPUReinitialized || ev == evGPURecoveryRetry) &&
		r.gpuRecoveryStage != gpuRecoveryIdle && r.gpuRecoveryConfig != nil && ctx.Err() == nil:
		r.scheduleRecoveryRetry(
			ctx,
			reloadID,
			"GPU lifecycle recovery panicked",
			fmt.Errorf("panic: %v", panicValue),
		)
	case (ev == evGPUReinitialized || ev == evGPURecoveryRetry) && ctx.Err() == nil:
		// Provider teardown may be incomplete; do not retry native initialization.
		r.nativeCleanupBlocked.Store(true)
		r.server.ReportTerminalError(fmt.Errorf("panic during GPU lifecycle reset: %v", panicValue))
	case ev == evDRAResourceSliceChanged && ctx.Err() == nil:
		// Match the bounded error path: the first DRA-triggered attempt gets
		// one replay even when registry construction panics.
		r.Trigger(evDRAResourceSliceRetry)
	}
}

// buildReloadConfig clones the startup-resolved settings for one rebuild.
// Reload paths call it instead of rereading YAML or command-line inputs.
func (r *reloadCoordinator) buildReloadConfig() (*appconfig.Config, error) {
	if r.reloadConfig != nil {
		return r.reloadConfig.Clone(), nil
	}

	return nil, fmt.Errorf("buildReloadConfig: no startup config snapshot; coordinator was not initialized via initReloadCoordinator")
}

// doConfigReload preserves the last-good registry until its replacement exists.
// It reports whether a replacement was installed so DRA topology reloads can
// schedule their single bounded retry after a transient build failure.
func (r *reloadCoordinator) doConfigReload(ctx context.Context, cfg *appconfig.Config, reloadID uint64) bool {
	slog.InfoContext(ctx, "Hot reload triggered - building new registry",
		slog.Uint64("reload_id", reloadID))
	startTime := time.Now()

	newRegistry, deviceWatchListMgr, err := r.buildReloadCandidate(ctx, cfg, reloadID)
	if r.nativeCleanupBlocked.Load() {
		return false
	}
	if err != nil {
		if rollbackErr := waitForCollectorRollback(ctx, err, r.cleanupWait(cfg, cleanupFailedBuild)); rollbackErr != nil {
			r.blockNativeCleanup(rollbackErr)
			logCleanupFailure(ctx, "Hot reload stopped because collector cleanup did not finish", rollbackErr,
				slog.Uint64("reload_id", reloadID),
				slog.String("build_error", err.Error()))
			return false
		}

		slog.ErrorContext(ctx, "Failed to build new registry during hot reload",
			slog.Uint64("reload_id", reloadID),
			slog.String("error", err.Error()),
			slog.String("metrics_state", "preserving last-good registry"))
		return false
	}

	if ctx.Err() != nil {
		if err := r.retireRegistry(ctx, newRegistry, cfg, cleanupCanceledBuild); err != nil {
			logCleanupFailure(ctx, "Canceled reload candidate did not retire safely", err,
				slog.Uint64("reload_id", reloadID))
		}
		return false
	}
	if check := r.dcgmCheck.Load(); check != nil && check.publishTopology(deviceWatchListMgr) &&
		r.cannotServeRequestedProfiling(newRegistry) {
		failure := fmt.Errorf("MIG topology rebuilt without requested profiling because capability discovery failed; restart required")
		if err := r.retireRegistry(ctx, newRegistry, cfg, cleanupFailedBuild); err != nil {
			failure = errors.Join(failure, err)
		}

		r.server.ReportTerminalError(failure)
		return false
	}

	oldRegistry := r.server.SwapMetricsRuntime(newRegistry, deviceWatchListMgr)
	if err := r.retireRegistry(ctx, oldRegistry, cfg, cleanupReload); err != nil {
		logCleanupFailure(ctx, "Hot reload stopped because the replaced registry did not retire", err,
			slog.Uint64("reload_id", reloadID))
		return false
	}

	if r.reloadConfig != nil && r.reloadConfig.EnableOTLP {
		r.reloadConfig = cfg.Clone()
	}
	duration := time.Since(startTime)
	slog.InfoContext(ctx, "Hot reload complete",
		slog.Uint64("reload_id", reloadID),
		slog.Duration("reload_duration", duration))
	logTopologyInfo(reloadID, deviceWatchListMgr, duration)
	return true
}

// buildReloadCandidate reads the metric source once before any GPU discovery.
// A base-only candidate leaves the profiling cache untouched.
func (r *reloadCoordinator) buildReloadCandidate(ctx context.Context, cfg *appconfig.Config, reloadID uint64) (*registry.Registry, devicewatchlistmanager.Manager, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	prepared, err := prepareCountersFunc(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare metric definitions: %w", err)
	}

	if !r.runtimeActive(ctx) {
		return nil, nil, context.Canceled
	}

	var dcp counters.DCPCapabilities
	var gpuInfo *deviceinfo.Info
	var collections []appconfig.OTLPWatchCollection
	if cfg.EnableOTLP {
		collections = cfg.OTLPWatchCollections
	}

	if counters.NeedsProfilingSupport(prepared, collections) {
		if err := r.refreshDCPMetrics(ctx, cfg, reloadID, false); err != nil {
			return nil, nil, fmt.Errorf("refresh GPU inventory and profiling support: %w", err)
		}

		dcp, gpuInfo = r.dcp, r.dcpGPUInfo
	}

	if !r.runtimeActive(ctx) {
		return nil, nil, context.Canceled
	}

	return r.buildRegistry(ctx, cfg, dcp, gpuInfo, prepared)
}

// clearMetricsRegistry removes the published registry and waits until it no
// longer has DCGM users. GPU reset calls it before tearing down providers;
// registry-only reloads retire the old registry after a successful swap.
func (r *reloadCoordinator) clearMetricsRegistry(ctx context.Context, cfg *appconfig.Config) error {
	oldRegistry := r.server.ClearRegistry()
	return r.retireRegistry(ctx, oldRegistry, cfg, cleanupReload)
}

// doGPULifecycleReset replaces provider and registry state after a completed GPU bind or unbind.
func (r *reloadCoordinator) doGPULifecycleReset(ctx context.Context, reloadID uint64) {
	if check := r.dcgmCheck.Load(); check != nil {
		if !r.pauseDCGMCheckForGPUReset(ctx, check) {
			return
		}
		defer func() {
			if r.runtimeActive(ctx) && r.gpuRecoveryStage == gpuRecoveryIdle {
				check.resumeIfPaused()
			}
		}()
	}

	slog.InfoContext(ctx, "GPU lifecycle event detected - resetting providers",
		slog.Uint64("reload_id", reloadID))
	r.gpuRecoveryStartedAt = time.Now()
	r.cancelRecoveryRetry()
	r.gpuRecoveryStage = gpuRecoveryIdle
	r.gpuRecoveryConfig = nil
	r.gpuRecoveryRetryDelay = lifecycleRetryInitial
	r.gpuRecoveryRetries = 0

	cfg, err := r.buildReloadConfig()
	if err != nil {
		slog.ErrorContext(ctx, "Failed to build GPU lifecycle reload config",
			slog.Uint64("reload_id", reloadID),
			slog.String("error", err.Error()))
		return
	}

	r.clearDCPSupport()
	r.dcpReusable = false
	r.dcpRetry = true

	// Stop the watcher before releasing the DCGM resources it uses.
	watcherStopped := false

	if r.gpuWatcher != nil {
		if err := r.stopGPUWatcher(); err != nil {
			r.logGPUWatchFailure(ctx, "GPU lifecycle reset stopped because the GPU watcher did not stop", err,
				slog.Uint64("reload_id", reloadID))
			return
		}
		watcherStopped = true

		// Restore the watch after an interrupted reset, unless the exporter is
		// ending because native work may still be running.
		defer func() {
			if watcherStopped {
				r.restoreGPUWatcherAfterReset(ctx, reloadID)
			}
		}()
	}

	if !r.retireGPUProviders(ctx, cfg, reloadID) {
		return
	}

	r.gpuRecoveryConfig = cfg
	r.gpuRecoveryStage = gpuRecoveryInitializeDCGM
	watcherStopped = false
	r.continueGPULifecycleRecovery(ctx, reloadID)
}

// restoreGPUWatcherAfterReset restores the old watcher when a reset stopped early.
func (r *reloadCoordinator) restoreGPUWatcherAfterReset(ctx context.Context, reloadID uint64) {
	if !r.runtimeActive(ctx) {
		return
	}

	if err := r.startGPUWatcher(ctx); err != nil && !errors.Is(err, context.Canceled) {
		slog.ErrorContext(ctx, "Failed to restore GPU watcher after interrupted lifecycle reset",
			slog.Uint64("reload_id", reloadID),
			slog.String("error", err.Error()))
	}
}

// pauseDCGMCheckForGPUReset blocks native cleanup if the check cannot relinquish DCGM.
func (r *reloadCoordinator) pauseDCGMCheckForGPUReset(ctx context.Context, check *dcgmCheck) bool {
	wait := r.cleanupWait(r.reloadConfig, cleanupDCGMCheckPause)
	pauseCtx, cancel := context.WithTimeout(ctx, wait.timeout)
	err := check.Pause(pauseCtx)
	cancel()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			err = wait.expired(err)
		}
		r.blockNativeCleanup(err)
		logCleanupFailure(ctx, "GPU lifecycle reset stopped because the DCGM check did not pause", err)
		return false
	}
	return true
}

// retireGPUProviders retires the registry before releasing NVML and DCGM in
// reverse startup order. It stops when the runtime can no longer be rebuilt.
func (r *reloadCoordinator) retireGPUProviders(ctx context.Context, cfg *appconfig.Config, reloadID uint64) bool {
	if !r.runtimeActive(ctx) {
		return false
	}

	slog.InfoContext(ctx, "Clearing registry - metrics remain empty during GPU lifecycle reset",
		slog.Uint64("reload_id", reloadID))
	if err := r.clearMetricsRegistry(ctx, cfg); err != nil {
		logCleanupFailure(ctx, "GPU lifecycle reset stopped because registry retirement did not finish", err,
			slog.Uint64("reload_id", reloadID))
		return false
	}

	if !r.runtimeActive(ctx) {
		return false
	}

	// Release providers in reverse startup order, then bring DCGM back first.
	slog.InfoContext(ctx, "Cleaning up exporter NVML resources",
		slog.Uint64("reload_id", reloadID))
	r.cleanupNVML()
	if !r.runtimeActive(ctx) {
		return false
	}

	slog.InfoContext(ctx, "Cleaning up DCGM resources",
		slog.Uint64("reload_id", reloadID))
	r.cleanupDCGM()
	if !r.runtimeActive(ctx) {
		return false
	}
	return true
}

// initializeRecoveryNVML attempts optional NVML setup before GPU discovery.
func (r *reloadCoordinator) initializeRecoveryNVML(ctx context.Context, cfg *appconfig.Config, reloadID uint64) {
	// Match startup scope: refresh optional NVML state on every lifecycle reset.
	if err := r.initializeNVML(); err != nil {
		level := slog.LevelWarn
		if cfg.Kubernetes && !cfg.DisableStartupValidate {
			level = slog.LevelError
		}
		slog.LogAttrs(ctx, level, "Failed to reinitialize NVML",
			slog.Uint64("reload_id", reloadID),
			slog.String("error", err.Error()))
	}

	r.gpuRecoveryStage = gpuRecoveryQueryProfiling
}

// retryGPULifecycleRecovery resumes a previously scheduled lifecycle step.
// It ignores stale retries after a successful recovery or a newer reset.
func (r *reloadCoordinator) retryGPULifecycleRecovery(ctx context.Context, reloadID uint64) {
	r.cancelRecoveryRetry()
	if ctx.Err() != nil || r.gpuRecoveryStage == gpuRecoveryIdle || r.gpuRecoveryConfig == nil {
		return
	}

	r.continueGPULifecycleRecovery(ctx, reloadID)
}

// continueGPULifecycleRecovery resumes the first unfinished GPU reset step.
// The coordinator invokes it initially and after retry events, retaining the
// metrics outage created by reset until a replacement registry is ready.
func (r *reloadCoordinator) continueGPULifecycleRecovery(ctx context.Context, reloadID uint64) {
	if !r.runtimeActive(ctx) || r.gpuRecoveryConfig == nil {
		return
	}

	if !r.initializeRecoveryDCGM(ctx, reloadID) || !r.runtimeActive(ctx) {
		return
	}
	if !r.restartRecoveryGPUWatcher(ctx, reloadID) || !r.runtimeActive(ctx) {
		return
	}
	if r.gpuRecoveryStage == gpuRecoveryInitializeNVML {
		r.initializeRecoveryNVML(ctx, r.gpuRecoveryConfig, reloadID)
	}

	if !r.runtimeActive(ctx) || !r.refreshRecoveryDiscovery(ctx, reloadID) {
		return
	}

	r.buildAndPublishRecoveredRegistry(ctx, reloadID)
}

// refreshRecoveryDiscovery resumes inventory and profiling work on the current
// session. A terminal DCGM failure needs a fresh process rather than backoff on
// an invalid session.
func (r *reloadCoordinator) refreshRecoveryDiscovery(ctx context.Context, reloadID uint64) bool {
	force := r.gpuRecoveryStage == gpuRecoveryQueryProfiling
	if !force && r.gpuRecoveryStage != gpuRecoveryBuildRegistry {
		return false
	}

	err := r.refreshDCPMetrics(ctx, r.gpuRecoveryConfig, reloadID, force)
	if !r.runtimeActive(ctx) {
		return false
	}

	if err == nil {
		r.gpuRecoveryStage = gpuRecoveryBuildRegistry
		return true
	}

	if dcgmerrors.IsFatalProfilingError(err) {
		r.cancelRecoveryRetry()
		r.server.ReportTerminalError(fmt.Errorf("GPU recovery discovery failed; restart required: %w", err))
		return false
	}

	r.scheduleRecoveryRetry(ctx, reloadID, "Failed to refresh GPU inventory and profiling support after lifecycle reset", err)
	return false
}

// initializeRecoveryDCGM opens a new DCGM client during GPU recovery.
func (r *reloadCoordinator) initializeRecoveryDCGM(ctx context.Context, reloadID uint64) bool {
	if r.gpuRecoveryStage != gpuRecoveryInitializeDCGM {
		return true
	}
	slog.InfoContext(ctx, "Reinitializing DCGM", slog.Uint64("reload_id", reloadID))
	if err := r.initializeDCGM(r.gpuRecoveryConfig); err != nil {
		r.scheduleRecoveryRetry(ctx, reloadID, "Failed to reinitialize DCGM after lifecycle reset", err)
		return false
	}

	if r.gpuWatcher != nil {
		r.gpuRecoveryStage = gpuRecoveryRestartWatcher
	} else {
		r.gpuRecoveryStage = gpuRecoveryInitializeNVML
	}
	return true
}

// restartRecoveryGPUWatcher restarts GPU lifecycle watching after DCGM recovery.
func (r *reloadCoordinator) restartRecoveryGPUWatcher(ctx context.Context, reloadID uint64) bool {
	if r.gpuRecoveryStage != gpuRecoveryRestartWatcher {
		return true
	}
	if err := r.startGPUWatcher(ctx); err != nil {
		if ctx.Err() == nil && !r.nativeCleanupBlocked.Load() {
			r.scheduleRecoveryRetry(ctx, reloadID, "Failed to restart GPU watcher after lifecycle reset", err)
		} else if errors.Is(err, watcher.ErrGPUWatchTimeout) {
			r.logGPUWatchFailure(ctx, "GPU watcher did not restart after lifecycle reset", err,
				slog.Uint64("reload_id", reloadID))
		}
		return false
	}

	r.gpuRecoveryStage = gpuRecoveryInitializeNVML
	return true
}

// buildAndPublishRecoveredRegistry builds and publishes the registry after GPU recovery.
func (r *reloadCoordinator) buildAndPublishRecoveredRegistry(ctx context.Context, reloadID uint64) {
	// Rebuild metrics only after the providers reflect the new topology. A
	// failed attempt schedules another coordinator event without blocking
	// config reloads or repeating provider teardown.
	newRegistry, deviceWatchListMgr, err := r.buildRegistry(ctx, r.gpuRecoveryConfig, r.dcp, r.dcpGPUInfo, nil)
	if r.nativeCleanupBlocked.Load() {
		return
	}
	if err != nil {
		if rollbackErr := waitForCollectorRollback(ctx, err, r.cleanupWait(r.gpuRecoveryConfig, cleanupFailedBuild)); rollbackErr != nil {
			r.blockNativeCleanup(rollbackErr)
			logCleanupFailure(ctx, "GPU lifecycle recovery stopped because candidate cleanup did not finish", rollbackErr,
				slog.Uint64("reload_id", reloadID))
			return
		}

		r.scheduleRecoveryRetry(ctx, reloadID, "Failed to build registry after GPU lifecycle reset", err)
		return
	}

	if ctx.Err() != nil {
		if err := r.retireRegistry(ctx, newRegistry, r.gpuRecoveryConfig, cleanupCanceledBuild); err != nil {
			logCleanupFailure(ctx, "Discarded registry did not retire safely", err,
				slog.Uint64("reload_id", reloadID))
		}
		return
	}

	if r.cannotServeRequestedProfiling(newRegistry) {
		failure := fmt.Errorf("GPU lifecycle recovery built without requested profiling because capability discovery failed; restart required")
		if err := r.retireRegistry(ctx, newRegistry, r.gpuRecoveryConfig, cleanupFailedBuild); err != nil {
			logCleanupFailure(ctx, "Rejected recovery candidate did not retire safely", err, slog.Uint64("reload_id", reloadID))
			failure = errors.Join(failure, err)
		}
		r.server.ReportTerminalError(failure)
		return
	}

	oldRegistry := r.server.SwapMetricsRuntime(newRegistry, deviceWatchListMgr)
	if err := r.retireRegistry(ctx, oldRegistry, r.gpuRecoveryConfig, cleanupReload); err != nil {
		logCleanupFailure(ctx, "Recovered registry replacement did not retire safely", err,
			slog.Uint64("reload_id", reloadID))
		return
	}

	duration := time.Since(r.gpuRecoveryStartedAt)
	slog.InfoContext(ctx, "GPU metrics resumed after lifecycle reset",
		slog.Uint64("reload_id", reloadID),
		slog.Duration("reload_duration", duration))
	logTopologyInfo(reloadID, deviceWatchListMgr, duration)
	if check := r.dcgmCheck.Load(); check != nil {
		check.Resume(publishedGPUCount(deviceWatchListMgr))
		check.publishTopology(deviceWatchListMgr)
	}
	r.finishGPURecovery()
}

// scheduleRecoveryRetry records a delayed retry for the first unfinished GPU
// lifecycle step. It replaces any older retry so work stays bounded.
func (r *reloadCoordinator) scheduleRecoveryRetry(
	ctx context.Context,
	reloadID uint64,
	message string,
	err error,
) {
	if !r.runtimeActive(ctx) {
		return
	}

	if r.gpuRecoveryRetries >= maxGPURecoveryRetries {
		recoveryErr := fmt.Errorf("GPU lifecycle recovery failed after %d retries: %w", r.gpuRecoveryRetries, err)
		r.cancelRecoveryRetry()
		r.nativeCleanupBlocked.Store(true)
		if r.server != nil {
			r.server.ReportTerminalError(recoveryErr)
		}
		slog.ErrorContext(ctx, "GPU lifecycle recovery stopped after retry limit",
			slog.Uint64("reload_id", reloadID),
			slog.String("error", recoveryErr.Error()),
			slog.Int("retry_limit", maxGPURecoveryRetries),
			slog.String("metrics_state", "terminal error"))
		return
	}
	delay := r.gpuRecoveryRetryDelay
	slog.ErrorContext(ctx, message,
		slog.Uint64("reload_id", reloadID),
		slog.String("error", err.Error()),
		slog.Duration("retry_delay", delay),
		slog.String("metrics_state", "recovery pending"))
	r.cancelRecoveryRetry()
	r.cancelGPURecoveryRetry = r.scheduleRetry(ctx, delay, func() {
		r.Trigger(evGPURecoveryRetry)
	})
	r.gpuRecoveryRetries++
	r.gpuRecoveryRetryDelay = nextLifecycleRetryDelay(delay)
}

// cancelRecoveryRetry stops the pending GPU lifecycle retry, if one exists.
// Reset, completion, and shutdown paths call it before changing lifecycle state.
func (r *reloadCoordinator) cancelRecoveryRetry() {
	if r.cancelGPURecoveryRetry != nil {
		r.cancelGPURecoveryRetry()
		r.cancelGPURecoveryRetry = nil
	}
}

// finishGPURecovery clears recovery state after a replacement registry is live.
func (r *reloadCoordinator) finishGPURecovery() {
	r.cancelRecoveryRetry()
	r.gpuRecoveryStage = gpuRecoveryIdle
	r.gpuRecoveryConfig = nil
	r.dcpGPUInfo = nil
	r.gpuRecoveryRetryDelay = lifecycleRetryInitial
	r.gpuRecoveryRetries = 0
	if r.reloadYAMLAfterGPURecovery {
		r.reloadYAMLAfterGPURecovery = false
		r.Trigger(evConfigChanged)
	}
}

// queryDCPMetrics queries profiling support at startup and after GPU recovery.
// Discovery and terminal native errors are returned to the caller.
func (r *reloadCoordinator) queryDCPMetrics(ctx context.Context, cfg *appconfig.Config, reloadID uint64) error {
	return r.refreshDCPMetrics(ctx, cfg, reloadID, true)
}

// refreshDCPMetrics checks the selected inventory before reusing capabilities.
// A transient query failure retains a successful result only for the same real
// GPU identities and MIG layout. Failed queries are retried on the next rebuild.
func (r *reloadCoordinator) refreshDCPMetrics(ctx context.Context, cfg *appconfig.Config, reloadID uint64, force bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	r.dcpGPUInfo = nil
	gpus, identity, reusable, gpuInfo, err := selectedProfilingGPUs(cfg)
	if err != nil {
		r.clearDCPSupport()
		r.dcpReusable = false
		r.dcpRetry = true
		return err
	}

	if !r.runtimeActive(ctx) {
		return context.Canceled
	}

	r.dcpGPUInfo = gpuInfo
	sameInventory := reusable && r.dcpReusable && identity == r.dcpInventory
	if !force && !r.dcpRetry && sameInventory {
		slog.Debug("Reusing DCGM profiling capabilities", slog.Time("queried_at", r.dcpQueriedAt))
		return nil
	}

	var support counters.ProfilingSupport
	if len(gpus) > 0 {
		support, err = queryProfilingSupport(ctx, gpus)
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	if err != nil {
		return r.handleProfilingQueryFailure(err, sameInventory, reloadID)
	}

	r.setDCPSupport(support)
	r.dcpInventory = identity
	r.dcpReusable = reusable
	r.dcpRetry = false
	r.dcpQueriedAt = time.Now()
	if len(gpus) == 0 {
		slog.Info("Not collecting DCP metrics: no selected GPU is reachable", slog.Uint64("reload_id", reloadID))
	} else {
		logProfilingSupport(reloadID, support)
	}

	return nil
}

// setDCPSupport records profiling support for counter parsing and watches.
// Counters accept every field some selected GPU supports; watches then keep
// each GPU to the fields it supports (see devicewatcher.SetDCPSupport).
func (r *reloadCoordinator) setDCPSupport(support counters.ProfilingSupport) {
	r.dcp = support.Union()
	devicewatcher.SetDCPSupport(dcgmprovider.Client(), support)
}

// clearDCPSupport disables profiling fields for counters and watches.
func (r *reloadCoordinator) clearDCPSupport() {
	r.dcp = counters.DCPCapabilities{}
	devicewatcher.ResetDCPSupport()
}

// handleProfilingQueryFailure retains usable cached capabilities on a
// transient error for the same inventory and returns terminal failures.
func (r *reloadCoordinator) handleProfilingQueryFailure(err error, sameInventory bool, reloadID uint64) error {
	r.dcpRetry = true
	fatal := dcgmerrors.IsFatalProfilingError(err)
	if !sameInventory || fatal {
		r.clearDCPSupport()
		r.dcpReusable = false
	}
	if fatal {
		return err
	}

	slog.Info("Failed to query DCP profiling support: "+err.Error(),
		slog.Bool("using_last_good", sameInventory), slog.Uint64("reload_id", reloadID))
	return nil
}

// runWatcher starts a file watcher in a goroutine and manages its lifecycle.
func runWatcher(ctx context.Context, w watcher.Watcher, onChange func(), wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		err := w.Watch(ctx, onChange)
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("Watcher failed", slog.String("error", err.Error()))
		}
	}()
}

// stopGPUWatcherOnDone stops the GPU watcher, if there is one, when ctx is
// canceled. Shutdown waits on wg so the watch ends before DCGM cleanup.
func (r *reloadCoordinator) stopGPUWatcherOnDone(ctx context.Context, wg *sync.WaitGroup) {
	if r.gpuWatcher == nil {
		return
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-ctx.Done()
		if r.nativeCleanupBlocked.Load() {
			return
		}

		if err := r.stopGPUWatcher(); err != nil {
			r.logGPUWatchFailure(context.WithoutCancel(ctx), "GPU watcher did not stop", err)
		}
	}()
}

// reloadEventForGPUState maps completed DCGM lifecycle states to coordinator
// work. GPU watcher callbacks use the boolean to ignore intermediate states.
func reloadEventForGPUState(state dcgm.BindUnbindEventState) (reloadEvent, bool) {
	switch state {
	case dcgm.DcgmBUEventStateSystemReinitializationCompleted:
		return evGPUReinitialized, true
	default:
		return evNone, false
	}
}

// runtimeStatus translates synchronized lifecycle state for HTTP probes without
// reading the coordinator's mutable recovery stage or making native calls.
func (r *reloadCoordinator) runtimeStatus() server.RuntimeStatus {
	status := server.RuntimeStatus{CoordinatorStopped: r.coordinatorStopped.Load()}
	if check := r.dcgmCheck.Load(); check != nil {
		status.DCGMConnectionLost = check.Status().ConnectionLost
	}
	return status
}

// handleTopologyChange uses the ordinary last-good rebuild path for a settled
// MIG layout. A failed candidate is terminal rather than leaving stale watches
// published indefinitely. Coalesced successful publications make this a no-op.
func (r *reloadCoordinator) handleTopologyChange(ctx context.Context, reloadID uint64) {
	check := r.dcgmCheck.Load()
	if check == nil || !check.needsTopologyRebuild() || r.gpuRecoveryStage != gpuRecoveryIdle {
		return
	}

	cfg, err := r.buildReloadConfig()
	if err != nil {
		r.server.ReportTerminalError(fmt.Errorf("prepare MIG topology rebuild: %w", err))
		return
	}

	slog.InfoContext(ctx, "Rebuilding registry after MIG layout changed", "reload_id", reloadID)
	if !r.doConfigReload(ctx, cfg, reloadID) && ctx.Err() == nil && !r.nativeCleanupBlocked.Load() {
		r.server.ReportTerminalError(fmt.Errorf("MIG topology rebuild failed; restart required to replace stale watches"))
	}
}

// cannotServeRequestedProfiling identifies an incomplete candidate after a
// failed capability query. Successful zero-GPU queries and reusable last-good
// capabilities do not prevent publication.
func (r *reloadCoordinator) cannotServeRequestedProfiling(current *registry.Registry) bool {
	return current != nil && current.ProfilingRequested() && r.dcpRetry && !r.dcpReusable
}
