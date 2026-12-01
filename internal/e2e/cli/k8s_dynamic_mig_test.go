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
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/dcgm-exporter/internal/e2e/config"
	e2eexec "github.com/NVIDIA/dcgm-exporter/internal/e2e/exec"
	"github.com/NVIDIA/dcgm-exporter/internal/e2e/scenario"
)

// dynamicMIGContextRunner verifies cleanup keeps working after the simulated child cancels its context.
type dynamicMIGContextRunner struct {
	base              *fakeRunner
	t                 *testing.T
	canceled          bool
	workloadDeadline  time.Time
	unprepareDeadline time.Time
}

// Run delegates mocked commands while checking every post-cancellation operation has a fresh bounded context.
func (r *dynamicMIGContextRunner) Run(ctx context.Context, command e2eexec.Command) e2eexec.Result {
	if r.canceled {
		deadline, ok := ctx.Deadline()
		if ctx.Err() != nil || !ok || time.Until(deadline) <= 0 || time.Until(deadline) > clusterInfoTimeout {
			r.t.Errorf("cleanup command lacks live bounded context: %s %v", command.Name, ctx.Err())
		}
	}
	switch {
	case command.Name == "kubectl" && containsArgs(command.Args, "get", "namespace", "dynamic-workloads"):
		r.workloadDeadline, _ = ctx.Deadline()
	case commandKey(command) == "nvidia-smi --query-gpu=uuid,mig.mode.current,mig.mode.pending --format=csv,noheader":
		r.unprepareDeadline, _ = ctx.Deadline()
		if r.workloadDeadline.IsZero() || !r.unprepareDeadline.After(r.workloadDeadline) {
			r.t.Error("node unprepare must have a new deadline after workload cleanup")
		}
	case command.Name == "helm" && containsArgs(command.Args, "uninstall", "nvidia-dra-driver-gpu"):
		deadline, ok := ctx.Deadline()
		if r.unprepareDeadline.IsZero() || !ok || !deadline.After(r.unprepareDeadline) {
			r.t.Error("driver cleanup must have a new deadline after unprepare")
		}
	}
	return r.base.Run(ctx, command)
}

// dynamicMIGCleanupCase selects the child outcome and any conflicting teardown evidence.
type dynamicMIGCleanupCase struct {
	name, conflict                          string
	partial, orphan, lateClaim, liveContext bool
}

// TestDynamicMIGCLICleanupOrdersUnprepare owns teardown even when the child or driver setup fails.
func TestDynamicMIGCLICleanupOrdersUnprepare(t *testing.T) {
	for _, tc := range []dynamicMIGCleanupCase{
		{name: "canceled child"},
		{name: "orphaned own claim", orphan: true},
		{name: "claim appears during pod deletion", lateClaim: true},
		{name: "pod name reused before deletion", conflict: "pod-replaced"},
		{name: "partial driver install", partial: true},
		{name: "unprepare observation fails", conflict: "unprepare"},
		{name: "live context blocks later group", conflict: "unprepare", liveContext: true},
		{name: "claim deletion fails after pod deletion", conflict: "claim-delete"},
		{name: "foreign namespace", conflict: "namespace"},
		{name: "different invocation", conflict: "invocation"},
		{name: "missing invocation", conflict: "unlabeled"},
		{name: "driver ownership changes", conflict: "driver-ownership"},
		{name: "driver uninstall fails", conflict: "driver-uninstall"},
		{name: "foreign claim template", conflict: "template"},
		{name: "template UID reused after DELETE", conflict: "template-replaced"},
		{name: "foreign workload pod", conflict: "pod"},
		{name: "foreign pod with the workload name but no claim", conflict: "pod-without-claim"},
		{name: "foreign claim", conflict: "claim"},
		{name: "foreign orphan claim", conflict: "claim", orphan: true},
		{name: "foreign reservation", conflict: "reservation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newDynamicMIGCleanupFixture(t, tc)
			fixture.execute()
			fixture.checkCleanup()
		})
	}
}

