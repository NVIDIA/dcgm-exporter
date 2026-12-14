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

package static_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/releaseutil"
	"sigs.k8s.io/yaml"
)

// TestExtraConfigMapRBAC checks namespace-scoped grants and cross-namespace subjects.
func TestExtraConfigMapRBAC(t *testing.T) {
	for _, tc := range []struct {
		name       string
		namespaces []string
		external   bool
		want       []string
	}{
		{name: "default", want: []string{"dcgm-exporter"}},
		{name: "explicit", namespaces: []string{"monitoring", "team-a", "team-a"}, want: []string{"team-a", "monitoring"}},
		{name: "external", namespaces: []string{"team-a"}, external: true, want: []string{"team-a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]interface{}{
				"config": map[string]interface{}{"metrics": []interface{}{map[string]interface{}{
					"file":                        "/etc/dcgm-exporter/default-counters.csv",
					"extra_configmaps_selector":   "extra=true",
					"extra_configmaps_namespaces": tc.namespaces,
				}}},
			}
			if tc.external {
				values["configMap"] = map[string]interface{}{"existingName": "external"}
				values["extraConfigMaps"] = map[string]interface{}{"enabled": true, "namespaces": tc.namespaces}
			}
			resources := renderChart(t, values)
			var namespaces []string
			for _, resource := range resources {
				if resource.Kind == "Role" {
					namespaces = append(namespaces, resource.Metadata.Namespace)
					require.Len(t, resource.Rules, 1)
					assert.Equal(t, []string{"configmaps"}, resource.Rules[0].Resources)
					assert.Equal(t, []string{"get", "list", "watch"}, resource.Rules[0].Verbs)
				}
			}
			assert.ElementsMatch(t, tc.want, namespaces)
			release, err := runHelmInstall(t, values)
			require.NoError(t, err)
			// Decode bindings separately so both the target namespace and SA namespace are asserted.
			var bindings int
			for _, doc := range releaseutil.SplitManifests(release.Manifest) {
				var binding struct {
					Kind     string `json:"kind"`
					Metadata struct {
						Namespace string `json:"namespace"`
					} `json:"metadata"`
					Subjects []struct {
						Name      string `json:"name"`
						Namespace string `json:"namespace"`
					} `json:"subjects"`
					RoleRef struct {
						Kind string `json:"kind"`
					} `json:"roleRef"`
				}
				require.NoError(t, yaml.Unmarshal([]byte(doc), &binding))
				if binding.Kind != "RoleBinding" {
					continue
				}
				bindings++
				assert.Contains(t, tc.want, binding.Metadata.Namespace)
				require.Len(t, binding.Subjects, 1)
				assert.Equal(t, "dcgm-exporter", binding.Subjects[0].Namespace)
				assert.Equal(t, "dcgm-exporter", binding.Subjects[0].Name)
				assert.Equal(t, "Role", binding.RoleRef.Kind)
			}
			assert.Len(t, tc.want, bindings)
			values["extraConfigMaps"] = map[string]interface{}{"enabled": tc.external, "namespaces": tc.namespaces, "rbac": map[string]interface{}{"create": false}}
			assert.False(t, hasResourceKind(renderChart(t, values), "Role"))
		})
	}
}
