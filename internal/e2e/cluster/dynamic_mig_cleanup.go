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

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	corev1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"

	e2eexec "github.com/NVIDIA/dcgm-exporter/internal/e2e/exec"
)

// WorkloadPodName is the CUDA pod identity shared by Kubernetes E2E fixtures and cleanup.
const WorkloadPodName = "cuda-workload"

const dynamicMIGRunIDLabel = "e2eRunID"

// CreateDynamicMIGNamespace reserves a fresh namespace before installing the driver or creating workloads.
func CreateDynamicMIGNamespace(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg Config, runID string) error {
	if runID == "" || cfg.Namespace == "" {
		return fmt.Errorf("dynamic MIG namespace creation requires a namespace and invocation ID")
	}

	manifest, err := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]any{
			"name": cfg.Namespace,
			"labels": map[string]string{
				managedByLabel:       managedByValue,
				runNameLabel:         cfg.runName(),
				dynamicMIGRunIDLabel: runID,
			},
		},
	})
	if err != nil {
		return fmt.Errorf("encode dynamic MIG namespace %q: %w", cfg.Namespace, err)
	}

	return runRequired(ctx, runner, w, "create_dynamic_mig_namespace", kubectlWithStdin(cfg, manifest, "create", "-f", "-"))
}

// dynamicMIGObject identifies the exact API object that may be deleted.
type dynamicMIGObject struct {
	resource, name, uid string
}

const (
	draNamespaceAPI      = "/apis/resource.k8s.io/v1/namespaces/"
	draResourceGroup     = ".resource.k8s.io"
	draClaimsResource    = "resourceclaims"
	draTemplatesResource = "resourceclaimtemplates"
)

// CleanupDynamicMIGWorkloads removes this invocation's pods and claims and checks claim template ownership.
// Final teardown also deletes templates. Every DELETE is conditional on the observed object UID.
func CleanupDynamicMIGWorkloads(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg Config, runID string, deleteTemplates bool) error {
	if runID == "" || cfg.Namespace == "" {
		return fmt.Errorf("dynamic MIG cleanup requires a namespace and invocation ID")
	}

	info, found, err := getNamespaceInfo(ctx, runner, w, cfg, cfg.Namespace)
	if err != nil || !found {
		return err
	}
	if !namespaceOwnedByRun(info.Labels, cfg.runName()) || info.Labels[dynamicMIGRunIDLabel] != runID {
		return fmt.Errorf("refusing dynamic MIG cleanup in namespace %s owned by another run", cfg.Namespace)
	}

	pods, templates, workloads, err := readDynamicMIGWorkloads(ctx, runner, cfg, runID)
	if err != nil {
		return err
	}
	if err := deleteDynamicMIGObjects(ctx, runner, w, cfg, workloads); err != nil {
		return err
	}

	// Claim creation can finish while a pod is being deleted. Refresh before removing orphaned claims.
	claims, err := readDynamicMIGClaims(ctx, runner, cfg, pods, runID)
	if err != nil {
		return err
	}
	if deleteTemplates {
		claims = append(claims, templates...)
	}

	return deleteDynamicMIGObjects(ctx, runner, w, cfg, claims)
}

// readDynamicMIGWorkloads checks every workload, claim, and template before any deletion.
func readDynamicMIGWorkloads(ctx context.Context, runner e2eexec.Runner, cfg Config, runID string) ([]corev1.Pod, []dynamicMIGObject, []dynamicMIGObject, error) {
	var pods corev1.PodList
	if err := readDynamicMIGObjects(ctx, runner, cfg, "pods", &pods); err != nil {
		return nil, nil, nil, err
	}
	var claims resourcev1.ResourceClaimList
	if err := readDynamicMIGObjects(ctx, runner, cfg, draClaimsResource+draResourceGroup, &claims); err != nil {
		return nil, nil, nil, err
	}
	var templates resourcev1.ResourceClaimTemplateList
	if err := readDynamicMIGObjects(ctx, runner, cfg, draTemplatesResource+draResourceGroup, &templates); err != nil {
		return nil, nil, nil, err
	}

	ownedTemplates, err := dynamicMIGTemplates(templates.Items, cfg.Namespace, runID)
	if err != nil {
		return nil, nil, nil, err
	}
	workloads, err := dynamicMIGPods(pods.Items, cfg.Namespace, runID)
	if err != nil {
		return nil, nil, nil, err
	}
	if _, err := dynamicMIGClaims(claims.Items, pods.Items, cfg.Namespace, runID); err != nil {
		return nil, nil, nil, err
	}

	return pods.Items, ownedTemplates, workloads, nil
}

