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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	e2eexec "github.com/NVIDIA/dcgm-exporter/internal/e2e/exec"
)

// prepareDynamicMIG records a clean host under the existing lock without creating partitions.
// DRA must unprepare all claims before this restore hook runs; residual instances are a conflict.
func prepareDynamicMIG(ctx context.Context, stdout io.Writer, runner e2eexec.Runner, lockPath string, lockUID int) (cleanup func(context.Context) error, err error) {
	noop := func(context.Context) error { return nil }
	uid, err := runCommandText(ctx, runner, "id", "-u")
	if err != nil {
		return noop, fmt.Errorf("read dynamic MIG run owner: %w", err)
	}

	if strings.TrimSpace(uid) != "0" {
		return noop, fmt.Errorf("dynamic MIG requires a root-owned local run")
	}

	release, err := acquireMIGLock(ctx, stdout, runner, lockPath, lockUID)
	if err != nil {
		return noop, err
	}

	defer func() {
		if err != nil {
			err = errors.Join(err, release())
		}
	}()
	previous, err := readDynamicMIGInventory(ctx, runner)
	if err != nil {
		return noop, err
	}

	if err := dynamicMIGBaseline(previous); err != nil {
		return noop, err
	}

	if err := refuseUnsafeMIGChange(ctx, runner); err != nil {
		return noop, err
	}

	cdi, err := saveCDISpec(ctx, runner)
	if err != nil {
		return noop, err
	}

	fmt.Fprintln(stdout, "[e2e] Recorded clean dynamic MIG baseline and CDI state; no partitions created")
	var once sync.Once
	var cleanupErr error
	return func(cleanupCtx context.Context) error {
		once.Do(func() {
			restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(cleanupCtx), migRollbackTimeout)
			defer cancel()
			cleanupErr = errors.Join(restoreDynamicMIG(restoreCtx, stdout, runner, previous, cdi), release())
		})
		return cleanupErr
	}, nil
}

const dynamicMIGInventoryQuery = "--query-gpu=uuid,mig.mode.current,mig.mode.pending"

// dynamicMIGGPU records both MIG modes for a physical GPU identified by its stable UUID.
type dynamicMIGGPU struct {
	uuid, current, pending string
}

// readDynamicMIGInventory reads and sorts the complete host inventory for mode and identity checks.
func readDynamicMIGInventory(ctx context.Context, runner e2eexec.Runner) ([]dynamicMIGGPU, error) {
	output, err := runCommandText(ctx, runner, nvidiaSMI, dynamicMIGInventoryQuery, "--format=csv,noheader")
	if err != nil {
		return nil, fmt.Errorf("query dynamic MIG inventory: %w", err)
	}

	var gpus []dynamicMIGGPU
	seen := make(map[string]bool)
	for line := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
		fields := strings.Split(line, ",")
		if len(fields) != 3 {
			return nil, fmt.Errorf("incomplete dynamic MIG inventory row %q", line)
		}
		uuid := strings.TrimSpace(fields[0])
		if !strings.HasPrefix(uuid, "GPU-") || seen[uuid] {
			return nil, fmt.Errorf("invalid or duplicate physical GPU UUID %q", uuid)
		}
		seen[uuid] = true
		gpus = append(gpus, dynamicMIGGPU{uuid: uuid, current: strings.TrimSpace(fields[1]), pending: strings.TrimSpace(fields[2])})
	}

	slices.SortFunc(gpus, func(a, b dynamicMIGGPU) int { return strings.Compare(a.uuid, b.uuid) })
	return gpus, nil
}

// dynamicMIGBaseline requires both modes Disabled on every GPU.
func dynamicMIGBaseline(gpus []dynamicMIGGPU) error {
	if len(gpus) < 2 {
		return fmt.Errorf("dynamic MIG requires at least two physical GPUs")
	}

	for _, gpu := range gpus {
		if !strings.EqualFold(gpu.current, "Disabled") || !strings.EqualFold(gpu.pending, "Disabled") {
			return fmt.Errorf("GPU %s must report MIG Disabled (current and pending), got %s/%s", gpu.uuid, gpu.current, gpu.pending)
		}
	}

	return nil
}

