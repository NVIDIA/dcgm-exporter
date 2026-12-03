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

package collector

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmerrors"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicemonitoring"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatcher"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatchlistmanager"
)

const unknownErr = "Unknown Error"

// DCGMCollector owns the watched DCGM fields for one entity type and converts
// their latest values into exporter metrics during each Prometheus collection.
type DCGMCollector struct {
	mu                       sync.Mutex
	client                   dcgmprovider.DCGM
	counters                 []counters.Counter
	watchResult              *devicewatcher.WatchResult
	useOldNamespace          bool
	deviceWatchList          devicewatchlistmanager.WatchList
	inheritedLabelFields     []dcgm.Short
	hostname                 string
	replaceBlanksInModelName bool
	enableOTLP               bool

	profilingStaleWindows    map[dcgm.Short]time.Duration
	profilingSamples         map[profilingSampleKey]profilingSample
	profilingUnready         map[profilingSampleKey]struct{}
	profilingRepairEvidence  map[profilingSampleKey]*profilingRepairReason
	profilingRepairPending   bool
	profilingRepairRechecked bool
	topologyRecheck          func()
	nextProfilingRepair      time.Time
	now                      func() time.Time
	reads                    []devicewatchlistmanager.ReadRequest
	readCounters             map[*devicewatchlistmanager.ReadLayout][]counters.Counter
	readsReady               bool
}

// dcgmClient returns the client captured when this collector and its watches
// were created. The fallback keeps direct test fixtures compatible while the
// registry factory always supplies a concrete generation client.
func (c *DCGMCollector) dcgmClient() dcgmprovider.DCGM {
	if c.client != nil {
		return c.client
	}
	return dcgmprovider.Client()
}

// profilingSampleKey identifies one profiling stream within a collector.
type profilingSampleKey struct {
	entityGroup dcgm.Field_Entity_Group
	entityID    uint
	fieldID     dcgm.Short
}

// profilingSample retains the last usable native row and its original local freshness window.
type profilingSample struct {
	timestamp      int64
	unchangedSince time.Time
	value          *dcgm.FieldValue_v1
	repairObserved bool
}

// profilingFallbackRow preserves the original expiry and identity of one returned sample.
type profilingFallbackRow struct {
	key       profilingSampleKey
	expiresAt time.Time
}

// profilingRepairReason describes the stale signal and its repair backoff.
type profilingRepairReason struct {
	key         profilingSampleKey
	status      int
	timestamp   int64
	staleFor    time.Duration
	backoff     time.Duration
	apiError    error
	newEvidence bool
}

// String formats a profiling repair reason for logs and returned errors.
func (r *profilingRepairReason) String() string {
	if r.apiError != nil {
		return fmt.Sprintf("DCGM returned a repairable profiling watch error: %v", r.apiError)
	}
	if isRepairableProfilingStatus(r.status) {
		return fmt.Sprintf("profiling field %d for entity %s:%d returned status %d",
			r.key.fieldID, r.key.entityGroup, r.key.entityID, r.status)
	}
	return fmt.Sprintf("profiling field %d for entity %s:%d has had timestamp %d for %s",
		r.key.fieldID, r.key.entityGroup, r.key.entityID, r.timestamp, r.staleFor)
}

// NewDCGMCollector creates a collector using the current process client for
// direct callers. Registry factories use the client-specific helper below.
func NewDCGMCollector(
	c []counters.Counter,
	hostname string,
	config *appconfig.Config,
	deviceWatchList devicewatchlistmanager.WatchList,
) (*DCGMCollector, error) {
	return newDCGMCollectorWithClient(dcgmprovider.Client(), c, hostname, config, deviceWatchList)
}

// newDCGMCollectorWithClient creates one scraper and its field watches with
// client. Collector factories use it so cleanup and later reads retain the
// same native session across reload generations.
func newDCGMCollectorWithClient(
	client dcgmprovider.DCGM,
	c []counters.Counter,
	hostname string,
	config *appconfig.Config,
	deviceWatchList devicewatchlistmanager.WatchList,
) (*DCGMCollector, error) {
	if deviceWatchList.IsEmpty() {
		return nil, errors.New("deviceWatchList is empty")
	}

	collector := &DCGMCollector{
		client:               client,
		counters:             c,
		deviceWatchList:      deviceWatchList,
		inheritedLabelFields: deviceWatchList.InheritedLabelFields(),
		hostname:             hostname,
	}

	if config == nil {
		slog.Warn("Config is empty")
		return collector, nil
	}

	if err := collector.prepareReads(); err != nil {
		return nil, err
	}
	collector.enableOTLP = config.EnableOTLP
	collector.useOldNamespace = config.UseOldNamespace
	collector.replaceBlanksInModelName = config.ReplaceBlanksInModelName

	// Track only profiling fields that this entity collector actually watches.
	profilingStaleWindows, err := resolveProfilingStaleWindows(
		c,
		collector.deviceWatchList.DeviceFields(),
		collector.deviceWatchList.FieldWatchGroups(),
	)
	if err != nil {
		return nil, err
	}
	collector.profilingStaleWindows = profilingStaleWindows
	if len(profilingStaleWindows) > 0 {
		collector.profilingSamples = make(map[profilingSampleKey]profilingSample)
	}

	watchResult, err := collector.deviceWatchList.Watch()
	if err != nil {
		return nil, err
	}

	collector.watchResult = watchResult

	return collector, nil
}

// Cleanup releases this collector's DCGM watch resources and is safe to call repeatedly.
func (c *DCGMCollector) Cleanup() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.cleanupWatches()
	if c.profilingRepairPending {
		slog.Info("Retired pending DCGM profiling watch repair", slog.Int("streams", len(c.profilingUnready)))
	}
	clear(c.profilingSamples)
	clear(c.profilingUnready)
	clear(c.profilingRepairEvidence)
	c.profilingRepairPending = false
	c.profilingRepairRechecked = false
	c.nextProfilingRepair = time.Time{}
}

