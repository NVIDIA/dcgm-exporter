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

package appconfig

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestExtraConfigMapSelector checks opt-in label selectors and prevents an accidental namespace-wide selection.
func TestExtraConfigMapSelector(t *testing.T) {
	for _, tc := range []struct {
		selector string
		valid    bool
	}{
		{"", true},
		{"dcgm-extra=true", true},
		{"dcgm-extra", true},
		{"team in (a,b)", true},
		{" ", false},
		{"bad===", false},
	} {
		t.Run(tc.selector, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.ExtraConfigMapsSelector = tc.selector
			errs := ValidateValues(cfg, func(string) string { return "test" })
			assert.Equal(t, tc.valid, len(errs) == 0, "%v", errs)
		})
	}
}
