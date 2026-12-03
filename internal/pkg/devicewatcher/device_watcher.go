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

package devicewatcher

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	. "github.com/NVIDIA/dcgm-exporter/internal/pkg/logging"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/utils"
)

// DeviceWatcher resolves fields and creates watches with one captured DCGM
// client. A registry owns its resulting cleanup closures, so those closures
// always release handles through the same client that created them.
type DeviceWatcher struct {
	client dcgmprovider.DCGM
}

// WatchBinding records one successful DCGM watch. Consumers use these exact
// pairs for reads and cleanup, avoiding invalid group-by-field-group cross-products
// when a watch list has multiple scopes or split field groups.
type WatchBinding struct {
	Group      dcgm.GroupHandle
	FieldGroup dcgm.FieldHandle
}

// WatchResult owns the resources created by one or more successful watch
// requests. A caller receives it only after all requested watches succeed and
// closes it when the owning collector retires; Close is safe to call repeatedly.
type WatchResult struct {
	client      dcgmprovider.DCGM
	groups      []dcgm.GroupHandle
	fieldGroups []dcgm.FieldHandle
	bindings    []WatchBinding
	interval    time.Duration
	parts       []*WatchResult
	closeFunc   func()
	closeOnce   sync.Once
	closeErr    error
	// joinedClose counts a cleanup of this result that a joined result's
	// Close has claimed and not yet finished, so Close can wait for it.
	joinedClose sync.WaitGroup
}

// Close releases exact watches before their field groups and entity groups.
// It works for a joined result as well as one physical watch request. When a
// joined result is already releasing this result, Close waits until it is done.
func (r *WatchResult) Close() {
	if r == nil {
		return
	}

	r.closeOnce.Do(r.close)
	r.joinedClose.Wait()
}

// CloseWithError releases the result and reports restore or fatal unwatch
// failures. Deferred registry restoration reports its own failures.
func (r *WatchResult) CloseWithError() error {
	if r == nil {
		return nil
	}

	r.Close()
	return r.closeErr
}

// Bindings returns copies of the exact group and field-group pairs installed
// by this result. Event collectors use these pairs for DCGM reads.
func (r *WatchResult) Bindings() []WatchBinding {
	if r == nil {
		return nil
	}
	if len(r.parts) > 0 {
		bindings := make([]WatchBinding, 0)
		for _, part := range r.parts {
			bindings = append(bindings, part.Bindings()...)
		}
		return bindings
	}
	return append([]WatchBinding(nil), r.bindings...)
}

// ShortestInterval returns the fastest installed watch across all owned scopes.
// Zero means the result holds no watches with a recorded cadence.
func (r *WatchResult) ShortestInterval() time.Duration {
	if r == nil {
		return 0
	}

	shortest := r.interval
	for _, part := range r.parts {
		interval := part.ShortestInterval()
		if interval > 0 && (shortest == 0 || interval < shortest) {
			shortest = interval
		}
	}

	return shortest
}

// JoinWatchResults gives one result ownership of prepared or installed scopes.
func JoinWatchResults(results ...*WatchResult) *WatchResult {
	parts := make([]*WatchResult, 0, len(results))
	for _, result := range results {
		if result != nil {
			parts = append(parts, result)
		}
	}
	return &WatchResult{parts: parts}
}

// ResultFromBindings wraps already-installed, explicitly paired watches from
// a non-DCGM Watcher implementation. The closer must release exactly those
// bindings and is called at most once by Close. DeviceWatcher builds results
// directly; this constructor keeps small test doubles usable at the boundary.
func ResultFromBindings(bindings []WatchBinding, closer func()) *WatchResult {
	return &WatchResult{
		bindings:  append([]WatchBinding(nil), bindings...),
		closeFunc: closer,
	}
}

// close releases the result's resources. For a joined result it gathers the
// physical results that are still open, unwatches all of their watches
// together (see unwatchLeaves), and then destroys each result's field groups and groups in reverse
// creation order. A result built with a closer releases itself through it.
func (r *WatchResult) close() {
	var claimed []*WatchResult
	defer func() {
		for _, part := range claimed {
			part.closeErr = r.closeErr
			part.joinedClose.Done()
		}
	}()

	leaves := r.openLeaves(nil, &claimed)

	r.closeErr = unwatchLeaves(leaves)

	for index := len(leaves) - 1; index >= 0; index-- {
		leaf := leaves[index]
		if leaf.closeFunc != nil {
			leaf.closeFunc()
			continue
		}

		if leaf.client != nil {
			leaf.destroyGroups()
		}
	}
}