// GetMetrics collects one scrape and repairs a stale profiling watch once when needed.
func (c *DCGMCollector) GetMetrics() (MetricsByCounter, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	var fallbackRows map[counters.Counter][]profilingFallbackRow
	if len(c.profilingStaleWindows) > 0 {
		fallbackRows = make(map[counters.Counter][]profilingFallbackRow)
	}
	metrics, reason, err := c.getMetricsOnce(fallbackRows)
	if err != nil {
		return nil, err
	}
	if c.profilingRepairPending {
		c.checkPendingProfilingRepair()
		if reason == nil || !reason.newEvidence || c.currentTime().Before(c.nextProfilingRepair) {
			return metrics, nil
		}
	}
	if reason == nil {
		return metrics, nil
	}

	return c.repairProfilingWatch(reason, metrics, fallbackRows)
}

// repairProfilingWatch rearms a stale watch and retries the affected streams once.
func (c *DCGMCollector) repairProfilingWatch(
	reason *profilingRepairReason,
	fallback MetricsByCounter,
	fallbackRows map[counters.Counter][]profilingFallbackRow,
) (MetricsByCounter, error) {
	// Start the cooldown before attempting repair so repeated failures cannot churn watches.
	now := c.currentTime()
	if now.Before(c.nextProfilingRepair) {
		slog.Error(
			"DCGM profiling watch repair is rate limited",
			slog.String("reason", reason.String()),
			slog.Duration("retryAfter", c.nextProfilingRepair.Sub(now)),
		)
		return c.freshProfilingFallback(fallback, fallbackRows), nil
	}
	clear(c.profilingRepairEvidence)
	c.nextProfilingRepair = now.Add(reason.backoff)
	c.profilingRepairPending = true
	c.profilingRepairRechecked = false

	// Rewatch before retrying so stale values are never returned to Prometheus.
	slog.Warn(
		"Repairing stale DCGM profiling watch",
		slog.String("reason", reason.String()),
		slog.Duration("repairBackoff", reason.backoff),
	)
	if err := c.rearmProfilingWatch(); err != nil {
		slog.Error("Failed to repair DCGM profiling watch", slog.String("error", err.Error()))
		c.recheckPendingProfilingRepair()
		// A failed replacement has no pending samples; retry after the cooldown.
		c.profilingRepairPending = false
		if dcgmerrors.IsFatalBuildError(err) {
			return nil, err
		}
		return c.freshProfilingFallback(fallback, fallbackRows), nil
	}

	// Give the replacement a full watch window even when rearming blocked on DCGM.
	c.nextProfilingRepair = c.currentTime().Add(reason.backoff)

	// The retry records fresh status/timestamp state but cannot trigger another repair.
	metrics, retryReason, err := c.getMetricsOnce(nil)
	if err != nil {
		slog.Error("Failed to collect metrics after repairing DCGM profiling watch", slog.String("error", err.Error()))
		c.recheckPendingProfilingRepair()
		if dcgmerrors.IsFatalScrapeError(err) {
			return nil, err
		}
		return c.freshProfilingFallback(fallback, fallbackRows), nil
	}
	if retryReason != nil {
		slog.Debug("DCGM profiling watch repair is pending", slog.String("reason", retryReason.String()))
	}
	c.checkPendingProfilingRepair()
	return metrics, nil
}

// checkPendingProfilingRepair completes only recovered streams and bounds topology rechecks.
func (c *DCGMCollector) checkPendingProfilingRepair() {
	if len(c.profilingUnready) == 0 {
		c.profilingRepairPending = false
		c.profilingRepairRechecked = false
		slog.Info("Repaired stale DCGM profiling watch")
		return
	}

	if !c.currentTime().Before(c.nextProfilingRepair) {
		c.recheckPendingProfilingRepair()
	}
}

// recheckPendingProfilingRepair requests one topology check for this watch repair.
func (c *DCGMCollector) recheckPendingProfilingRepair() {
	if !c.profilingRepairRechecked {
		c.profilingRepairRechecked = true
		c.requestTopologyRecheck()
	}
}

// rememberProfilingRepair keeps actionable evidence until its stream recovers or a repair consumes it.
func (c *DCGMCollector) rememberProfilingRepair(reason *profilingRepairReason) {
	if c.profilingRepairEvidence == nil {
		c.profilingRepairEvidence = make(map[profilingSampleKey]*profilingRepairReason)
	}
	c.profilingRepairEvidence[reason.key] = reason
}

// recordProfilingFallback records each new profiling metric's native identity and original expiry.
func (c *DCGMCollector) recordProfilingFallback(
	metrics MetricsByCounter,
	entity dcgm.GroupEntityPair,
	rows map[counters.Counter][]profilingFallbackRow,
) {
	for _, counter := range c.counters {
		window, watched := c.profilingStaleWindows[counter.FieldID]
		if !watched {
			continue
		}
		key := profilingSampleKey{entity.EntityGroupId, entity.EntityId, counter.FieldID}
		sample := c.profilingSamples[key]
		for len(rows[counter]) < len(metrics[counter]) {
			rows[counter] = append(rows[counter], profilingFallbackRow{key: key, expiresAt: sample.unchangedSince.Add(window)})
		}
	}
}

// freshProfilingFallback preserves ordinary rows and only still-fresh, unaffected profiling rows.
func (c *DCGMCollector) freshProfilingFallback(
	metrics MetricsByCounter,
	rows map[counters.Counter][]profilingFallbackRow,
) MetricsByCounter {
	now := c.currentTime()
	fresh := make(MetricsByCounter, len(metrics))
	for counter, values := range metrics {
		provenance, tracked := rows[counter]
		if !tracked {
			fresh[counter] = values
			continue
		}
		for i, value := range values {
			row := provenance[i]
			_, affected := c.profilingUnready[row.key]
			if !affected && now.Before(row.expiresAt) {
				fresh[counter] = append(fresh[counter], value)
			}
		}
	}
	return fresh
}

