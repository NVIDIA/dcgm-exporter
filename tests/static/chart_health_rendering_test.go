// Copyright (c) 2026, NVIDIA CORPORATION. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package static_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/yaml"
)

// chartHealthCase describes one chart render and the health listener it should produce.
type chartHealthCase struct {
	name, tlsPolicy           string
	listen                    *string
	wantBind, wantHost        string
	wantHealthPort            int32
	externalPort              int
	basicAuth, externalConfig bool
	noStartup, hostNetwork    bool
}

// TestChartHealthListenerRenderContract checks the health binds and the
// separate targets kubelet and metrics clients use.
func TestChartHealthListenerRenderContract(t *testing.T) {
	for _, test := range []chartHealthCase{
		{name: "default", wantBind: ":9401", wantHealthPort: 9401},
		{name: "empty bind uses the default", listen: new(""), wantBind: ":9401", wantHealthPort: 9401},
		{name: "verified client certificate", tlsPolicy: "RequireAndVerifyClientCert", wantBind: ":9401", wantHealthPort: 9401},
		{name: "any client certificate with a custom bind", tlsPolicy: "RequireAnyClientCert", listen: new(":09402"), wantBind: ":09402", wantHealthPort: 9402},
		{name: "optional client certificate", tlsPolicy: "VerifyClientCertIfGiven", wantBind: ":9401", wantHealthPort: 9401},
		{name: "basic auth", basicAuth: true, wantBind: ":9401", wantHealthPort: 9401},
		{name: "host network defaults to loopback", hostNetwork: true, wantBind: "127.0.0.1:9401", wantHost: "127.0.0.1", wantHealthPort: 9401},
		{name: "host network uses loopback with a custom port", hostNetwork: true, listen: new("127.0.0.1:9403"), wantBind: "127.0.0.1:9403", wantHost: "127.0.0.1", wantHealthPort: 9403},
		{name: "external config ignores managed bind", externalConfig: true, listen: new(":9400"), tlsPolicy: "RequireAnyClientCert", wantBind: ":9401", wantHealthPort: 9401},
		{name: "external config uses declared port", externalConfig: true, externalPort: 9403, wantBind: ":9403", wantHealthPort: 9403},
		{name: "external config on host network", externalConfig: true, hostNetwork: true, externalPort: 9403, wantBind: "127.0.0.1:9403", wantHost: "127.0.0.1", wantHealthPort: 9403},
		{name: "startup probe disabled", wantBind: ":9401", wantHealthPort: 9401, noStartup: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			release, err := runHelmInstall(t, test.values())
			require.NoError(t, err)

			test.assertExporterProbes(t, release.Manifest)

			resources := parseManifest(t, release.Manifest)
			test.assertConfig(t, resources, release.Info.Notes)
			test.assertMetricsNetworking(t, resources, release.Manifest)
		})
	}
}

// values builds the Helm overrides for this health listener case.
func (test chartHealthCase) values() map[string]any {
	values := map[string]any{"serviceMonitor": map[string]any{"enabled": true}}
	if test.tlsPolicy != "" {
		values["tlsServerConfig"] = map[string]any{
			"enabled": true, "existingSecret": "exporter-tls", "clientAuthType": test.tlsPolicy,
		}
	}
	if test.basicAuth {
		values["basicAuth"] = map[string]any{"users": map[string]any{"exporter": "fixture"}}
	}
	if test.listen != nil {
		values["config"] = map[string]any{"server": map[string]any{"listen_health": *test.listen}}
	}
	if test.externalConfig {
		configMap := map[string]any{"existingName": "exporter-config"}
		if test.externalPort != 0 {
			configMap["healthPort"] = test.externalPort
		}
		values["configMap"] = configMap
	}
	if test.noStartup {
		values["startupProbe"] = map[string]any{"enabled": false}
		values["readinessProbe"] = map[string]any{"initialDelaySeconds": 3, "periodSeconds": 7, "timeoutSeconds": 2, "failureThreshold": 4}
	}
	if test.hostNetwork {
		values["hostNetwork"] = true
	} else {
		values["networkPolicy"] = map[string]any{"enabled": true, "allowedPeers": []map[string]any{{}}}
	}

	return values
}

