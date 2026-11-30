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

package mig

import (
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/dcgm-exporter/internal/e2e/config"
	e2eexec "github.com/NVIDIA/dcgm-exporter/internal/e2e/exec"
)

const (
	testDynamicMIGInventoryCommand = "nvidia-smi --query-gpu=uuid,mig.mode.current,mig.mode.pending --format=csv,noheader"
	cleanDynamicMIGInventory       = "GPU-a, Disabled, Disabled\nGPU-b, Disabled, Disabled"
	enabledDynamicMIGInventory     = "GPU-a, Enabled, Enabled\nGPU-b, Disabled, Disabled"
	pendingDynamicMIGInventory     = "GPU-a, Disabled, Enabled\nGPU-b, Disabled, Disabled"
)

// TestDynamicMIGRecordsAndRestores verifies snapshot-only setup and unchanged CDI without unnecessary writes.
func TestDynamicMIGRecordsAndRestores(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("MIG host configuration requires Linux")
	}

	runner := &fakeRunner{outputs: map[string][]byte{
		"id -u":                        []byte("0\n"),
		testDynamicMIGInventoryCommand: []byte(cleanDynamicMIGInventory),
		"nvidia-smi -L":                []byte("GPU 0: Test GPU\nGPU 1: Test GPU\n"),
		commandKey(sudoCommand("cat", cdiSpecPath)): []byte("original CDI bytes\n"),
	}}
	cleanup, err := prepareHostBeforeCluster(context.Background(), io.Discard, runner, config.TestOptions{Scenarios: []string{"k8s/draDynamicMig"}}, testMIGLockPath(t), os.Geteuid())
	require.NoError(t, err)
	setup := len(runner.commands)
	for _, cmd := range runner.commands {
		require.NotContains(t, commandKey(cmd), " -mig ", "setup changed MIG")
		require.NotContains(t, commandKey(cmd), " -cgi ", "setup created a partition")
	}
	runner.outputs[testDynamicMIGInventoryCommand] = []byte(enabledDynamicMIGInventory)
	restoredByUUID := false
	runner.beforeRun = func(_ context.Context, command e2eexec.Command) {
		if commandKey(command) == commandKey(sudoCommand(nvidiaSMI, "-i", "GPU-a", "-mig", "0")) {
			restoredByUUID = true
			runner.outputs[testDynamicMIGInventoryCommand] = []byte("GPU-b, Disabled, Disabled\nGPU-a, Disabled, Disabled")
		}
	}
	require.NoError(t, cleanup(context.Background()))
	require.True(t, restoredByUUID, "mode restore did not target the baseline GPU UUID")
	require.True(t, assertDynamicMIGCleanupCommands(t, runner.commands[setup:]), "CDI state was not checked")

	calls := len(runner.commands)
	require.NoError(t, cleanup(context.Background()))
	require.Len(t, runner.commands, calls, "cleanup repeated")
}

// assertDynamicMIGCleanupCommands rejects partition and CDI writes and reports whether CDI was read.
func assertDynamicMIGCleanupCommands(t *testing.T, commands []e2eexec.Command) bool {
	t.Helper()

	checkedCDI := false
	for _, cmd := range commands {
		key := commandKey(cmd)
		for _, forbidden := range []string{" -dci", " -dgi", "install -m", "rm -f", "rmdir"} {
			require.NotContains(t, key, forbidden, "destructive restore")
		}
		checkedCDI = checkedCDI || key == commandKey(sudoCommand("cat", cdiSpecPath))
	}

	return checkedCDI
}

