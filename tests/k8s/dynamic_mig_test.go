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
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"

	"github.com/NVIDIA/dcgm-exporter/internal/e2e/cluster"
	e2eexec "github.com/NVIDIA/dcgm-exporter/internal/e2e/exec"
	"github.com/NVIDIA/dcgm-exporter/tests/internal/metriccontract"
)

const (
	// dynamicMIGCheckInterval controls the real runtime topology watcher in the exporter under test.
	dynamicMIGCheckInterval = 2 * time.Second
	// dynamicMIGRebuildAllowance bounds registry construction and sampling after detection.
	dynamicMIGRebuildAllowance = 30 * time.Second
)

var _ = Describe("DRA dynamic MIG lifecycle", Label("draDynamicMig"), func() {
	It("should add and remove an attributed partition while preserving healthy GPU profiling", func(ctx context.Context) {
		Expect(dynamicMIGOwnershipError(testContext.ownedLocalCluster, testContext.freshLocalCluster, testContext.dynamicMIGPrepared)).To(Succeed())
		shouldInstallHelmChartWithJSONValues(ctx, helmClient,
			[]string{
				exporterArguments("-d=f", "--enable-mig-change-watch", "--mig-change-poll-interval=2s", "-c=1000"),
				"config.sources.dra.mode=kubernetes",
			},
			[]string{draMetricsJSONValue, customMetricsJSONValue(gpuTempRow, fbUsedRow, "DCGM_FI_PROF_GR_ENGINE_UTIL_RATIO, gauge, Graphics engine activity ratio.")})
		exporter := shouldFindExporterPod(ctx, kubeClient, dcgmExporterPodLabels)
		shouldCheckIfPodIsReady(ctx, kubeClient, exporter.Namespace, exporter.Name)

		var target dynamicMIGTarget
		Eventually(func() error {
			output, err := kubectlGetJSON(ctx, "get", "resourceslices.v1.resource.k8s.io")
			if err != nil {
				return err
			}
			var list resourcev1.ResourceSliceList
			if err := json.Unmarshal(output, &list); err != nil {
				return err
			}

			target, err = dynamicMIGTargetFromSlices(list.Items)
			return err
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(pollingIntervalNormal).Should(Succeed())
		Expect(exporter.Spec.NodeName).To(Equal(target.node))
		Expect(testContext.cudaWorkloadImage).NotTo(BeEmpty())

		var healthy, baseline metriccontract.TopologySnapshot
		var err error
		Eventually(func() error {
			families, err := metriccontract.ParseText(shouldReadMetrics(ctx, kubeClient, exporter, dcgmExporterPort))
			if err != nil {
				return err
			}
			if err := dynamicMIGBaselineMetrics(families, target); err != nil {
				return err
			}

			previous := baseline
			baseline, err = metriccontract.SnapshotTopologyFamilies(families)
			if err != nil {
				return err
			}
			if previous == nil {
				return fmt.Errorf("waiting for a second valid baseline scrape")
			}
			if err := metriccontract.CompareTopologySnapshots(previous, baseline); err != nil {
				return err
			}
			healthy, err = topologyWithoutGPU(families, target.parent)
			return err
		}).WithContext(ctx).WithTimeout(metricsWaitTimeout).WithPolling(pollingIntervalNormal).Should(Succeed())
		exporter, err = kubeClient.GetPod(ctx, exporter.Namespace, exporter.Name)
		Expect(err).NotTo(HaveOccurred())

		namespace, name := exporter.Namespace, exporter.Name

		readPod := func(ctx context.Context) (*corev1.Pod, error) { return kubeClient.GetPod(ctx, namespace, name) }
		readMetrics := func(ctx context.Context) ([]byte, error) {
			return kubeClient.DoHTTPRequest(ctx, namespace, name, dcgmExporterPort, "metrics")
		}
		observeTransition := func(phase string, before *corev1.Pod) (*dynamicMIGObservation, func(), func()) {
			observation := &dynamicMIGObservation{changedGPU: target.parent, baseline: healthy}
			preflightCtx, cancelPreflight := context.WithTimeout(ctx, metricsReadTimeout)
			preflight, preflightPod, err := dynamicMIGScrapeWithIdentity(preflightCtx, before, readPod, readMetrics)
			cancelPreflight()
			fmt.Fprintf(GinkgoWriter, "Dynamic MIG %s preflight: %s; error=%v\n", phase, dynamicMIGContainerEvidence(before, preflightPod), err)
			_, err = observation.record(preflight, err)
			Expect(err).NotTo(HaveOccurred(), "valid pre-mutation scrape and container identity")
			Expect(observation.failure()).NotTo(HaveOccurred())
			observeCtx, stopObservation := context.WithCancel(ctx)
			observed, ready, begin := make(chan struct{}), make(chan struct{}), make(chan struct{})
			go func() {
				defer close(observed)
				close(ready)
				select {
				case <-observeCtx.Done():
					return
				case <-begin:
				}
				ticker := time.NewTicker(time.Second)
				defer ticker.Stop()
				observation.observe(observeCtx, ticker.C, func(ctx context.Context) ([]byte, error) {
					body, _, err := dynamicMIGScrapeWithIdentity(ctx, before, readPod, readMetrics)
					return body, err
				})
			}()
			<-ready
			stopAndWait := func() { stopObservation(); <-observed }
			DeferCleanup(stopAndWait)
			return observation, func() { close(begin) }, stopAndWait
		}

		createObservation, beginCreateObservation, finishCreateObservation := observeTransition("create", exporter)
		var createWindowStart, createWindowEnd time.Time
		DeferCleanup(func() {
			_, evidence := createObservation.windowEvidence(createWindowStart, createWindowEnd)
			fmt.Fprintf(GinkgoWriter, "Dynamic MIG create sampling: %s\n", evidence)
		})
		By(fmt.Sprintf("Create dynamic MIG claim after exporter startup: pool=%s parent=%s profile=%s", target.pool, target.parent, target.profile))
		bound := 3*dynamicMIGCheckInterval + dynamicMIGRebuildAllowance
		createCtx, cancelCreate := context.WithTimeout(ctx, podCreationTimeout)
		defer cancelCreate()
		createWindowStart = time.Now()
		beginCreateObservation()
		shouldRunKubectlWithInput(createCtx, dynamicMIGWorkloadManifest(testContext.namespace, testContext.cudaWorkloadImage, runID.String(), target), "create", "-f", "-")
		cancelCreate()

		allocationCtx, cancelAllocation := context.WithTimeout(ctx, podReadinessTimeout)
		defer cancelAllocation()
		var allocation regularDRAAllocation
		var node string
		Eventually(func() error {
			var err error
			requestCtx, cancelRequest := context.WithTimeout(allocationCtx, kubectlGetTimeout)
			defer cancelRequest()
			allocation, node, err = readRegularDRAAllocation(requestCtx)
			return err
		}).WithContext(allocationCtx).WithTimeout(podReadinessTimeout).WithPolling(pollingIntervalNormal).Should(Succeed())
		cancelAllocation()
		Expect(node).To(Equal(target.node))

		// Give kubectl its full readiness wait plus a bounded client overhead allowance.
		readyCtx, cancelReady := context.WithTimeout(ctx, podReadinessTimeout+kubectlGetTimeout)
		defer cancelReady()
		shouldRunKubectl(readyCtx, "-n", testContext.namespace, "wait", "--for=condition=Ready", "pod/"+workloadPodName, "--timeout="+podReadinessTimeout.String())
		cancelReady()
		createWindowEnd = time.Now()
		// Identity discovery and scrapes share the recovery budget starting at Ready.
		createClock := time.Now()
		createObservationCtx, cancelCreateObservation := context.WithTimeout(ctx, bound)
		defer cancelCreateObservation()
		workload := shouldGetWorkloadPod(createObservationCtx)
		identity := shouldReadMIGWorkloadAttribution(createObservationCtx, workload)
		Expect(identity.GPUUUID).To(Equal(target.parent))

		afterCreate := exporter
		createHTTPRecovery := "not observed"
		DeferCleanup(func() {
			fmt.Fprintf(GinkgoWriter, "Dynamic MIG create: %s; validated_http=%s; continuity=%v\n", dynamicMIGContainerEvidence(exporter, afterCreate), createHTTPRecovery, createObservation.failure())
		})
		Eventually(func() error {
			metrics, current, err := dynamicMIGScrapeWithIdentity(createObservationCtx, exporter, readPod, readMetrics)
			if current != nil {
				afterCreate = current
			}
			families, err := createObservation.record(metrics, err)
			if err != nil {
				return err
			}
			if err := dynamicMIGOutcomeError(exporter, current, families, healthy, dynamicMIGExpectation{target: target, allocation: allocation, instance: identity.GPUInstanceID, created: true}); err != nil {
				return err
			}

			if err := createObservationCtx.Err(); err != nil {
				return err
			}
			createHTTPRecovery = fmt.Sprintf("%s elapsed=%s", time.Now().UTC().Format(time.RFC3339Nano), time.Since(createClock))
			return nil
		}).WithContext(createObservationCtx).WithTimeout(bound).WithPolling(time.Second).Should(Succeed())

		finishCreateObservation()
		afterCreate, err = readPod(ctx)
		Expect(err).NotTo(HaveOccurred(), "read exporter identity after the final create scrape")
		Expect(healthyMIGTransitionError(exporter, afterCreate, createObservation.failure())).NotTo(HaveOccurred())

		deleteObservation, beginDeleteObservation, finishDeleteObservation := observeTransition("delete", afterCreate)
		var deleteWindowStart, deleteWindowEnd time.Time
		DeferCleanup(func() {
			_, evidence := deleteObservation.windowEvidence(deleteWindowStart, deleteWindowEnd)
			fmt.Fprintf(GinkgoWriter, "Dynamic MIG delete sampling: %s\n", evidence)
		})
		By("Delete the dynamic MIG workload and claim; require removed instance and workload labels to leave")
		deleteCtx, cancelDelete := context.WithTimeout(ctx, 2*time.Minute)
		defer cancelDelete()
		cleanupConfig := cluster.Config{Kubeconfig: testContext.kubeconfig, Namespace: testContext.namespace, RunName: testContext.runName}
		// Leave template deletion to final teardown so it cannot delay the recovery clock.
		deleteWindowStart = time.Now()
		beginDeleteObservation()
		Expect(cluster.CleanupDynamicMIGWorkloads(deleteCtx, e2eexec.OSRunner{}, GinkgoWriter, cleanupConfig, runID.String(), false)).To(Succeed())
		deleteWindowEnd = time.Now()
		deleteClock := time.Now()
		deleteObservationCtx, cancelDeleteObservation := context.WithTimeout(ctx, bound)
		defer cancelDeleteObservation()
		afterDelete := afterCreate
		deleteHTTPRecovery := "not observed"
		DeferCleanup(func() {
			fmt.Fprintf(GinkgoWriter, "Dynamic MIG delete: %s; validated_http=%s; continuity=%v\n", dynamicMIGContainerEvidence(afterCreate, afterDelete), deleteHTTPRecovery, deleteObservation.failure())
		})
		Eventually(func() error {
			metrics, current, err := dynamicMIGScrapeWithIdentity(deleteObservationCtx, afterCreate, readPod, readMetrics)
			if current != nil {
				afterDelete = current
			}
			families, err := deleteObservation.record(metrics, err)
			if err != nil {
				return err
			}
			if err := dynamicMIGOutcomeError(afterCreate, current, families, healthy, dynamicMIGExpectation{target: target, allocation: allocation, instance: identity.GPUInstanceID}); err != nil {
				return err
			}
			topology, err := metriccontract.SnapshotTopologyFamilies(families)
			if err != nil {
				return err
			}
			if err := metriccontract.CompareTopologySnapshots(baseline, topology); err != nil {
				return err
			}

			if err := deleteObservationCtx.Err(); err != nil {
				return err
			}
			deleteHTTPRecovery = fmt.Sprintf("%s elapsed=%s", time.Now().UTC().Format(time.RFC3339Nano), time.Since(deleteClock))
			return nil
		}).WithContext(deleteObservationCtx).WithTimeout(bound).WithPolling(time.Second).Should(Succeed())

		finishDeleteObservation()
		afterDelete, err = readPod(ctx)
		Expect(err).NotTo(HaveOccurred(), "read exporter identity after the final delete scrape")
		Expect(healthyMIGTransitionError(afterCreate, afterDelete, deleteObservation.failure())).NotTo(HaveOccurred())
		createSampled, createEvidence := createObservation.windowEvidence(createWindowStart, createWindowEnd)
		deleteSampled, deleteEvidence := deleteObservation.windowEvidence(deleteWindowStart, deleteWindowEnd)
		if !createSampled || !deleteSampled {
			Skip(fmt.Sprintf("recovery and retirement passed, but mutation continuity was not observed: create [%s]; delete [%s]", createEvidence, deleteEvidence))
		}
	})
})
