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

package counters

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
)

// extraMetricMap creates a labeled metric source in the requested namespace.
func extraMetricMap(namespace, name, csv string) *corev1.ConfigMap {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      name,
			Labels:    map[string]string{"dcgm-extra": "true"},
		},
		Data: map[string]string{"metrics": csv},
	}
	return cm
}

// extraMetricConfig configures an inline base plus same-namespace API discovery.
func extraMetricConfig(t *testing.T, objects ...runtime.Object) (*appconfig.Config, *fake.Clientset) {
	t.Helper()
	t.Setenv("POD_NAMESPACE", "monitoring")
	client := fake.NewSimpleClientset(objects...)
	previous := getKubeClient
	getKubeClient = func() (kubernetes.Interface, error) { return client, nil }
	t.Cleanup(func() { getKubeClient = previous })
	cfg := appconfig.DefaultConfig()
	cfg.ExtraConfigMapsSelector = "dcgm-extra=true"
	cfg.MetricSource = appconfig.MetricSource{
		Kind: appconfig.MetricSourceInline,
		Fields: []appconfig.MetricField{{
			Name:           "DCGM_FI_DEV_GPU_TEMP_CELSIUS",
			PrometheusType: "gauge",
			Help:           "temperature",
		}},
	}
	return cfg, client
}

// TestExtraConfigMapsMerge checks deterministic merge, deduplication and namespace/label filtering.
func TestExtraConfigMapsMerge(t *testing.T) {
	ignored := extraMetricMap("monitoring", "unselected", "invalid CSV")
	ignored.Labels = nil
	cfg, client := extraMetricConfig(t,
		extraMetricMap("monitoring", "z-last", "DCGM_FI_DEV_MEM_CLOCK,gauge,memory clock\n"),
		extraMetricMap("monitoring", "a-first", "DCGM_FI_DEV_GPU_TEMP_CELSIUS,gauge,temperature\nDCGM_FI_DEV_SM_CLOCK,gauge,sm clock\n"),
		extraMetricMap("other", "wrong-namespace", "invalid CSV"), ignored,
	)
	set, err := PrepareCounters(context.Background(), cfg)
	require.NoError(t, err)
	require.Len(t, set.DCGMCounters, 3)
	assert.Equal(t, "DCGM_FI_DEV_GPU_TEMP_CELSIUS", set.DCGMCounters[0].FieldName)
	assert.Equal(t, "DCGM_FI_DEV_SM_CLOCK", set.DCGMCounters[1].FieldName)
	assert.Equal(t, "DCGM_FI_DEV_MEM_CLOCK", set.DCGMCounters[2].FieldName)
	require.Len(t, client.Actions(), 1)
	action := client.Actions()[0].(ktesting.ListAction)
	assert.Equal(t, "monitoring", action.GetNamespace())
	assert.Equal(t, "dcgm-extra=true", action.GetListRestrictions().Labels.String())
}

// TestExtraConfigMapsRejectInvalidSources checks errors identify ConfigMaps and conflicting rows.
func TestExtraConfigMapsRejectInvalidSources(t *testing.T) {
	for _, tc := range []struct{ name, csv, want string }{
		{"alias conflict", "DCGM_FI_DEV_GPU_TEMP,gauge,temperature", "output name"},
		{"type conflict", "DCGM_FI_DEV_GPU_TEMP_CELSIUS,counter,temperature", "TYPE"},
		{"help conflict", "DCGM_FI_DEV_GPU_TEMP_CELSIUS,gauge,different", "HELP"},
		{"invalid type", "DCGM_FI_DEV_SM_CLOCK,invalid,clock", "unsupported Prometheus metric type"},
		{"malformed CSV", "\"unterminated", "parse error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := extraMetricConfig(t, extraMetricMap("monitoring", "team-a", tc.csv))
			_, err := PrepareCounters(context.Background(), cfg)
			require.ErrorContains(t, err, tc.want)
			assert.Contains(t, err.Error(), "monitoring/team-a")
			assert.False(t, IsExtraConfigMapReadError(err))
			if IsDuplicateDefinitionError(err) {
				assert.Contains(t, err.Error(), "inline fields[0]")
				assert.Contains(t, err.Error(), "record 1")
			}
		})
	}
}