// TestDynamicMIGRefusesUnsafeBaselineAndCleanup preserves foreign workloads and layouts.
func TestDynamicMIGRefusesUnsafeBaselineAndCleanup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("MIG host configuration requires Linux")
	}

	for _, tt := range []struct {
		name, key, output string
		cleanup           bool
	}{
		{name: "nonroot", key: "id -u", output: "1000"},
		{name: "one GPU", key: testDynamicMIGInventoryCommand, output: "GPU-a, Disabled, Disabled"},
		{name: "enabled baseline", key: testDynamicMIGInventoryCommand, output: enabledDynamicMIGInventory},
		{name: "pending baseline", key: testDynamicMIGInventoryCommand, output: pendingDynamicMIGInventory},
		{name: "duplicate GPU UUID", key: testDynamicMIGInventoryCommand, output: "GPU-a, Disabled, Disabled\nGPU-a, Disabled, Disabled"},
		{name: "missing pending mode", key: testDynamicMIGInventoryCommand, output: "GPU-a, Disabled, Disabled\nGPU-b, Disabled"},
		{name: "pending change during cleanup", key: testDynamicMIGInventoryCommand, output: pendingDynamicMIGInventory, cleanup: true},
		{name: "different GPU at same index", key: testDynamicMIGInventoryCommand, output: "GPU-c, Enabled, Enabled\nGPU-b, Disabled, Disabled", cleanup: true},
		{name: "foreign partition baseline", key: "nvidia-smi -L", output: "GPU 0: Test\n MIG 1g.10gb Device 0"},
		{name: "active baseline", key: "nvidia-smi --query-compute-apps=pid,gpu_uuid,process_name --format=csv,noheader", output: "123, GPU-a, compute"},
		{name: "residual partition cleanup", key: "nvidia-smi -L", output: "GPU 0: Test\n MIG 1g.10gb Device 0", cleanup: true},
		{name: "new foreign workload cleanup", key: "nvidia-smi --query-compute-apps=pid,gpu_uuid,process_name --format=csv,noheader", output: "123, GPU-a, compute", cleanup: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runner := &fakeRunner{outputs: map[string][]byte{"id -u": []byte("0"), testDynamicMIGInventoryCommand: []byte(cleanDynamicMIGInventory), "nvidia-smi -L": []byte("GPU 0: Test\nGPU 1: Test")}}
			if !tt.cleanup {
				runner.outputs[tt.key] = []byte(tt.output)
			}
			cleanup, err := prepareHostBeforeCluster(context.Background(), io.Discard, runner, config.TestOptions{Scenarios: []string{"k8s/draDynamicMig"}}, testMIGLockPath(t), os.Geteuid())
			if tt.cleanup {
				require.NoError(t, err)
				runner.outputs[tt.key] = []byte(tt.output)
				err = cleanup(context.Background())
			}
			require.Error(t, err, "unsafe state accepted")
			assertDynamicMIGCleanupCommands(t, runner.commands)
			for _, cmd := range runner.commands {
				require.NotContains(t, commandKey(cmd), " -mig ", "unsafe mode mutation")
			}
		})
	}
}

// TestDynamicMIGCannotShareHostMutation rejects conflicting selections before probes.
func TestDynamicMIGCannotShareHostMutation(t *testing.T) {
	for _, opts := range []config.TestOptions{
		{Scenarios: []string{"k8s/draDynamicMig", "k8s/dra"}},
		{Scenarios: []string{"k8s/draDynamicMig"}, MIGConfigure: "true"},
	} {
		runner := &fakeRunner{results: map[string]e2eexec.Result{}}
		_, err := prepareHostBeforeCluster(context.Background(), io.Discard, runner, opts, testMIGLockPath(t), os.Geteuid())
		if err == nil || len(runner.commands) != 0 {
			t.Fatalf("conflicting selection probed or accepted: %v", err)
		}
	}
}

// TestDynamicMIGPreservesCDIChanges rejects edits and new files instead of restoring over another actor's state.
func TestDynamicMIGPreservesCDIChanges(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("MIG host configuration requires Linux")
	}

	for _, tt := range []struct {
		name       string
		absent     bool
		key, value string
		missing    bool
	}{
		{name: "existing file edited", key: commandKey(sudoCommand("cat", cdiSpecPath)), value: "foreign bytes"},
		{name: "existing mode changed", key: commandKey(sudoCommand("stat", "-c", "%a %u:%g", cdiSpecPath)), value: "600 0:0"},
		{name: "existing owner changed", key: commandKey(sudoCommand("stat", "-c", "%a %u:%g", cdiSpecPath)), value: "644 1000:0"},
		{name: "existing group changed", key: commandKey(sudoCommand("stat", "-c", "%a %u:%g", cdiSpecPath)), value: "644 0:1000"},
		{name: "existing file removed", key: commandKey(sudoCommand("test", "-e", cdiSpecPath)), missing: true},
		{name: "new foreign file", absent: true, key: commandKey(sudoCommand("cat", cdiSpecPath)), value: "new foreign bytes"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runner := &fakeRunner{outputs: map[string][]byte{"id -u": []byte("0"), testDynamicMIGInventoryCommand: []byte(cleanDynamicMIGInventory), "nvidia-smi -L": []byte("GPU 0: Test\nGPU 1: Test"), commandKey(sudoCommand("cat", cdiSpecPath)): []byte("original bytes")}, results: map[string]e2eexec.Result{}}
			exists := commandKey(sudoCommand("test", "-e", cdiSpecPath))
			if tt.absent {
				runner.results[exists] = e2eexec.Result{ExitCode: 1}
			}
			cleanup, err := prepareHostBeforeCluster(context.Background(), io.Discard, runner, config.TestOptions{Scenarios: []string{"k8s/draDynamicMig"}}, testMIGLockPath(t), os.Geteuid())
			require.NoError(t, err)
			delete(runner.results, exists)
			if tt.missing {
				runner.results[tt.key] = e2eexec.Result{ExitCode: 1}
			} else {
				runner.outputs[tt.key] = []byte(tt.value)
			}
			setup := len(runner.commands)
			err = cleanup(context.Background())
			require.ErrorContains(t, err, "CDI state changed")
			assertDynamicMIGCleanupCommands(t, runner.commands[setup:])
		})
	}
}