// openLeaves appends r's physical results to leaves in creation order. The
// caller has already claimed r; each nested part is claimed here through its
// own closeOnce, so a part that was closed earlier is skipped. Each claimed
// part is added to claimed with its joinedClose raised, and a later Close of
// it waits until the caller lowers it after the cleanup.
func (r *WatchResult) openLeaves(leaves []*WatchResult, claimed *[]*WatchResult) []*WatchResult {
	if len(r.parts) == 0 {
		return append(leaves, r)
	}

	for _, part := range r.parts {
		won := false
		part.closeOnce.Do(func() {
			part.joinedClose.Add(1)
			won = true
		})
		if won {
			*claimed = append(*claimed, part)
			leaves = part.openLeaves(leaves, claimed)
		}
	}
	return leaves
}

// unwatchBatch collects the watches of the results that share one batching
// client.
type unwatchBatch struct {
	unwatcher dcgmprovider.FieldGroupUnwatcher
	watches   []dcgmprovider.FieldGroupWatch
}

// unwatchLeaves removes the exact installed watches of every DCGM-built leaf.
// Leaves whose client implements dcgmprovider.FieldGroupUnwatcher are
// unwatched with one UnwatchFieldGroups call per client, so the client
// restores surviving watches once; other clients unwatch each binding. A field
// group may belong to a different scope than a nearby entity group, so a
// Cartesian cleanup would be invalid. It returns errors that affect continued
// collection.
func unwatchLeaves(leaves []*WatchResult) error {
	var batches []*unwatchBatch
	var failures []error
	for _, leaf := range leaves {
		if leaf.closeFunc != nil || leaf.client == nil || len(leaf.bindings) == 0 {
			continue
		}

		unwatcher, ok := leaf.client.(dcgmprovider.FieldGroupUnwatcher)
		if !ok {
			failures = append(failures, leaf.unwatchEachBinding())
			continue
		}

		batch := batchFor(&batches, unwatcher)
		for _, binding := range leaf.bindings {
			batch.watches = append(batch.watches, dcgmprovider.FieldGroupWatch{FieldGroup: binding.FieldGroup, Group: binding.Group})
		}
	}

	for _, batch := range batches {
		failures = append(failures, reportUnwatchFailures(batch.unwatcher.UnwatchFieldGroups(batch.watches)))
	}

	return errors.Join(failures...)
}

// batchFor returns the batch for unwatcher, adding a new one when no batch
// uses it yet. Batching clients are pointers, so they compare by identity.
func batchFor(batches *[]*unwatchBatch, unwatcher dcgmprovider.FieldGroupUnwatcher) *unwatchBatch {
	for _, batch := range *batches {
		if batch.unwatcher == unwatcher {
			return batch
		}
	}

	batch := &unwatchBatch{unwatcher: unwatcher}
	*batches = append(*batches, batch)
	return batch
}

// unwatchEachBinding removes r's watches one binding at a time, for a client
// that cannot unwatch in a batch, and reports fatal failures.
func (r *WatchResult) unwatchEachBinding() error {
	var failures []error
	for _, binding := range r.bindings {
		failures = append(failures, reportUnwatchFailures(r.client.UnwatchFields(binding.FieldGroup, binding.Group)))
	}

	return errors.Join(failures...)
}

// reportUnwatchFailures logs unexpected unwatch errors and returns failures
// that affect continued collection. The provider logs restoration failures.
func reportUnwatchFailures(err error) error {
	var failures []error
	for _, unwatchErr := range splitJoinedErrors(err) {
		var restoreErr *dcgmprovider.RestoreError
		if errors.As(unwatchErr, &restoreErr) {
			failures = append(failures, unwatchErr)
			continue
		}

		if dcgmerrors.IsFatalScrapeError(unwatchErr) {
			failures = append(failures, unwatchErr)
		}

		errMsg := unwatchErr.Error()
		if !strings.Contains(errMsg, DCGM_ST_NOT_CONFIGURED) &&
			!strings.Contains(errMsg, DCGM_ST_FIELD_NOT_WATCHED) {
			slog.Warn("Failed to unwatch fields", slog.String(ErrorKey, errMsg))
		}
	}

	return errors.Join(failures...)
}

// splitJoinedErrors returns the errors that errors.Join combined into err, or
// err alone when it is not a joined error. A nil err gives nil.
func splitJoinedErrors(err error) []error {
	if err == nil {
		return nil
	}

	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		return joined.Unwrap()
	}
	return []error{err}
}

// destroyGroups runs after unwatching, while the creating client remains alive.
func (r *WatchResult) destroyGroups() {
	client := r.client

	// Destroy field groups, then groups: the reverse of creation order.
	for _, fieldGroup := range r.fieldGroups {
		if err := client.FieldGroupDestroy(fieldGroup); err != nil {
			if !strings.Contains(err.Error(), DCGM_ST_NOT_CONFIGURED) {
				slog.Warn("Cannot destroy field group", slog.String(ErrorKey, err.Error()))
			}
		}
	}

	for _, group := range r.groups {
		if destroyErr := client.DestroyGroup(group); destroyErr != nil {
			if !strings.Contains(destroyErr.Error(), DCGM_ST_NOT_CONFIGURED) {
				slog.LogAttrs(
					context.Background(), slog.LevelWarn, "cannot destroy group",
					slog.Any(GroupIDKey, group),
					slog.String(ErrorKey, destroyErr.Error()),
				)
			}
		}
	}
}

