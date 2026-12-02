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
	"reflect"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/NVIDIA/dcgm-exporter/tests/k8s/internal/framework"
)

const (
	// legacyChartVersion has the removed values and fixed resource names.
	legacyChartVersion = "4.8.4"
	// previousChartRepositoryURL publishes the charts used by the upgrade tests.
	// The tests trust the chart served at runtime. Run them on a disposable cluster.
	previousChartRepositoryURL = "https://nvidia.github.io/dcgm-exporter/helm-charts"
	// previousMetricsConfigMapName and previousRoleName are the fixed names the
	// previous chart gave the metrics ConfigMap and its Role.
	previousMetricsConfigMapName = "exporter-metrics-config-map"
	previousRoleName             = "dcgm-exporter-read-cm"
)

// previousChartValues returns Helm values that use keys of the previous chart
// which the current chart removed.
func previousChartValues() []string {
	return []string{
		"arguments={}",
		"kubernetes.enablePodLabels=true",
		"kubernetes.podLabelAllowlistRegex[0]=.*",
		"service.webReadTimeout=10s",
	}
}

// currentChartValues returns the values of previousChartValues written for the
// current chart, as its removed-value error names them.
func currentChartValues() []string {
	return []string{
		"arguments={}",
		"config.sources.kubernetes.pod_labels.enabled=true",
		"config.sources.kubernetes.pod_labels.allow[0]=.*",
		"config.server.read_timeout=10s",
	}
}

var _ = Describe("dcgm-exporter chart upgrade scenarios", func() {
	Context("DCGM exporter upgrades from published charts", Label("chartUpgrade"), func() {
		AfterEach(func(ctx context.Context) {
			cleanupTestContext(ctx, kubeClient, helmClient)
		})

		It("should upgrade from the latest published chart and keep serving GPU metrics", func(ctx context.Context) {
			currentChart, err := loader.Load(testContext.chart)
			Expect(err).NotTo(HaveOccurred(), "load the candidate chart version")

			// Start with the image configured by the published chart.
			values := slices.DeleteFunc(getDefaultHelmValues(), func(value string) bool {
				return strings.HasPrefix(value, "image.repository=") ||
					strings.HasPrefix(value, "image.tag=") ||
					strings.HasPrefix(value, "image.digest=")
			})
			releaseName := shouldInstallReleasedChart(ctx, "<"+currentChart.Metadata.Version, values)
			previousPod := shouldFindExporterPod(ctx, kubeClient, dcgmExporterPodLabels)
			shouldCheckIfPodIsReady(ctx, kubeClient, previousPod.Namespace, previousPod.Name)
			shouldWaitForMetrics(ctx, kubeClient, previousPod, dcgmExporterPort)

			owner := metav1.GetControllerOf(previousPod)
			Expect(owner).NotTo(BeNil(), "the exporter pod should have a DaemonSet controller")
			Expect(owner.Kind).To(Equal("DaemonSet"))
			oldTemplate, err := kubeClient.DaemonSetPodTemplate(ctx, previousPod.Namespace, owner.Name)
			Expect(err).NotTo(HaveOccurred())

			shouldUpgradeHelmChart(ctx, helmClient, releaseName, nil, nil)
			version, err := helmClient.ReleaseChartVersion(releaseName)
			Expect(err).NotTo(HaveOccurred(), "read the upgraded Helm release")
			Expect(version).To(Equal(currentChart.Metadata.Version), "the release should use the candidate chart")

			newTemplate, err := kubeClient.DaemonSetPodTemplate(ctx, previousPod.Namespace, owner.Name)
			Expect(err).NotTo(HaveOccurred())

			// A pod template change can roll the exporter even when the image stays the same.
			var pod *corev1.Pod
			if reflect.DeepEqual(oldTemplate, newTemplate) {
				pod = shouldFindReadyExporterPodOnNode(ctx, kubeClient, previousPod.Spec.NodeName)
			} else {
				pod = shouldCheckIfReplacementPodCreated(ctx, kubeClient, dcgmExporterPodLabels, previousPod)
				shouldCheckIfPodIsReady(ctx, kubeClient, pod.Namespace, pod.Name)
			}

			shouldEventuallyReadMetrics(ctx, pod, baselineWithoutWorkload, 2*time.Minute)
		})

		It("should reject the previous chart's removed values and upgrade with their replacements", func(ctx context.Context) {
			values := mergeHelmValues(getDefaultHelmValues(), previousChartValues())
			releaseName := shouldInstallReleasedChart(ctx, legacyChartVersion, values)
			previousPod := shouldFindExporterPod(ctx, kubeClient, dcgmExporterPodLabels)
			shouldCheckIfPodIsReady(ctx, kubeClient, previousPod.Namespace, previousPod.Name)

			// The upgrade check below only means something if the previous chart created these objects.
			shouldHaveConfigMap(ctx, previousPod.Namespace, previousMetricsConfigMapName, true)
			shouldHaveRole(ctx, previousPod.Namespace, previousRoleName, true)

			By("Upgrading with the previous chart's values, which the chart rejects")
			_, err := helmClient.Upgrade(ctx, releaseName,
				framework.HelmChartOptions{Timeout: helmInstallTimeout, Wait: true},
				framework.WithValues(mergeHelmValues(getDefaultHelmValues(), previousChartValues())...),
				framework.WithStringValues(getDefaultHelmStringValues()...),
			)
			Expect(removedValuesError(err)).To(Succeed())

			By("Upgrading with the replacement values")
			shouldUpgradeHelmChart(ctx, helmClient, releaseName, currentChartValues(), nil)
			upgradedPod := shouldCheckIfReplacementPodCreated(ctx, kubeClient, dcgmExporterPodLabels, previousPod)
			shouldCheckIfPodIsReady(ctx, kubeClient, upgradedPod.Namespace, upgradedPod.Name)
			shouldEventuallyReadMetrics(ctx, upgradedPod, baselineWithoutWorkload, 2*time.Minute)

			By("Checking that the chart replaced the previous chart's fixed-name objects")
			namespace := upgradedPod.Namespace
			shouldHaveConfigMap(ctx, namespace, previousMetricsConfigMapName, false)
			shouldHaveRole(ctx, namespace, previousRoleName, false)
			shouldHaveConfigMap(ctx, namespace, chartMetricsConfigMapName(releaseName), true)
		})
	})
})

// shouldHaveConfigMap fails the spec unless the ConfigMap exists when want is true, or is absent when want is false.
func shouldHaveConfigMap(ctx context.Context, namespace, name string, want bool) {
	Eventually(func(g Gomega) {
		exists, err := kubeClient.ConfigMapExists(ctx, namespace, name)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(exists).To(Equal(want), "ConfigMap %s/%s", namespace, name)
	}).WithPolling(pollingIntervalNormal).Within(time.Minute).Should(Succeed())
}

// shouldHaveRole fails the spec unless the Role exists when want is true, or is absent when want is false.
func shouldHaveRole(ctx context.Context, namespace, name string, want bool) {
	Eventually(func(g Gomega) {
		exists, err := kubeClient.RoleExists(ctx, namespace, name)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(exists).To(Equal(want), "Role %s/%s", namespace, name)
	}).WithPolling(pollingIntervalNormal).Within(time.Minute).Should(Succeed())
}