// dynamicMIGTemplates returns the identities of claim templates owned by this invocation.
func dynamicMIGTemplates(templates []resourcev1.ResourceClaimTemplate, namespace, runID string) ([]dynamicMIGObject, error) {
	var objects []dynamicMIGObject
	for _, template := range templates {
		if template.Namespace != namespace || !ownsDynamicMIGObject(template.Name, string(template.UID), template.Labels, runID) {
			return nil, fmt.Errorf("refusing to delete foreign resource claim template %s/%s", template.Namespace, template.Name)
		}
		objects = append(objects, dynamicMIGObject{draTemplatesResource, template.Name, string(template.UID)})
	}

	return objects, nil
}

// dynamicMIGPods returns claim-consuming pods and rejects a foreign pod at the workload name.
func dynamicMIGPods(pods []corev1.Pod, namespace, runID string) ([]dynamicMIGObject, error) {
	var objects []dynamicMIGObject
	for _, pod := range pods {
		if len(pod.Spec.ResourceClaims) == 0 {
			if pod.Name == WorkloadPodName {
				return nil, fmt.Errorf("refusing dynamic MIG cleanup: workload name %s/%s is occupied by a pod without a claim", pod.Namespace, pod.Name)
			}
			continue
		}
		if pod.Namespace != namespace || !ownsDynamicMIGObject(pod.Name, string(pod.UID), pod.Labels, runID) {
			return nil, fmt.Errorf("refusing to delete foreign claim-consuming pod %s/%s", pod.Namespace, pod.Name)
		}
		objects = append(objects, dynamicMIGObject{"pods", pod.Name, string(pod.UID)})
	}

	return objects, nil
}

// readDynamicMIGClaims refreshes the claim list after pods are deleted.
func readDynamicMIGClaims(ctx context.Context, runner e2eexec.Runner, cfg Config, pods []corev1.Pod, runID string) ([]dynamicMIGObject, error) {
	var claims resourcev1.ResourceClaimList
	if err := readDynamicMIGObjects(ctx, runner, cfg, draClaimsResource+draResourceGroup, &claims); err != nil {
		return nil, err
	}

	return dynamicMIGClaims(claims.Items, pods, cfg.Namespace, runID)
}

// dynamicMIGClaims returns owned MIG claims reserved only for the original workload.
func dynamicMIGClaims(claims []resourcev1.ResourceClaim, pods []corev1.Pod, namespace, runID string) ([]dynamicMIGObject, error) {
	var objects []dynamicMIGObject
	for _, claim := range claims {
		if claim.Namespace != namespace || !ownsDynamicMIGObject(claim.Name, string(claim.UID), claim.Labels, runID) {
			return nil, fmt.Errorf("refusing to delete foreign resource claim %s/%s", claim.Namespace, claim.Name)
		}
		requests := claim.Spec.Devices.Requests
		if len(requests) != 1 || requests[0].Exactly == nil || requests[0].Exactly.DeviceClassName != "mig.nvidia.com" {
			return nil, fmt.Errorf("resource claim %s is not a dynamic MIG workload claim", claim.Name)
		}
		if err := validateDynamicMIGClaimWorkload(claim, pods, runID); err != nil {
			return nil, err
		}
		objects = append(objects, dynamicMIGObject{draClaimsResource, claim.Name, string(claim.UID)})
	}

	return objects, nil
}

// ownsDynamicMIGObject requires both an invocation label and the identity needed for a conditional DELETE.
func ownsDynamicMIGObject(name, uid string, labels map[string]string, runID string) bool {
	return name != "" && uid != "" && labels[dynamicMIGRunIDLabel] == runID
}

// dynamicMIGClaimOwner returns the single Pod owner required for safe orphan cleanup.
func dynamicMIGClaimOwner(claim resourcev1.ResourceClaim) (corev1.ObjectReference, error) {
	var owner corev1.ObjectReference
	for _, ref := range claim.OwnerReferences {
		if ref.APIVersion != "v1" || ref.Kind != "Pod" || ref.Name == "" || ref.UID == "" {
			continue
		}
		if owner.UID != "" {
			return corev1.ObjectReference{}, fmt.Errorf("resource claim %s needs exactly one workload owner", claim.Name)
		}
		owner = corev1.ObjectReference{Name: ref.Name, UID: ref.UID}
	}
	if owner.UID == "" {
		return corev1.ObjectReference{}, fmt.Errorf("resource claim %s needs exactly one workload owner", claim.Name)
	}

	return owner, nil
}