// dynamicMIGCleanupFixture tracks object deletion and teardown across one simulated Kubernetes run.
type dynamicMIGCleanupFixture struct {
	t                                                         *testing.T
	caseConfig                                                dynamicMIGCleanupCase
	run                                                       *k8sSuiteRun
	runner                                                    *dynamicMIGContextRunner
	cancel                                                    context.CancelFunc
	entry                                                     scenario.Scenario
	options                                                   config.TestOptions
	events                                                    []string
	podDeleted, claimDeleted, templateDeleted                 bool
	installed, childRan, namespaceCreated, credentialsRemoved bool
	laterCommands                                             int
}

// newDynamicMIGCleanupFixture runs real group orchestration against command responses from the fixture.
func newDynamicMIGCleanupFixture(t *testing.T, tc dynamicMIGCleanupCase) *dynamicMIGCleanupFixture {
	t.Helper()

	root := t.TempDir()
	writeTestVersions(t, root)
	opts, err := parseTests([]string{"--scenario", "k8s/draDynamicMig", "--dra-configure=true"}, io.Discard)
	require.NoError(t, err)
	opts.RunName, opts.Namespace, opts.WaitTimeout = "dynamic-owned", "dynamic-workloads", "1s"
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	base := &fakeRunner{outputs: fakeK8sProbeOutputs(), namespaceOwner: opts.RunName}
	runner := &dynamicMIGContextRunner{base: base, t: t}
	entry := scenario.MustFind(scenario.Catalog, scenario.SuiteK8s, "draDynamicMig")
	run := newK8sSuiteRun(ctx, io.Discard, root, runner, config.Config{TestOptions: opts}, "/tmp/dcgm-exporter-k8s.test", "", []scenario.Scenario{entry}, nil)
	run.freshLocalCluster, run.dynamicMIGPrepared = true, true
	run.preserveExistingCluster = false
	base.outputs["k3d cluster list"] = []byte(run.clusterCfg.ClusterName + " 1/1 0/0\n")

	f := &dynamicMIGCleanupFixture{t: t, caseConfig: tc, run: run, runner: runner, cancel: cancel, entry: entry, options: opts, podDeleted: tc.orphan}
	base.resultMatcher = f.commandResult
	run.cleanupFuncs = []func(context.Context) error{
		func(context.Context) error { f.events = append(f.events, "host-restore"); return nil },
		func(context.Context) error { f.credentialsRemoved = true; return nil },
	}

	return f
}

// execute checks the group error and verifies blocked cleanup prevents later scheduling.
func (f *dynamicMIGCleanupFixture) execute() {
	f.t.Helper()

	require.NoError(f.t, f.run.prepareDynamicMIGNamespace())
	first := scenario.PlanGroup{Name: f.entry.Group, Labels: []string{f.entry.Name}}
	if !f.caseConfig.liveContext {
		require.Error(f.t, f.run.runK8sGroup(&f.options, first), "child/setup failure was lost")
		require.ErrorIs(f.t, f.run.ctx.Err(), context.Canceled)
		return
	}

	second := scenario.PlanGroup{Name: scenario.GroupK8sStandaloneBaseline, Labels: []string{"remoteDcgm"}}
	_, err := f.run.runPlanGroups(scenario.Plan{Groups: []scenario.PlanGroup{first, second}})
	require.Error(f.t, err, "child/setup failure was lost")
	require.Zero(f.t, f.laterCommands)
	require.NoError(f.t, f.run.ctx.Err())
	before := len(f.runner.base.commands)
	require.Error(f.t, f.run.runK8sGroup(&f.options, second))
	require.Len(f.t, f.runner.base.commands, before, "direct group execution bypassed blocked cleanup")
}