// assertExporterProbes checks the DaemonSet's ports, probe targets, and timing.
func (test chartHealthCase) assertExporterProbes(t *testing.T, manifest string) {
	t.Helper()

	var daemonSet appsv1.DaemonSet
	require.NoError(t, yaml.UnmarshalStrict(requireManifestKind(t, manifest, "DaemonSet"), &daemonSet))
	require.NotEmpty(t, daemonSet.Spec.Template.Spec.Containers)
	exporter := daemonSet.Spec.Template.Spec.Containers[0]
	require.Equal(t, "exporter", exporter.Name)
	assert.Equal(t, []corev1.ContainerPort{
		{Name: "metrics", ContainerPort: 9400},
		{Name: "health", ContainerPort: test.wantHealthPort},
	}, exporter.Ports)

	if test.noStartup {
		assert.Nil(t, exporter.StartupProbe)
		assert.EqualValues(t, 45, exporter.LivenessProbe.InitialDelaySeconds)
		assert.EqualValues(t, 3, exporter.ReadinessProbe.InitialDelaySeconds)
		assert.EqualValues(t, 7, exporter.ReadinessProbe.PeriodSeconds)
		assert.EqualValues(t, 2, exporter.ReadinessProbe.TimeoutSeconds)
		assert.EqualValues(t, 4, exporter.ReadinessProbe.FailureThreshold)
	} else {
		assertHealthChartProbe(t, exporter.StartupProbe, "/healthz", test.wantHost)
		assert.EqualValues(t, 5, exporter.StartupProbe.PeriodSeconds)
		assert.EqualValues(t, 60, exporter.StartupProbe.FailureThreshold)
		assert.Zero(t, exporter.LivenessProbe.InitialDelaySeconds)
		assert.Zero(t, exporter.ReadinessProbe.InitialDelaySeconds)
	}
	assertHealthChartProbe(t, exporter.LivenessProbe, "/healthz", test.wantHost)
	assertHealthChartProbe(t, exporter.ReadinessProbe, "/readyz", test.wantHost)
	assert.EqualValues(t, 5, exporter.LivenessProbe.PeriodSeconds)
}

// assertConfig checks that the exporter gets its health bind and TLS policy
// from the appropriate configuration.
func (test chartHealthCase) assertConfig(t *testing.T, resources []chartResource, notes string) {
	t.Helper()

	if test.externalConfig {
		assert.False(t, hasResourceName(resources, "ConfigMap", defaultConfigMap))
		requireConfigMount(t, resources, "exporter-config", "config.yaml")
		assert.Contains(t, notes, fmt.Sprintf("server.listen_health to %q", test.wantBind))
	} else {
		configMap := requireResourceName(t, resources, "ConfigMap", defaultConfigMap)
		document := parseConfigDocument(t, configMap.Data["config.yaml"])
		assert.Equal(t, test.wantBind, nestedValue(document, "server", "listen_health"))
	}

	if test.tlsPolicy != "" {
		config := decodeWebConfig(t, requireResourceName(t, resources, "Secret", webConfigResourceName))
		require.NotNil(t, config.TLSServerConfig)
		assert.Equal(t, test.tlsPolicy, config.TLSServerConfig.ClientAuthType)
	}
}

// assertMetricsNetworking checks that scrape traffic stays on the metrics port.
func (test chartHealthCase) assertMetricsNetworking(t *testing.T, resources []chartResource, manifest string) {
	t.Helper()

	var service corev1.Service
	require.NoError(t, yaml.UnmarshalStrict(requireManifestKind(t, manifest, "Service"), &service))
	require.Len(t, service.Spec.Ports, 1)
	assert.EqualValues(t, 9400, service.Spec.Ports[0].Port)
	assert.Equal(t, "metrics", service.Spec.Ports[0].Name)
	assert.EqualValues(t, 9400, service.Spec.Ports[0].TargetPort.IntVal)
	monitor := requireResourceKind(t, resources, "ServiceMonitor")
	require.Len(t, monitor.Spec.Endpoints, 1)
	assert.Equal(t, "metrics", monitor.Spec.Endpoints[0].Port)
	assert.Equal(t, "/metrics", monitor.Spec.Endpoints[0].Path)

	if !test.hostNetwork {
		var policy networkingv1.NetworkPolicy
		require.NoError(t, yaml.UnmarshalStrict(requireManifestKind(t, manifest, "NetworkPolicy"), &policy))
		require.Len(t, policy.Spec.Ingress, 1)
		require.Len(t, policy.Spec.Ingress[0].Ports, 1)
		assert.EqualValues(t, 9400, policy.Spec.Ingress[0].Ports[0].Port.IntVal)
	}
}

// assertHealthChartProbe checks that kubelet reaches the dedicated HTTP port.
func assertHealthChartProbe(t *testing.T, probe *corev1.Probe, path, host string) {
	t.Helper()

	require.NotNil(t, probe)
	assert.Nil(t, probe.TCPSocket)
	require.NotNil(t, probe.HTTPGet)
	assert.Equal(t, path, probe.HTTPGet.Path)
	assert.Equal(t, host, probe.HTTPGet.Host)
	assert.Equal(t, corev1.URISchemeHTTP, probe.HTTPGet.Scheme)
	assert.Equal(t, "health", probe.HTTPGet.Port.StrVal)
}

