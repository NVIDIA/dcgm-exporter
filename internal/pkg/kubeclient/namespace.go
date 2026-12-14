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

package kubeclient

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

const namespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// CurrentNamespace reads the pod namespace from the Downward API or its service account.
// An empty namespace is an error: discovery must never fall back to all namespaces.
func CurrentNamespace() (string, error) {
	return currentNamespace(os.Getenv("POD_NAMESPACE"), os.ReadFile)
}

// currentNamespace resolves and validates a namespace without contacting the API.
func currentNamespace(value string, readFile func(string) ([]byte, error)) (string, error) {
	if value == "" {
		data, err := readFile(namespaceFile)
		if err != nil {
			return "", fmt.Errorf("read exporter pod namespace: set POD_NAMESPACE from metadata.namespace or mount the service account namespace: %w", err)
		}
		value = string(data)
	}
	value = strings.TrimSpace(value)
	if problems := validation.IsDNS1123Label(value); len(problems) > 0 {
		return "", fmt.Errorf("invalid exporter pod namespace: %s", strings.Join(problems, "; "))
	}
	return value, nil
}

// ConfigMapNamespaces resolves an explicit namespace set or defaults to the current pod.
// Empty names and all-namespace wildcards are rejected rather than widening API access.
func ConfigMapNamespaces(configured []string) ([]string, error) {
	if len(configured) == 0 {
		namespace, err := CurrentNamespace()
		if err != nil {
			return nil, err
		}
		return []string{namespace}, nil
	}
	namespaces := slices.Clone(configured)
	for _, namespace := range namespaces {
		if problems := validation.IsDNS1123Label(namespace); len(problems) > 0 {
			return nil, fmt.Errorf("invalid extra ConfigMap namespace %q: %s", namespace, strings.Join(problems, "; "))
		}
	}
	slices.Sort(namespaces)
	return slices.Compact(namespaces), nil
}