// getMetricsOnce performs one scrape and reports stale profiling state separately from API errors.
// Restored rows never update freshness.
func (c *DCGMCollector) getMetricsOnce(fallbackRows map[counters.Counter][]profilingFallbackRow) (MetricsByCounter, *profilingRepairReason, error) {
	readTimestamp := c.currentTime().UnixMicro()
	if !c.readsReady {
		if err := c.prepareReads(); err != nil {
			return nil, nil, err
		}
	}

	metrics := make(MetricsByCounter)
	parents := make(map[uint]*SourceIdentity)
	physicalGPUValues := make(map[uint][]dcgm.FieldValue_v1)
	var firstReason *profilingRepairReason
	for _, read := range c.reads {
		vals, reason, err := c.valuesAndProfilingReason(read, physicalGPUValues, firstReason)
		if err != nil {
			return nil, nil, err
		}
		firstReason = reason

		vals = c.restoreProfilingValues(read.NativeEntity, vals)
		vals = c.readyProfilingValues(read.NativeEntity, vals)

		// GPU entities report only the fields their scope reports; other
		// entity types keep their own label and identity rules.
		if c.deviceWatchList.DeviceInfo().InfoType() == dcgm.FE_GPU {
			c.addScopedMetrics(metrics, read, vals, readTimestamp, parents)
		} else {
			c.addMetrics(metrics, vals, read.Entity, readTimestamp)
		}
		if fallbackRows != nil {
			c.recordProfilingFallback(metrics, read.NativeEntity, fallbackRows)
		}
	}

	for _, reason := range c.profilingRepairEvidence {
		if firstReason == nil || !firstReason.newEvidence {
			firstReason = reason
		}
	}
	return metrics, firstReason, nil
}

// valuesAndProfilingReason reads one request and updates the scrape's repair reason from errors and samples.
func (c *DCGMCollector) valuesAndProfilingReason(
	read devicewatchlistmanager.ReadRequest,
	physicalGPUValues map[uint][]dcgm.FieldValue_v1,
	firstReason *profilingRepairReason,
) ([]dcgm.FieldValue_v1, *profilingRepairReason, error) {
	vals, err := c.valuesForRead(read, physicalGPUValues)
	if err != nil {
		if reason := c.repairReasonForError(err); reason != nil {
			c.markUnreadProfilingFields(read, vals, reason)
			firstReason = reason
		} else {
			handleScrapeError(err)
			return nil, nil, err
		}
	}

	if reason := c.observeProfilingSamples(read.NativeEntity, vals); reason != nil && (firstReason == nil || reason.newEvidence && !firstReason.newEvidence) {
		firstReason = reason
	}

	return vals, firstReason, nil
}

// markUnreadProfilingFields records repair evidence only for profiling fields absent from this read.
func (c *DCGMCollector) markUnreadProfilingFields(
	read devicewatchlistmanager.ReadRequest,
	values []dcgm.FieldValue_v1,
	reason *profilingRepairReason,
) {
	// The API error covers this read, not other entities or fields.
	returned := make(map[dcgm.Short]struct{}, len(values))
	for _, value := range values {
		returned[value.FieldID] = struct{}{}
	}

	for _, fieldID := range read.Fields {
		if _, ok := returned[fieldID]; ok {
			continue
		}

		if _, ok := c.profilingStaleWindows[fieldID]; ok {
			key := profilingSampleKey{read.NativeEntity.EntityGroupId, read.NativeEntity.EntityId, fieldID}
			c.markProfilingUnready(key)
			streamReason := *reason
			streamReason.key = key
			c.rememberProfilingRepair(&streamReason)
		}
	}
}

// addScopedMetrics shares parent PCIe identity within one collection and converts the reported metrics.
func (c *DCGMCollector) addScopedMetrics(
	metrics MetricsByCounter,
	read devicewatchlistmanager.ReadRequest,
	values []dcgm.FieldValue_v1,
	readTimestamp int64,
	parents map[uint]*SourceIdentity,
) {
	var source *SourceIdentity
	if c.enableOTLP {
		source = sourceIdentity(read.Entity, values, c.deviceWatchList.DeviceInfo())
		if read.Entity.Entity.EntityGroupId == dcgm.FE_GPU {
			parents[read.Entity.DeviceInfo.GPU] = source
		} else {
			source.preserveParentPCIe(parents[read.Entity.DeviceInfo.GPU])
		}
	}

	selected := c.readCounters[read.Layout]
	c.toSelectedMetrics(metrics, values, read.Entity, readTimestamp, source, selected)
}

// countersForFields keeps the counters of the reported fields and every
// configured label counter.
func countersForFields(all []counters.Counter, fields []dcgm.Short) []counters.Counter {
	allowed := make(map[dcgm.Short]struct{}, len(fields))
	for _, field := range fields {
		allowed[field] = struct{}{}
	}

	var selected []counters.Counter
	for _, counter := range all {
		if _, ok := allowed[counter.FieldID]; ok || counter.IsLabel() {
			selected = append(selected, counter)
		}
	}
	return selected
}

// valuesForRead reads one entity's fields and adds the GPU-level label values
// its physical GPU holds. A failed read retains values from earlier successful batches.
func (c *DCGMCollector) valuesForRead(
	read devicewatchlistmanager.ReadRequest,
	physicalGPUValues map[uint][]dcgm.FieldValue_v1,
) ([]dcgm.FieldValue_v1, error) {
	values, readErr := c.latestValuesForBatches(read.NativeEntity, read.Layout.Batches, len(read.Fields))
	if readErr != nil && (len(values) == 0 || c.repairReasonForError(readErr) == nil) {
		return values, readErr
	}

	values, labelErr := c.withInheritedLabels(read, values, physicalGPUValues)
	if labelErr != nil {
		return nil, errors.Join(readErr, fmt.Errorf("inherit physical GPU labels: %w", labelErr))
	}
	return values, readErr
}