// NewDeviceWatcher creates a watcher using the process's current client for
// compatibility callers. Runtime construction uses NewDeviceWatcherWithClient
// to make the creating client explicit.
func NewDeviceWatcher() *DeviceWatcher {
	return NewDeviceWatcherWithClient(dcgmprovider.Client())
}

// NewDeviceWatcherWithClient creates a watcher bound to client. The caller
// keeps client alive until all returned watch cleanup closures have completed.
func NewDeviceWatcherWithClient(client dcgmprovider.DCGM) *DeviceWatcher {
	return &DeviceWatcher{client: client}
}

// dcgmClient returns the captured client for production watchers. The fallback
// keeps zero-value watchers used by older unit tests compatible while runtime
// construction always supplies an explicit client.
func (d *DeviceWatcher) dcgmClient() dcgmprovider.DCGM {
	if d.client != nil {
		return d.client
	}
	return dcgmprovider.Client()
}

// GetDeviceFields resolves configured counters supported by entityType and
// groups the accepted fields by the extra scopes callers must watch and scrape.
func (d *DeviceWatcher) GetDeviceFields(counters []counters.Counter, entityType dcgm.Field_Entity_Group) (ResolvedFields, error) {
	var fields ResolvedFields
	var failedCount int
	for _, counter := range counters {
		meta, err := d.dcgmClient().FieldGetByID(counter.FieldID)
		if err != nil {
			failedCount++
			slog.Debug("FieldGetByID failed; skipping field", slog.Any("field_id", counter.FieldID), slog.String(ErrorKey, err.Error()))
			continue
		}

		if meta.FieldID != counter.FieldID {
			return ResolvedFields{}, fmt.Errorf("resolve field %d: metadata names field %d", counter.FieldID, meta.FieldID)
		}

		if err := fields.recordField(meta, entityType); err != nil {
			return ResolvedFields{}, err
		}
	}

	if failedCount > 0 {
		slog.Warn("Some fields were skipped because FieldGetByID failed", slog.Int("failed_count", failedCount), slog.Int("total_count", len(counters)), slog.Any("entity_type", entityType))
	}

	return fields, nil
}

// recordField validates native applicability before applying the exporter's reporting policy.
func (r *ResolvedFields) recordField(meta dcgm.FieldMeta, target dcgm.Field_Entity_Group) error {
	if target == dcgm.FE_LINK {
		return r.recordLinkField(meta)
	}

	supported, err := dcgm.FieldSupportsTarget(meta, dcgm.GroupEntityPair{EntityGroupId: target}, dcgm.GroupEntityPair{})
	if err != nil {
		return fmt.Errorf("resolve field %d for entity group %d: %w", meta.FieldID, target, err)
	}

	if supported && reportsDeclaredGroup(target, meta.EntityLevel) {
		r.Fields = append(r.Fields, meta.FieldID)
		r.recordEntityLevel(meta.FieldID, meta.EntityLevel)
	}

	return nil
}

// recordLinkField records each supported parent projection without duplicating native field classification.
func (r *ResolvedFields) recordLinkField(meta dcgm.FieldMeta) error {
	accepted := false
	for _, parentType := range []dcgm.Field_Entity_Group{dcgm.FE_GPU, dcgm.FE_SWITCH} {
		parent := dcgm.GroupEntityPair{EntityGroupId: parentType}
		target, err := dcgm.LinkEntityPair(0, parentType, 0)
		if err != nil {
			return fmt.Errorf("resolve link target for parent %d: %w", parentType, err)
		}

		supported, err := dcgm.FieldSupportsTarget(meta, target, parent)
		if err != nil {
			return fmt.Errorf("resolve field %d for link parent %d: %w", meta.FieldID, parentType, err)
		}

		if !supported || !reportsDeclaredGroup(dcgm.FE_LINK, meta.EntityLevel) {
			continue
		}

		accepted = true
		if parentType == dcgm.FE_GPU {
			r.GPULinkFields = append(r.GPULinkFields, meta.FieldID)
		} else {
			r.SwitchLinkFields = append(r.SwitchLinkFields, meta.FieldID)
		}
	}

	if accepted {
		r.Fields = append(r.Fields, meta.FieldID)
	}

	return nil
}

// reportsDeclaredGroup preserves exporter reporting scopes independently of native alias support.
func reportsDeclaredGroup(entityType, fieldLevel dcgm.Field_Entity_Group) bool {
	if fieldLevel == entityType || fieldLevel == dcgm.FE_NONE {
		return true
	}
	switch entityType {
	case dcgm.FE_GPU:
		return fieldLevel == dcgm.FE_GPU_CI || fieldLevel == dcgm.FE_GPU_I || fieldLevel == dcgm.FE_VGPU
	case dcgm.FE_CPU:
		return fieldLevel == dcgm.FE_CPU_CORE
	case dcgm.FE_LINK:
		return fieldLevel == dcgm.FE_GPU
	default:
		return false
	}
}

