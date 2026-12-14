/*
 * Copyright (c) 2025, NVIDIA CORPORATION.  All rights reserved.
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

package kubeclient

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCurrentNamespace checks Downward API and service-account fallback without an all-namespace default.
func TestCurrentNamespace(t *testing.T) {
	for _, tc := range []struct {
		name, env, file, want string
		bad                   bool
	}{
		{name: "downward API", env: "monitoring", file: "other", want: "monitoring"},
		{name: "service account", file: "team-a-space\n", want: "team-a-space"},
		{name: "empty", bad: true},
		{name: "invalid", env: "all/namespaces", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := currentNamespace(tc.env, func(path string) ([]byte, error) {
				require.Equal(t, namespaceFile, path)
				return []byte(tc.file), nil
			})
			if tc.bad {
				require.Error(t, err)
				require.Empty(t, got)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
		})
	}
	_, err := currentNamespace("", func(string) ([]byte, error) { return nil, errors.New("missing namespace file") })
	require.ErrorContains(t, err, "POD_NAMESPACE")
}

// TestConfigMapNamespaces checks defaulting, canonical ordering and bounded scope.
func TestConfigMapNamespaces(t *testing.T) {
	t.Setenv("POD_NAMESPACE", "monitoring")
	got, err := ConfigMapNamespaces(nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"monitoring"}, got)
	input := []string{"z-team-a", "a-team-a", "z-team-a"}
	got, err = ConfigMapNamespaces(input)
	require.NoError(t, err)
	assert.Equal(t, []string{"a-team-a", "z-team-a"}, got)
	assert.Equal(t, []string{"z-team-a", "a-team-a", "z-team-a"}, input)
	for _, invalid := range []string{"", "*", "ALL", "team-a/other"} {
		_, err = ConfigMapNamespaces([]string{invalid})
		require.Error(t, err)
	}
}