// withInheritedLabels adds to the values of a GPU-instance or compute-instance
// read the GPU-level label values of its physical GPU. physicalGPUValues holds
// the values of physical GPUs read so far in this scrape; the watch plan reads
// physical GPUs first, and a physical GPU that was not read yet is read for its
// labels only. Physical GPU reads are recorded and returned unchanged, as are
// reads without fields.
func (c *DCGMCollector) withInheritedLabels(
	read devicewatchlistmanager.ReadRequest,
	values []dcgm.FieldValue_v1,
	physicalGPUValues map[uint][]dcgm.FieldValue_v1,
) ([]dcgm.FieldValue_v1, error) {
	if len(c.inheritedLabelFields) == 0 || len(read.Fields) == 0 {
		return values, nil
	}

	gpu := read.Entity.DeviceInfo.GPU
	if read.Entity.Entity.EntityGroupId == dcgm.FE_GPU {
		physicalGPUValues[gpu] = values
		return values, nil
	}

	gpuValues := physicalGPUValues[gpu]
	var missing []dcgm.Short
	for _, fieldID := range c.inheritedLabelFields {
		if !slices.ContainsFunc(gpuValues, func(value dcgm.FieldValue_v1) bool { return value.FieldID == fieldID }) {
			missing = append(missing, fieldID)
		}
	}
	if len(missing) > 0 {
		physicalGPU := devicemonitoring.Info{Entity: dcgm.GroupEntityPair{EntityGroupId: dcgm.FE_GPU, EntityId: gpu}}
		labels, err := c.latestValuesForBatches(physicalGPU.Entity, devicewatchlistmanager.ReadFieldBatches(missing), len(missing))
		if err != nil {
			return nil, err
		}
		gpuValues = append(gpuValues, labels...)
		physicalGPUValues[gpu] = gpuValues
	}

	inherited := make([]dcgm.FieldValue_v1, 0, len(c.inheritedLabelFields))
	for _, value := range gpuValues {
		if slices.Contains(c.inheritedLabelFields, value.FieldID) {
			inherited = append(inherited, value)
		}
	}
	return append(values, inherited...), nil
}

// readyProfilingValues excludes only streams awaiting usable, advancing data.
func (c *DCGMCollector) readyProfilingValues(entity dcgm.GroupEntityPair, values []dcgm.FieldValue_v1) []dcgm.FieldValue_v1 {
	if len(c.profilingStaleWindows) == 0 {
		return values
	}

	var ready []dcgm.FieldValue_v1
	for i, value := range values {
		key := profilingSampleKey{entity.EntityGroupId, entity.EntityId, value.FieldID}
		_, blocked := c.profilingUnready[key]
		_, profiling := c.profilingStaleWindows[value.FieldID]
		if blocked || profiling && !isUsableProfilingSample(value) {
			if ready == nil {
				ready = make([]dcgm.FieldValue_v1, i, len(values))
				copy(ready, values[:i])
			}
			continue
		}
		if ready != nil {
			ready = append(ready, value)
		}
	}
	if ready == nil {
		return values
	}
	return ready
}

// restoreProfilingValues preserves unaffected original samples only within their original freshness window.
func (c *DCGMCollector) restoreProfilingValues(
	entity dcgm.GroupEntityPair,
	values []dcgm.FieldValue_v1,
) []dcgm.FieldValue_v1 {
	if len(c.profilingSamples) == 0 {
		return values
	}

	now := c.currentTime()
	for fieldID, window := range c.profilingStaleWindows {
		key := profilingSampleKey{entity.EntityGroupId, entity.EntityId, fieldID}
		if _, affected := c.profilingUnready[key]; affected {
			continue
		}
		sample, found := c.profilingSamples[key]
		if !found || sample.value == nil || now.Sub(sample.unchangedSince) >= window {
			continue
		}

		index := slices.IndexFunc(values, func(row dcgm.FieldValue_v1) bool { return row.FieldID == fieldID })
		if index < 0 {
			values = append(values, *sample.value)
		} else if values[index].Status == dcgm.DCGM_ST_OK && values[index].TS > 0 && !isUsableProfilingSample(values[index]) {
			values[index] = *sample.value
		}
	}
	return values
}

// isUsableProfilingSample requires a native timestamp and a finite renderable scalar.
func isUsableProfilingSample(value dcgm.FieldValue_v1) bool {
	if value.TS <= 0 || value.Status != dcgm.DCGM_ST_OK {
		return false
	}

	switch value.FieldType {
	case dcgm.DCGM_FT_INT64:
		return !isInt64Blank(value.Int64())
	case dcgm.DCGM_FT_DOUBLE:
		number := value.Float64()
		return !isFloat64Blank(number) && !math.IsNaN(number) && !math.IsInf(number, 0)
	case dcgm.DCGM_FT_STRING:
		number, err := strconv.ParseFloat(toString(value), 64)
		return err == nil && !math.IsNaN(number) && !math.IsInf(number, 0)
	}
	return false
}

// latestValuesForBatches reads immutable cached batches using the requested native identity.
// A failed batch returns earlier successful batches alongside the error.
func (c *DCGMCollector) latestValuesForBatches(native dcgm.GroupEntityPair, batches [][]dcgm.Short, count int) ([]dcgm.FieldValue_v1, error) {
	values := make([]dcgm.FieldValue_v1, 0, count)
	start := 0
	for _, batch := range batches {
		got, err := c.dcgmClient().EntityGetLatestValues(native.EntityGroupId, native.EntityId, batch)
		if err != nil {
			return values, fmt.Errorf("get latest values for entity group %d entity %d field batch [%d:%d]: %w", native.EntityGroupId, native.EntityId, start, start+len(batch), err)
		}
		values = append(values, got...)
		start += len(batch)
	}
	return values, nil
}

// prepareReads captures this collector's immutable requests and one counter selection per shared layout.
func (c *DCGMCollector) prepareReads() error {
	reads, err := c.deviceWatchList.Reads()
	if err != nil {
		return fmt.Errorf("list the entities to read: %w", err)
	}

	selected := make(map[*devicewatchlistmanager.ReadLayout][]counters.Counter)
	for _, read := range reads {
		if _, exists := selected[read.Layout]; !exists {
			selected[read.Layout] = countersForFields(c.counters, read.ReportedFields)
		}
	}

	c.reads = reads
	c.readCounters = selected
	c.readsReady = true

	return nil
}

