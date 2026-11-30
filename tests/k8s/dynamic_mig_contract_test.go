/*
 * Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 * http://www.apache.org/licenses/LICENSE-2.0
 */

package k8s

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	dto "github.com/prometheus/client_model/go"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"

	"github.com/NVIDIA/dcgm-exporter/internal/e2e/cluster"
	"github.com/NVIDIA/dcgm-exporter/tests/internal/metriccontract"
)

// dynamicMIGTarget selects one offered partition and its parent from a complete node pool.
type dynamicMIGTarget struct {
	node, pool, parent, profile string
	parents                     []string
}

// dynamicMIGTargetFromSlices derives exact parent/profile selectors without model-specific profile names.
func dynamicMIGTargetFromSlices(items []resourcev1.ResourceSlice) (dynamicMIGTarget, error) {
	pools := map[string][]resourcev1.ResourceSlice{}
	for _, item := range items {
		if item.Spec.Driver == "gpu.nvidia.com" && item.Spec.NodeName != nil {
			pools[item.Spec.Pool.Name] = append(pools[item.Spec.Pool.Name], item)
		}
	}

	var targets []dynamicMIGTarget
	for pool, members := range pools {
		targets = append(targets, dynamicMIGPoolTargets(pool, members)...)
	}

	if len(targets) == 0 {
		return dynamicMIGTarget{}, fmt.Errorf("no complete DRA node pool offers a MIG profile and two parent GPUs")
	}

	sort.Slice(targets, func(i, j int) bool {
		a, b := targets[i], targets[j]
		return a.pool+"/"+a.parent+"/"+a.profile < b.pool+"/"+b.parent+"/"+b.profile
	})
	return targets[0], nil
}

// dynamicMIGPoolTargets finds eligible placements in the newest complete generation of a node pool.
func dynamicMIGPoolTargets(pool string, members []resourcev1.ResourceSlice) []dynamicMIGTarget {
	current := latestDynamicMIGPoolSlices(members)
	node := *current[0].Spec.NodeName
	parents := map[string]bool{}
	var candidates []dynamicMIGTarget
	for _, item := range current {
		if item.Spec.Pool.ResourceSliceCount != int64(len(current)) || *item.Spec.NodeName != node {
			return nil
		}
		for _, device := range item.Spec.Devices {
			if gpu := dynamicMIGPhysicalGPU(device); gpu != "" {
				parents[gpu] = true
			}
			if candidate, ok := dynamicMIGPlacement(device, node, pool); ok {
				candidates = append(candidates, candidate)
			}
		}
	}
	if len(parents) < 2 {
		return nil
	}

	return dynamicMIGTargetsWithParents(candidates, parents)
}

// latestDynamicMIGPoolSlices selects the current generation from a nonempty pool.
func latestDynamicMIGPoolSlices(members []resourcev1.ResourceSlice) []resourcev1.ResourceSlice {
	generation := members[0].Spec.Pool.Generation
	for _, item := range members {
		generation = max(generation, item.Spec.Pool.Generation)
	}
	var current []resourcev1.ResourceSlice
	for _, item := range members {
		if item.Spec.Pool.Generation == generation {
			current = append(current, item)
		}
	}

	return current
}

// dynamicMIGTargetsWithParents keeps only placements whose parent is advertised in the same pool.
func dynamicMIGTargetsWithParents(candidates []dynamicMIGTarget, parents map[string]bool) []dynamicMIGTarget {
	uuids := make([]string, 0, len(parents))
	for parent := range parents {
		uuids = append(uuids, parent)
	}
	sort.Strings(uuids)

	var targets []dynamicMIGTarget
	for _, candidate := range candidates {
		if parents[candidate.parent] {
			candidate.parents = uuids
			targets = append(targets, candidate)
		}
	}

	return targets
}

// dynamicMIGAttribute reads a short or driver-qualified ResourceSlice attribute.
func dynamicMIGAttribute(device resourcev1.Device, key string) string {
	value, ok := device.Attributes[resourcev1.QualifiedName(key)]
	if !ok {
		value = device.Attributes[resourcev1.QualifiedName("gpu.nvidia.com/"+key)]
	}
	if value.StringValue == nil {
		return ""
	}

	return *value.StringValue
}

// dynamicMIGPhysicalGPU returns the UUID only for a whole GPU device.
func dynamicMIGPhysicalGPU(device resourcev1.Device) string {
	if dynamicMIGAttribute(device, "type") != "gpu" {
		return ""
	}

	return dynamicMIGAttribute(device, "uuid")
}

