//go:build k8s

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

package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	"github.com/NVIDIA/dcgm-exporter/tests/internal/metriccontract"
)

var _ = Describe("dcgm-exporter metric scenarios", func() {
	Context("DCGM exporter is deployed on kubernetes and uses a default helm configuration", Ordered, Label("default"), func() {
		var (
			dcgmExpPod *corev1.Pod
			workload   *corev1.Pod
		)

		AfterAll(func(ctx context.Context) {
			cleanupTestContext(ctx, kubeClient, helmClient)
		})

		It("should install dcgm-exporter helm chart [default]", func(ctx context.Context) {
			shouldInstallHelmChart(ctx, helmClient, []string{})
		})

		It("should create a workload pod and select its node-local exporter [default]", func(ctx context.Context) {
			workload = shouldCreateWorkloadPod(ctx, kubeClient, testRunLabels)
			dcgmExpPod = shouldFindReadyExporterPodForWorkload(ctx, kubeClient, workload)
		})

		It("should wait for metrics to be available [default]", func(ctx context.Context) {
			shouldWaitForMetrics(ctx, kubeClient, dcgmExpPod, dcgmExporterPort)
		})

		var metricsResponse []byte

		It("should read metrics [default]", func(ctx context.Context) {
			metricsResponse = shouldReadMetrics(ctx, kubeClient, dcgmExpPod, dcgmExporterPort)
		})

		It("should verify metrics [default]", func(ctx context.Context) {
			Eventually(func(g Gomega) {
				metricsResponse = shouldReadMetrics(ctx, kubeClient, dcgmExpPod, dcgmExporterPort)
				g.Expect(metricsResponse).ShouldNot(BeEmpty())

				g.Expect(defaultCSVMetricContractError(metricsResponse)).Should(Succeed())
			}).WithPolling(5 * time.Second).Within(2 * time.Minute).Should(Succeed())
		})

		It("should match the GPUs nvidia-smi reports [default]", func(ctx context.Context) {
			shouldMatchGPUInventory(ctx, workload, dcgmExpPod)
		})

		It("should name the workload pod on its GPU only, without pod_uid [default]", func(ctx context.Context) {
			want := shouldReadWorkloadAttribution(ctx, workload)
			want.ForbidPodUID = true
			shouldAttributeOnlyWorkloadGPU(ctx, dcgmExpPod, want)
		})
	})

	Context("DCGM exporter is deployed with a custom metrics config matrix", Ordered, Label("configMatrix"), func() {
		var (
			dcgmExpPod      *corev1.Pod
			helmReleaseName string
		)

		AfterAll(func(ctx context.Context) {
			cleanupTestContext(ctx, kubeClient, helmClient)
		})

		It("should install dcgm-exporter helm chart with default metrics [configMatrix]", func(ctx context.Context) {
			helmReleaseName = shouldInstallHelmChart(ctx, helmClient, []string{})
		})

		It("should create a workload pod and select its node-local exporter [configMatrix]", func(ctx context.Context) {
			workload := shouldCreateWorkloadPod(ctx, kubeClient, testRunLabels)
			dcgmExpPod = shouldFindReadyExporterPodForWorkload(ctx, kubeClient, workload)
		})

		It("should wait for metrics to be available [configMatrix]", func(ctx context.Context) {
			shouldWaitForMetrics(ctx, kubeClient, dcgmExpPod, dcgmExporterPort)
		})

		It("should verify the default metrics contract before upgrade [configMatrix]", func(ctx context.Context) {
			Eventually(func(g Gomega) {
				metricsResponse := shouldReadMetrics(ctx, kubeClient, dcgmExpPod, dcgmExporterPort)
				g.Expect(metricsResponse).ShouldNot(BeEmpty())
				g.Expect(baselineMetricContractError(metricsResponse, true)).Should(Succeed())
			}).WithPolling(5 * time.Second).Within(2 * time.Minute).Should(Succeed())
		})

		It("should upgrade custom metrics and restart the exporter pod [configMatrix]", func(ctx context.Context) {
			jsonValues := []string{
				customMetricsJSONValue(
					"DCGM_FI_DEV_GPU_TEMP_CELSIUS, gauge, GPU temperature (in C).",
					"DCGM_FI_DEV_FB_USED_BYTES, gauge, Framebuffer memory used (in bytes).",
					"DCGM_FI_DRIVER_VERSION, label, Driver Version",
				),
			}
			shouldUpgradeHelmChart(ctx, helmClient, helmReleaseName, nil, jsonValues)

			Expect(kubeClient.DeletePod(ctx, dcgmExpPod.Namespace, dcgmExpPod.Name)).Should(Succeed(),
				"replace the pod so this check does not wait for the kubelet's ConfigMap sync; the defaultChartMounts scenario checks the reload in a running pod")
			dcgmExpPod = shouldCheckIfReplacementPodCreated(ctx, kubeClient, dcgmExporterPodLabels, dcgmExpPod)
			shouldCheckIfPodIsReady(ctx, kubeClient, dcgmExpPod.Namespace, dcgmExpPod.Name)
			shouldWaitForMetrics(ctx, kubeClient, dcgmExpPod, dcgmExporterPort)
		})

		It("should verify the upgraded custom metrics contract [configMatrix]", func(ctx context.Context) {
			Eventually(func(g Gomega) {
				metricsResponse := shouldReadMetrics(ctx, kubeClient, dcgmExpPod, dcgmExporterPort)
				g.Expect(metricsResponse).ShouldNot(BeEmpty())
				g.Expect(customMetricsContractError(metricsResponse)).Should(Succeed())
			}).WithPolling(5 * time.Second).Within(2 * time.Minute).Should(Succeed())
		})
	})

	Context("DCGM exporter loads metrics from Kubernetes ConfigMap data", Ordered, Label("configMapData"), func() {
		AfterAll(func(ctx context.Context) {
			cleanupTestContext(ctx, kubeClient, helmClient)
		})

		It("should reject conflicting API-backed metrics and serve the corrected list", func(ctx context.Context) {
			values := []string{
				"config.sources.kubernetes.pod_labels.enabled=true",
				"config.sources.kubernetes.pod_labels.allow[0]=.*",
				"kubernetes.rbac.create=true",
			}
			correctedRows := []string{
				"DCGM_FI_DEV_GPU_TEMP_CELSIUS, gauge, GPU temperature (in C).",
				"DCGM_FI_DEV_FB_USED_BYTES, gauge, Framebuffer memory used (in bytes).",
				"DCGM_FI_DRIVER_VERSION, label, Driver Version",
			}

			// Keep the mounted CSV valid and distinct from the API-backed source.
			mountedRows := []string{gpuTempRow}
			jsonValues := []string{customMetricsJSONValue(mountedRows...)}
			releaseName := shouldInstallHelmChartWithJSONValues(ctx, helmClient, values, jsonValues)
			mountedPod := shouldFindExporterPod(ctx, kubeClient, dcgmExporterPodLabels)
			shouldEventuallyReadMetrics(ctx, mountedPod, func(metrics []byte) error {
				missing, err := missingMetricFamilies(metrics, []string{"DCGM_FI_DEV_FB_USED_BYTES"})
				if err != nil {
					return err
				}
				if len(missing) != 1 {
					return fmt.Errorf("mounted CSV unexpectedly served API-only framebuffer metrics")
				}

				return metriccontract.ValidateGPUTemperatureMetrics(metrics)
			}, metricsWaitTimeout)

			apiConfigMapName := chartFullName(releaseName) + "-api-metrics"
			Expect(apiConfigMapName).NotTo(Equal(chartMetricsConfigMapName(releaseName)))
			DeferCleanup(func(ctx context.Context) {
				Expect(kubeClient.DeleteConfigMap(ctx, testContext.namespace, apiConfigMapName)).To(Succeed())
			})
			conflictingConfigMap, err := kubeClient.CreateConfigMap(ctx, testContext.namespace, apiConfigMapName,
				map[string]string{"metrics": strings.Join(conflictingTemperatureRows, "\n")})
			Expect(err).NotTo(HaveOccurred())
			Expect(conflictingConfigMap.UID).NotTo(BeEmpty())
			Expect(conflictingConfigMap.ResourceVersion).NotTo(BeEmpty())

			grantName := chartFullName(releaseName) + "-read-cm"
			DeferCleanup(func(ctx context.Context) {
				Expect(kubeClient.DeleteConfigMapReadGrant(ctx, testContext.namespace, grantName)).To(Succeed())
			})
			Expect(kubeClient.GrantConfigMapRead(ctx, testContext.namespace, grantName,
				apiConfigMapName, chartFullName(releaseName))).To(Succeed())

			configMapData := "--configmap-data=" + testContext.namespace + ":" + apiConfigMapName
			apiValues := append(values, exporterArguments(configMapData))
			conflictingRevision := "conflicting-" + runID.String()
			upgradeHelmChart(ctx, helmClient, releaseName,
				append(slices.Clone(apiValues), "podAnnotations.e2e-config-revision="+conflictingRevision),
				jsonValues, false)
			observedConflict := shouldReadMetricsConfigRevision(ctx, apiConfigMapName, conflictingTemperatureRows)
			Expect(observedConflict.UID).To(Equal(conflictingConfigMap.UID))
			shouldReadMetricsConfigRevision(ctx, chartMetricsConfigMapName(releaseName), mountedRows)
			failedPod := shouldRejectConfigMapMetrics(ctx, configMapData, conflictingRevision)

			Expect(kubeClient.DeleteConfigMap(ctx, testContext.namespace, apiConfigMapName)).To(Succeed())
			correctedConfigMap, err := kubeClient.CreateConfigMap(ctx, testContext.namespace, apiConfigMapName,
				map[string]string{"metrics": strings.Join(correctedRows, "\n")})
			Expect(err).NotTo(HaveOccurred())
			Expect(correctedConfigMap.UID).NotTo(Equal(conflictingConfigMap.UID))
			Expect(correctedConfigMap.ResourceVersion).NotTo(Equal(conflictingConfigMap.ResourceVersion))

			correctedRevision := "corrected-" + runID.String()
			shouldUpgradeHelmChart(ctx, helmClient, releaseName,
				append(slices.Clone(apiValues), "podAnnotations.e2e-config-revision="+correctedRevision), jsonValues)
			observedCorrection := shouldReadMetricsConfigRevision(ctx, apiConfigMapName, correctedRows)
			Expect(observedCorrection.UID).To(Equal(correctedConfigMap.UID))
			shouldReadMetricsConfigRevision(ctx, chartMetricsConfigMapName(releaseName), mountedRows)

			workload := shouldCreateWorkloadPod(ctx, kubeClient, testRunLabels)

			// Require the corrected rollout: both API-backed revisions use the same flag.
			var dcgmExpPod *corev1.Pod
			Eventually(func(g Gomega) {
				dcgmExpPod = shouldFindReadyExporterPodForWorkload(ctx, kubeClient, workload)
				exporter := findContainer(dcgmExpPod.Spec.Containers, exporterContainerName)
				g.Expect(exporter).NotTo(BeNil(), "exporter container")
				g.Expect(exporter.Args).To(ContainElement(configMapData))
				g.Expect(dcgmExpPod.Annotations["e2e-config-revision"]).To(Equal(correctedRevision))
				g.Expect(dcgmExpPod.UID).NotTo(Equal(failedPod.UID))
			}).WithPolling(5 * time.Second).Within(2 * time.Minute).Should(Succeed())

			Eventually(func(g Gomega) {
				metrics := shouldReadMetrics(ctx, kubeClient, dcgmExpPod, dcgmExporterPort)
				g.Expect(metrics).NotTo(BeEmpty())
				g.Expect(customMetricsContractError(metrics)).To(Succeed())
				g.Expect(metriccontract.ValidateGPUTemperatureMetrics(metrics)).To(Succeed())
			}).WithPolling(5 * time.Second).Within(2 * time.Minute).Should(Succeed())
		})
	})

	Context("DCGM exporter loads YAML config mounted by Helm", Ordered, Label("yamlConfig"), func() {
		AfterAll(func(ctx context.Context) {
			cleanupTestContext(ctx, kubeClient, helmClient)
		})

		It("should use inline YAML metrics from the generated config ConfigMap", func(ctx context.Context) {
			yamlConfig := strings.TrimSpace(`
version: 2
metrics:
  - name: gpu
    every: 1s
    fields:
      - name: DCGM_FI_DEV_GPU_TEMP_CELSIUS
        prometheus_type: gauge
        help: GPU temperature (in C).
      - name: DCGM_FI_DEV_FB_USED_BYTES
        prometheus_type: gauge
        help: Framebuffer memory used (in bytes).
outputs:
  prometheus:
    type: prometheus
    schema: dcgm/v1
`)

			_, _ = shouldInstallExporterAndReadMetrics(ctx,
				[]string{
					"arguments={}",
				},
				[]string{"config=" + configJSON(yamlConfig)},
				nil,
				func(metrics []byte) error {
					omitted, err := missingMetricFamilies(metrics, []string{"DCGM_FI_DEV_BOARD_POWER_WATTS"})
					if err != nil {
						return err
					}
					var defaultMetricErr error
					if len(omitted) == 0 {
						defaultMetricErr = errors.New("YAML config should replace the default DCGM_FI_DEV_BOARD_POWER_WATTS metric")
					}
					return errors.Join(
						metricsHaveFamilyName(metrics, "DCGM_FI_DEV_GPU_TEMP_CELSIUS"),
						metricsHaveFamilyName(metrics, "DCGM_FI_DEV_FB_USED_BYTES"),
						defaultMetricErr,
					)
				})
		})
	})

	Context("DCGM exporter emits legacy Kubernetes namespace labels", Ordered, Label("oldNamespace"), func() {
		AfterAll(func(ctx context.Context) {
			cleanupTestContext(ctx, kubeClient, helmClient)
		})

		It("should use old pod_name, pod_namespace, and container_name labels", func(ctx context.Context) {
			_, _ = shouldInstallExporterAndReadMetrics(ctx,
				[]string{
					exporterArguments("--use-old-namespace"),
					"config.sources.kubernetes.pod_labels.enabled=true",
					"config.sources.kubernetes.pod_labels.allow[0]=.*",
					"kubernetes.rbac.create=true",
				},
				nil,
				testRunLabels,
				func(metrics []byte) error {
					return errors.Join(
						legacyNamespaceMetricContractError(metrics),
						metricsHaveLabelValue(metrics, "pod_name", workloadPodName),
						metricsHaveLabelValue(metrics, "pod_namespace", testContext.namespace),
						metricsHaveLabelValue(metrics, "container_name", workloadContainerName),
						metricsDoNotHaveAnyLabel(metrics, "pod", "namespace", "container", "UUID", "Hostname"),
					)
				})
		})
	})

	Context("DCGM exporter emits clock event counters", Ordered, Label("clockEventsCounters"), func() {
		AfterAll(func(ctx context.Context) {
			cleanupTestContext(ctx, kubeClient, helmClient)
		})

		It("should emit exporter-owned clock event counters", func(ctx context.Context) {
			_, _ = shouldInstallExporterAndReadMetrics(ctx,
				nil,
				[]string{customMetricsJSONValue(
					"DCGM_FI_DEV_GPU_TEMP_CELSIUS, gauge, GPU temperature (in C).",
					"DCGM_EXP_CLOCK_EVENTS_COUNT, gauge, Clock events observed during the configured time window.",
					"DCGM_EXP_CLOCK_EVENTS_TOTAL, counter, Total clock events observed since exporter start.",
				)},
				testRunLabels,
				func(metrics []byte) error {
					return errors.Join(
						metricsHaveFamilyName(metrics, "DCGM_EXP_CLOCK_EVENTS_COUNT"),
						metricsHaveNonNegativeFamilyIfPresent(metrics, "DCGM_EXP_CLOCK_EVENTS_TOTAL"),
					)
				})
		})
	})
})