// addMetrics renders values with the labels and identity fields for their entity type.
func (c *DCGMCollector) addMetrics(
	metrics MetricsByCounter,
	values []dcgm.FieldValue_v1,
	mi devicemonitoring.Info,
	readTimestamp int64,
) {
	var source *SourceIdentity
	if c.enableOTLP {
		source = sourceIdentity(mi, values, c.deviceWatchList.DeviceInfo())
	}

	// InstanceInfo is nil for whole-GPU entities.
	switch c.deviceWatchList.DeviceInfo().InfoType() {
	case dcgm.FE_LINK:
		if mi.ParentType == dcgm.FE_SWITCH {
			c.toSwitchMetric(metrics, values, mi, readTimestamp, source)
		} else {
			c.toGPUNvLinkMetric(metrics, values, mi, readTimestamp, source)
		}
	case dcgm.FE_SWITCH:
		c.toSwitchMetric(metrics, values, mi, readTimestamp, source)
	case dcgm.FE_CPU:
		serial := cpuSerialForEntity(c.deviceWatchList.DeviceInfo(), mi.Entity.EntityId)
		c.toCPUMetric(metrics, values, mi, serial, readTimestamp, source)
	case dcgm.FE_CPU_CORE:
		c.toCPUMetric(metrics, values, mi, "", readTimestamp, source)
	default:
		c.toMetric(metrics, values, mi, readTimestamp, source)
	}
}

// cleanupWatches closes and clears the collector-owned watch result.
func (c *DCGMCollector) cleanupWatches() {
	if c.watchResult != nil {
		c.watchResult.Close()
		c.watchResult = nil
	}
}

// rearmProfilingWatch replaces the current watches and refreshes their first
// samples. At the group limit it restarts the watches on their existing handles.
func (c *DCGMCollector) rearmProfilingWatch() error {
	watchResult, err := c.deviceWatchList.Watch()
	if err != nil {
		if client, ok := c.dcgmClient().(interface {
			RearmFieldGroups([]dcgmprovider.FieldGroupWatch) error
		}); ok && dcgmerrors.IsGroupLimit(err) && !dcgmerrors.IsFatalBuildError(err) {
			bindings := c.watchResult.Bindings()
			watches := make([]dcgmprovider.FieldGroupWatch, 0, len(bindings))
			for _, binding := range bindings {
				watches = append(watches, dcgmprovider.FieldGroupWatch{FieldGroup: binding.FieldGroup, Group: binding.Group})
			}
			if rearmErr := client.RearmFieldGroups(watches); rearmErr != nil {
				return errors.Join(err, fmt.Errorf("rearm DCGM field watches at group limit: %w", rearmErr))
			}

			return nil
		}

		return fmt.Errorf("failed to recreate DCGM field watches: %w", err)
	}

	previous := c.watchResult
	c.watchResult = watchResult
	// Retirement may replay shared watches, so refresh after it finishes.
	if err := previous.CloseWithError(); err != nil {
		return fmt.Errorf("retire previous DCGM field watches: %w", err)
	}

	if err := c.dcgmClient().UpdateAllFields(); err != nil {
		return fmt.Errorf("failed to update fields after recreating DCGM field watches: %w", err)
	}

	return nil
}

// resolveProfilingStaleWindows maps watched profiling fields to twice their watch interval.
func resolveProfilingStaleWindows(
	configuredCounters []counters.Counter,
	watchedFields []dcgm.Short,
	watchGroups []devicewatcher.FieldWatchGroup,
) (map[dcgm.Short]time.Duration, error) {
	// Counter names are authoritative for identifying profiling metrics.
	profilingFields := make(map[dcgm.Short]struct{})
	for _, counter := range configuredCounters {
		if counter.IsProfilingMetric() {
			profilingFields[counter.FieldID] = struct{}{}
		}
	}

	// Limit tracking to fields this entity collector actually watches.
	windows := make(map[dcgm.Short]time.Duration)
	for _, fieldID := range watchedFields {
		if _, ok := profilingFields[fieldID]; ok {
			windows[fieldID] = 0
		}
	}
	if len(windows) == 0 {
		return nil, nil
	}

	if err := setProfilingWindows(windows, watchGroups); err != nil {
		return nil, err
	}
	for fieldID, window := range windows {
		if window == 0 {
			return nil, fmt.Errorf("profiling field %d has no configured watch interval", fieldID)
		}
	}
	return windows, nil
}

// setProfilingWindows validates group intervals and sets each tracked field's freshness window.
func setProfilingWindows(windows map[dcgm.Short]time.Duration, watchGroups []devicewatcher.FieldWatchGroup) error {
	for _, watchGroup := range watchGroups {
		for _, fieldID := range watchGroup.Fields {
			if _, ok := windows[fieldID]; !ok {
				continue
			}
			if watchGroup.IntervalMSec <= 0 {
				return fmt.Errorf("profiling field %d has invalid watch interval %dms", fieldID, watchGroup.IntervalMSec)
			}
			// A slower entity scope must not appear stale because another scope updates faster.
			windows[fieldID] = max(windows[fieldID], 2*time.Duration(watchGroup.IntervalMSec)*time.Millisecond)
		}
	}
	return nil
}

// observeProfilingSamples returns the first status- or timestamp-based repair signal.
func (c *DCGMCollector) observeProfilingSamples(
	entity dcgm.GroupEntityPair,
	values []dcgm.FieldValue_v1,
) *profilingRepairReason {
	if len(c.profilingStaleWindows) == 0 {
		return nil
	}

	now := c.currentTime()
	var firstReason *profilingRepairReason
	for _, value := range values {
		staleWindow, ok := c.profilingStaleWindows[value.FieldID]
		if !ok {
			continue
		}

		key := profilingSampleKey{
			entityGroup: entity.EntityGroupId,
			entityID:    entity.EntityId,
			fieldID:     value.FieldID,
		}
		if reason := c.observeProfilingSample(key, value, staleWindow, now); reason != nil && (firstReason == nil || reason.newEvidence && !firstReason.newEvidence) {
			firstReason = reason
		}
	}

	return firstReason
}