// dynamicMIGPlacement admits an advertised reset-free partition placement.
func dynamicMIGPlacement(device resourcev1.Device, node, pool string) (dynamicMIGTarget, bool) {
	if dynamicMIGAttribute(device, "type") != "mig" {
		return dynamicMIGTarget{}, false
	}
	parent, profile := dynamicMIGAttribute(device, "parentUUID"), dynamicMIGAttribute(device, "profile")
	if parent == "" || profile == "" {
		return dynamicMIGTarget{}, false
	}
	version := device.Attributes["cudaComputeCapability"].VersionValue
	if version == nil {
		version = device.Attributes["gpu.nvidia.com/cudaComputeCapability"].VersionValue
	}
	if version == nil {
		return dynamicMIGTarget{}, false
	}
	majorText, _, _ := strings.Cut(*version, ".")
	major, err := strconv.Atoi(majorText)
	if err != nil || major < 9 {
		return dynamicMIGTarget{}, false
	}

	return dynamicMIGTarget{node: node, pool: pool, parent: parent, profile: profile}, true
}

// dynamicMIGWorkloadManifest reuses the recovery workload with exact live partition selectors.
func dynamicMIGWorkloadManifest(namespace, image, runID string, target dynamicMIGTarget) string {
	selector := fmt.Sprintf("device.attributes['gpu.nvidia.com'].parentUUID == %s && device.attributes['gpu.nvidia.com'].profile == %s", strconv.Quote(target.parent), strconv.Quote(target.profile))
	identity := draWorkloadIdentity{runID: runID, pod: cluster.WorkloadPodName, container: cluster.WorkloadPodName}
	return renderDRAWorkloadManifestWithClaim(namespace, image, map[string]string{"kubernetes.io/hostname": target.node}, identity,
		longRunningDRAWorkloadProcess(), draWorkloadClaim{class: "mig.nvidia.com", selector: selector})
}

// topologyWithoutGPU snapshots unaffected series without changing the original scrape.
func topologyWithoutGPU(families map[string]*dto.MetricFamily, parent string) (metriccontract.TopologySnapshot, error) {
	healthy := make(map[string]*dto.MetricFamily, len(families))
	profiling := false
	for name, family := range families {
		var kept []*dto.Metric
		for _, sample := range family.Metric {
			labels := regularDRAMetricLabels(sample.Label)
			if labels["UUID"] == parent {
				continue
			}
			kept = append(kept, sample)
			if strings.HasPrefix(name, "DCGM_FI_PROF_") && labels["UUID"] != "" {
				profiling = true
			}
		}
		if len(kept) > 0 {
			healthy[name] = &dto.MetricFamily{Name: family.Name, Type: family.Type, Metric: kept}
		}
	}

	if !profiling {
		return nil, fmt.Errorf("healthy other GPUs have no profiling samples")
	}

	return metriccontract.SnapshotTopologyFamilies(healthy)
}

// dynamicMIGObservation shares continuity evidence between the background and recovery scrapes.
type dynamicMIGObservation struct {
	changedGPU string
	baseline   metriccontract.TopologySnapshot

	mu           sync.Mutex
	consecutive  int
	firstFailure error
	samples      []dynamicMIGTimedSample
}

// record latches continuity failures and returns the parsed response for recovery checks.
func (o *dynamicMIGObservation) record(metrics []byte, scrapeErr error) (map[string]*dto.MetricFamily, error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if scrapeErr != nil {
		o.consecutive++
		if o.firstFailure == nil && o.consecutive >= 2 {
			o.firstFailure = fmt.Errorf("repeated scrape errors during MIG change: %w", scrapeErr)
		}
		return nil, scrapeErr
	}

	o.consecutive = 0
	families, parseErr := metriccontract.ParseText(metrics)
	if o.firstFailure != nil {
		return families, parseErr
	}

	if parseErr != nil {
		o.firstFailure = fmt.Errorf("incomplete scrape during MIG change: %w", parseErr)
		return families, parseErr
	}
	if err := dynamicMIGSampleError(families); err != nil {
		o.firstFailure = fmt.Errorf("invalid DCGM samples during MIG change: %w", err)
		return families, err
	}
	healthy, err := topologyWithoutGPU(families, o.changedGPU)
	if err == nil {
		err = metriccontract.CompareTopologySnapshots(o.baseline, healthy)
	}
	if err != nil {
		o.firstFailure = fmt.Errorf("unaffected GPU series changed during MIG change: %w", err)
	}

	return families, parseErr
}

// dynamicMIGTimedSample brackets one background HTTP observation and its identity checks.
type dynamicMIGTimedSample struct {
	started, finished time.Time
	valid             bool
}

