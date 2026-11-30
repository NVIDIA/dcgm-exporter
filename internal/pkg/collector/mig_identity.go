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

package collector

import (
	"strconv"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/devicemonitoring"
)

// fillMIGIdentity preserves the topology's NVML IDs, including compute instance zero.
// DCGM entity IDs remain separate and are used only for native requests and lookup.
func fillMIGIdentity(metric *Metric, info devicemonitoring.Info) {
	if info.InstanceInfo != nil {
		metric.MigProfile = info.InstanceInfo.ProfileName
		metric.GPUInstanceID = strconv.FormatUint(uint64(info.InstanceInfo.Info.NvmlInstanceId), 10)
	}
	if info.ComputeInstanceInfo != nil {
		metric.GPUComputeInstanceID = strconv.FormatUint(uint64(info.ComputeInstanceInfo.InstanceInfo.NvmlComputeInstanceId), 10)
	}
}