// TestChartHealthListenerRejectsUnusableBinds checks the Pod address and port rules.
func TestChartHealthListenerRejectsUnusableBinds(t *testing.T) {
	for _, test := range []struct {
		name, want  string
		listen      any
		hostNetwork bool
	}{
		{name: "hostname", listen: "localhost:9401", want: "wildcard address"},
		{name: "IPv6 host", listen: "[::]:9401", want: "wildcard address"},
		{name: "number", listen: 9401, want: "wildcard address"},
		{name: "false", listen: false, want: "wildcard address"},
		{name: "named port", listen: ":http", want: "wildcard address"},
		{name: "zero", listen: ":0", want: "1 to 65535"},
		{name: "too large", listen: ":65536", want: "1 to 65535"},
		{name: "overflow", listen: ":99999999999999999999", want: "1 to 65535"},
		{name: "metrics port", listen: ":9400", want: "different from service.port"},
		{name: "metrics port with leading zero", listen: ":09400", want: "different from service.port"},
		{name: "host networking custom wildcard", listen: ":9402", hostNetwork: true, want: "127.0.0.1:PORT"},
		{name: "host networking metrics port", listen: "127.0.0.1:9400", hostNetwork: true, want: "different from service.port"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := renderChartError(t, map[string]any{
				"config":      map[string]any{"server": map[string]any{"listen_health": test.listen}},
				"hostNetwork": test.hostNetwork,
			})
			require.ErrorContains(t, err, "config.server.listen_health")
			require.ErrorContains(t, err, test.want)
		})
	}

	t.Run("default health port conflicts with custom metrics port", func(t *testing.T) {
		err := renderChartError(t, map[string]any{
			"config": map[string]any{
				"outputs": map[string]any{"prometheus": map[string]any{"listen": ":9401"}},
			},
			"service": map[string]any{"port": 9401},
		})
		require.ErrorContains(t, err, "config.server.listen_health must use a port different from service.port (9401)")
	})
}

// TestChartHealthListenerRejectsUnusableExternalPorts checks the declared
// probe port for a ConfigMap the chart cannot read.
func TestChartHealthListenerRejectsUnusableExternalPorts(t *testing.T) {
	for _, test := range []struct {
		name, want string
		port       any
	}{
		{name: "not a number", port: "http", want: "1 to 65535"},
		{name: "decimal", port: 9401.5, want: "1 to 65535"},
		{name: "zero", port: 0, want: "1 to 65535"},
		{name: "negative", port: -1, want: "1 to 65535"},
		{name: "too large", port: 65536, want: "1 to 65535"},
		{name: "metrics port", port: 9400, want: "different from service.port"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := renderChartError(t, map[string]any{
				"configMap": map[string]any{"existingName": "external", "healthPort": test.port},
			})
			require.ErrorContains(t, err, "configMap.healthPort")
			require.ErrorContains(t, err, test.want)
		})
	}

	err := renderChartError(t, map[string]any{"configMap": map[string]any{"healthPort": 9403}})
	require.ErrorContains(t, err, "configMap.healthPort requires configMap.existingName")
}

// TestChartHealthListenerProtectsItsConfigFile rejects overrides that could
// make the exporter use a different health bind from kubelet's probe port.
func TestChartHealthListenerProtectsItsConfigFile(t *testing.T) {
	for _, test := range []struct {
		name   string
		values map[string]any
	}{
		{name: "flag equals value", values: map[string]any{"arguments": []string{"--config-file=/other.yaml"}}},
		{name: "flag separate value", values: map[string]any{"arguments": []string{"--config-file", "/other.yaml"}}},
		{name: "environment", values: map[string]any{"extraEnv": []map[string]any{
			{"name": "DCGM_EXPORTER_CONFIG_FILE", "value": "/other.yaml"},
		}}},
		{name: "environment reference", values: map[string]any{"extraEnv": []map[string]any{
			{"name": "DCGM_EXPORTER_CONFIG_FILE", "valueFrom": map[string]any{"secretKeyRef": map[string]any{
				"name": "exporter-settings", "key": "config-path",
			}}},
		}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := renderChartError(t, test.values)
			require.ErrorContains(t, err, "config.server.listen_health")
			require.ErrorContains(t, err, "--config-file")
			require.ErrorContains(t, err, "DCGM_EXPORTER_CONFIG_FILE")

			test.values["hostNetwork"] = true
			require.ErrorContains(t, renderChartError(t, test.values), "config.server.listen_health")

			test.values["configMap"] = map[string]any{"existingName": "external-config"}
			require.ErrorContains(t, renderChartError(t, test.values), "configMap.existingName")
		})
	}
}
