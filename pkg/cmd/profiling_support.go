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

package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/counters"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/dcgmprovider"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/deviceinfo"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicemonitoring"
)

// selectedProfilingGPUs returns the physical GPUs that the GPU watch of cfg's
// device selection covers and that DCGM can reach: the selected whole GPUs and
// the parents of selected MIG instances, each once. It uses the same discovery
// and selection as the registry build. GPUs whose DCGM status is not OK are
// excluded from capability queries; DCGM can still reject them during watch
// group creation. The identity includes the GPU UUIDs, selector and MIG layout;
// reusable is false for placeholder identities. Use the returned discovery
// snapshot to build the same candidate's GPU watch list.
func selectedProfilingGPUs(cfg *appconfig.Config) (gpus []counters.ProfilingGPU, selectionIdentity string, reusable bool, info *deviceinfo.Info, err error) {
	defer func() {
		if p := recover(); p != nil {
			gpus, selectionIdentity, reusable, info = nil, "", false, nil
			err = fmt.Errorf("discover selected GPUs: %w", profilingPanicError("GPU inventory discovery", p))
		}
	}()

	info, err = deviceinfo.Initialize(
		cfg.GPUDeviceOptions, cfg.SwitchDeviceOptions, cfg.CPUDeviceOptions, cfg.UseFakeGPUs, dcgm.FE_GPU,
	)
	if err != nil {
		return nil, "", false, nil, fmt.Errorf("discover selected GPUs: %w", err)
	}

	identity := []string{fmt.Sprintf("selection:%v", cfg.GPUDeviceOptions)}
	reusable = true
	for _, gpu := range devicemonitoring.GetPhysicalGPUs(info) {
		id := gpu.DeviceInfo.GPU
		discovered := info.GPU(id)

		// Keep identity changes visible even when this GPU cannot answer a query.
		reusable = reusable && !discovered.SyntheticGPUUUID && gpu.DeviceInfo.UUID != ""
		identity = append(identity, fmt.Sprintf("GPU:%d:%q:%q:%v:%t", id,
			gpu.DeviceInfo.UUID, gpu.DeviceInfo.Identifiers.Model, discovered.Status, discovered.MigEnabled))

		for _, instance := range discovered.GPUInstances {
			identity = append(identity, fmt.Sprintf("GI:%d:%d:%v", id, instance.EntityId, instance.Info))
			for _, compute := range instance.ComputeInstances {
				identity = append(identity, fmt.Sprintf("CI:%d:%d:%d:%v", id, instance.EntityId, compute.EntityId, compute.InstanceInfo))
			}
		}

		if discovered.Status != dcgm.EntityStatusOk {
			slog.Debug("Not asking a GPU for profiling support because DCGM cannot reach it",
				slog.Uint64("gpu", uint64(id)), slog.Any("status", discovered.Status))
			continue
		}

		gpus = append(gpus, counters.ProfilingGPU{ID: id, Model: gpuModelName(gpu.DeviceInfo)})
	}

	slices.Sort(identity)
	return gpus, strings.Join(identity, "\n"), reusable, info, nil
}

// logProfilingSupport logs the result of one support query. When the GPUs
// support different profiling fields, it also logs each GPU's model and field
// count and the names of the fields that only some GPUs support.
func logProfilingSupport(reloadID uint64, support counters.ProfilingSupport) {
	fieldCount := len(support.Union().FieldIDs())
	var models, details []string

	for _, gpu := range support.PerGPU {
		details = append(details, fmt.Sprintf("GPU %d (%s): %d profiling fields", gpu.GPU.ID, gpu.GPU.Model, len(gpu.FieldIDs)))
		if !slices.Contains(models, gpu.GPU.Model) {
			models = append(models, gpu.GPU.Model)
		}
	}

	if unshared := support.UnsharedFieldIDs(); len(unshared) > 0 {
		slog.Info("Selected GPUs support different profiling fields; watching each GPU's supported fields",
			slog.Uint64("reload_id", reloadID),
			slog.String("gpus", strings.Join(details, "; ")),
			slog.Int("shared_field_count", len(support.Shared.FieldIDs())),
			slog.String("partially_supported_fields", strings.Join(profilingFieldNames(unshared), ", ")))
	}

	slog.Info("Successfully queried DCGM profiling metric groups",
		slog.Uint64("reload_id", reloadID),
		slog.Int("gpu_count", len(support.PerGPU)),
		slog.Int("field_count", fieldCount),
		slog.String("gpu_model", strings.Join(models, ", ")))
}

// profilingFieldNames returns DCGM's name for each field, such as
// "dram_active", or "field ID <n>" when DCGM has no name for it.
func profilingFieldNames(fieldIDs []uint) []string {
	client := dcgmprovider.Client()
	names := make([]string, 0, len(fieldIDs))

	for _, fieldID := range fieldIDs {
		meta, err := client.FieldGetByID(dcgm.Short(fieldID)) //nolint:gosec // DCGM field IDs fit in 16 bits
		if err != nil || meta.Tag == "" {
			names = append(names, "field ID "+strconv.FormatUint(uint64(fieldID), 10))
			continue
		}
		names = append(names, meta.Tag)
	}

	return names
}

// gpuModelName returns the GPU's model name, or "unknown" when DCGM did not
// report one.
func gpuModelName(device dcgm.Device) string {
	if device.Identifiers.Model == "" {
		return "unknown"
	}

	return device.Identifiers.Model
}

// queryProfilingSupport converts optional profiling API panics into query failures.
func queryProfilingSupport(ctx context.Context, gpus []counters.ProfilingGPU) (support counters.ProfilingSupport, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = profilingPanicError("profiling API", p)
		}
	}()

	client := dcgmprovider.Client()
	return counters.QueryProfilingSupport(gpus, func(id uint) ([]dcgm.MetricGroup, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		return client.GetSupportedMetricGroups(id)
	})
}

// profilingPanicError keeps native status codes available to recovery decisions.
func profilingPanicError(operation string, value any) error {
	if err, ok := value.(error); ok {
		return fmt.Errorf("%s panicked: %w", operation, err)
	}

	return fmt.Errorf("%s panicked: %v", operation, value)
}