// observeProfilingSample applies status policy and timestamp freshness to one stream.
func (c *DCGMCollector) observeProfilingSample(
	key profilingSampleKey,
	value dcgm.FieldValue_v1,
	staleWindow time.Duration,
	now time.Time,
) *profilingRepairReason {
	// Preserve the last valid native timestamp until usable data strictly advances.
	sample, found := c.profilingSamples[key]
	usable := isUsableProfilingSample(value)
	if usable && (!found || value.TS > sample.timestamp) {
		c.recordProfilingBaseline(key, value, staleWindow, now, found)
		delete(c.profilingUnready, key)
		delete(c.profilingRepairEvidence, key)
		return nil
	}

	// Unsupported or unavailable statuses do not justify a new watch repair.
	if value.Status != dcgm.DCGM_ST_OK && !isRepairableProfilingStatus(value.Status) {
		return nil
	}

	staleFor := now.Sub(sample.unchangedSince)
	if isRepairableProfilingStatus(value.Status) || (found && staleFor >= staleWindow) {
		alreadyObserved := sample.repairObserved
		if found {
			sample.repairObserved = true
			c.profilingSamples[key] = sample
		}
		c.markProfilingUnready(key)
		reason := &profilingRepairReason{
			key: key, status: value.Status, timestamp: sample.timestamp,
			staleFor: staleFor, backoff: staleWindow,
			newEvidence: isRepairableProfilingStatus(value.Status) || !alreadyObserved,
		}
		if reason.newEvidence {
			c.rememberProfilingRepair(reason)
		}
		return reason
	}

	// A regressing value is never published, even during the freshness window.
	if found && usable && value.TS < sample.timestamp {
		c.markProfilingUnready(key)
	}
	return nil
}

// markProfilingUnready retains an affected stream until it advances or is retired.
func (c *DCGMCollector) markProfilingUnready(key profilingSampleKey) {
	if c.profilingUnready == nil {
		c.profilingUnready = make(map[profilingSampleKey]struct{})
	}
	c.profilingUnready[key] = struct{}{}
}

// recordProfilingBaseline stores a new timestamp and logs the stream's first sample.
func (c *DCGMCollector) recordProfilingBaseline(
	key profilingSampleKey,
	value dcgm.FieldValue_v1,
	staleWindow time.Duration,
	now time.Time,
	found bool,
) {
	if !found {
		slog.Debug(
			"Established DCGM profiling sample baseline",
			slog.String("entityGroup", key.entityGroup.String()),
			slog.Uint64("entityID", uint64(key.entityID)),
			slog.Uint64("fieldID", uint64(key.fieldID)),
			slog.Int("status", value.Status),
			slog.Int64("timestamp", value.TS),
			slog.Duration("sampleAge", now.Sub(time.UnixMicro(value.TS))),
			slog.Duration("staleWindow", staleWindow),
		)
	}
	c.profilingSamples[key] = profilingSample{timestamp: value.TS, unchangedSince: now, value: &value}
}

// repairReasonForError converts repairable DCGM API errors into a watch repair signal.
func (c *DCGMCollector) repairReasonForError(err error) *profilingRepairReason {
	if len(c.profilingStaleWindows) == 0 || dcgmerrors.IsFatalScrapeError(err) {
		return nil
	}

	code, ok := dcgmErrorCode(err)
	if !ok || !isRepairableProfilingStatus(code) {
		return nil
	}

	return &profilingRepairReason{
		status:      code,
		backoff:     c.maxProfilingStaleWindow(),
		apiError:    err,
		newEvidence: true,
	}
}

// maxProfilingStaleWindow returns the most conservative backoff for an API-level error.
func (c *DCGMCollector) maxProfilingStaleWindow() time.Duration {
	var maxWindow time.Duration
	for _, window := range c.profilingStaleWindows {
		if window > maxWindow {
			maxWindow = window
		}
	}
	return maxWindow
}

// currentTime returns the collector clock, using a test clock when configured.
func (c *DCGMCollector) currentTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// dcgmErrorCode extracts a status code through the shared classifier or typed DCGM error.
func dcgmErrorCode(err error) (int, bool) {
	if diagnostic, ok := dcgmerrors.Classify(err); ok {
		return diagnostic.Code, true
	}

	var dcgmErr *dcgm.Error
	if !errors.As(err, &dcgmErr) {
		return 0, false
	}
	return int(dcgmErr.Code), true
}

// isRepairableProfilingStatus reports whether a status identifies a stale or missing watch.
func isRepairableProfilingStatus(status int) bool {
	return status == dcgm.DCGM_ST_NOT_WATCHED || status == dcgm.DCGM_ST_STALE_DATA
}

// handleScrapeError logs DCGM diagnostics while leaving application shutdown
// policy to the server and command loop that receive the returned scrape error.
func handleScrapeError(err error) {
	if diagnostic, ok := dcgmerrors.Classify(err); ok {
		slog.Error(
			diagnostic.Message,
			slog.String("status", diagnostic.Status),
			slog.String("error", err.Error()),
			slog.String("hint", diagnostic.Hint),
		)
	}
}

// findCounterField returns the counter for fieldID or an error when none is configured.
func findCounterField(c []counters.Counter, fieldID dcgm.Short) (counters.Counter, error) {
	for i := 0; i < len(c); i++ {
		if c[i].FieldID == fieldID {
			return c[i], nil
		}
	}

	return counters.Counter{}, fmt.Errorf("could not find counter corresponding to field ID '%d'", fieldID)
}

// cpuSerialForEntity returns the serial recorded for the given CPU entity, or
// "" when the entity is unknown or has no serial. Only FE_CPU metrics resolve a
// serial; FE_CPU_CORE metrics intentionally pass "".
func cpuSerialForEntity(deviceInfo deviceinfo.Provider, entityID uint) string {
	for _, cpu := range deviceInfo.CPUs() {
		if cpu.EntityId == entityID {
			return cpu.Serial
		}
	}

	return ""
}