// recordEntityLevel adds an accepted field to the subsets its declared entity
// level calls for: compute-instance fields, fields DCGM also stores on parent
// GPUs, or GPU-level fields.
func (r *ResolvedFields) recordEntityLevel(fieldID dcgm.Short, level dcgm.Field_Entity_Group) {
	switch level {
	case dcgm.FE_GPU_CI:
		r.ComputeInstanceFields = append(r.ComputeInstanceFields, fieldID)
		if usesMultipleEntityScopes(fieldID) {
			r.FieldsAtMultipleScopes = append(r.FieldsAtMultipleScopes, fieldID)
		}
	case dcgm.FE_GPU:
		r.GPULevelFields = append(r.GPULevelFields, fieldID)
	}
}

// usesMultipleEntityScopes identifies fields whose values DCGM stores at more
// than the field metadata's entity level.
func usesMultipleEntityScopes(fieldID dcgm.Short) bool {
	return fieldID == dcgm.DCGM_FI_DEV_XID_ERRORS
}

// WatchScopes prepares an entire watch list before changing live DCGM watches.
// It releases candidate resources on failure and transfers ownership on success.
func (d *DeviceWatcher) WatchScopes(deviceInfo deviceinfo.Provider, scopes []ScopeWatch) (*WatchResult, error) {
	var results []*WatchResult
	var installs []func() error
	for _, scope := range scopes {
		if deviceInfo.InfoType() == dcgm.FE_GPU && anyDCPField(scope.FieldWatchGroups) &&
			dcpSupportActive(d.dcgmClient()) {
			// See dcpSupport: one group per set of supported profiling fields.
			var err error
			results, installs, err = d.prepareScopeByDCPSupport(results, installs, deviceInfo, scope)
			if err != nil {
				JoinWatchResults(results...).Close()
				return nil, watchScopeError(scope.Scope, err)
			}
			continue
		}

		resources := &WatchResult{client: d.dcgmClient()}
		results = append(results, resources)

		groups, err := d.createGroups(deviceInfo, scope.Scope)
		resources.groups = groups
		if err != nil {
			JoinWatchResults(results...).Close()
			return nil, watchScopeError(scope.Scope, err)
		}
		if len(groups) == 0 {
			continue
		}

		for _, fieldWatchGroup := range scope.FieldWatchGroups {
			installs, err = prepareFieldWatchGroup(installs, resources, fieldWatchGroup, deviceInfo, scope.Scope)
			if err != nil {
				JoinWatchResults(results...).Close()
				return nil, watchScopeError(scope.Scope, err)
			}
		}
	}

	// Installing can change watches shared with an active collector.
	result := JoinWatchResults(results...)
	for _, install := range installs {
		if err := install(); err != nil {
			return nil, errors.Join(err, result.CloseWithError())
		}
	}

	if len(results) == 1 {
		return results[0], nil
	}

	return result, nil
}

// prepareScopeByDCPSupport prepares one result per set of supported profiling
// fields among the scope's GPU entities. Each result's group holds only those
// entities and watches only the fields they support; a set left with no field
// to watch gets no group. Results are appended as they are created so the
// caller can close them on failure.
func (d *DeviceWatcher) prepareScopeByDCPSupport(
	results []*WatchResult,
	installs []func() error,
	deviceInfo deviceinfo.Provider,
	scope ScopeWatch,
) ([]*WatchResult, []func() error, error) {
	entities, err := EntitiesForScope(deviceInfo, scope.Scope)
	if err != nil {
		return results, installs, err
	}

	for _, partition := range partitionEntitiesByDCPSupport(d.dcgmClient(), entities) {
		fieldWatchGroups, anyField := filterWatchGroupsForSupport(scope.FieldWatchGroups, partition.supported)
		if !anyField {
			continue
		}

		resources := &WatchResult{client: d.dcgmClient()}
		results = append(results, resources)
		group, err := d.createGroupForEntities(partition.entities)
		if err != nil {
			return results, installs, err
		}
		resources.groups = []dcgm.GroupHandle{*group}

		for _, fieldWatchGroup := range fieldWatchGroups {
			installs, err = prepareFieldWatchGroup(installs, resources, fieldWatchGroup, deviceInfo, scope.Scope)
			if err != nil {
				return results, installs, err
			}
		}
	}
	return results, installs, nil
}

// watchScopeError adds the link owner when setup fails for a link scope.
func watchScopeError(scope WatchScope, err error) error {
	switch scope {
	case WatchGPULinks:
		return fmt.Errorf("watch GPU-owned links: %w", err)
	case WatchSwitchLinks:
		return fmt.Errorf("watch NVSwitch-owned links: %w", err)
	default:
		return err
	}
}

