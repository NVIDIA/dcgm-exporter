/*
 * Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

package devicewatchlistmanager

import (
	"fmt"
	"slices"
	"sync"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicemonitoring"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicewatcher"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/signalcatalog"
)

// watchPolicy holds the interval and history limits shared by a field group.
type watchPolicy struct {
	name       string
	sources    []string
	interval   int64
	maxAge     float64
	maxSamples int32
}

// watchPolicyKey is the part of a watchPolicy that decides whether two fields
// can share one watch.
type watchPolicyKey struct {
	interval   int64
	maxAge     float64
	maxSamples int32
}

// mergeWatchGroups adds OTLP fields while preserving Prometheus watch policies.
func mergeWatchGroups(prometheus, selected []devicewatcher.FieldWatchGroup) ([]devicewatcher.FieldWatchGroup, error) {
	if len(selected) == 0 {
		return prometheus, nil
	}

	policies := make(map[dcgm.Short]watchPolicy)
	order := addWatchPolicies(policies, nil, selected)
	for _, group := range prometheus {
		policy := watchPolicy{
			name: group.Name, sources: group.IntervalSources, interval: group.IntervalMSec,
			maxAge: group.MaxKeepAge, maxSamples: group.MaxKeepSamples,
		}
		for _, field := range group.Fields {
			policies[field] = policy
		}
	}

	order = unionFields(groupFields(prometheus), order)
	groups := make([]devicewatcher.FieldWatchGroup, 0)
	positions := make(map[watchPolicyKey]int)
	for _, field := range order {
		policy := policies[field]
		if policy.interval <= 0 || policy.maxAge < 0 || policy.maxSamples < 0 || (policy.maxAge == 0 && policy.maxSamples == 0) {
			return nil, fmt.Errorf(
				"field %d has invalid merged watch policy from %q: interval=%dms, max age=%gs, max samples=%d; "+
					"interval must be positive, limits nonnegative, and at least one history limit must be finite",
				field, policy.name, policy.interval, policy.maxAge, policy.maxSamples,
			)
		}

		key := watchPolicyKey{interval: policy.interval, maxAge: policy.maxAge, maxSamples: policy.maxSamples}
		index, exists := positions[key]
		if !exists {
			index = len(groups)
			positions[key] = index
			groups = append(groups, devicewatcher.FieldWatchGroup{
				Name: policy.name, IntervalMSec: policy.interval,
				MaxKeepAge: policy.maxAge, MaxKeepSamples: policy.maxSamples,
			})
		}
		// Fields with the same policy share one watch, so it names every
		// setting that asked for its interval.
		groups[index].IntervalSources = mergeIntervalSources(groups[index].IntervalSources, policy.sources)
		groups[index].Fields = append(groups[index].Fields, field)
	}

	return groups, nil
}

// addWatchPolicies resolves overlapping OTLP collection requests in first-seen field order.
func addWatchPolicies(policies map[dcgm.Short]watchPolicy, order []dcgm.Short, groups []devicewatcher.FieldWatchGroup) []dcgm.Short {
	for _, group := range groups {
		incoming := watchPolicy{
			name: group.Name, sources: group.IntervalSources, interval: group.IntervalMSec,
			maxAge: group.MaxKeepAge, maxSamples: group.MaxKeepSamples,
		}
		for _, field := range group.Fields {
			policy, exists := policies[field]
			if !exists {
				order = append(order, field)
				policies[field] = incoming
				continue
			}

			// The fastest interval wins, so the error for a rejected interval
			// names the request that asked for it.
			switch {
			case incoming.interval < policy.interval:
				policy.interval = incoming.interval
				policy.sources = incoming.sources
			case incoming.interval == policy.interval:
				policy.sources = mergeIntervalSources(policy.sources, incoming.sources)
			}
			policy.maxAge = mergeRetentionBound(policy.maxAge, incoming.maxAge)
			policy.maxSamples = mergeRetentionBound(policy.maxSamples, incoming.maxSamples)
			if policy.maxAge == 0 && policy.maxSamples == 0 {
				policy.name += " and " + incoming.name
			}
			policies[field] = policy
		}
	}

	return order
}

// mergeIntervalSources returns a new list of the settings in sources followed
// by those in more, each named once, or nil when there are none. It never
// writes into either input, which other fields' policies may share.
func mergeIntervalSources(sources, more []string) []string {
	var merged []string
	for _, source := range slices.Concat(sources, more) {
		if source != "" && !slices.Contains(merged, source) {
			merged = append(merged, source)
		}
	}

	return merged
}

// mergeRetentionBound selects the larger limit, with zero retaining its unbounded meaning.
func mergeRetentionBound[T ~int32 | ~float64](a, b T) T {
	if a == 0 || b == 0 {
		return 0
	}

	return max(a, b)
}

// gpuWatchScopes keeps physical-GPU reads before instance reads so instance
// identities can reuse PCIe attributes collected from their parent GPU.
var gpuWatchScopes = []devicewatcher.WatchScope{
	devicewatcher.WatchSelectedGPUs,
	devicewatcher.WatchUnselectedParentGPUs,
	devicewatcher.WatchGPUInstances,
	devicewatcher.WatchOnlyComputeInstances,
}

// scopedWatchGroups is one scope of a watch plan: the entities it covers, the
// watch groups installed on them, and the configured fields reported from
// them.
type scopedWatchGroups struct {
	scope  devicewatcher.WatchScope
	groups []devicewatcher.FieldWatchGroup
	// reportedFields are the configured metric and label fields reported from
	// this scope. Fields watched only for OTLP collections are read but not
	// reported.
	reportedFields []dcgm.Short
}

// MaxReadFields is the native latest-value request's field-ID capacity.
const MaxReadFields = 128

// ReadLayout holds immutable native field batches shared by entities in one resolved scope.
type ReadLayout struct {
	Batches [][]dcgm.Short
}

// ReadRequest is one entity a scrape reads and the fields it reads there.
type ReadRequest struct {
	Entity devicemonitoring.Info
	// NativeEntity is the checked request key; Entity retains the local output identity.
	NativeEntity dcgm.GroupEntityPair
	// Layout is shared and immutable, like the field lists below.
	Layout *ReadLayout
	// Fields are every field read on the entity.
	Fields []dcgm.Short
	// ReportedFields are the configured metric and label fields that the
	// scrape reports from the entity. They are a subset of Fields.
	ReportedFields []dcgm.Short
}

// readCache holds the reads of one watch plan. A list's device topology does
// not change, so the reads are built once, on first use, and shared by copies
// of the list.
type readCache struct {
	once     sync.Once
	reads    []ReadRequest
	entities []devicemonitoring.Info
	err      error
}

// HasOTLPWatches reports whether OTLP watch collections added fields or
// policies to this list's watch plan.
func (d *WatchList) HasOTLPWatches() bool {
	return d.otlpWatches
}

// setLinkWatchPlan partitions link fields by parent while retaining each field's policy.
func (d *WatchList) setLinkWatchPlan(device, labels devicewatcher.ResolvedFields) {
	var plan []scopedWatchGroups
	for _, projection := range []struct {
		scope          devicewatcher.WatchScope
		fields, labels []dcgm.Short
	}{
		{devicewatcher.WatchGPULinks, device.GPULinkFields, labels.GPULinkFields},
		{devicewatcher.WatchSwitchLinks, device.SwitchLinkFields, labels.SwitchLinkFields},
	} {
		if len(projection.fields) == 0 {
			continue
		}

		fields := buildWatchFields(projection.fields, projection.labels)
		plan = append(plan, scopedWatchGroups{
			scope: projection.scope, groups: d.fieldWatchGroupsForFields(fields),
			reportedFields: fields,
		})
	}
	d.setPlan(plan)
}

// Reads returns, for each entity in the watch plan, the fields read from it,
// physical GPUs first. Entities whose scope holds none of the list's fields
// are not read. The reads are built once per plan; callers get their own
// slice and must not change the field lists in it.
func (d *WatchList) Reads() ([]ReadRequest, error) {
	cache := d.cachedReads()
	if cache.err != nil {
		return nil, cache.err
	}

	return slices.Clone(cache.reads), nil
}

// MonitoredEntities lists the entities this list reads, in read order. The
// list is built once per plan; callers get their own slice.
func (d *WatchList) MonitoredEntities() ([]devicemonitoring.Info, error) {
	cache := d.cachedReads()
	if cache.err != nil {
		return nil, cache.err
	}

	return slices.Clone(cache.entities), nil
}

// cachedReads builds the reads of the current plan on first use. Concurrent
// scrapes share one build.
func (d *WatchList) cachedReads() *readCache {
	cache := d.reads
	if cache == nil {
		// A list built without a plan, such as a zero WatchList, reads nothing.
		return &readCache{}
	}

	cache.once.Do(func() {
		cache.reads, cache.err = d.buildReads()
		if cache.err != nil {
			return
		}

		cache.entities = make([]devicemonitoring.Info, 0, len(cache.reads))
		for _, read := range cache.reads {
			cache.entities = append(cache.entities, read.Entity)
		}
	})
	return cache
}

// buildReads lists the entities of every scope in the plan with the fields
// read on them. Field lists are capped so appending to one cannot change
// another read's list.
func (d *WatchList) buildReads() ([]ReadRequest, error) {
	filter, _ := d.watcher.(devicewatcher.ReadFieldFilter)
	var reads []ReadRequest
	for _, scoped := range d.scopedWatchGroups {
		entities, err := devicewatcher.EntitiesForScope(d.deviceInfo, scoped.scope)
		if err != nil {
			return nil, fmt.Errorf("list the entities of watch scope %d: %w", scoped.scope, err)
		}

		fields := slices.Clip(groupFields(scoped.groups))
		reported := slices.Clip(scoped.reportedFields)
		layout := &ReadLayout{Batches: ReadFieldBatches(fields)}
		// Entities whose watches hold fewer fields read only those; entities
		// with the same field list share one layout.
		narrowed := make(map[string]entityReadFields)
		for _, entity := range entities {
			native := entity.Entity
			if native.EntityGroupId == dcgm.FE_LINK {
				native, err = dcgm.LinkEntityPair(entity.Entity.EntityId, entity.ParentType, entity.ParentId)
				if err != nil {
					return nil, fmt.Errorf("resolve link %d under parent %d/%d: %w", entity.Entity.EntityId, entity.ParentType, entity.ParentId, err)
				}
			}
			read := ReadRequest{Entity: entity, NativeEntity: native, Layout: layout, Fields: fields, ReportedFields: reported}
			if filter != nil {
				read.Layout, read.Fields, read.ReportedFields = narrowedReadFields(filter, entity, read, narrowed)
			}
			reads = append(reads, read)
		}
	}

	// Instances take GPU-level labels and PCIe identity from their physical
	// GPU, so physical GPUs are read first.
	slices.SortStableFunc(reads, func(a, b ReadRequest) int {
		return physicalGPUFirst(a.Entity) - physicalGPUFirst(b.Entity)
	})
	return reads, nil
}

// entityReadFields is a narrowed field list with its read layout.
type entityReadFields struct {
	layout           *ReadLayout
	fields, reported []dcgm.Short
}

// narrowedReadFields applies filter to a read's field lists. It returns the
// read's own layout and lists when filter drops nothing, and otherwise shares
// one layout among the entities that narrow to the same fields.
func narrowedReadFields(
	filter devicewatcher.ReadFieldFilter,
	entity devicemonitoring.Info,
	read ReadRequest,
	narrowed map[string]entityReadFields,
) (*ReadLayout, []dcgm.Short, []dcgm.Short) {
	fields := filter.ReadFields(entity, read.Fields)
	if len(fields) == len(read.Fields) {
		return read.Layout, read.Fields, read.ReportedFields
	}

	key := fmt.Sprint(fields)
	if cached, ok := narrowed[key]; ok {
		return cached.layout, cached.fields, cached.reported
	}
	cached := entityReadFields{
		fields:   slices.Clip(fields),
		reported: slices.Clip(filter.ReadFields(entity, read.ReportedFields)),
	}
	cached.layout = &ReadLayout{Batches: ReadFieldBatches(cached.fields)}
	narrowed[key] = cached
	return cached.layout, cached.fields, cached.reported
}

// ReadFieldBatches divides an immutable field list into native-sized slices without copying field IDs.
func ReadFieldBatches(fields []dcgm.Short) [][]dcgm.Short {
	batches := make([][]dcgm.Short, 0, (len(fields)+MaxReadFields-1)/MaxReadFields)
	for start := 0; start < len(fields); start += MaxReadFields {
		end := min(start+MaxReadFields, len(fields))
		batches = append(batches, fields[start:end:end])
	}
	return batches
}

// physicalGPUFirst orders physical GPUs before every other entity.
func physicalGPUFirst(entity devicemonitoring.Info) int {
	if entity.Entity.EntityGroupId == dcgm.FE_GPU {
		return 0
	}
	return 1
}

// setPlan replaces the watch plan and starts a new read cache for it.
func (d *WatchList) setPlan(plan []scopedWatchGroups) {
	d.scopedWatchGroups = plan
	d.reads = &readCache{}
}

// groupFields returns field IDs once, in their first-seen order.
func groupFields(groups []devicewatcher.FieldWatchGroup) []dcgm.Short {
	var fields []dcgm.Short
	for _, group := range groups {
		fields = append(fields, group.Fields...)
	}

	return dedupeFields(fields)
}

// combinedScopes maps sets of disjoint GPU scopes to the one scope that
// covers exactly the same entities.
var combinedScopes = []struct {
	scope devicewatcher.WatchScope
	parts []devicewatcher.WatchScope
}{
	{devicewatcher.WatchConfiguredEntities, []devicewatcher.WatchScope{
		devicewatcher.WatchSelectedGPUs, devicewatcher.WatchGPUInstances,
	}},
	{devicewatcher.WatchComputeInstanceEntities, []devicewatcher.WatchScope{
		devicewatcher.WatchSelectedGPUs, devicewatcher.WatchOnlyComputeInstances,
	}},
	{devicewatcher.WatchPhysicalGPUs, []devicewatcher.WatchScope{
		devicewatcher.WatchSelectedGPUs, devicewatcher.WatchUnselectedParentGPUs,
	}},
	{devicewatcher.WatchAllGPUEntities, []devicewatcher.WatchScope{
		devicewatcher.WatchSelectedGPUs, devicewatcher.WatchUnselectedParentGPUs,
		devicewatcher.WatchGPUInstances, devicewatcher.WatchOnlyComputeInstances,
	}},
}

// resolvedPlan lists the scopes this list watches and reads, each with the
// fields DCGM holds there: selected GPUs hold every field, GPU instances the
// fields that are neither compute-instance-only nor GPU-level, compute
// instances their own fields, and unselected parent GPUs the GPU-level fields
// and the fields DCGM also keeps on parent GPUs. GPU-level fields are split
// out only when GPU instances are selected. Scopes without a metric field are
// left out, and scopes with equal groups are combined.
func (d *WatchList) resolvedPlan() []scopedWatchGroups {
	if d.IsEmpty() {
		return nil
	}

	entityType := dcgm.FE_NONE
	if d.deviceInfo != nil {
		entityType = d.deviceInfo.InfoType()
	}
	if entityType != dcgm.FE_GPU && entityType != dcgm.FE_NONE {
		groups := d.fieldWatchGroupsForFields(d.watchFields)
		if len(groups) == 0 {
			return nil
		}
		return []scopedWatchGroups{{scope: devicewatcher.WatchConfiguredEntities, groups: groups, reportedFields: groupFields(groups)}}
	}

	prometheus := d.prometheusGroups()
	return scopePlan(prometheus, prometheus)
}

// scopePlan builds a plan from the groups of each disjoint GPU scope, in the
// order of gpuWatchScopes, and combines the scopes when they all have the same
// groups. reported holds the configured groups of each scope, whose fields are
// reported from it.
func scopePlan(groups, reported map[devicewatcher.WatchScope][]devicewatcher.FieldWatchGroup) []scopedWatchGroups {
	var plan []scopedWatchGroups
	for _, scope := range gpuWatchScopes {
		if len(groups[scope]) == 0 {
			continue
		}

		plan = append(plan, scopedWatchGroups{scope: scope, groups: groups[scope], reportedFields: groupFields(reported[scope])})
	}

	return combineScopes(plan)
}

// combineScopes replaces each set of disjoint scopes that use the same watch
// groups and report the same fields with the one scope covering the same
// entities, so DCGM needs one native group instead of one per scope. A
// combined scope takes the place of its first part, and scopes without a
// match keep their place.
func combineScopes(plan []scopedWatchGroups) []scopedWatchGroups {
	if len(plan) < 2 {
		return plan
	}

	combinedPlan := make([]scopedWatchGroups, 0, len(plan))
	used := make([]bool, len(plan))
	for first := range plan {
		if used[first] {
			continue
		}

		// Collect the later scopes that match this one exactly.
		parts := []int{first}
		for next := first + 1; next < len(plan); next++ {
			if !used[next] && sameScopeContent(plan[first], plan[next]) {
				parts = append(parts, next)
			}
		}

		scoped := plan[first]
		if scope, ok := coveringScope(plan, parts); ok {
			scoped.scope = scope
			for _, part := range parts {
				used[part] = true
			}
		}
		used[first] = true
		combinedPlan = append(combinedPlan, scoped)
	}
	return combinedPlan
}

// scopeParts returns the disjoint GPU scopes that a combined scope covers,
// or the scope itself when it is not a combined one.
func scopeParts(scope devicewatcher.WatchScope) []devicewatcher.WatchScope {
	for _, combined := range combinedScopes {
		if combined.scope == scope {
			return combined.parts
		}
	}
	return []devicewatcher.WatchScope{scope}
}

// sameScopeContent reports whether two scopes watch the same groups and
// report the same fields.
func sameScopeContent(first, second scopedWatchGroups) bool {
	return sameWatchGroups(first.groups, second.groups) && slices.Equal(first.reportedFields, second.reportedFields)
}

// coveringScope returns the one scope that covers exactly the entities of
// the plan scopes at parts, and false when no single scope does.
func coveringScope(plan []scopedWatchGroups, parts []int) (devicewatcher.WatchScope, bool) {
	if len(parts) < 2 {
		return 0, false
	}

	scopes := make([]devicewatcher.WatchScope, 0, len(parts))
	for _, part := range parts {
		scopes = append(scopes, plan[part].scope)
	}
	slices.Sort(scopes)

	for _, combined := range combinedScopes {
		if slices.Equal(scopes, slices.Sorted(slices.Values(combined.parts))) {
			return combined.scope, true
		}
	}
	return 0, false
}

// sameWatchGroups reports whether two group lists watch the same fields with the same policies.
func sameWatchGroups(first, second []devicewatcher.FieldWatchGroup) bool {
	return slices.EqualFunc(first, second, func(a, b devicewatcher.FieldWatchGroup) bool {
		return a.Name == b.Name && a.IntervalMSec == b.IntervalMSec && a.MaxKeepAge == b.MaxKeepAge &&
			a.MaxKeepSamples == b.MaxKeepSamples && slices.Equal(a.Fields, b.Fields)
	})
}

// SourceView returns a copy of the list that watches and reads only fields,
// on the entities whose scope holds them, with the policies of this list's
// plan. The copy does not watch label fields but still knows them, so
// collectors can read label values. Every field must be one of this list's
// resolved device fields.
func (d *WatchList) SourceView(fields []dcgm.Short) (WatchList, error) {
	for _, field := range fields {
		if !slices.Contains(d.deviceFields, field) {
			return WatchList{}, fmt.Errorf("source field %d is not resolved for this entity type", field)
		}
	}

	view := *d
	view.deviceFields = dedupeFields(fields)
	view.watchFields = view.deviceFields
	view.computeInstanceFields = intersectFields(d.computeInstanceFields, fields)
	view.fieldsAtMultipleScopes = intersectFields(d.fieldsAtMultipleScopes, fields)
	view.gpuLevelFields = intersectFields(d.gpuLevelFields, fields)
	view.fieldWatchGroups = d.fieldWatchGroupsForFields(view.deviceFields)
	view.otlpWatches = false

	// Each disjoint scope keeps the policies it has in this list's plan.
	// Combined scopes are split back into their parts first, so the view can
	// combine its own scopes differently.
	var plan []scopedWatchGroups
	for _, scoped := range d.scopedWatchGroups {
		list := *d
		list.fieldWatchGroups = scoped.groups
		groups := list.fieldWatchGroupsForFields(intersectFields(groupFields(scoped.groups), fields))
		if len(groups) == 0 {
			continue
		}

		for _, part := range scopeParts(scoped.scope) {
			plan = append(plan, scopedWatchGroups{scope: part, groups: groups, reportedFields: groupFields(groups)})
		}
	}
	slices.SortStableFunc(plan, func(a, b scopedWatchGroups) int {
		return slices.Index(gpuWatchScopes, a.scope) - slices.Index(gpuWatchScopes, b.scope)
	})

	view.setPlan(combineScopes(plan))
	return view, nil
}

// intersectFields returns the fields of first that are also in second, in first's order.
func intersectFields(first, second []dcgm.Short) []dcgm.Short {
	var result []dcgm.Short
	for _, field := range first {
		if slices.Contains(second, field) {
			result = append(result, field)
		}
	}
	return result
}

// prometheusGroups captures the configured fields and policies for each
// disjoint GPU scope. When GPU instances are selected, GPU-level fields are
// kept off GPU instances and compute instances and are watched on the
// unselected parent GPUs instead.
func (d *WatchList) prometheusGroups() map[devicewatcher.WatchScope][]devicewatcher.FieldWatchGroup {
	gpuLevelFields := d.gpuLevelWatchFields()
	rest := d.withoutFields(gpuLevelFields)
	instanceFields := fieldsOutsideScope(rest.deviceFields, rest.computeInstanceFields)
	instanceFields = unionFields(instanceFields, rest.fieldsAtMultipleScopes)
	parentFields := buildWatchFields(rest.fieldsAtMultipleScopes, rest.labelDeviceFields)
	if len(gpuLevelFields) > 0 {
		parentFields = unionFields(d.physicalGPUFields(gpuLevelFields), parentFields)
	}

	return map[devicewatcher.WatchScope][]devicewatcher.FieldWatchGroup{
		devicewatcher.WatchSelectedGPUs:         d.fieldWatchGroupsForFields(d.watchFields),
		devicewatcher.WatchGPUInstances:         d.fieldWatchGroupsForFields(buildWatchFields(instanceFields, rest.labelDeviceFields)),
		devicewatcher.WatchOnlyComputeInstances: d.fieldWatchGroupsForFields(buildWatchFields(rest.computeInstanceFields, rest.labelDeviceFields)),
		devicewatcher.WatchUnselectedParentGPUs: d.fieldWatchGroupsForFields(parentFields),
	}
}

// addOTLPWatchPlan merges the watch demands of OTLP collections into each
// scope of list's plan. Scopes report only their configured fields, and the
// plan combines scopes the same way as a plan without OTLP collections.
func (e *WatchListManager) addOTLPWatchPlan(list *WatchList, watcher devicewatcher.WatchInstaller) error {
	if len(e.otlpCollections) == 0 {
		return nil
	}

	prometheus := list.prometheusGroups()
	selected := make(map[devicewatcher.WatchScope][]devicewatcher.FieldWatchGroup)
	for _, collection := range e.otlpCollections {
		if err := e.addCollectionGroups(selected, collection, list, watcher); err != nil {
			return err
		}
	}

	if len(selected) == 0 {
		return nil
	}

	// Merge each scope's demands, keeping Prometheus policies where both ask.
	merged := make(map[devicewatcher.WatchScope][]devicewatcher.FieldWatchGroup, len(gpuWatchScopes))
	var allGroups []devicewatcher.FieldWatchGroup
	for _, scope := range gpuWatchScopes {
		groups, err := mergeWatchGroups(prometheus[scope], selected[scope])
		if err != nil {
			return err
		}
		merged[scope] = groups
		allGroups = append(allGroups, groups...)
	}

	list.setPlan(scopePlan(merged, prometheus))
	list.otlpWatches = true
	list.fieldWatchGroups = allGroups
	return nil
}

// addCollectionGroups resolves one collection's fields, scopes, and inherited retention into watch demands.
func (e *WatchListManager) addCollectionGroups(
	selected map[devicewatcher.WatchScope][]devicewatcher.FieldWatchGroup,
	collection appconfig.OTLPWatchCollection,
	list *WatchList,
	watcher devicewatcher.WatchInstaller,
) error {
	physical, flexible, err := sourceCounters(collection.Sources)
	if err != nil {
		return fmt.Errorf("collection %q: %w", collection.Name, err)
	}

	gpuFields, err := watcher.GetDeviceFields(physical, dcgm.FE_GPU)
	if err != nil {
		return fmt.Errorf("collection %q physical fields: %w", collection.Name, err)
	}
	flexFields, err := watcher.GetDeviceFields(flexible, dcgm.FE_GPU)
	if err != nil {
		return fmt.Errorf("collection %q flexible fields: %w", collection.Name, err)
	}

	retention := collection.Retention.Resolve(effectiveRetention(e.watchRetention))
	samples, err := retention.DCGMMaxKeepSamples()
	if err != nil {
		return fmt.Errorf("collection %q retention: %w", collection.Name, err)
	}

	fields := map[devicewatcher.WatchScope][]dcgm.Short{
		devicewatcher.WatchSelectedGPUs: unionFields(gpuFields.Fields, flexFields.Fields),
		devicewatcher.WatchGPUInstances: dedupeFields(append(
			fieldsOutsideScope(fieldsOutsideScope(flexFields.Fields, flexFields.ComputeInstanceFields), flexFields.GPULevelFields),
			flexFields.FieldsAtMultipleScopes...,
		)),
		devicewatcher.WatchOnlyComputeInstances: fieldsOutsideScope(flexFields.ComputeInstanceFields, flexFields.GPULevelFields),
		devicewatcher.WatchUnselectedParentGPUs: unionFields(gpuFields.Fields, unionFields(flexFields.GPULevelFields, flexFields.FieldsAtMultipleScopes)),
	}
	for _, scope := range gpuWatchScopes {
		if len(fields[scope]) == 0 {
			continue
		}
		selected[scope] = append(selected[scope], devicewatcher.FieldWatchGroup{
			Name: collection.Name, Fields: fields[scope], IntervalMSec: int64(collection.Interval),
			IntervalSources: []string{fmt.Sprintf("OTLP collection %q", collection.Name)},
			MaxKeepAge:      retention.MaxAge.Seconds(), MaxKeepSamples: samples,
		})
	}

	list.deviceFields = unionFields(list.deviceFields, unionFields(gpuFields.Fields, flexFields.Fields))
	list.computeInstanceFields = unionFields(list.computeInstanceFields, flexFields.ComputeInstanceFields)
	list.fieldsAtMultipleScopes = unionFields(list.fieldsAtMultipleScopes, flexFields.FieldsAtMultipleScopes)
	list.watchFields = buildWatchFields(list.deviceFields, list.labelDeviceFields)
	return nil
}

// unionFields returns a deduplicated copy of both field lists.
func unionFields(first, second []dcgm.Short) []dcgm.Short {
	fields := append([]dcgm.Short(nil), first...)
	return dedupeFields(append(fields, second...))
}

// sourceCounters separates physical-GPU dependencies from sources that retain native instance scopes.
func sourceCounters(sources []signalcatalog.WatchSource) (counters.CounterList, counters.CounterList, error) {
	var physical, flexible counters.CounterList
	for _, selected := range sources {
		fields, err := countersForSource(selected.Source)
		if err != nil {
			return nil, nil, err
		}

		if selected.Entity == signalcatalog.EntityGPU {
			physical = append(physical, fields...)
		} else {
			flexible = append(flexible, fields...)
		}
	}

	return physical, flexible, nil
}

// countersForSource reuses exporter backing fields or retains the selected native source.
func countersForSource(source signalcatalog.Source) (counters.CounterList, error) {
	if source.Kind == signalcatalog.SourceDCGM {
		return counters.CounterList{{FieldID: dcgm.Short(source.FieldID), FieldName: source.Name}}, nil
	}

	family, ok := counters.DCGMFields[source.Name]
	if !ok {
		return nil, fmt.Errorf("unknown exporter watch source %q", source.Name)
	}

	set := counters.CounterSet{ExporterCounters: counters.CounterList{{FieldID: dcgm.Short(family), FieldName: source.Name}}}
	return set.WatchCounters(), nil
}
