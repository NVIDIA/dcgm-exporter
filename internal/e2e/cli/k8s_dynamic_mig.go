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

package cli

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/NVIDIA/dcgm-exporter/internal/e2e/cluster"
	"github.com/NVIDIA/dcgm-exporter/internal/e2e/config"
	"github.com/NVIDIA/dcgm-exporter/internal/e2e/mig"
	"github.com/NVIDIA/dcgm-exporter/internal/e2e/scenario"
)

// usesDynamicMIG reports whether the scenario needs the locked MIG baseline.
func usesDynamicMIG(entry scenario.Scenario) bool {
	return slices.Contains(entry.Features, "host:dynamic_mig")
}

// validateDynamicMIGSelection checks the original selection before bootstrap or phase splitting.
func validateDynamicMIGSelection(selected []scenario.Scenario, opts config.TestOptions) error {
	if !slices.ContainsFunc(selected, usesDynamicMIG) {
		return nil
	}

	switch {
	case opts.Kubeconfig != "":
		return fmt.Errorf("dynamic MIG requires a fresh E2E-owned local cluster")
	case len(selected) != 1 || mig.MutationRequested(opts.MIGConfigure):
		return fmt.Errorf("dynamic MIG must run alone without --mig-configure mutation")
	case !opts.Cleanup || opts.KeepCluster:
		return fmt.Errorf("dynamic MIG requires cleanup enabled and no retained cluster so DRA unprepares before host restoration")
	}

	return nil
}

// groupUsesDynamicMIG reads the selected catalog need rather than the scenario or group name.
func (r *k8sSuiteRun) groupUsesDynamicMIG(group scenario.PlanGroup) bool {
	for _, entry := range r.selected {
		if entry.Group == group.Name && slices.Contains(group.Labels, entry.Name) && usesDynamicMIG(entry) {
			return true
		}
	}

	return false
}

// prepareDynamicMIGNamespace establishes invocation ownership before registry or driver setup.
func (r *k8sSuiteRun) prepareDynamicMIGNamespace() error {
	r.dynamicMIGRunID = uuid.NewString()
	if err := cluster.CreateDynamicMIGNamespace(r.ctx, r.runner, r.stdout, r.clusterCfg, r.dynamicMIGRunID); err != nil {
		return r.blockDynamicMIGCleanup(err)
	}

	return nil
}

// blockDynamicMIGCleanup prevents later group scheduling and all suite teardown.
func (r *k8sSuiteRun) blockDynamicMIGCleanup(err error) error {
	r.dynamicMIGCleanupBlocked = fmt.Errorf("dynamic MIG cleanup incomplete; retaining cluster %s and stopping further host or driver cleanup (namespace %s, run-id %s): %w", r.clusterCfg.ClusterName, r.clusterCfg.Namespace, r.dynamicMIGRunID, err)
	fmt.Fprintln(r.stdout, r.dynamicMIGCleanupBlocked)
	return r.dynamicMIGCleanupBlocked
}

// guardDynamicMIGCleanup keeps the driver alive until CLI-owned workloads and node partitions are gone.
// A failure retains the remaining run state, credentials and cluster for manual recovery.
func (r *k8sSuiteRun) guardDynamicMIGCleanup(group scenario.PlanGroup, next func(context.Context) error) func(context.Context) error {
	if !r.groupUsesDynamicMIG(group) {
		return next
	}

	return func(ctx context.Context) error {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), clusterInfoTimeout)
		defer cancel()
		err := cluster.CleanupDynamicMIGWorkloads(cleanupCtx, r.runner, r.stdout, r.clusterCfg, r.dynamicMIGRunID, true)
		if err == nil {
			// Workload deletion can use its full timeout before node unprepare starts.
			unprepareCtx, cancelUnprepare := context.WithTimeout(context.WithoutCancel(ctx), clusterInfoTimeout)
			err = mig.WaitForDynamicMIGUnprepare(unprepareCtx, r.runner)
			cancelUnprepare()
		}
		if err == nil {
			// A slow unprepare must leave driver cleanup its full timeout.
			nextCtx, cancelNext := context.WithTimeout(context.WithoutCancel(ctx), clusterInfoTimeout)
			err = next(nextCtx)
			cancelNext()
		}
		if err != nil {
			return r.blockDynamicMIGCleanup(err)
		}

		return nil
	}
}