// ExplainWatchFailure adds a plain explanation to err when the hostengine
// refused some fields of groups. It uses this watcher's own DCGM client and
// returns err unchanged in every other case.
func (d *DeviceWatcher) ExplainWatchFailure(groups []FieldWatchGroup, err error) error {
	return ExplainRefusedFields(d.dcgmClient(), groups, err)
}

// prepareFieldWatchGroup creates the field groups and records how to install
// them once every scope is ready. The result owns the handles immediately.
func prepareFieldWatchGroup(
	installs []func() error,
	resources *WatchResult,
	fieldWatchGroup FieldWatchGroup,
	deviceInfo deviceinfo.Provider,
	scope WatchScope,
) ([]func() error, error) {
	fields := dedupeFields(fieldWatchGroup.Fields)
	if len(fields) == 0 {
		return installs, nil
	}

	keepAge, keepSamples := retentionWithCompatibilityDefault(
		fieldWatchGroup.MaxKeepAge,
		fieldWatchGroup.MaxKeepSamples,
	)
	client := resources.client
	interval := time.Duration(fieldWatchGroup.IntervalMSec) * time.Millisecond
	if interval > 0 && (resources.interval == 0 || interval < resources.interval) {
		resources.interval = interval
	}

	updateFreqInUsec := fieldWatchGroup.IntervalMSec * 1000
	fieldChunks := chunkFields(fields, maxFieldIDsPerFieldGroup)
	chunkCount := len(fieldChunks)
	fieldOffset := 0
	for chunkIndex, chunk := range fieldChunks {
		logSplitFieldWatchGroup(fieldWatchGroup.Name, len(fields), chunkIndex+1, chunkCount, len(chunk))

		fieldGroup, createErr := newFieldGroupWithClient(client, chunk)
		if createErr != nil {
			return nil, newFieldGroupCreateError(
				fieldWatchGroup.Name,
				chunkIndex+1,
				chunkCount,
				fieldOffset+1,
				fieldOffset+len(chunk),
				createErr,
			)
		}
		resources.fieldGroups = append(resources.fieldGroups, fieldGroup)
		fieldOffset += len(chunk)

		installs = append(installs, func() error {
			for _, group := range resources.groups {
				logWatchFieldsCall(client, deviceInfo, group, fieldGroup, chunk)
				watchErr := watchFieldGroup(client, group, fieldGroup, updateFreqInUsec, keepAge, keepSamples)
				if watchErr != nil {
					watchErr = dcgmerrors.ExplainWatchInterval(
						watchErr,
						interval,
						fieldWatchGroup.intervalSource(),
					)
					logWatchFieldsFailure(client, deviceInfo, group, fieldGroup, chunk, watchErr)
					return watchScopeError(scope, fmt.Errorf(
						"watch fields for logical group %q chunk %d/%d (group_handle=%d, field_group_handle=%d): %w",
						fieldWatchGroup.Name,
						chunkIndex+1,
						chunkCount,
						group.GetHandle(),
						fieldGroup.GetHandle(),
						watchErr,
					))
				}
				resources.bindings = append(resources.bindings, WatchBinding{Group: group, FieldGroup: fieldGroup})
			}

			return nil
		})
	}

	return installs, nil
}

// createGroups resolves the group construction strategy for a device type and
// scope. Link and CPU-core groups use their own topology rules; other entities
// use the named scope to decide which GPU entities belong in the group.
func (d *DeviceWatcher) createGroups(
	deviceInfo deviceinfo.Provider,
	scope WatchScope,
) ([]dcgm.GroupHandle, error) {
	switch deviceInfo.InfoType() {
	case dcgm.FE_LINK:
		return d.createNVLinkGroups(deviceInfo, scope)
	case dcgm.FE_CPU_CORE:
		return d.createCPUCoreGroups(deviceInfo)
	default:
		group, err := d.createGenericGroup(deviceInfo, scope)
		if err != nil {
			return nil, err
		}
		if group == nil {
			return nil, nil
		}
		return []dcgm.GroupHandle{*group}, nil
	}
}

// createGenericGroup creates a group for the named scope's selected entities.
func (d *DeviceWatcher) createGenericGroup(
	deviceInfo deviceinfo.Provider,
	scope WatchScope,
) (*dcgm.GroupHandle, error) {
	monitoringInfo, err := EntitiesForScope(deviceInfo, scope)
	if err != nil {
		return nil, err
	}
	return d.createGroupForEntities(monitoringInfo)
}

