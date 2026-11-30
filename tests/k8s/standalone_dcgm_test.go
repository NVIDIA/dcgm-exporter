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
	"errors"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"

	"github.com/NVIDIA/dcgm-exporter/tests/internal/metriccontract"
)

var _ = Describe("dcgm-exporter standalone DCGM scenarios", func() {
	Context("DCGM exporter connects to a remote DCGM", Ordered, func() {
		AfterEach(func(ctx context.Context) {
			cleanupTestContext(ctx, kubeClient, helmClient)
		})

		registerWatchRetentionSpec()

		It("should emit the default metric contract through a standalone DCGM", Label("remoteDcgm"), func(ctx context.Context) {
			Expect(testContext.remoteDcgm).NotTo(BeEmpty(), "remote DCGM scenario requires -remote-dcgm")
			_, _ = shouldInstallExporterAndReadMetrics(ctx,
				[]string{exporterArguments(fmt.Sprintf("-r=%s", testContext.remoteDcgm))},
				nil,
				nil,
				func(metrics []byte) error {
					return baselineMetricContractError(metrics, false)
				})
		})

		It("should recover metrics after the standalone DCGM restarts", Label("remoteDcgmRestart"), func(ctx context.Context) {
			Expect(testContext.remoteDcgm).NotTo(BeEmpty(), "remote DCGM restart scenario requires -remote-dcgm")
			Expect(testContext.remoteDcgm).To(Equal(remoteDcgmServiceAddress()), "restart scenario must connect to the E2E-owned DCGM Service")
			Expect(testContext.dcgmProbeBinary).NotTo(BeEmpty(), "restart freshness requires -dcgm-probe-binary")
			exporterPod, initialMetrics := shouldInstallExporterAndReadMetrics(ctx,
				[]string{exporterArguments(fmt.Sprintf("-r=%s", testContext.remoteDcgm))},
				nil,
				nil,
				func(metrics []byte) error {
					return baselineMetricContractError(metrics, false)
				})

			Expect(exporterPod.Status.ContainerStatuses).To(HaveLen(1))
			wantTopology, err := metriccontract.SnapshotTopology(initialMetrics)
			Expect(err).NotTo(HaveOccurred())
			initialContainer := exporterPod.Status.ContainerStatuses[0]
			Expect(initialContainer.Name).To(Equal("exporter"))
			Expect(initialContainer.State.Running).NotTo(BeNil())
			baseline, err := restartEnergySamples(initialMetrics)
			Expect(err).NotTo(HaveOccurred())

			dcgmPod := shouldRestartRemoteDCGM(ctx)
			Expect(dcgmPod.Status.ContainerStatuses).To(HaveLen(1))
			Expect(dcgmPod.Status.ContainerStatuses[0].State.Running).NotTo(BeNil())
			// Hostengine sample times and its container start time use the same
			// node clock, avoiding a comparison against the controller's clock.
			dcgmStartedAt := dcgmPod.Status.ContainerStatuses[0].State.Running.StartedAt.Time
			portForwardCtx, cancelPortForward := context.WithCancel(ctx)
			defer cancelPortForward()
			hostengine := shouldPortForwardRemoteDCGM(portForwardCtx)
			outputDir := GinkgoT().TempDir()
			recoveryCtx, cancelRecovery := context.WithTimeout(ctx, 2*time.Minute)
			defer cancelRecovery()

			failedScrapes := 0
			Eventually(func(g Gomega) {
				// A scrape may trigger terminal-error recovery when the connection is lost.
				metrics, scrapeErr := recoveryScrape(recoveryCtx, func(ctx context.Context) (string, error) {
					return forwardRecoveryPod(ctx, exporterPod.Namespace, exporterPod.Name, dcgmExporterPort)
				}, readRecoveryMetrics)
				var bodyError recoveryMetricsBodyError
				if errors.As(scrapeErr, &bodyError) {
					StopTrying("exporter returned an incomplete HTTP 200 during recovery").Wrap(bodyError).Now()
				}
				if scrapeErr == nil {
					if err := metriccontract.CompareTopology(wantTopology, metrics); err != nil {
						StopTrying("exporter returned an incomplete HTTP 200 during recovery").Wrap(err).Now()
					}
				}
				var responseError recoveryMetricsHTTPError
				if errors.As(scrapeErr, &responseError) {
					failedScrapes++
				} else if scrapeErr != nil {
					fmt.Fprintf(GinkgoWriter, "Exporter transport unavailable: %v\n", scrapeErr)
				}

				currentPod, err := kubeClient.GetPod(recoveryCtx, exporterPod.Namespace, exporterPod.Name)
				g.Expect(err).NotTo(HaveOccurred())
				if failedScrapes > 1 && len(currentPod.Status.ContainerStatuses) == 1 && currentPod.Status.ContainerStatuses[0].RestartCount == initialContainer.RestartCount {
					StopTrying("exporter had repeated failed scrapes without a container restart").Now()
				}
				g.Expect(exporterContainerRecoveryError(exporterPod, currentPod)).To(Succeed())
				g.Expect(scrapeErr).NotTo(HaveOccurred())

				g.Expect(baselineMetricContractError(metrics, false)).To(Succeed())
				// Read history after the scrape so it includes the exact native
				// sample even when the energy counter advances between requests.
				report, err := readCacheCounts(recoveryCtx, outputDir, hostengine, restartEnergyFieldID)
				g.Expect(err).NotTo(HaveOccurred())
				freshnessErr := energyFreshnessError(metrics, baseline, report, dcgmStartedAt)
				if freshnessErr != nil {
					// Preserve the semantic failure if a later query reaches the
					// recovery deadline and replaces Eventually's final error.
					fmt.Fprintf(GinkgoWriter, "Post-restart freshness comparison failed: %v\n", freshnessErr)
				}
				g.Expect(freshnessErr).To(Succeed())
				By(fmt.Sprintf("Exporter pod %s kept UID %s; container restart count %d -> %d and is ready; energy samples match post-restart DCGM history", exporterPod.Name, exporterPod.UID, initialContainer.RestartCount, currentPod.Status.ContainerStatuses[0].RestartCount))
			}).WithPolling(5 * time.Second).Within(2 * time.Minute).WithContext(recoveryCtx).Should(Succeed())
		})

		It("should emit metrics through an IPv6-only standalone DCGM Service hostname", Label("remoteDcgmIPv6Hostname"), func(ctx context.Context) {
			Expect(testContext.remoteDcgm).To(Equal(remoteDcgmServiceAddress()), "IPv6 hostname scenario must use the E2E-owned Service DNS name")
			Eventually(func() error {
				return remoteDcgmIPv6ServiceReady(ctx)
			}).WithPolling(pollingIntervalSlow).Within(metricsWaitTimeout).Should(Succeed())

			_, _ = shouldInstallExporterAndReadMetrics(ctx,
				[]string{exporterArguments(fmt.Sprintf("-r=%s", testContext.remoteDcgm))},
				nil,
				nil,
				func(metrics []byte) error {
					return baselineMetricContractError(metrics, false)
				})
		})
	})
})

