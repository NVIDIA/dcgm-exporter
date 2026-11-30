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
	"fmt"
	"net"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/NVIDIA/dcgm-exporter/tests/internal/metriccontract"
)

var _ = Describe("GPU Operator DRA recovery event order", Label("gpuOperatorDRARecovery"), func() {
	It("should recover on the first scrape after DCGM restart then ResourceSlice replacement", func(ctx context.Context) {
		shouldRecoverDRA(ctx, true, false)
	})
	It("should recover when a scrape precedes ResourceSlice replacement after DCGM restart", func(ctx context.Context) {
		shouldRecoverDRA(ctx, true, true)
	})
	It("should preserve attribution when ResourceSlices change with DCGM healthy", func(ctx context.Context) {
		shouldRecoverDRA(ctx, false, false)
	})
})

// shouldRecoverDRA runs the event order and checks the first post-rebuild scrape once.
// Kubernetes health, logs and direct DCGM queries never read exporter metrics.
func shouldRecoverDRA(ctx context.Context, restartDCGM, scrapeFirst bool) {
	Expect(freshRecoveryClusterError(testContext.ownedLocalCluster, testContext.freshLocalCluster)).To(Succeed())
	DeferCleanup(func(cleanupCtx context.Context) {
		shouldRunKubectl(cleanupCtx, "-n", testContext.namespace, "delete", "pod", workloadPodName, "--ignore-not-found=true", "--wait=true", "--timeout=60s")
	})

	Expect(testContext.dcgmProbeBinary).NotTo(BeEmpty(), "DRA recovery requires -dcgm-probe-binary")
	Expect(testContext.cudaWorkloadImage).NotTo(BeEmpty(), "DRA recovery requires a CUDA workload image")
	manifest := renderLongRunningDRAWorkloadManifestForIdentity(testContext.namespace, testContext.cudaWorkloadImage, getE2ENodeSelector(), runID.String(), workloadPodName, workloadContainerName)
	shouldRunKubectlWithInput(ctx, manifest, "apply", "-f", "-")
	shouldRunKubectl(ctx, "-n", testContext.namespace, "wait", "--for=condition=Ready", "pod/"+workloadPodName, "--timeout="+podReadinessTimeout.String())

	var allocation regularDRAAllocation
	var node string
	Eventually(func() error {
		var err error
		allocation, node, err = readRegularDRAAllocation(ctx)
		return err
	}).WithContext(ctx).WithTimeout(podReadinessTimeout).Should(Succeed())
	exporter := shouldFindGPUOperatorExporterPodOnNode(ctx, node)
	By("Setup: wait for the owned hostengine and require a clean exporter restart history before baseline")
	dcgm := shouldFindDRAHostengine(ctx, exporter)
	shouldCheckIfPodIsReady(ctx, kubeClient, dcgm.Namespace, dcgm.Name)
	dcgm, err := kubeClient.GetPod(ctx, dcgm.Namespace, dcgm.Name)
	Expect(err).NotTo(HaveOccurred())
	exporter, err = kubeClient.GetPod(ctx, exporter.Namespace, exporter.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(controllerUID(*exporter)).NotTo(BeEmpty(), "baseline exporter must have an owning controller")
	Expect(exporter.Status.ContainerStatuses).To(HaveLen(1))
	if exporter.Status.ContainerStatuses[0].RestartCount > 0 {
		By("Setup: replace only the owned exporter pod to clear startup restart backoff before baseline")
		exporter = shouldReplaceOwnedPod(ctx, *exporter)
	}

	shouldCheckIfPodIsReady(ctx, kubeClient, exporter.Namespace, exporter.Name)
	exporter, err = kubeClient.GetPod(ctx, exporter.Namespace, exporter.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(exporter.Status.ContainerStatuses).To(HaveLen(1))
	Expect(exporter.Status.ContainerStatuses[0].RestartCount).To(BeZero(), "pre-fault baseline must start without inherited container backoff")
	Expect(exporter.Status.ContainerStatuses[0].Ready).To(BeTrue())
	Expect(exporterContainerEnvError(*exporter, gpuOperatorRemoteHostengineEnv, gpuOperatorDRAHostengine)).To(Succeed())
	wantDRA := regularDRAMetricExpectation{
		Pod: workloadPodName, Namespace: testContext.namespace,
		Container: workloadContainerName, regularDRAAllocation: allocation,
	}
	workload := shouldGetWorkloadPod(ctx)
	wantPod := shouldReadWorkloadAttribution(ctx, workload)
	outputDir := GinkgoT().TempDir()
	initialForwardCtx, cancelInitialForward := context.WithCancel(ctx)
	defer cancelInitialForward()
	hostengine := shouldForwardRecoveryPod(initialForwardCtx, dcgm.Namespace, dcgm.Name, 5555)
	inventory, err := readCacheCounts(ctx, outputDir, hostengine, restartEnergyFieldID)
	Expect(err).NotTo(HaveOccurred(), "read independent pre-fault GPU and MIG inventory")

	var baselineMetrics []byte
	Eventually(func(g Gomega) {
		baselineMetrics = shouldReadGPUOperatorExporterMetrics(ctx, exporter)
		g.Expect(regularDRAAttributionContract(baselineMetrics, wantDRA)).To(Succeed())
		families, err := metriccontract.ParseText(baselineMetrics)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(metriccontract.ValidateSharedPodAttribution(families, wantPod)).To(Succeed())
		g.Expect(recoveryBaselineProfilingError(baselineMetrics, testContext.defaultCounterRows, testContext.fieldSupport)).To(Succeed())
		baselineEnergy, err := restartEnergySamples(baselineMetrics)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(recoveryEnergyInventoryError(baselineEnergy, inventory)).To(Succeed())
	}).WithContext(ctx).WithTimeout(metricsWaitTimeout).Should(Succeed())
	exporter, err = kubeClient.GetPod(ctx, exporter.Namespace, exporter.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(exporter.Status.ContainerStatuses).To(HaveLen(1))
	Expect(exporter.Status.ContainerStatuses[0].RestartCount).To(BeZero(), "exporter restarted during baseline capture; fault was not injected")
	Expect(exporter.Status.ContainerStatuses[0].Ready).To(BeTrue())
	topology, err := metriccontract.SnapshotTopology(baselineMetrics)
	Expect(err).NotTo(HaveOccurred())
	baseline, err := restartEnergySamples(baselineMetrics)
	Expect(err).NotTo(HaveOccurred())
	recoveryCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if restartDCGM {
		cancelInitialForward()
		By("Event: restart the exporter node's DCGM pod; exporter metrics requests since restart: 0")
		previousDCGM := dcgm
		dcgm = shouldReplaceOwnedPod(recoveryCtx, *previousDCGM)
		topology, err = hostengineReplacementTopology(baselineMetrics, *previousDCGM, *dcgm)
		Expect(err).NotTo(HaveOccurred())
		hostengine = shouldForwardRecoveryPod(recoveryCtx, dcgm.Namespace, dcgm.Name, 5555)
	}

	Expect(dcgm.Status.ContainerStatuses).To(HaveLen(1))
	Expect(dcgm.Status.ContainerStatuses[0].State.Running).NotTo(BeNil())
	boundary := dcgm.Status.ContainerStatuses[0].State.Running.StartedAt.Time

	requests := 0
	// Count the actual metrics calls; log/status/native polling uses other APIs.
	scrape := func() ([]byte, error) {
		return recoveryScrape(recoveryCtx, func(ctx context.Context) (string, error) {
			return forwardRecoveryPod(ctx, exporter.Namespace, exporter.Name, dcgmExporterPort)
		}, func(ctx context.Context, address string) ([]byte, error) {
			requests++
			return readRecoveryMetrics(ctx, address)
		})
	}
	if scrapeFirst {
		By("Control event: successfully scrape the exporter before changing ResourceSlices")
		Eventually(func() error {
			metrics, err := scrape()
			if err != nil {
				return err
			}
			return metriccontract.CompareTopology(topology, metrics)
		}).WithContext(recoveryCtx).WithTimeout(90 * time.Second).WithPolling(time.Second).Should(Succeed())
	}
	beforeSliceRequests := requests

	By(fmt.Sprintf("Event: replace node GPU ResourceSlices; exporter metrics requests since baseline: %d", requests))
	if scrapeFirst {
		Expect(requests).To(BeNumerically(">", 0))
	} else {
		Expect(requests).To(BeZero(), "required event order forbids metrics requests before the ResourceSlice change")
	}
	recreated := shouldReplaceNodeGPUSlices(recoveryCtx, node, allocation)
	shouldWaitForRegistryRecovery(recoveryCtx, exporter, recreated)
	// The cache's node-clock timestamp after reload bounds freshness without
	// comparing against the controller's clock or reading exporter metrics.
	boundaryReport, err := readCacheCounts(recoveryCtx, outputDir, hostengine, restartEnergyFieldID)
	Expect(err).NotTo(HaveOccurred())
	for _, sample := range boundaryReport.History {
		if sample.TimestampUsec > boundary.UnixMicro() {
			boundary = time.UnixMicro(sample.TimestampUsec)
		}
	}
	Eventually(func() error {
		report, err := readCacheCounts(recoveryCtx, outputDir, hostengine, restartEnergyFieldID)
		if err != nil {
			return err
		}
		return freshNativeEnergyError(report, baseline, boundary)
	}).WithContext(recoveryCtx).WithTimeout(time.Minute).WithPolling(2 * time.Second).Should(Succeed())

	currentWorkload, err := kubeClient.GetPod(recoveryCtx, workload.Namespace, workload.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(recoveryWorkloadRunningError(workload, currentWorkload)).To(Succeed())

	By("Event: FIRST exporter metrics request after ResourceSlice replacement and registry recovery evidence")
	Expect(requests).To(Equal(beforeSliceRequests), "registry recovery must not warm exporter metrics")
	metrics, err := scrape()
	Expect(requests).To(Equal(beforeSliceRequests + 1))
	Expect(err).NotTo(HaveOccurred(), "the first post-event scrape must succeed")
	current, err := kubeClient.GetPod(recoveryCtx, exporter.Namespace, exporter.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(exporterRecoveryError(exporter, current, metrics, topology)).To(Succeed())
	Expect(regularDRAAttributionContract(metrics, wantDRA)).To(Succeed())
	families, err := metriccontract.ParseText(metrics)
	Expect(err).NotTo(HaveOccurred())
	Expect(metriccontract.ValidateSharedPodAttribution(families, wantPod)).To(Succeed())
	report, err := readCacheCounts(recoveryCtx, outputDir, hostengine, restartEnergyFieldID)
	Expect(err).NotTo(HaveOccurred())
	Expect(energyFreshnessError(metrics, baseline, report, boundary)).To(Succeed())

	if !restartDCGM {
		currentDCGM, err := kubeClient.GetPod(recoveryCtx, dcgm.Namespace, dcgm.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(recoveryHostengineUnchanged(dcgm, currentDCGM)).To(Succeed())
	}
}

// shouldForwardRecoveryPod opens a loopback address without issuing a request to the pod.
func shouldForwardRecoveryPod(ctx context.Context, namespace, pod string, targetPort int) string {
	address, err := forwardRecoveryPod(ctx, namespace, pod, targetPort)
	Expect(err).NotTo(HaveOccurred())

	return address
}

// forwardRecoveryPod opens a tunnel without making an HTTP request.
func forwardRecoveryPod(ctx context.Context, namespace, pod string, targetPort int) (string, error) {
	port, err := kubeClient.PortForward(ctx, namespace, pod, targetPort)
	if err != nil {
		return "", err
	}
	if port <= 0 {
		return "", fmt.Errorf("port forward returned invalid local port %d", port)
	}

	return net.JoinHostPort(localPortForwardHost, strconv.Itoa(port)), nil
}