// conflictingTemperatureRows contains two definitions of one field with different HELP text.
var conflictingTemperatureRows = []string{
	"DCGM_FI_DEV_GPU_TEMP_CELSIUS, gauge, GPU temperature in Celsius.",
	"DCGM_FI_DEV_GPU_TEMP_CELSIUS, gauge, Current GPU temperature.",
}

// shouldRejectConfigMapMetrics waits for the pod using the API-backed source to report a definition conflict.
func shouldRejectConfigMapMetrics(ctx context.Context, sourceArg, revision string) *corev1.Pod {
	var rejected *corev1.Pod
	Eventually(func(g Gomega) {
		pods, err := kubeClient.GetPodsByLabel(ctx, testContext.namespace, dcgmExporterPodLabels)
		g.Expect(err).NotTo(HaveOccurred())
		for _, pod := range pods {
			exporter := findContainer(pod.Spec.Containers, exporterContainerName)
			if pod.DeletionTimestamp != nil || exporter == nil || !slices.Contains(exporter.Args, sourceArg) || pod.Annotations["e2e-config-revision"] != revision {
				continue
			}

			logs, err := kubeClient.GetPodLogs(ctx, pod.Namespace, pod.Name, exporterContainerName, nil)
			if err != nil || !strings.Contains(logs, "conflicting definitions for") {
				// The failed startup may already be in the previous container.
				logs, err = runKubectlAllowOutput(ctx, "-n", pod.Namespace, "logs", pod.Name, "-c", exporterContainerName, "--previous", "--tail=200")
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(logs).To(ContainSubstring("conflicting definitions for"))
			g.Expect(logs).To(ContainSubstring("DCGM_FI_DEV_GPU_TEMP_CELSIUS"))
			i := slices.IndexFunc(pod.Status.ContainerStatuses, func(status corev1.ContainerStatus) bool {
				return status.Name == exporterContainerName
			})
			g.Expect(i).To(BeNumerically(">=", 0))
			status := pod.Status.ContainerStatuses[i]
			terminated := status.State.Terminated
			if terminated == nil {
				terminated = status.LastTerminationState.Terminated
			}
			g.Expect(terminated).NotTo(BeNil())
			g.Expect(terminated.ExitCode).NotTo(BeZero())
			g.Expect(status.Ready).To(BeFalse())
			rejected = pod.DeepCopy()
			fmt.Fprintf(GinkgoWriter, "Rejected ConfigMap rollout pod=%s uid=%s revision=%s restart_count=%d startup logs:\n%s\n", pod.Name, pod.UID, revision, status.RestartCount, logs)
			return
		}

		g.Expect(false).To(BeTrue(), "waiting for the exporter pod with %s", sourceArg)
	}).WithContext(ctx).WithPolling(pollingIntervalNormal).Within(podReadinessTimeout).Should(Succeed())

	return rejected
}

// shouldReadMetricsConfigRevision verifies a named ConfigMap's exact list and returns its identity.
func shouldReadMetricsConfigRevision(ctx context.Context, name string, rows []string) *corev1.ConfigMap {
	output := shouldRunKubectl(ctx, "-n", testContext.namespace, "get", "configmap", name, "-o", "json")
	var configMap corev1.ConfigMap
	Expect(json.Unmarshal([]byte(output), &configMap)).To(Succeed())
	Expect(strings.TrimSpace(configMap.Data["metrics"])).To(Equal(strings.Join(rows, "\n")))
	Expect(configMap.ResourceVersion).NotTo(BeEmpty())

	Expect(configMap.UID).NotTo(BeEmpty())
	fmt.Fprintf(GinkgoWriter, "Metrics ConfigMap=%s uid=%s resource_version=%s rows=%d\n", name, configMap.UID, configMap.ResourceVersion, len(rows))

	return &configMap
}
