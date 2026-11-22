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
	"strings"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
)

// matchesRuntimeStatus visits every joined or wrapped failure, preserving typed
// statuses over an outer message that happens to contain another status text.
func matchesRuntimeStatus(err error, matches func(int) bool) bool {
	if err == nil {
		return false
	}
	if native, ok := err.(*dcgm.Error); ok {
		return matches(int(native.Code))
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if matchesRuntimeStatus(child, matches) {
				return true
			}
		}
		return false
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return matchesRuntimeStatus(wrapped.Unwrap(), matches)
	}
	code, ok := runtimeStatus(err)
	return ok && matches(code)
}

// runtimeStatus reads typed statuses first, with a narrow fallback for native
// calls whose released bindings return only DCGM's complete status text.
func runtimeStatus(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	var native *dcgm.Error
	if errors.As(err, &native) {
		return int(native.Code), true
	}
	return StatusFromText(err.Error())
}

// StatusFromText recognizes complete DCGM status text from released bindings
// that do not return a typed error.
func StatusFromText(message string) (int, bool) {
	text := strings.ToLower(message)
	for _, status := range []struct {
		code int
		text string
	}{
		{dcgm.DCGM_ST_CONNECTION_NOT_VALID, "host engine connection invalid/disconnected"},
		{dcgm.DCGM_ST_UNINITIALIZED, "object is in an undefined state"},
		{dcgm.DCGM_ST_NVML_NOT_LOADED, "cannot perform the requested operation because nvml doesn't exist on this system."},
		{dcgm.DCGM_ST_NOT_SUPPORTED, "feature not supported"},
		{dcgm.DCGM_ST_LIBRARY_NOT_FOUND, "dcgm library could not be found"},
		{dcgm.DCGM_ST_INIT_ERROR, "dcgm initialization error"},
		{dcgm.DCGM_ST_NO_PERMISSION, "no permission"},
		{dcgm.DCGM_ST_MAX_LIMIT, "max limit reached for the object"},
		{dcgm.DCGM_ST_NOT_WATCHED, "field is not being watched"},
		{dcgm.DCGM_ST_NOT_CONFIGURED, "setting not configured"},
		{dcgm.DCGM_ST_PROFILING_NOT_SUPPORTED, "profiling is not supported for this group of gpus or gpu"},
	} {
		if text == status.text || strings.HasSuffix(text, ": "+status.text) {
			return status.code, true
		}
	}
	return 0, false
}

// IsGroupLimit reports whether DCGM rejected a group allocation at its limit.
func IsGroupLimit(err error) bool {
	return matchesRuntimeStatus(err, func(code int) bool { return code == dcgm.DCGM_ST_MAX_LIMIT })
}

// IsWatchAlreadyStopped reports whether an unwatch found no active watch.
func IsWatchAlreadyStopped(err error) bool {
	return matchesRuntimeStatus(err, func(code int) bool {
		return code == dcgm.DCGM_ST_NOT_WATCHED || code == dcgm.DCGM_ST_NOT_CONFIGURED
	})
}

// IsFatalBuildError preserves the scrape fatal status set while recognizing
// the status-only errors returned by released group and watch bindings.
func IsFatalBuildError(err error) bool {
	return matchesRuntimeStatus(err, isFatalScrapeCode)
}