// checkCleanup verifies preservation on conflicts and exact teardown ordering on successful cleanup.
func (f *dynamicMIGCleanupFixture) checkCleanup() {
	f.t.Helper()

	require.Equal(f.t, !f.caseConfig.partial, f.childRan)
	err := f.run.cleanup(f.run.ctx)
	if f.caseConfig.conflict != "" {
		f.checkRetainedCleanup(err)
		return
	}

	require.NoError(f.t, err)
	required := []string{"node-unprepared", "driver-uninstall", "host-restore", "cluster-delete"}
	if !f.caseConfig.partial {
		required = append([]string{"claim-delete", "template-delete"}, required...)
		if !f.caseConfig.orphan {
			required = append([]string{"pod-delete"}, required...)
		}
	}
	previous := -1
	for _, name := range required {
		index := slices.Index(f.events, name)
		require.Greater(f.t, index, previous, "cleanup order %v does not contain %v in order", f.events, required)
		previous = index
	}
}

// checkRetainedCleanup checks that an unsafe cleanup leaves the cluster and driver resources in place.
func (f *dynamicMIGCleanupFixture) checkRetainedCleanup(err error) {
	f.t.Helper()

	require.ErrorContains(f.t, err, "retaining cluster")
	require.False(f.t, f.credentialsRemoved)
	for _, event := range []string{"host-restore", "driver-uninstall", "driver-resources-cleaned", "cluster-delete"} {
		require.NotContains(f.t, f.events, event)
	}
	switch f.caseConfig.conflict {
	case "unprepare", "claim-delete", "driver-ownership", "driver-uninstall", "template-replaced":
		// These failures happen after at least one owned workload object is removed.
	default:
		require.NotContains(f.t, f.events, "pod-delete")
		require.NotContains(f.t, f.events, "claim-delete")
	}
}

// commandResult dispatches setup, workload and driver commands to their stateful responses.
func (f *dynamicMIGCleanupFixture) commandResult(command e2eexec.Command) (e2eexec.Result, bool) {
	if f.caseConfig.liveContext && f.run.dynamicMIGCleanupBlocked != nil {
		f.laterCommands++
		return dynamicMIGTestFailure("later group touched retained cluster"), true
	}
	if result, ok := f.setupResult(command); ok {
		return result, true
	}
	if result, ok := f.workloadResult(command); ok {
		return result, true
	}

	return f.driverTeardownResult(command)
}

// setupResult handles namespace reservation, worker startup, and DRA driver installation.
func (f *dynamicMIGCleanupFixture) setupResult(command e2eexec.Command) (e2eexec.Result, bool) {
	switch {
	case command.LogName == "create_dynamic_mig_namespace":
		f.checkNamespaceCreate(command)
		f.namespaceCreated = true
		return e2eexec.Result{}, true
	case command.Name == f.run.binary:
		f.childRan = true
		require.NotEmpty(f.t, f.run.dynamicMIGRunID)
		require.Contains(f.t, command.Args, "-run-id="+f.run.dynamicMIGRunID)
		if f.caseConfig.liveContext {
			return dynamicMIGTestFailure("child failed while caller remains live"), true
		}
		f.cancelChild()
		return e2eexec.Result{ExitCode: 1, Err: context.Canceled}, true
	case command.Name == "helm" && containsArgs(command.Args, "upgrade", "--install", "nvidia-dra-driver-gpu"):
		require.True(f.t, f.namespaceCreated, "driver installed before invocation namespace creation")
		f.installed = true
		if f.caseConfig.partial {
			f.cancelChild()
			return dynamicMIGTestFailure("partial install failure"), true
		}
	case commandKey(command) == "kubectl get resourceslices -o json":
		if !f.installed {
			return dynamicMIGTestOutput(`{"items":[]}`), true
		}
		return dynamicMIGTestOutput(`{"items":[{"spec":{"driver":"gpu.nvidia.com","devices":[{"attributes":{"type":{"string":"gpu"}}}]}}]}`), true
	}

	return e2eexec.Result{}, false
}