// metricTimestamp preserves native sample times and substitutes only missing ones.
func metricTimestamp(sourceTimestamp, readTimestamp int64) int64 {
	if sourceTimestamp != 0 {
		return sourceTimestamp
	}
	return readTimestamp
}

// toSwitchMetric translates switch and switch NVLink samples using the collector's label settings.
func (c *DCGMCollector) toSwitchMetric(
	metrics MetricsByCounter,
	values []dcgm.FieldValue_v1,
	mi devicemonitoring.Info,
	readTimestamp int64,
	source *SourceIdentity,
) {
	labels := labelsFromValues(values, c.counters, c.hostname)
	nvSwitchID := mi.Entity.EntityId
	nvLinkID := ""
	if mi.Entity.EntityGroupId == dcgm.FE_LINK {
		nvSwitchID = mi.ParentId
		nvLinkID = fmt.Sprintf("%d", mi.Entity.EntityId)
	}

	for _, val := range values {
		v := toString(val)
		// Filter out counters with no value and ignored fields for this entity

		counter, err := findCounterField(c.counters, val.FieldID)
		if err != nil {
			continue
		}
		if v == skipDCGMValue {
			logFieldValueSkipped(
				val,
				counter.FieldName,
				mi.Entity.EntityGroupId,
				mi.Entity.EntityId,
			)
			continue
		}

		if counter.IsLabel() {
			continue
		}
		uuid := "UUID"
		if c.useOldNamespace {
			uuid = "uuid"
		}
		m := Metric{
			Source:     source,
			Counter:    counter,
			Value:      v,
			Timestamp:  metricTimestamp(val.TS, readTimestamp),
			UUID:       uuid,
			NvLink:     nvLinkID,
			NvSwitch:   fmt.Sprintf("nvswitch%d", nvSwitchID),
			Hostname:   c.hostname,
			Labels:     labels,
			Attributes: nil,
			ParentType: mi.ParentType,
		}

		metrics[m.Counter] = append(metrics[m.Counter], m)
	}
}

// toCPUMetric translates one CPU or CPU-core entity sample into metrics with
// explicit CPU and core identities for the renderer.
func (c *DCGMCollector) toCPUMetric(
	metrics MetricsByCounter,
	values []dcgm.FieldValue_v1,
	mi devicemonitoring.Info,
	cpuSerial string,
	readTimestamp int64,
	source *SourceIdentity,
) {
	labels := labelsFromValues(values, c.counters, c.hostname)
	cpu := fmt.Sprintf("%d", mi.Entity.EntityId)
	cpuCore := ""
	if mi.Entity.EntityGroupId == dcgm.FE_CPU_CORE {
		cpu = fmt.Sprintf("%d", mi.ParentId)
		cpuCore = fmt.Sprintf("%d", mi.Entity.EntityId)
	}

	for _, val := range values {
		v := toString(val)
		// Filter out counters with no value and ignored fields for this entity

		counter, err := findCounterField(c.counters, val.FieldID)
		if err != nil {
			continue
		}
		if v == skipDCGMValue {
			logFieldValueSkipped(
				val,
				counter.FieldName,
				mi.Entity.EntityGroupId,
				mi.Entity.EntityId,
			)
			continue
		}

		if counter.IsLabel() {
			continue
		}
		uuid := "UUID"
		if c.useOldNamespace {
			uuid = "uuid"
		}
		m := Metric{
			Source:       source,
			Counter:      counter,
			Value:        v,
			Timestamp:    metricTimestamp(val.TS, readTimestamp),
			UUID:         uuid,
			CPU:          cpu,
			CPUCore:      cpuCore,
			GPUUUID:      "",
			GPUDevice:    fmt.Sprintf("%d", mi.ParentId),
			GPUModelName: "",
			GPUPCIBusID:  "",
			Hostname:     c.hostname,
			CPUSerial:    cpuSerial,
			Labels:       labels,
			Attributes:   nil,
			ParentType:   mi.ParentType,
		}

		metrics[m.Counter] = append(metrics[m.Counter], m)
	}
}

// toGPUNvLinkMetric adds one metric per non-label value for an NVLink link
// that belongs to a GPU. The model name follows the replace-blanks setting.
func (c *DCGMCollector) toGPUNvLinkMetric(
	metrics MetricsByCounter,
	values []dcgm.FieldValue_v1,
	mi devicemonitoring.Info,
	readTimestamp int64,
	source *SourceIdentity,
) {
	labels := labelsFromValues(values, c.counters, c.hostname)

	for _, val := range values {
		v := toString(val)
		// Filter out counters with no value and ignored fields for this entity

		counter, err := findCounterField(c.counters, val.FieldID)
		if err != nil {
			continue
		}
		if v == skipDCGMValue {
			logFieldValueSkipped(
				val,
				counter.FieldName,
				mi.Entity.EntityGroupId,
				mi.Entity.EntityId,
			)
			continue
		}

		if counter.IsLabel() {
			continue
		}
		uuid := "UUID"
		attrs := map[string]string{}

		m := Metric{
			Source:       source,
			Counter:      counter,
			Value:        v,
			Timestamp:    metricTimestamp(val.TS, readTimestamp),
			UUID:         uuid,
			GPU:          fmt.Sprintf("%d", mi.DeviceInfo.GPU),
			GPUUUID:      mi.DeviceInfo.UUID,
			NvLink:       fmt.Sprintf("%d", mi.Entity.EntityId),
			GPUDevice:    fmt.Sprintf("nvidia%d", mi.DeviceInfo.GPU),
			GPUModelName: getGPUModel(mi.DeviceInfo, c.replaceBlanksInModelName),
			GPUPCIBusID:  mi.DeviceInfo.PCI.BusID,
			Hostname:     c.hostname,
			Labels:       labels,
			Attributes:   attrs,
			ParentType:   mi.ParentType,
		}

		metrics[m.Counter] = append(metrics[m.Counter], m)
	}
}

// toMetric converts one supported entity sample into metrics for its configured counters.
func (c *DCGMCollector) toMetric(
	metrics MetricsByCounter,
	values []dcgm.FieldValue_v1,
	mi devicemonitoring.Info,
	readTimestamp int64,
	source *SourceIdentity,
) {
	c.toSelectedMetrics(metrics, values, mi, readTimestamp, source, c.counters)
}

