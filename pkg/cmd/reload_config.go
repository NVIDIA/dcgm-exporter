/*
 * SPDX-FileCopyrightText: Copyright (c) 2024-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
 * SPDX-License-Identifier: Apache-2.0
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
	"errors"
	"slices"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
)

// buildConfigReload rereads a configured YAML file when OTLP was enabled at
// startup; otherwise it copies the saved config. Changes to output selection,
// metric file paths, exporter metrics, scrape limits, the health listen address,
// HPC job mapping, debug dumps, the DCGM cleanup timeout, GPU selection, or GPU
// watching require a restart.
func (r *reloadCoordinator) buildConfigReload() (*appconfig.Config, error) {
	if r.reloadConfig == nil || !r.reloadConfig.EnableOTLP || r.reloadConfig.ConfigFile == "" {
		return r.buildReloadConfig()
	}

	if r.readConfig == nil {
		return nil, errors.New("buildConfigReload: no YAML reader configured")
	}

	cfg, err := r.readConfig()
	if err != nil {
		return nil, err
	}

	if err := validateConfigReload(cfg, r.reloadConfig); err != nil {
		return nil, err
	}

	cfg.ServiceInstanceID = r.reloadConfig.ServiceInstanceID
	return cfg, nil
}

// validateConfigReload rejects changes to settings whose resources are fixed
// at startup. Call it before publishing a reread configuration.
func validateConfigReload(next, current *appconfig.Config) error {
	if next.ExtraConfigMapsSelector != current.ExtraConfigMapsSelector || !slices.Equal(next.ExtraConfigMapsNamespaces, current.ExtraConfigMapsNamespaces) {
		return errors.New("changing extra ConfigMap discovery settings requires exporter restart")
	}
	if next.DisablePrometheus != current.DisablePrometheus || next.EnableOTLP != current.EnableOTLP {
		return errors.New("changing output selection requires exporter restart")
	}

	oldMetricFile, oldWatched := current.MetricFileWatcherPath()
	newMetricFile, newWatched := next.MetricFileWatcherPath()
	if oldWatched != newWatched || oldMetricFile != newMetricFile {
		return errors.New("changing metrics.file source requires exporter restart")
	}

	if next.EnableExporterMetrics != current.EnableExporterMetrics {
		return errors.New("changing metrics.enableExporterMetrics requires exporter restart")
	}

	if next.MaxConcurrentScrapes != current.MaxConcurrentScrapes {
		return errors.New("changing server.maxConcurrentScrapes requires exporter restart")
	}

	if next.ListenHealth != current.ListenHealth {
		return errors.New("changing server.listen_health requires exporter restart")
	}

	if hpcJobMappingChanged(next, current) {
		return errors.New("changing sources.hpc_jobs requires exporter restart")
	}

	if next.DumpConfig != current.DumpConfig {
		return errors.New("changing debug_dump requires exporter restart")
	}

	if next.DCGMHostengineUnreachableTimeout != current.DCGMHostengineUnreachableTimeout || next.MIGChangePollInterval != current.MIGChangePollInterval || next.EnableMIGChangeWatch != current.EnableMIGChangeWatch {
		return errors.New("changing sources.dcgm background check settings requires exporter restart")
	}

	if next.DCGMCleanupTimeout != current.DCGMCleanupTimeout {
		return errors.New("changing sources.dcgm.cleanup_timeout requires exporter restart")
	}

	// Profiling support is queried only for the GPUs selected at startup.
	if !sameDeviceOptions(next.GPUDeviceOptions, current.GPUDeviceOptions) {
		return errors.New("changing metrics[0].entities.gpu requires exporter restart")
	}

	if next.EnableGPUBindUnbindWatch != current.EnableGPUBindUnbindWatch ||
		next.GPUBindUnbindPollInterval != current.GPUBindUnbindPollInterval {
		return errors.New("changing sources.dcgm.detectBindUnbind requires exporter restart")
	}

	return nil
}

// sameDeviceOptions reports whether two device selections select the same
// devices. An empty range and a missing range are the same.
func sameDeviceOptions(a, b appconfig.DeviceOptions) bool {
	return a.Flex == b.Flex && slices.Equal(a.MajorRange, b.MajorRange) && slices.Equal(a.MinorRange, b.MinorRange)
}

// hpcJobMappingChanged says the HPC mapping directory or one of its file
// limits differs. The mapper keeps the values it started with.
func hpcJobMappingChanged(next, current *appconfig.Config) bool {
	return next.HPCJobMappingDir != current.HPCJobMappingDir ||
		next.HPCJobMappingMaxFileBytes != current.HPCJobMappingMaxFileBytes ||
		next.HPCJobMappingMaxJobIDBytes != current.HPCJobMappingMaxJobIDBytes ||
		next.HPCJobMappingMaxJobsPerFile != current.HPCJobMappingMaxJobsPerFile
}