// createGroupForEntities creates one group containing exactly monitoringInfo.
// It returns nil without a group when monitoringInfo is empty.
func (d *DeviceWatcher) createGroupForEntities(monitoringInfo []devicemonitoring.Info) (*dcgm.GroupHandle, error) {
	if len(monitoringInfo) == 0 {
		return nil, nil
	}

	groupID, err := createGroupWithClient(d.dcgmClient())
	if err != nil {
		return nil, err
	}

	for _, mi := range monitoringInfo {
		if err := d.dcgmClient().AddEntityToGroup(groupID, mi.Entity.EntityGroupId, mi.Entity.EntityId); err != nil {
			if destroyErr := d.dcgmClient().DestroyGroup(groupID); destroyErr != nil {
				slog.Warn("Cannot destroy group after failed entity setup", slog.String(ErrorKey, destroyErr.Error()))
			}
			return nil, err
		}
	}

	return &groupID, nil
}

// EntitiesForScope gives watches and reads the same device selection.
func EntitiesForScope(deviceInfo deviceinfo.Provider, scope WatchScope) ([]devicemonitoring.Info, error) {
	switch scope {
	case WatchGPULinks, WatchSwitchLinks:
		parent := dcgm.FE_GPU
		if scope == WatchSwitchLinks {
			parent = dcgm.FE_SWITCH
		}
		var links []devicemonitoring.Info
		for _, entity := range devicemonitoring.GetMonitoredEntities(deviceInfo) {
			if entity.Entity.EntityGroupId == dcgm.FE_LINK && entity.ParentType == parent {
				links = append(links, entity)
			}
		}
		return links, nil
	case WatchConfiguredEntities:
		return devicemonitoring.GetMonitoredEntities(deviceInfo), nil
	case WatchComputeInstanceEntities:
		return devicemonitoring.GetMonitoredEntitiesForComputeInstanceFields(deviceInfo), nil
	case WatchUnselectedParentGPUs:
		return devicemonitoring.GetParentGPUsForMonitoredGPUInstances(deviceInfo), nil
	case WatchAllGPUEntities:
		return devicemonitoring.GetMonitoredEntitiesAtAllGPUScopes(deviceInfo), nil
	case WatchPhysicalGPUs:
		return devicemonitoring.GetPhysicalGPUs(deviceInfo), nil
	case WatchSelectedGPUs:
		return selectedEntitiesOfType(deviceInfo, dcgm.FE_GPU), nil
	case WatchGPUInstances:
		return selectedEntitiesOfType(deviceInfo, dcgm.FE_GPU_I), nil
	case WatchOnlyComputeInstances:
		return selectedEntitiesOfType(deviceInfo, dcgm.FE_GPU_CI), nil
	default:
		return nil, fmt.Errorf("unsupported watch scope %d", scope)
	}
}

// selectedEntitiesOfType narrows the monitored selection to one GPU, GI, or CI entity type.
func selectedEntitiesOfType(deviceInfo deviceinfo.Provider, entityType dcgm.Field_Entity_Group) []devicemonitoring.Info {
	var selected []devicemonitoring.Info
	for _, entity := range devicemonitoring.GetMonitoredEntitiesIncludingComputeInstances(deviceInfo) {
		if entity.Entity.EntityGroupId == entityType {
			selected = append(selected, entity)
		}
	}
	return selected
}

// entityGroupFiller hands out the group for each next entity of a scope and
// creates a new group only when the current one has been handed out
// dcgm.DCGM_GROUP_MAX_ENTITIES times, so a scope uses as few groups as the
// limit allows. It creates groups through result's client and records them in
// result, which owns their cleanup; callers add entities through the same
// client.
type entityGroupFiller struct {
	result  *WatchResult
	current dcgm.GroupHandle
	count   int
}

// nextGroup returns the group for the next entity, creating one when the
// current group is full or none exists yet. An entity DCGM later refuses still
// counts toward the limit.
func (f *entityGroupFiller) nextGroup() (dcgm.GroupHandle, error) {
	if f.count%dcgm.DCGM_GROUP_MAX_ENTITIES == 0 {
		group, err := createGroupWithClient(f.result.client)
		if err != nil {
			return dcgm.GroupHandle{}, err
		}

		f.current = group
		f.result.groups = append(f.result.groups, group)
	}

	f.count++
	return f.current, nil
}

// createCPUCoreGroups puts the watched cores of every watched CPU into shared
// groups, each filled up to the DCGM group limit.
func (d *DeviceWatcher) createCPUCoreGroups(deviceInfo deviceinfo.Provider) ([]dcgm.GroupHandle, error) {
	result := &WatchResult{client: d.dcgmClient()}
	filler := &entityGroupFiller{result: result}

	for _, cpu := range deviceInfo.CPUs() {
		if !deviceInfo.IsCPUWatched(cpu.EntityId) {
			continue
		}

		if err := d.addCPUCores(filler, cpu, deviceInfo); err != nil {
			result.Close()
			return nil, err
		}
	}
	return result.groups, nil
}

