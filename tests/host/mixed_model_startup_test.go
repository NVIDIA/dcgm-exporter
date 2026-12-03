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

package host

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/NVIDIA/dcgm-exporter/tests/internal/nvmlinjection"
)

// gpuTemperatureFamily is a GPU metric family that every injected GPU reports.
const gpuTemperatureFamily = "DCGM_FI_DEV_GPU_TEMP_CELSIUS"

var (
	// profilingQueryFailureLog is the exporter's log line when a GPU's profiling
	// support query fails; it names the GPU's ID and model.
	profilingQueryFailureLog = regexp.MustCompile(`Failed to query DCP profiling support: query profiling support of GPU (\d+) \(([^)]+)\)`)
	// dcgmiUUID matches a GPU UUID in dcgmi discovery output.
	dcgmiUUID = regexp.MustCompile(`Device UUID: (GPU-[0-9a-f-]+)`)
)

// noProfilingFixture is the DCGM SKU fixture of a GPU model without profiling
// support. DCGM ships it in the same folder as the run's H200 fixture.
const noProfilingFixture = "T400.yaml"

// runMixedModelStartup starts the exporter with the shipped default metric
// file, which has profiling fields, on GPUs of two models, one of which has no
// profiling support. DCGM refuses a profiling watch on a group of GPUs when any
// of them lacks a watched field, so the exporter must start, serve every GPU,
// log which GPU turned profiling off, and serve no profiling family. The run
// must set NVML_INJECTION_MODE and NVML_YAML_FILE to a fixture of a model with
// profiling support; the test adds the GPU of the T400 fixture from the same
// folder and starts a private hostengine on the merged fixture.
func runMixedModelStartup(t testing.TB) {
	if testing.Short() {
		t.Skip("skipping test in short mode.")
	}

	require.Equal(t, "True", os.Getenv("NVML_INJECTION_MODE"), "NVML injection is required")
	require.NotEmpty(t, os.Getenv("NVML_YAML_FILE"), "NVML_YAML_FILE is required")
	fixtureEnv := []string{"NVML_YAML_FILE=" + mixedModelFixture(t, os.Getenv("NVML_YAML_FILE"))}

	// GPU 0 must report profiling groups, or no profiling field would ever be
	// watched and the check below would prove nothing.
	engine := startTCPHostEngineWithEnv(t, fixtureEnv)
	profile, ok := engine.dcgmi(t, "profile", "-l", "-i", "0")
	require.True(t, ok, "dcgmi profile -l -i 0 failed:\n%s", profile)
	require.Contains(t, profile, "gr_engine_active", "GPU 0 reports no profiling groups:\n%s", profile)
	discovery, ok := engine.dcgmi(t, "discovery", "-l")
	require.True(t, ok, "dcgmi discovery -l failed:\n%s", discovery)
	fixtureUUIDs := matchedValues(dcgmiUUID, discovery)

	port := getRandomAvailablePort(t)
	process, metricsResp := startFastExporterAndWaitWithEnv(
		t,
		fmt.Sprintf("http://localhost:%d/metrics", port),
		fixtureEnv,
		"--collectors", canonicalDefaultCollectorsFile(t),
		"--address", fmt.Sprintf(":%d", port),
		"--remote-hostengine-info", engine.uri(),
	)

	families, err := parseMetricFamilies(metricsResp)
	require.NoError(t, err)
	require.Contains(t, families, gpuTemperatureFamily)
	models := gpuModelsByUUID(families[gpuTemperatureFamily])
	require.ElementsMatch(t, fixtureUUIDs, slices.Collect(maps.Keys(models)), "the exporter must serve every GPU of the fixture")
	require.GreaterOrEqual(t, len(distinctModels(models)), 2, "the fixture must hold GPUs of more than one model: %v", models)

	// The exporter names the GPU whose missing profiling support turned profiling off.
	logs := process.output.String()
	match := profilingQueryFailureLog.FindStringSubmatch(logs)
	require.NotNil(t, match, "the exporter must log which GPU has no profiling support:\n%s", logs)
	require.NotEqual(t, "0", match[1], "GPU 0 reports profiling groups, so another GPU must turn profiling off")
	require.Contains(t, distinctModels(models), match[2], "the logged model must be a served GPU model")

	for name := range families {
		require.False(t, strings.HasPrefix(name, "DCGM_FI_PROF_"),
			"profiling family %s is served although a GPU of another model has no profiling support", name)
	}
}

// mixedModelFixture writes, in a test directory, a fixture holding the GPUs
// of runFixture followed by the GPU of the T400 fixture in the same folder,
// and returns its path. It fails the test when that fixture is missing.
func mixedModelFixture(t testing.TB, runFixture string) string {
	t.Helper()
	extra := filepath.Join(filepath.Dir(runFixture), noProfilingFixture)
	// #nosec G703 -- the path is the run's own fixture folder, read only.
	_, err := os.Stat(extra)
	require.NoErrorf(t, err, "%s must be next to the run's NVML injection fixture %s", noProfilingFixture, runFixture)

	merged := filepath.Join(t.TempDir(), "mixed-models.yaml")
	require.NoError(t, nvmlinjection.MergeFixtures(merged, runFixture, extra))
	return merged
}

// gpuModelsByUUID maps the UUID label of each sample in family to the
// sample's modelName label. family must be a GPU family whose samples carry
// both labels, as the exporter's GPU series do; a sample without them maps an
// empty UUID or model.
func gpuModelsByUUID(family *io_prometheus_client.MetricFamily) map[string]string {
	models := map[string]string{}
	for _, metric := range family.GetMetric() {
		labels := labelMap(metric)
		models[labels["UUID"]] = labels["modelName"]
	}
	return models
}

// distinctModels returns each model name in models, a map of GPU UUID to
// model name such as gpuModelsByUUID builds, once and in no particular order.
func distinctModels(models map[string]string) []string {
	var names []string
	for _, model := range models {
		if !slices.Contains(names, model) {
			names = append(names, model)
		}
	}
	return names
}

// matchedValues returns the text of the first capture group of every match of
// pattern in text. pattern must have at least one capture group.
func matchedValues(pattern *regexp.Regexp, text string) []string {
	var values []string
	for _, match := range pattern.FindAllStringSubmatch(text, -1) {
		values = append(values, match[1])
	}
	return values
}