// validateDynamicMIGClaimWorkload rejects claims connected to a different owner or reservation.
func validateDynamicMIGClaimWorkload(claim resourcev1.ResourceClaim, pods []corev1.Pod, runID string) error {
	owner, err := dynamicMIGClaimOwner(claim)
	if err != nil {
		return err
	}
	for _, pod := range pods {
		if pod.Name == owner.Name && (pod.UID != owner.UID || pod.Labels[dynamicMIGRunIDLabel] != runID) {
			return fmt.Errorf("resource claim %s references a foreign workload", claim.Name)
		}
	}
	for _, reservation := range claim.Status.ReservedFor {
		if reservation.APIGroup != "" || reservation.Resource != "pods" || reservation.Name != owner.Name || reservation.UID != owner.UID {
			return fmt.Errorf("resource claim %s is reserved for another workload", claim.Name)
		}
	}

	return nil
}

// deleteDynamicMIGObjects stops at the first failed or replaced object.
func deleteDynamicMIGObjects(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg Config, objects []dynamicMIGObject) error {
	for _, object := range objects {
		if err := deleteDynamicMIGObject(ctx, runner, w, cfg, object); err != nil {
			return err
		}
	}

	return nil
}

// readDynamicMIGObjects retrieves namespaced cleanup evidence without selecting away foreign claims.
func readDynamicMIGObjects(ctx context.Context, runner e2eexec.Runner, cfg Config, resource string, out any) error {
	command := kubectl(cfg, "-n", cfg.Namespace, "get", resource, "-o", "json")
	result := runner.Run(ctx, command)
	if result.ExitCode != 0 || result.Err != nil {
		return resultError(commandString(command), result)
	}

	if err := json.Unmarshal(result.Stdout, out); err != nil {
		return fmt.Errorf("read dynamic MIG %s: %w", resource, err)
	}

	return nil
}

// deleteDynamicMIGObject preserves a name reused by another actor and waits for the observed resource to leave.
func deleteDynamicMIGObject(ctx context.Context, runner e2eexec.Runner, w io.Writer, cfg Config, object dynamicMIGObject) error {
	resource, name, uid := object.resource, object.name, object.uid
	prefix, getResource := "/api/v1/namespaces/", resource
	if resource != "pods" {
		prefix, getResource = draNamespaceAPI, resource+draResourceGroup
	}
	endpoint := prefix + url.PathEscape(cfg.Namespace) + "/" + resource + "/" + url.PathEscape(name)
	body, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": map[string]string{"uid": uid}})
	if err != nil {
		return err
	}

	command := kubectlWithStdin(cfg, body, "delete", "--raw", endpoint, "-f", "-")
	deletionErr := runRequired(ctx, runner, w, "delete_dynamic_mig_"+resource, command)
	// A pod owner can garbage-collect its claim before this explicit delete.
	get := kubectl(cfg, "-n", cfg.Namespace, "get", getResource, name, "--ignore-not-found=true", "-o", "json")
	if deletionErr != nil {
		observedUID, err := dynamicMIGObjectUID(ctx, runner, get)
		if err == nil && observedUID == "" {
			return nil
		}
		return deletionErr
	}

	var lastErr, replacementErr error
	waitErr := cfg.poll(ctx, "2m", func() bool {
		var observedUID string
		observedUID, lastErr = dynamicMIGObjectUID(ctx, runner, get)
		if lastErr != nil {
			return false
		}
		if observedUID != "" && observedUID != uid {
			replacementErr = fmt.Errorf("dynamic MIG %s %s was replaced during deletion", resource, name)
			return true
		}
		return observedUID == ""
	}, func() error { return context.DeadlineExceeded })
	if waitErr != nil {
		if lastErr != nil {
			return fmt.Errorf("check dynamic MIG %s %s after deletion: %w", resource, name, errors.Join(waitErr, lastErr))
		}
		return fmt.Errorf("dynamic MIG %s %s is still present after deletion: %w", resource, name, waitErr)
	}

	return replacementErr
}

// dynamicMIGObjectUID reads the current UID, returning an empty UID only for an absent object.
func dynamicMIGObjectUID(ctx context.Context, runner e2eexec.Runner, get e2eexec.Command) (string, error) {
	result := runner.Run(ctx, get)
	if result.ExitCode != 0 || result.Err != nil {
		return "", resultError(commandString(get), result)
	}
	if strings.TrimSpace(string(result.Stdout)) == "" {
		return "", nil
	}

	var object struct {
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(result.Stdout, &object); err != nil {
		return "", fmt.Errorf("read dynamic MIG object UID: %w", err)
	}
	if object.Metadata.UID == "" {
		return "", fmt.Errorf("dynamic MIG object has no UID")
	}

	return object.Metadata.UID, nil
}
