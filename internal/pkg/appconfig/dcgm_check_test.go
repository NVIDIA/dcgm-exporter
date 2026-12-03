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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDCGMCheckSettings checks fixed defaults, YAML application, and resolved bounds.
func TestDCGMCheckSettings(t *testing.T) {
	defaults := DefaultConfig()
	assert.Equal(t, 5*time.Minute, defaults.DCGMHostengineUnreachableTimeout)
	assert.Equal(t, 10*time.Second, defaults.MIGChangePollInterval)
	assert.True(t, defaults.EnableMIGChangeWatch)
	for _, tt := range []struct {
		interval, timeout string
		valid             bool
	}{
		{"1s", "2s", true},
		{"2m30s", "5m", true},
		{"2s", "4s", true},
		{"0s", "5m", false},
		{"500ms", "5m", false},
		{"151s", "6m", false},
		{"10s", "19s", false},
		{"10s", "0s", false},
	} {
		t.Run(tt.interval+"/"+tt.timeout, func(t *testing.T) {
			y, err := ParseYAMLConfig([]byte(fmt.Sprintf("version: 2\nsources:\n  dcgm:\n    hostengine_unreachable_timeout: %s\n    detect_mig_changes: {enabled: false, every: %s}\n", tt.timeout, tt.interval)))
			if err != nil {
				require.False(t, tt.valid)
				return
			}
			config := DefaultConfig()
			err = y.ApplyTo(config)
			if err != nil {
				require.False(t, tt.valid)
				return
			}
			errs := ValidateValues(config, func(field string) string { return field })
			assert.Equal(t, tt.valid, len(errs) == 0, errs)
			assert.False(t, config.EnableMIGChangeWatch)
			assert.Equal(t, "sources.dcgm.detect_mig_changes.every", y.SettingOrigins()["MIGChangePollInterval"])
		})
	}
}
