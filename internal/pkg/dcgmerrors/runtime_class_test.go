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

// TestClassifyRuntimeError checks typed errors and the exact legacy status messages.
func TestClassifyRuntimeError(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want RuntimeClass
	}{
		{"connection typed", &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID}, RuntimeConnectionLost},
		{"connection legacy", errors.New("Host engine connection invalid/disconnected"), RuntimeConnectionLost},
		{"uninitialized legacy", errors.New("Object is in an undefined state"), RuntimeConnectionLost},
		{"nvml typed", &dcgm.Error{Code: dcgm.DCGM_ST_NVML_NOT_LOADED}, RuntimeNVMLUnavailable},
		{"nvml legacy", errors.New("Cannot perform the requested operation because NVML doesn't exist on this system."), RuntimeNVMLUnavailable},
		{"unsupported", errors.New("Feature not supported"), RuntimeUnsupported},
		{"timeout", &dcgm.Error{Code: dcgm.DCGM_ST_TIMEOUT}, RuntimeTransient},
		{"unknown", errors.New("NVML unavailable"), RuntimeTransient},
		{"similar text", errors.New("not an Object is in an undefined state"), RuntimeTransient},
		{"typed status wins", fmt.Errorf("%w: Host engine connection invalid/disconnected", &dcgm.Error{Code: dcgm.DCGM_ST_TIMEOUT}), RuntimeTransient},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := fmt.Errorf("discovery: %w", tt.err)
			assert.Equal(t, tt.want, ClassifyRuntimeError(err))
		})
	}
}

// TestRuntimeClassVisitsEveryBranch retains recovery actions behind wrapped
// or joined nonfatal failures.
func TestRuntimeClassVisitsEveryBranch(t *testing.T) {
	nvml := &dcgm.Error{Code: dcgm.DCGM_ST_NVML_NOT_LOADED}
	connection := &dcgm.Error{Code: dcgm.DCGM_ST_CONNECTION_NOT_VALID}
	timeout := &dcgm.Error{Code: dcgm.DCGM_ST_TIMEOUT}
	for _, tt := range []struct {
		name  string
		err   error
		class RuntimeClass
	}{
		{"missing NVML", nvml, RuntimeNVMLUnavailable},
		{"timeout", timeout, RuntimeTransient},
		{"joined NVML then connection", errors.Join(nvml, connection), RuntimeConnectionLost},
		{"joined timeout then legacy connection", errors.Join(timeout, errors.New("Host engine connection invalid/disconnected")), RuntimeConnectionLost},
		{"wrapped join", fmt.Errorf("discovery: %w", errors.Join(timeout, connection)), RuntimeConnectionLost},
		{"wrapped mixed legacy join", fmt.Errorf("discovery: %w", errors.Join(timeout, errors.New("Host engine connection invalid/disconnected"))), RuntimeConnectionLost},
		{"legacy missing NVML", errors.New("Cannot perform the requested operation because NVML doesn't exist on this system."), RuntimeNVMLUnavailable},
		{"initialization", &dcgm.Error{Code: dcgm.DCGM_ST_INIT_ERROR}, RuntimeTransient},
		{"library", &dcgm.Error{Code: dcgm.DCGM_ST_LIBRARY_NOT_FOUND}, RuntimeTransient},
		{"legacy initialization", errors.New("DCGM initialization error"), RuntimeTransient},
		{"legacy library", errors.New("DCGM library could not be found"), RuntimeTransient},
		{"uninitialized", &dcgm.Error{Code: dcgm.DCGM_ST_UNINITIALIZED}, RuntimeConnectionLost},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.class, ClassifyRuntimeError(tt.err))
		})
	}
}