// restoreDynamicMIG restores mode and checks that CDI stayed unchanged after DRA removed its partitions.
// It never destroys residual compute or GPU instances, which may belong to another actor.
func restoreDynamicMIG(ctx context.Context, stdout io.Writer, runner e2eexec.Runner, previous []dynamicMIGGPU, cdi cdiSpecState) error {
	if err := refuseUnsafeMIGChange(ctx, runner); err != nil {
		return fmt.Errorf("dynamic MIG cleanup conflict; retaining host state: %w", err)
	}

	current, err := readDynamicMIGInventory(ctx, runner)
	if err != nil {
		return err
	}

	if !sameDynamicMIGGPUs(previous, current) {
		return fmt.Errorf("dynamic MIG cleanup conflict: GPU inventory changed")
	}
	if err := validateDynamicMIGRestoreModes(current); err != nil {
		return err
	}

	var errs []error
	for _, gpu := range current {
		if strings.EqualFold(gpu.current, "Enabled") {
			errs = append(errs, runInstallCommand(ctx, stdout, runner, "restore_dynamic_mig_mode", sudoCommand(nvidiaSMI, "-i", gpu.uuid, "-mig", "0")))
		}
	}

	errs = append(errs, verifyDynamicMIGRestore(ctx, runner, previous))

	// This setup never writes CDI, so any change belongs to another actor.
	currentCDI, err := saveCDISpec(ctx, runner)
	if err != nil {
		errs = append(errs, fmt.Errorf("check CDI state after dynamic MIG cleanup: %w", err))
	} else if currentCDI.dirExisted != cdi.dirExisted || currentCDI.exists != cdi.exists ||
		currentCDI.mode != cdi.mode || currentCDI.uid != cdi.uid || currentCDI.gid != cdi.gid ||
		!bytes.Equal(currentCDI.content, cdi.content) {
		errs = append(errs, fmt.Errorf("dynamic MIG cleanup conflict: host CDI state changed; preserving current state"))
	}

	return errors.Join(errs...)
}

// validateDynamicMIGRestoreModes refuses unsupported modes and pending enables on currently disabled GPUs.
func validateDynamicMIGRestoreModes(current []dynamicMIGGPU) error {
	for _, gpu := range current {
		validPending := strings.EqualFold(gpu.pending, "Disabled") || strings.EqualFold(gpu.pending, "Enabled") && strings.EqualFold(gpu.current, "Enabled")
		if !validPending || (!strings.EqualFold(gpu.current, "Disabled") && !strings.EqualFold(gpu.current, "Enabled")) {
			return fmt.Errorf("dynamic MIG cleanup conflict: GPU %s reports current/pending mode %s/%s", gpu.uuid, gpu.current, gpu.pending)
		}
	}

	return nil
}

// verifyDynamicMIGRestore checks that the original GPUs all report both modes disabled.
func verifyDynamicMIGRestore(ctx context.Context, runner e2eexec.Runner, previous []dynamicMIGGPU) error {
	verified, err := readDynamicMIGInventory(ctx, runner)
	if err != nil {
		return err
	}
	if !sameDynamicMIGGPUs(previous, verified) {
		return fmt.Errorf("dynamic MIG cleanup conflict: GPU inventory changed during restoration")
	}
	if err := dynamicMIGBaseline(verified); err != nil {
		return fmt.Errorf("verify restored MIG modes: %w", err)
	}

	return nil
}

// sameDynamicMIGGPUs compares the stable identities of two sorted inventories.
func sameDynamicMIGGPUs(a, b []dynamicMIGGPU) bool {
	return slices.EqualFunc(a, b, func(left, right dynamicMIGGPU) bool { return left.uuid == right.uuid })
}

// WaitForDynamicMIGUnprepare observes the clean baseline while the DRA driver can still unprepare claims.
// It never deletes partitions or changes MIG mode; the caller bounds the wait with a live cleanup context.
func WaitForDynamicMIGUnprepare(ctx context.Context, runner e2eexec.Runner) error {
	return waitForDynamicMIGUnprepare(ctx, runner, time.Second)
}

// waitForDynamicMIGUnprepare polls both MIG modes and the instance inventory at the supplied cadence.
func waitForDynamicMIGUnprepare(ctx context.Context, runner e2eexec.Runner, interval time.Duration) error {
	for {
		layout, err := runCommandText(ctx, runner, nvidiaSMI, "-L")
		if err != nil {
			return fmt.Errorf("observe dynamic MIG unprepare: %w", err)
		}
		modes, err := readDynamicMIGInventory(ctx, runner)
		if err != nil {
			return err
		}
		if !strings.Contains(layout, "MIG-GPU") && !strings.Contains(layout, "MIG ") && !strings.Contains(layout, "UUID: MIG-") && dynamicMIGBaseline(modes) == nil {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("DRA did not unprepare dynamic MIG before cleanup deadline: %w", ctx.Err())
		case <-time.After(interval):
		}
	}
}