// addCPUCores adds one CPU's watched cores to the groups filler hands out;
// the caller owns failure cleanup.
func (d *DeviceWatcher) addCPUCores(
	filler *entityGroupFiller, cpu deviceinfo.CPUInfo, deviceInfo deviceinfo.Provider,
) error {
	client := filler.result.client

	for _, core := range cpu.Cores {
		if !deviceInfo.IsCoreWatched(core, cpu.EntityId) {
			continue
		}

		groupID, err := filler.nextGroup()
		if err != nil {
			return err
		}

		if err := client.AddEntityToGroup(groupID, dcgm.FE_CPU_CORE, core); err != nil {
			return err
		}
	}
	return nil
}

// createNVLinkGroups fills groups up to the DCGM limit for the requested scope.
// WatchGPULinks selects GPU links; WatchSwitchLinks selects watched switch links.
// Other scopes retain the combined selection of both parent types.
func (d *DeviceWatcher) createNVLinkGroups(deviceInfo deviceinfo.Provider, scope WatchScope) ([]dcgm.GroupHandle, error) {
	result := &WatchResult{client: d.dcgmClient()}

	gpuLinks := &entityGroupFiller{result: result}
	for _, gpu := range deviceInfo.GPUs() {
		if scope == WatchSwitchLinks || gpu.Status == dcgm.EntityStatusDetached {
			continue
		}

		if err := d.addGPUNVLinks(gpuLinks, gpu); err != nil {
			result.Close()
			return nil, err
		}
	}

	switchLinks := &entityGroupFiller{result: result}
	for _, sw := range deviceInfo.Switches() {
		if scope == WatchGPULinks || !deviceInfo.IsSwitchWatched(sw.EntityId) {
			continue
		}

		if err := d.addSwitchNVLinks(switchLinks, deviceInfo, sw); err != nil {
			result.Close()
			return nil, err
		}
	}
	return result.groups, nil
}

// addGPUNVLinks adds the GPU's supported links to the groups filler hands
// out. Links DCGM refuses are logged and skipped; only group-creation errors
// are returned.
func (d *DeviceWatcher) addGPUNVLinks(filler *entityGroupFiller, gpu deviceinfo.GPUInfo) error {
	client := filler.result.client

	for _, link := range gpu.NvLinks {
		if link.State == dcgm.LS_NOT_SUPPORTED {
			continue
		}

		groupID, err := filler.nextGroup()
		if err != nil {
			return err
		}

		if err := client.AddLinkEntityToGroup(groupID, link.Index, dcgm.FE_GPU, gpu.DeviceInfo.GPU); err != nil {
			slog.Warn(fmt.Sprintf("could not add link %d on GPU %d to group %d: %s", link.Index, gpu.DeviceInfo.GPU, groupID, err))
		}
	}
	return nil
}

// addSwitchNVLinks adds the switch's watched, up links to the groups filler
// hands out. Links DCGM refuses are logged and skipped; only group-creation
// errors are returned.
func (d *DeviceWatcher) addSwitchNVLinks(
	filler *entityGroupFiller, deviceInfo deviceinfo.Provider, sw deviceinfo.SwitchInfo,
) error {
	client := filler.result.client

	for _, link := range sw.NvLinks {
		if link.State != dcgm.LS_UP || !deviceInfo.IsLinkWatched(link.Index, sw.EntityId) {
			continue
		}

		groupID, err := filler.nextGroup()
		if err != nil {
			return err
		}

		if err := client.AddLinkEntityToGroup(groupID, link.Index, dcgm.FE_SWITCH, link.ParentId); err != nil {
			slog.Warn(fmt.Sprintf("could not add link %d on NvSwitch %d to group %d: %s", link.Index, link.ParentId, groupID, err))
		}
	}
	return nil
}

// newFieldGroupWithClient creates one deduplicated field group through the
// client that will later destroy it as part of the containing WatchResult.
func newFieldGroupWithClient(client dcgmprovider.DCGM, deviceFields []dcgm.Short) (dcgm.FieldHandle, error) {
	newFieldGroupNumber, err := utils.RandUint64()
	if err != nil {
		return dcgm.FieldHandle{}, err
	}
	return client.FieldGroupCreate(
		fmt.Sprintf("gpu-collector-fieldgroup-%d", newFieldGroupNumber),
		dedupeFields(deviceFields),
	)
}

// dedupeFields removes repeated field IDs while preserving their first-seen order.
func dedupeFields(fields []dcgm.Short) []dcgm.Short {
	if len(fields) == 0 {
		return nil
	}

	seen := make(map[dcgm.Short]struct{}, len(fields))
	deduped := make([]dcgm.Short, 0, len(fields))
	for _, field := range fields {
		if _, ok := seen[field]; ok {
			continue
		}
		seen[field] = struct{}{}
		deduped = append(deduped, field)
	}

	return deduped
}

