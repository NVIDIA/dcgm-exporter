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

import (
	"errors"
	"fmt"
	"testing"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
)

// TestFatalProfilingErrorVisitsEveryBranch checks wrapped and joined terminal
// failures while keeping missing NVML a capability failure.
func TestFatalProfilingErrorVisitsEveryBranch(t *testing.T) {
	nvml := &dcgm.Error{Code: dcgm.DCGM_ST_NVML_NOT_LOADED}
	connection := &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID}
	timeout := &dcgm.Error{Code: dcgm.DCGM_ST_TIMEOUT}
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"no failure", nil, false},
		{"missing NVML", nvml, false},
		{"timeout", timeout, false},
		{"joined NVML then connection", errors.Join(nvml, connection), true},
		{"joined timeout then legacy connection", errors.Join(timeout, errors.New("Host engine connection invalid/disconnected")), true},
		{"wrapped join", fmt.Errorf("discovery: %w", errors.Join(timeout, connection)), true},
		{"wrapped mixed legacy join", fmt.Errorf("discovery: %w", errors.Join(timeout, errors.New("Host engine connection invalid/disconnected"))), true},
		{"legacy missing NVML", errors.New("Cannot perform the requested operation because NVML doesn't exist on this system."), false},
		{"initialization", &dcgm.Error{Code: dcgm.DCGM_ST_INIT_ERROR}, true},
		{"library", &dcgm.Error{Code: dcgm.DCGM_ST_LIBRARY_NOT_FOUND}, true},
		{"legacy initialization", errors.New("DCGM initialization error"), true},
		{"legacy library", errors.New("DCGM library could not be found"), true},
		{"uninitialized", &dcgm.Error{Code: dcgm.DCGM_ST_UNINITIALIZED}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, IsFatalProfilingError(tt.err))
		})
	}
}