// checkNamespaceCreate verifies the actual create-only request carries invocation ownership.
func (f *dynamicMIGCleanupFixture) checkNamespaceCreate(command e2eexec.Command) {
	f.t.Helper()

	var namespace struct {
		Metadata struct {
			Name   string
			Labels map[string]string
		}
	}
	require.NoError(f.t, json.Unmarshal(command.Stdin, &namespace))
	require.True(f.t, containsArgs(command.Args, "create", "-f", "-"))
	require.Equal(f.t, f.options.Namespace, namespace.Metadata.Name)
	require.Equal(f.t, f.options.RunName, namespace.Metadata.Labels["e2eRunName"])
	require.NotEmpty(f.t, f.run.dynamicMIGRunID)
	require.Equal(f.t, f.run.dynamicMIGRunID, namespace.Metadata.Labels["e2eRunID"])
}

// cancelChild triggers the fixture's cleanup deadline checks before canceling the suite context.
func (f *dynamicMIGCleanupFixture) cancelChild() {
	f.runner.canceled = true
	f.cancel()
}

// workloadResult handles namespace inspection and the exact read/delete calls for workload objects.
func (f *dynamicMIGCleanupFixture) workloadResult(command e2eexec.Command) (e2eexec.Result, bool) {
	key := commandKey(command)
	if command.Name == "kubectl" && containsArgs(command.Args, "get", "namespace", f.options.Namespace) {
		return f.namespaceResult(), true
	}
	if command.Name == "kubectl" && containsArgs(command.Args, "delete", "--raw") {
		return f.deleteResult(command), true
	}

	prefix := "kubectl -n " + f.options.Namespace + " get "
	switch key {
	case prefix + "pods -o json":
		return f.podList(), true
	case prefix + "resourceclaims.resource.k8s.io -o json":
		return f.claimList(), true
	case prefix + "resourceclaimtemplates.resource.k8s.io -o json":
		return f.templateList(), true
	case prefix + "pods cuda-workload --ignore-not-found=true -o json":
		return dynamicMIGObservedUID(f.caseConfig.conflict == "pod-replaced", "foreign-pod"), true
	case prefix + "resourceclaims.resource.k8s.io claim-owned --ignore-not-found=true -o json":
		return dynamicMIGObservedUID(!f.claimDeleted, "claim-owned"), true
	case prefix + "resourceclaimtemplates.resource.k8s.io gpu-claim-template --ignore-not-found=true -o json":
		require.True(f.t, f.templateDeleted, "template polled before deletion")
		return dynamicMIGObservedUID(f.caseConfig.conflict == "template-replaced", "foreign-template"), true
	}

	return e2eexec.Result{}, false
}

// namespaceResult reports namespace ownership for this fixture.
func (f *dynamicMIGCleanupFixture) namespaceResult() e2eexec.Result {
	runName, id := f.options.RunName, f.run.dynamicMIGRunID
	switch f.caseConfig.conflict {
	case "namespace":
		runName = "foreign"
	case "invocation":
		id = "foreign"
	case "unlabeled":
		id = ""
	}

	return dynamicMIGTestOutput(fmt.Sprintf(`{"metadata":{"labels":{"app.kubernetes.io/managed-by":"dcgm-exporter-e2e","e2eRunName":%q,"e2eRunID":%q}},"status":{"phase":"Active"}}`, runName, id))
}

// podList returns the original workload, an injected foreign Pod, or an empty inventory.
func (f *dynamicMIGCleanupFixture) podList() e2eexec.Result {
	if f.podDeleted || f.caseConfig.partial {
		return dynamicMIGTestOutput(`{"items":[]}`)
	}
	if f.caseConfig.conflict == "pod-without-claim" {
		return dynamicMIGTestOutput(fmt.Sprintf(`{"items":[{"metadata":{"name":"cuda-workload","namespace":%q,"uid":"foreign-pod"}}]}`, f.options.Namespace))
	}

	return dynamicMIGTestOutput(fmt.Sprintf(`{"items":[{"metadata":{"name":"cuda-workload","namespace":%q,"uid":"pod-owned","labels":{"e2eRunID":%q}},"spec":{"resourceClaims":[{"name":"gpu","resourceClaimTemplateName":"gpu-claim-template"}]}}]}`, f.options.Namespace, f.objectRunID("pod")))
}