// TestExtraConfigMapsChanges checks additions, deletions, empty CSVs and missing keys.
func TestExtraConfigMapsChanges(t *testing.T) {
	cfg, client := extraMetricConfig(t)
	set, err := PrepareCounters(context.Background(), cfg)
	require.NoError(t, err)
	require.Len(t, set.DCGMCounters, 1)
	cm, err := client.CoreV1().ConfigMaps("monitoring").Create(t.Context(), extraMetricMap("monitoring", "team-a", "DCGM_FI_DEV_SM_CLOCK,gauge,clock"), metav1.CreateOptions{})
	require.NoError(t, err)
	set, err = GetCounterSet(t.Context(), cfg, DCPCapabilities{})
	require.NoError(t, err)
	require.Len(t, set.DCGMCounters, 2)
	cm.Data["metrics"] = "# all extra metrics removed\n"
	_, err = client.CoreV1().ConfigMaps("monitoring").Update(t.Context(), cm, metav1.UpdateOptions{})
	require.NoError(t, err)
	set, err = PrepareCounters(t.Context(), cfg)
	require.NoError(t, err)
	require.Len(t, set.DCGMCounters, 1)
	cm.Data = nil
	_, err = client.CoreV1().ConfigMaps("monitoring").Update(t.Context(), cm, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = PrepareCounters(t.Context(), cfg)
	require.ErrorContains(t, err, "missing data.metrics")
	require.NoError(t, client.CoreV1().ConfigMaps("monitoring").Delete(t.Context(), cm.Name, metav1.DeleteOptions{}))
	set, err = PrepareCounters(t.Context(), cfg)
	require.NoError(t, err)
	require.Len(t, set.DCGMCounters, 1)
}

// TestExtraConfigMapReadFailure checks that an API failure is not interpreted as an empty selection.
func TestExtraConfigMapReadFailure(t *testing.T) {
	cfg, client := extraMetricConfig(t)
	client.PrependReactor("list", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("API unavailable")
	})
	set, err := PrepareCounters(t.Context(), cfg)
	require.ErrorContains(t, err, "API unavailable")
	require.Nil(t, set)
	require.True(t, IsExtraConfigMapReadError(err))
	cfg.ExtraConfigMapsSelector = ""
	set, err = PrepareCounters(t.Context(), cfg)
	require.NoError(t, err)
	require.Len(t, set.DCGMCounters, 1)
	assert.Len(t, client.Actions(), 1, "disabled discovery never calls Kubernetes")
}

// TestExtraConfigMapsMultipleNamespaces requires a complete snapshot across selected namespaces.
func TestExtraConfigMapsMultipleNamespaces(t *testing.T) {
	cfg, client := extraMetricConfig(t,
		extraMetricMap("team-a", "extra", "DCGM_FI_DEV_SM_CLOCK,gauge,sm clock"),
		extraMetricMap("monitoring", "extra", "DCGM_FI_DEV_MEM_CLOCK,gauge,memory clock"),
	)
	cfg.ExtraConfigMapsNamespaces = []string{"monitoring", "team-a", "team-a"}
	set, err := PrepareCounters(context.Background(), cfg)
	require.NoError(t, err)
	require.Len(t, set.DCGMCounters, 3)
	assert.Equal(t, "DCGM_FI_DEV_MEM_CLOCK", set.DCGMCounters[1].FieldName)
	require.Len(t, client.Actions(), 2)
	assert.Equal(t, "monitoring", client.Actions()[0].GetNamespace())
	assert.Equal(t, "team-a", client.Actions()[1].GetNamespace())
	client.PrependReactor("list", "configmaps", func(action ktesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == "team-a" {
			return true, nil, errors.New("forbidden")
		}
		return false, nil, nil
	})
	set, err = PrepareCounters(context.Background(), cfg)
	require.ErrorContains(t, err, "team-a")
	assert.True(t, IsExtraConfigMapReadError(err))
	assert.Nil(t, set)
}