// logWatchFieldsCall records the exact watch call and resolves field names
// through the same client that will own the created handles.
func logWatchFieldsCall(
	client dcgmprovider.DCGM,
	deviceInfo deviceinfo.Provider,
	group dcgm.GroupHandle,
	fieldGroup dcgm.FieldHandle,
	fieldIDs []dcgm.Short,
) {
	if !slog.Default().Enabled(context.Background(), slog.LevelDebug) {
		return
	}

	slog.LogAttrs(
		context.Background(),
		slog.LevelDebug,
		"Watching DCGM fields",
		watchLogAttrs(client, deviceInfo, group, fieldGroup, fieldIDs)...,
	)
}

// logWatchFieldsFailure records a failed watch call with the creating client's
// field metadata, keeping diagnostics in the same generation as the failure.
func logWatchFieldsFailure(
	client dcgmprovider.DCGM,
	deviceInfo deviceinfo.Provider,
	group dcgm.GroupHandle,
	fieldGroup dcgm.FieldHandle,
	fieldIDs []dcgm.Short,
	err error,
) {
	attrs := append(
		watchLogAttrs(client, deviceInfo, group, fieldGroup, fieldIDs),
		slog.String(ErrorKey, err.Error()),
	)
	slog.LogAttrs(context.Background(), slog.LevelError, "Failed to watch DCGM fields", attrs...)
}

// watchLogAttrs builds structured watch diagnostics from one captured client.
func watchLogAttrs(
	client dcgmprovider.DCGM,
	deviceInfo deviceinfo.Provider,
	group dcgm.GroupHandle,
	fieldGroup dcgm.FieldHandle,
	fieldIDs []dcgm.Short,
) []slog.Attr {
	options := deviceOptionsForInfoType(deviceInfo)
	return []slog.Attr{
		slog.String("entity_type", deviceInfo.InfoType().String()),
		slog.Any(GroupIDKey, group),
		slog.Any("field_group", fieldGroup),
		slog.Any("field_ids", fieldIDs),
		slog.Any("field_names", fieldNames(client, fieldIDs)),
		slog.String("device_option_mode", deviceOptionMode(options)),
		slog.Any("device_options", options),
	}
}

// fieldNames resolves field IDs through the client that owns the active watch
// so diagnostics do not accidentally consult a replacement DCGM session.
func fieldNames(client dcgmprovider.DCGM, fieldIDs []dcgm.Short) []string {
	names := make([]string, 0, len(fieldIDs))
	if client == nil {
		return names
	}

	for _, fieldID := range fieldIDs {
		meta, err := client.FieldGetByID(fieldID)
		if err == nil && meta.Tag != "" {
			names = append(names, meta.Tag)
		}
	}

	return names
}

// deviceOptionsForInfoType returns the device-selection options for the provider's entity type.
func deviceOptionsForInfoType(deviceInfo deviceinfo.Provider) appconfig.DeviceOptions {
	switch deviceInfo.InfoType() {
	case dcgm.FE_SWITCH, dcgm.FE_LINK:
		return deviceInfo.SOpts()
	case dcgm.FE_CPU, dcgm.FE_CPU_CORE:
		return deviceInfo.COpts()
	default:
		return deviceInfo.GOpts()
	}
}

// deviceOptionMode maps device options to the short mode recorded in watch diagnostics.
func deviceOptionMode(options appconfig.DeviceOptions) string {
	switch {
	case options.Flex:
		return "f"
	case len(options.MajorRange) > 0:
		return "g"
	case len(options.MinorRange) > 0:
		return "i"
	default:
		return ""
	}
}

// watchFieldGroup installs one resolved field-group policy with DCGM. Watch
// calls it for each exact group and field-group pair it installs. See
// dcgmprovider.DCGM.WatchFieldsWithGroupExNoRefresh for what DCGM samples
// when the watch starts.
func watchFieldGroup(
	client dcgmprovider.DCGM,
	group dcgm.GroupHandle,
	field dcgm.FieldHandle,
	updateFreq int64,
	keepAge float64,
	keepSamples int32,
) error {
	return client.WatchFieldsWithGroupExNoRefresh(field, group, updateFreq, keepAge, keepSamples)
}

// retentionWithCompatibilityDefault preserves the policy used before FieldWatchGroup carried retention fields.
// Runtime configuration rejects an explicit 0/0 policy before watch groups reach this package.
func retentionWithCompatibilityDefault(keepAge float64, keepSamples int32) (float64, int32) {
	if keepAge == 0 && keepSamples == 0 {
		return maxKeepAge, maxKeepSamples
	}
	return keepAge, keepSamples
}

// createGroupWithClient creates one group with the client that owns its
// containing WatchResult. The result later destroys the handle on that client.
func createGroupWithClient(client dcgmprovider.DCGM) (dcgm.GroupHandle, error) {
	newGroupNumber, err := utils.RandUint64()
	if err != nil {
		return dcgm.GroupHandle{}, err
	}

	groupID, err := client.CreateGroup(fmt.Sprintf("gpu-collector-group-%d", newGroupNumber))
	if err != nil {
		return dcgm.GroupHandle{}, err
	}
	return groupID, nil
}