// recordTimed retains request timing separately from the continuity failure latch.
func (o *dynamicMIGObservation) recordTimed(started, finished time.Time, body []byte, scrapeErr error) {
	_, err := o.record(body, scrapeErr)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.samples = append(o.samples, dynamicMIGTimedSample{started: started, finished: finished, valid: err == nil && o.firstFailure == nil})
}

// windowEvidence counts only complete background probes inside the mutation window.
// A successful recovery scrape outside the window cannot establish continuity within it.
func (o *dynamicMIGObservation) windowEvidence(started, finished time.Time) (bool, string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if started.IsZero() || finished.IsZero() || finished.Before(started) {
		return false, "mutation window incomplete; continuity unobserved"
	}
	attempts, valid, first, last := countDynamicMIGWindowProbes(o.samples, started, finished)
	state := "unsampled"
	if valid > 0 {
		state = "sampled"
	}
	if o.firstFailure != nil {
		state = "failed"
	}
	firstProbe, lastProbe := "none", "none"
	if valid > 0 {
		firstProbe, lastProbe = first.UTC().Format(time.RFC3339Nano), last.UTC().Format(time.RFC3339Nano)
	}
	return valid > 0, fmt.Sprintf("continuity=%s window_start=%s window_end=%s attempts=%d valid_samples=%d first_probe=%s last_probe=%s", state, started.UTC().Format(time.RFC3339Nano), finished.UTC().Format(time.RFC3339Nano), attempts, valid, firstProbe, lastProbe)
}

// countDynamicMIGWindowProbes counts only probes contained in the mutation window.
func countDynamicMIGWindowProbes(samples []dynamicMIGTimedSample, started, finished time.Time) (attempts, valid int, first, last time.Time) {
	for _, sample := range samples {
		if sample.finished.Before(sample.started) || sample.started.Before(started) || sample.finished.After(finished) {
			continue
		}
		attempts++
		if !sample.valid {
			continue
		}
		valid++
		if first.IsZero() || sample.started.Before(first) {
			first = sample.started
		}
		if last.IsZero() || sample.finished.After(last) {
			last = sample.finished
		}
	}
	return attempts, valid, first, last
}