// claimList can delay claim creation until after the pod has been deleted.
func (f *dynamicMIGCleanupFixture) claimList() e2eexec.Result {
	if f.claimDeleted || f.caseConfig.partial || (f.caseConfig.lateClaim && !f.podDeleted) {
		return dynamicMIGTestOutput(`{"items":[]}`)
	}
	consumer := "pod-owned"
	if f.caseConfig.conflict == "reservation" {
		consumer = "foreign"
	}

	return dynamicMIGTestOutput(fmt.Sprintf(`{"items":[{"metadata":{"name":"claim-owned","namespace":%q,"uid":"claim-owned","labels":{"e2eRunID":%q},"ownerReferences":[{"apiVersion":"v1","kind":"Pod","name":"cuda-workload","uid":"pod-owned"}]},"spec":{"devices":{"requests":[{"name":"gpu","exactly":{"deviceClassName":"mig.nvidia.com"}}]}},"status":{"reservedFor":[{"resource":"pods","name":"cuda-workload","uid":%q}]}}]}`, f.options.Namespace, f.objectRunID("claim"), consumer))
}

// templateList reports whether a template was created before setup failed.
func (f *dynamicMIGCleanupFixture) templateList() e2eexec.Result {
	if f.caseConfig.partial {
		return dynamicMIGTestOutput(`{"items":[]}`)
	}

	return dynamicMIGTestOutput(fmt.Sprintf(`{"items":[{"metadata":{"name":"gpu-claim-template","namespace":%q,"uid":"template-owned","labels":{"e2eRunID":%q}}}]}`, f.options.Namespace, f.objectRunID("template")))
}

// objectRunID gives the selected object class a foreign invocation ID when requested.
func (f *dynamicMIGCleanupFixture) objectRunID(kind string) string {
	if f.caseConfig.conflict == kind {
		return "foreign"
	}

	return f.run.dynamicMIGRunID
}

// deleteResult verifies the observed UID is sent in the API delete request.
func (f *dynamicMIGCleanupFixture) deleteResult(command e2eexec.Command) e2eexec.Result {
	var options struct {
		Preconditions struct {
			UID string `json:"uid"`
		} `json:"preconditions"`
	}
	require.NoError(f.t, json.Unmarshal(command.Stdin, &options))

	key := commandKey(command)
	kind, deleted := "claim", &f.claimDeleted
	switch {
	case strings.Contains(key, "/pods/"):
		kind, deleted = "pod", &f.podDeleted
	case strings.Contains(key, "/resourceclaimtemplates/"):
		kind, deleted = "template", &f.templateDeleted
	}
	require.Equal(f.t, kind+"-owned", options.Preconditions.UID, "deletion lacks observed UID precondition")

	return f.applyDelete(kind, deleted)
}

// applyDelete models API conflicts and records a successful deletion only for the original object.
func (f *dynamicMIGCleanupFixture) applyDelete(kind string, deleted *bool) e2eexec.Result {
	if kind == "pod" && f.caseConfig.conflict == "pod-replaced" {
		f.events = append(f.events, "pod-delete-attempt")
		return dynamicMIGTestFailure("UID precondition failed")
	}
	if kind == "claim" && f.caseConfig.conflict == "claim-delete" {
		f.events = append(f.events, "claim-delete-attempt")
		return dynamicMIGTestFailure("claim deletion denied")
	}
	*deleted = true
	f.events = append(f.events, kind+"-delete")

	return e2eexec.Result{}
}