// TestDynamicMIGCleanupSurvivesCancellation keeps cleanup bounded and releases ownership even after a mode error.
func TestDynamicMIGCleanupSurvivesCancellation(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("MIG host configuration requires Linux")
	}

	for _, failMode := range []bool{false, true} {
		t.Run(fmt.Sprintf("mode failure %t", failMode), func(t *testing.T) {
			runner := &fakeRunner{outputs: map[string][]byte{"id -u": []byte("0"), testDynamicMIGInventoryCommand: []byte(cleanDynamicMIGInventory), "nvidia-smi -L": []byte("GPU 0: Test\nGPU 1: Test")}, results: map[string]e2eexec.Result{}}
			path := testMIGLockPath(t)
			cleanup, err := prepareHostBeforeCluster(context.Background(), io.Discard, runner, config.TestOptions{Scenarios: []string{"k8s/draDynamicMig"}}, path, os.Geteuid())
			require.NoError(t, err)
			modeCommand := commandKey(sudoCommand(nvidiaSMI, "-i", "GPU-a", "-mig", "0"))
			runner.outputs[testDynamicMIGInventoryCommand] = []byte(enabledDynamicMIGInventory)
			if failMode {
				runner.results[modeCommand] = e2eexec.Result{ExitCode: 1, Stderr: []byte("mode restore failure")}
			}
			runner.beforeRun = func(commandCtx context.Context, cmd e2eexec.Command) {
				assertLiveMIGContext(t, commandCtx)
				assertBoundedMIGCleanup(t, commandCtx)
				assertDynamicMIGLockHeld(t, commandCtx, path)
				if !failMode && commandKey(cmd) == modeCommand {
					runner.outputs[testDynamicMIGInventoryCommand] = []byte(cleanDynamicMIGInventory)
				}
			}
			setup := len(runner.commands)
			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			err = cleanup(canceled)
			if failMode {
				require.ErrorContains(t, err, "mode restore failure")
			} else {
				require.NoError(t, err)
			}
			require.True(t, assertDynamicMIGCleanupCommands(t, runner.commands[setup:]), "cleanup skipped CDI check")
			release, err := acquireMIGLock(context.Background(), io.Discard, &fakeRunner{}, path, os.Geteuid())
			require.NoError(t, err, "cleanup retained lock")
			require.NoError(t, release())
		})
	}
}

// assertDynamicMIGLockHeld checks that a second run cannot acquire the lock during restoration.
func assertDynamicMIGLockHeld(t *testing.T, ctx context.Context, path string) {
	t.Helper()

	release, err := acquireMIGLock(ctx, io.Discard, &fakeRunner{}, path, os.Geteuid())
	if err == nil {
		require.NoError(t, release())
		t.Error("cleanup released ownership before restoration finished")
	}
}

// TestWaitForDynamicMIGUnprepare waits for a pending mode to clear before driver teardown may proceed.
func TestWaitForDynamicMIGUnprepare(t *testing.T) {
	for _, tc := range []struct {
		name        string
		first       string
		readyOnRead int
	}{
		{name: "already clean", first: cleanDynamicMIGInventory, readyOnRead: 1},
		{name: "pending then clean", first: pendingDynamicMIGInventory, readyOnRead: 2},
		{name: "pending at deadline", first: pendingDynamicMIGInventory},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner, reads := dynamicMIGUnprepareRunner(tc.first, tc.readyOnRead)

			timeout := 5 * time.Second
			if tc.readyOnRead == 0 {
				timeout = 0
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			err := waitForDynamicMIGUnprepare(ctx, runner, time.Millisecond)
			if tc.readyOnRead == 0 {
				require.ErrorIs(t, err, context.DeadlineExceeded)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.readyOnRead, *reads)
			}
			for _, cmd := range runner.commands {
				require.Equal(t, "nvidia-smi", cmd.Name)
				require.Empty(t, cmd.LogName, "unprepare observation mutated host")
			}
		})
	}
}

// dynamicMIGUnprepareRunner changes the inventory on the requested read and counts inventory polls.
func dynamicMIGUnprepareRunner(first string, readyOnRead int) (*fakeRunner, *int) {
	runner := &fakeRunner{outputs: map[string][]byte{
		"nvidia-smi -L":                []byte("GPU 0: Test\nGPU 1: Test"),
		testDynamicMIGInventoryCommand: []byte(first),
	}}
	reads := new(int)
	runner.beforeRun = func(_ context.Context, command e2eexec.Command) {
		if commandKey(command) != testDynamicMIGInventoryCommand {
			return
		}
		*reads++
		if *reads == readyOnRead {
			runner.outputs[testDynamicMIGInventoryCommand] = []byte(cleanDynamicMIGInventory)
		}
	}

	return runner, reads
}