// observe probes immediately and then on every tick until canceled.
func (o *dynamicMIGObservation) observe(ctx context.Context, ticks <-chan time.Time, scrape func(context.Context) ([]byte, error)) {
	for {
		if ctx.Err() != nil {
			return
		}
		started := time.Now()
		body, err := scrape(ctx)
		finished := time.Now()
		if ctx.Err() != nil && err != nil {
			return
		}
		o.recordTimed(started, finished, body, err)
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

// dynamicMIGScrapeWithIdentity checks the same exporter before and after the GET,
// including failed GETs, so a restart during a valid response cannot pass unnoticed.
func dynamicMIGScrapeWithIdentity(ctx context.Context, baseline *corev1.Pod, readPod func(context.Context) (*corev1.Pod, error), scrape func(context.Context) ([]byte, error)) ([]byte, *corev1.Pod, error) {
	before, err := readPod(ctx)
	if err != nil {
		return nil, before, err
	}
	if err := healthyMIGTransitionError(baseline, before, nil); err != nil {
		return nil, before, err
	}
	body, scrapeErr := scrape(ctx)
	after, statusErr := readPod(ctx)
	if statusErr != nil {
		return body, after, errors.Join(scrapeErr, statusErr)
	}
	return body, after, errors.Join(scrapeErr, healthyMIGTransitionError(before, after, nil))
}

// failure returns the first continuity failure recorded by either scrape stream.
func (o *dynamicMIGObservation) failure() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.firstFailure
}

// healthyMIGTransitionError requires the same running container and preserves
// every continuity failure. A restart cannot establish an in-place transition.
func healthyMIGTransitionError(before, after *corev1.Pod, scrapeErr error) error {
	if err := exporterContainerRecoveryError(before, after); err != nil {
		return errors.Join(scrapeErr, err)
	}
	if before.Status.ContainerStatuses[0].RestartCount != after.Status.ContainerStatuses[0].RestartCount {
		return errors.Join(scrapeErr, fmt.Errorf("exporter restarted; dynamic MIG in-place continuity was not established"))
	}
	if !reflect.DeepEqual(before.Status.ContainerStatuses[0].LastTerminationState, after.Status.ContainerStatuses[0].LastTerminationState) {
		return errors.Join(scrapeErr, fmt.Errorf("exporter termination evidence changed during an in-place transition"))
	}
	return scrapeErr
}

// dynamicMIGContainerEvidence records lifecycle identities and the last exit
// without classifying a recovered restart as an in-place result.
func dynamicMIGContainerEvidence(before, after *corev1.Pod) string {
	if before == nil || after == nil || len(before.Status.ContainerStatuses) != 1 || len(after.Status.ContainerStatuses) != 1 {
		return "exporter lifecycle evidence unavailable"
	}
	old, current := before.Status.ContainerStatuses[0], after.Status.ContainerStatuses[0]
	evidence := fmt.Sprintf("pod_uid=%s->%s container_id=%s->%s restart_count=%d->%d ready=%t", before.UID, after.UID, old.ContainerID, current.ContainerID, old.RestartCount, current.RestartCount, current.Ready)
	if terminated := current.LastTerminationState.Terminated; terminated != nil {
		evidence += fmt.Sprintf(" terminated_container_id=%s exit_code=%d reason=%q finished_at=%s", terminated.ContainerID, terminated.ExitCode, terminated.Reason, terminated.FinishedAt.Time.UTC().Format(time.RFC3339Nano))
	}
	return evidence
}

// dynamicMIGExpectation describes the workload identity before or after claim removal.
type dynamicMIGExpectation struct {
	target     dynamicMIGTarget
	allocation regularDRAAllocation
	instance   string
	created    bool
}

// dynamicMIGOutcomeError requires the same container, healthy GPU coverage, and workload attribution.
func dynamicMIGOutcomeError(before, after *corev1.Pod, families map[string]*dto.MetricFamily, healthy metriccontract.TopologySnapshot, expected dynamicMIGExpectation) error {
	if err := dynamicMIGSampleError(families); err != nil {
		return err
	}
	if err := healthyMIGTransitionError(before, after, nil); err != nil {
		return err
	}
	other, err := topologyWithoutGPU(families, expected.target.parent)
	if err != nil {
		return err
	}
	if err := metriccontract.CompareTopologySnapshots(healthy, other); err != nil {
		return err
	}

	return expected.checkAttribution(families)
}

// checkAttribution checks each DCGM family and requires both metrics on a created instance.
func (e dynamicMIGExpectation) checkAttribution(families map[string]*dto.MetricFamily) error {
	expected := e.labels()
	matched := map[string]bool{}
	for name, family := range families {
		if !strings.HasPrefix(name, "DCGM_") {
			continue
		}
		hasInstance, err := e.checkFamily(name, family, expected)
		if err != nil {
			return err
		}
		matched[name] = hasInstance
	}
	if !e.created {
		return nil
	}

	for _, name := range []string{"DCGM_FI_DEV_FB_USED_BYTES", "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO"} {
		if !matched[name] {
			return fmt.Errorf("missing %s for parent %s instance %s", name, e.target.parent, e.instance)
		}
	}

	return nil
}

// labels returns the expected workload, claim, and instance identity.
func (e dynamicMIGExpectation) labels() map[string]string {
	return map[string]string{
		"UUID": e.target.parent, "GPU_I_ID": e.instance,
		"pod": cluster.WorkloadPodName, "namespace": e.allocation.ClaimNamespace, "container": cluster.WorkloadPodName,
		"dra_claim_name": e.allocation.ClaimName, "dra_claim_namespace": e.allocation.ClaimNamespace,
		"dra_driver_name": e.allocation.Driver, "dra_pool_name": e.allocation.Pool,
		"dra_device_name": e.allocation.Device, "dra_mig_profile": e.target.profile,
	}
}

// checkFamily reports whether a family contains a correctly attributed instance.
func (e dynamicMIGExpectation) checkFamily(name string, family *dto.MetricFamily, expected map[string]string) (bool, error) {
	matched := false
	for _, sample := range family.Metric {
		labels := regularDRAMetricLabels(sample.Label)
		match, err := e.checkSample(name, labels, expected)
		if err != nil {
			return false, err
		}
		matched = matched || match
	}

	return matched, nil
}

// checkSample rejects stale or misplaced attribution and validates each targeted instance sample.
func (e dynamicMIGExpectation) checkSample(name string, labels, expected map[string]string) (bool, error) {
	parent := labels["UUID"] == e.target.parent
	instance := parent && (hasMIGLabels(labels) || labels["GPU_CI_ID"] != "")
	workload := labels["pod"] == cluster.WorkloadPodName || labels["container"] == cluster.WorkloadPodName || labels["dra_claim_name"] == e.allocation.ClaimName
	if !e.created {
		if workload || instance || (parent && hasDynamicMIGClaimLabels(labels)) {
			return false, fmt.Errorf("%s retains removed MIG or workload labels: %v", name, labels)
		}
		return false, nil
	}
	if workload && (!parent || labels["GPU_I_ID"] != e.instance) {
		return false, fmt.Errorf("%s attributes the workload outside parent %s instance %s: %v", name, e.target.parent, e.instance, labels)
	}
	if !instance {
		return false, nil
	}
	if err := e.validateMIGInstanceLabels(name, labels, expected); err != nil {
		return false, err
	}

	return true, nil
}

// validateMIGInstanceLabels checks the selected instance's labels and profile.
func (e dynamicMIGExpectation) validateMIGInstanceLabels(name string, labels, expected map[string]string) error {
	for key, want := range expected {
		if labels[key] != want {
			return fmt.Errorf("%s has %s=%q, want %q", name, key, labels[key], want)
		}
	}
	if strings.TrimPrefix(labels["GPU_I_PROFILE"], "MIG ") != e.target.profile {
		return fmt.Errorf("%s has GPU_I_PROFILE=%q, want %q", name, labels["GPU_I_PROFILE"], e.target.profile)
	}

	return nil
}

// dynamicMIGOwnershipError rejects direct runs without the CLI's host baseline record.
func dynamicMIGOwnershipError(owned, fresh, prepared bool) error {
	if !owned || !fresh {
		return fmt.Errorf("dynamic MIG requires a fresh E2E-owned local k3d cluster prepared by the e2e CLI")
	}

	if !prepared {
		return fmt.Errorf("dynamic MIG requires the e2e CLI's locked clean-host baseline record")
	}

	return nil
}

// dynamicMIGBaselineMetrics requires ordinary and profiling samples for every advertised parent before mutation.
func dynamicMIGBaselineMetrics(families map[string]*dto.MetricFamily, target dynamicMIGTarget) error {
	if err := dynamicMIGSampleError(families); err != nil {
		return err
	}
	for _, name := range []string{"DCGM_FI_DEV_FB_USED_BYTES", "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO"} {
		if err := checkDynamicMIGBaselineFamily(name, families[name].GetMetric(), target.parents); err != nil {
			return err
		}
	}

	return nil
}

// checkDynamicMIGBaselineFamily requires one whole-GPU sample for each advertised parent.
func checkDynamicMIGBaselineFamily(name string, samples []*dto.Metric, parents []string) error {
	seen := map[string]bool{}
	for _, sample := range samples {
		labels := regularDRAMetricLabels(sample.Label)
		if labels["GPU_I_ID"] != "" || labels["GPU_I_PROFILE"] != "" || labels["GPU_CI_ID"] != "" {
			return fmt.Errorf("baseline %s contains existing instance %v", name, labels)
		}
		if labels["UUID"] == "" || labels["gpu"] == "" || seen[labels["UUID"]] {
			return fmt.Errorf("baseline %s has missing or repeated GPU identity: %v", name, labels)
		}
		seen[labels["UUID"]] = true
	}
	for _, parent := range parents {
		if !seen[parent] {
			return fmt.Errorf("baseline %s missing parent %s", name, parent)
		}
	}
	return nil
}

// dynamicMIGSampleError rejects unusable values, duplicate series, and empty
// required framebuffer/profiling families before their labels can prove coverage.
func dynamicMIGSampleError(families map[string]*dto.MetricFamily) error {
	for _, name := range []string{fbUsedFamily, "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO"} {
		for _, sample := range families[name].GetMetric() {
			// Protobuf getters default an absent numeric value to zero.
			numeric := sample != nil && ((sample.Gauge != nil && sample.Gauge.Value != nil) ||
				(sample.Counter != nil && sample.Counter.Value != nil) ||
				(sample.Untyped != nil && sample.Untyped.Value != nil))
			if !numeric {
				return fmt.Errorf("dynamic MIG %s has a missing numeric value", name)
			}
		}
	}
	if err := metriccontract.ValidateDCGMSamples(families); err != nil {
		return err
	}
	return metriccontract.ValidateContracts(families, []metriccontract.FamilyContract{
		{Name: fbUsedFamily, Labels: []string{"UUID", "gpu"}, Finite: true, NonNegative: true},
		{Name: "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO", Labels: []string{"UUID", "gpu"}, Finite: true, NonNegative: true},
	})
}

// hasDynamicMIGClaimLabels detects claim enrichment left behind after removal,
// even if the pod and claim-name labels have already disappeared.
func hasDynamicMIGClaimLabels(labels map[string]string) bool {
	for key, value := range labels {
		if strings.HasPrefix(key, "dra_") && value != "" {
			return true
		}
	}
	return false
}