// driverTeardownResult observes host unprepare and records each driver and cluster cleanup attempt.
func (f *dynamicMIGCleanupFixture) driverTeardownResult(command e2eexec.Command) (e2eexec.Result, bool) {
	switch {
	case commandKey(command) == "nvidia-smi -L":
		if f.caseConfig.conflict == "unprepare" {
			return dynamicMIGTestFailure("cannot observe node unprepare"), true
		}
		return dynamicMIGTestOutput("GPU 0: Test\nGPU 1: Test\n"), true
	case commandKey(command) == "nvidia-smi --query-gpu=uuid,mig.mode.current,mig.mode.pending --format=csv,noheader":
		f.events = append(f.events, "node-unprepared")
		return dynamicMIGTestOutput("GPU-a, Disabled, Disabled\nGPU-b, Disabled, Disabled\n"), true
	case command.Name == "kubectl" && containsArgs(command.Args, "get", "namespace", "nvidia-dra-driver-gpu"):
		if f.caseConfig.conflict == "driver-ownership" && slices.Contains(f.events, "node-unprepared") {
			return dynamicMIGTestOutput(`{"metadata":{"labels":{"app.kubernetes.io/managed-by":"dcgm-exporter-e2e","e2eRunName":"foreign"}},"status":{"phase":"Active"}}`), true
		}
	case command.Name == "helm" && containsArgs(command.Args, "uninstall", "nvidia-dra-driver-gpu"):
		if f.caseConfig.conflict == "driver-uninstall" {
			f.events = append(f.events, "driver-uninstall-attempt")
			return dynamicMIGTestFailure("driver uninstall failed"), true
		}
		f.events = append(f.events, "driver-uninstall")
	case command.LogName == "kubectl_delete_dra_namespace", command.LogName == "kubectl_unlabel_dra_nodes":
		f.events = append(f.events, "driver-resources-cleaned")
	case command.Name == "k3d" && containsArgs(command.Args, "cluster", "delete"):
		f.events = append(f.events, "cluster-delete")
	}

	return e2eexec.Result{}, false
}

// dynamicMIGObservedUID models a kubectl GET whose absent-object response is empty.
func dynamicMIGObservedUID(present bool, uid string) e2eexec.Result {
	if present {
		return dynamicMIGTestOutput(fmt.Sprintf(`{"metadata":{"uid":%q}}`, uid))
	}

	return e2eexec.Result{}
}

// dynamicMIGTestOutput returns text from a successful fixture command.
func dynamicMIGTestOutput(body string) e2eexec.Result {
	return e2eexec.Result{Stdout: []byte(body)}
}

// dynamicMIGTestFailure returns an injected command failure.
func dynamicMIGTestFailure(message string) e2eexec.Result {
	return e2eexec.Result{ExitCode: 1, Stderr: []byte(message)}
}

// TestRunTestsRejectsUnsafeDynamicMIGSelection checks admission using the original command options.
func TestRunTestsRejectsUnsafeDynamicMIGSelection(t *testing.T) {
	for _, tt := range []struct {
		name, want string
		args       []string
	}{
		{name: "external", args: []string{"--kubeconfig", "/test/external-kubeconfig"}, want: "fresh E2E-owned local cluster"},
		{name: "mixed MIG phases", args: []string{"--scenario", "k8s/mig", "--mig-configure=true"}, want: "must run alone"},
		{name: "other suite", args: []string{"--scenario", "static/chartRbacRendering"}, want: "must run alone"},
		{name: "keep cluster", args: []string{"--k3d-keep-cluster"}, want: "requires cleanup enabled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module test\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			runner := &fakeRunner{namespaceOwner: "dcgm-exporter"}
			args := append([]string{"tests", "--scenario", "k8s/draDynamicMig"}, tt.args...)
			err := runWithRootRunner(args, io.Discard, io.Discard, root, runner)
			code, _ := ExitCode(err)
			if err == nil || !strings.Contains(err.Error(), tt.want) || code != exitSetupFailure {
				t.Fatalf("admission error = %v, code = %d, want %q", err, code, tt.want)
			}
			if len(runner.commands) != 0 {
				t.Fatalf("unsupported selection ran commands: %+v", runner.commands)
			}
		})
	}
}
