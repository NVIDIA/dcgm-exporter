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

package dcgmerrors

import "github.com/NVIDIA/go-dcgm/pkg/dcgm"

// IsFatalProfilingError reports terminal profiling-discovery failures. Missing
// NVML is a capability failure here; the existing scrape taxonomy stays stricter.
func IsFatalProfilingError(err error) bool {
	return matchesRuntimeStatus(err, func(code int) bool {
		return code != dcgm.DCGM_ST_NVML_NOT_LOADED && isFatalScrapeCode(code)
	})
}

// IsDiscoveryTimeout reports whether DCGM timed out reading GPU inventory.
func IsDiscoveryTimeout(err error) bool {
	return matchesRuntimeStatus(err, func(code int) bool { return code == dcgm.DCGM_ST_TIMEOUT })
}