// shouldRestartRemoteDCGM replaces only the owned DCGM pod and returns its ready replacement.
func shouldRestartRemoteDCGM(ctx context.Context) *corev1.Pod {
	namespace := remoteDcgmNamespace()
	name := remoteDcgmName()
	labels := map[string]string{"app.kubernetes.io/name": "dcgm", "app.kubernetes.io/instance": name}
	pods, err := kubeClient.GetPodsByLabel(ctx, namespace, labels)
	Expect(err).NotTo(HaveOccurred())
	Expect(pods).To(HaveLen(1), "restart requires exactly one owned standalone DCGM pod")
	oldPod := pods[0]

	return shouldReplaceOwnedPod(ctx, oldPod)
}

// remoteDcgmNamespace returns the standalone DCGM namespace used by e2e.
func remoteDcgmNamespace() string {
	if testContext.dcgmNS != "" {
		return testContext.dcgmNS
	}
	return testContext.namespace + "-dcgm"
}

// remoteDcgmName returns the standalone DCGM deployment and service name used by e2e.
func remoteDcgmName() string {
	if testContext.dcgmName != "" {
		return testContext.dcgmName
	}
	return "dcgm"
}

// remoteDcgmServiceAddress builds the in-cluster DNS address using the configured or default port.
func remoteDcgmServiceAddress() string {
	port := testContext.dcgmPort
	if port == "" {
		port = "5555"
	}
	return fmt.Sprintf("%s.%s.svc.cluster.local:%s", remoteDcgmName(), remoteDcgmNamespace(), port)
}

// remoteDcgmIPv6ServiceReady waits until the E2E-owned Service and its ready
// endpoints are both IPv6-only before the exporter is installed.
func remoteDcgmIPv6ServiceReady(ctx context.Context) error {
	namespace := remoteDcgmNamespace()
	name := remoteDcgmName()
	serviceOutput, err := runKubectlAllowOutput(ctx, "-n", namespace, "get", "service", name, "-o", "json")
	if err != nil {
		return fmt.Errorf("read standalone DCGM Service: %w: %s", err, strings.TrimSpace(serviceOutput))
	}
	if err := validateRemoteDcgmIPv6Service([]byte(serviceOutput)); err != nil {
		return err
	}

	endpointOutput, err := runKubectlAllowOutput(ctx, "-n", namespace, "get", "endpointslice", "-l", "kubernetes.io/service-name="+name, "-o", "json")
	if err != nil {
		return fmt.Errorf("read standalone DCGM EndpointSlices: %w: %s", err, strings.TrimSpace(endpointOutput))
	}
	return validateRemoteDcgmIPv6Endpoints([]byte(endpointOutput))
}