// toSelectedMetrics applies Prometheus value and label rules to the supplied counter selection.
func (c *DCGMCollector) toSelectedMetrics(
	metrics MetricsByCounter,
	values []dcgm.FieldValue_v1,
	mi devicemonitoring.Info,
	readTimestamp int64,
	source *SourceIdentity,
	selected []counters.Counter,
) {
	labels := labelsFromValues(values, selected, c.hostname)
	uuid := "UUID"
	if c.useOldNamespace {
		uuid = "uuid"
	}
	gpu := strconv.FormatUint(uint64(mi.DeviceInfo.GPU), 10)
	gpuDevice := "nvidia" + gpu
	gpuModel := getGPUModel(mi.DeviceInfo, c.replaceBlanksInModelName)
	identity := Metric{}
	fillMIGIdentity(&identity, mi)

	for _, val := range values {
		// Binary values expand into one metric per struct member. Values
		// without a registered layout fall through and are skipped below.
		if val.FieldType == dcgm.DCGM_FT_BINARY &&
			c.appendBinaryFieldMetrics(metrics, val, mi, readTimestamp, source, selected, labels) {
			continue
		}

		v := toString(val)
		// Filter out counters with no value and ignored fields for this entity
		if v == skipDCGMValue {
			logFieldValueSkipped(
				val,
				counterFieldNameOrUnknown(selected, val.FieldID),
				mi.Entity.EntityGroupId,
				mi.Entity.EntityId,
			)
			continue
		}
		counter, err := findCounterField(selected, val.FieldID)
		if err != nil {
			continue
		}

		if counter.IsLabel() {
			continue
		}
		attrs := map[string]string{}
		if counter.FieldID == dcgm.DCGM_FI_DEV_XID_ERRORS {
			errCode := int(val.Int64())
			attrs["err_code"] = strconv.Itoa(errCode)
			attrs["err_msg"] = xidErrorMessage(errCode)
		}

		m := Metric{
			Source:    source,
			Counter:   counter,
			Value:     v,
			Timestamp: metricTimestamp(val.TS, readTimestamp),

			UUID:         uuid,
			GPU:          gpu,
			GPUUUID:      mi.DeviceInfo.UUID,
			GPUDevice:    gpuDevice,
			GPUModelName: gpuModel,
			GPUPCIBusID:  mi.DeviceInfo.PCI.BusID,
			Hostname:     c.hostname,

			Labels:               labels,
			Attributes:           attrs,
			ParentType:           mi.ParentType,
			MigProfile:           identity.MigProfile,
			GPUInstanceID:        identity.GPUInstanceID,
			GPUComputeInstanceID: identity.GPUComputeInstanceID,
		}

		metrics[m.Counter] = append(metrics[m.Counter], m)
	}
}

// xidErrorMessage returns the description of a known XID, or the unknown-error text.
func xidErrorMessage(errCode int) string {
	if 0 <= errCode && errCode < len(xidErrCodeToText) {
		return xidErrCodeToText[errCode]
	}
	return unknownErr
}

// labelsFromValues builds labels from the label counters present in values,
// skipping failed or blank samples. A "hostname" label counter is dropped when
// hostname is empty.
func labelsFromValues(values []dcgm.FieldValue_v1, c []counters.Counter, hostname string) map[string]string {
	labels := map[string]string{}
	for _, val := range values {
		counter, err := findCounterField(c, val.FieldID)
		if err != nil || !counter.IsLabel() {
			continue
		}

		v := toString(val)
		if v == skipDCGMValue {
			continue
		}
		addMetricLabel(labels, counter, v, hostname)
	}

	return labels
}

// getGPUModel returns the model, optionally collapsing whitespace and replacing spaces with hyphens.
func getGPUModel(d dcgm.Device, replaceBlanksInModelName bool) string {
	gpuModel := d.Identifiers.Model

	if replaceBlanksInModelName {
		parts := strings.Fields(gpuModel)
		gpuModel = strings.Join(parts, " ")
		gpuModel = strings.ReplaceAll(gpuModel, " ", "-")
	}
	return gpuModel
}

// addMetricLabel stores value under the counter's field name, except that a
// "hostname" label is dropped when hostname is empty.
func addMetricLabel(labels map[string]string, counter counters.Counter, value string, hostname string) {
	if hostname == "" && strings.EqualFold(counter.FieldName, "hostname") {
		return
	}

	labels[counter.FieldName] = value
}

// toString formats an OK DCGM value by its field type. It returns skipDCGMValue
// for failed, blank, or unsupported values.
func toString(value dcgm.FieldValue_v1) string {
	if value.Status != dcgm.DCGM_ST_OK {
		return skipDCGMValue
	}

	switch value.FieldType {
	case dcgm.DCGM_FT_INT64:
		v := value.Int64()
		if isInt64Blank(v) {
			return skipDCGMValue
		}
		return strconv.FormatInt(v, 10)
	case dcgm.DCGM_FT_DOUBLE:
		v := value.Float64()
		if isFloat64Blank(v) {
			return skipDCGMValue
		}
		return strconv.FormatFloat(v, 'f', 6, 64)
	case dcgm.DCGM_FT_STRING:
		v := value.String()
		if isStringBlank(v) {
			return skipDCGMValue
		}
		return v
	}

	return skipDCGMValue
}

// SetTopologyRecheck installs the nonblocking background-check callback before
// publication. The registry never rewrites this callback while scrapes run.
func (c *DCGMCollector) SetTopologyRecheck(request func()) {
	c.topologyRecheck = request
}

// requestTopologyRecheck signals discovery without adding a native scrape call.
func (c *DCGMCollector) requestTopologyRecheck() {
	if c.topologyRecheck != nil {
		c.topologyRecheck()
	}
}

// InstalledWatchInterval reports the fastest native watch before publication.
func (c *DCGMCollector) InstalledWatchInterval() time.Duration {
	return c.watchResult.ShortestInterval()
}
