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

// RuntimeClass names the recovery action a DCGM failure permits.
type RuntimeClass int

const (
	RuntimeTransient RuntimeClass = iota
	RuntimeConnectionLost
	RuntimeNVMLUnavailable
	RuntimeUnsupported
)

// ClassifyRuntimeError classifies native failures for background checks and rebuilds.
// Nil has no failure; callers handle it before asking for a recovery action.
func ClassifyRuntimeError(err error) RuntimeClass {
	for _, class := range []RuntimeClass{RuntimeConnectionLost, RuntimeNVMLUnavailable, RuntimeUnsupported} {
		if matchesRuntimeStatus(err, func(code int) bool { return classifyRuntimeCode(code) == class }) {
			return class
		}
	}
	return RuntimeTransient
}

// classifyRuntimeCode names the action for one native DCGM status.
func classifyRuntimeCode(code int) RuntimeClass {
	switch code {
	case dcgm.DCGM_ST_CONNECTION_NOT_VALID, dcgm.DCGM_ST_UNINITIALIZED:
		return RuntimeConnectionLost
	case dcgm.DCGM_ST_NVML_NOT_LOADED:
		return RuntimeNVMLUnavailable
	case dcgm.DCGM_ST_NOT_SUPPORTED:
		return RuntimeUnsupported
	default:
		return RuntimeTransient
	}
}
