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

package transformation

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	resourcev1 "k8s.io/api/resource/v1"
	resourcev1beta1 "k8s.io/api/resource/v1beta1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	k8stesting "k8s.io/client-go/testing"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
)

// TestResolveDRAClaimPermissions checks both APIs and required/auto startup
// policies against the claim dependency, including the selector sent to the API.
func TestResolveDRAClaimPermissions(t *testing.T) {
	previous := getKubeClientFunc
	t.Cleanup(func() { getKubeClientFunc = previous })
	socket := serveSocket(t)
	t.Setenv("NODE_NAME", "node-a")
	for _, beta := range []bool{false, true} {
		for _, denied := range []string{"", "resourceclaims", "pods"} {
			for _, mode := range []appconfig.EnrichmentMode{appconfig.EnrichmentRequired, appconfig.EnrichmentAuto} {
				t.Run(fmt.Sprintf("beta=%t/denied=%s/mode=%v", beta, denied, mode), func(t *testing.T) {
					version := resourcev1.SchemeGroupVersion.String()
					if beta {
						version = resourcev1beta1.SchemeGroupVersion.String()
					}
					client := fakeClientWithResources(&metav1.APIResourceList{GroupVersion: version, APIResources: []metav1.APIResource{resourceSlicesAPIResource}})
					if denied != "" {
						client.PrependReactor("list", denied, func(k8stesting.Action) (bool, runtime.Object, error) {
							return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: denied}, "", fmt.Errorf("rbac denied"))
						})
					}
					getKubeClientFunc = func() (kubernetes.Interface, error) { return client, nil }
					config := &appconfig.Config{
						Kubernetes: true, KubernetesEnableDRA: true, PodResourcesKubeletSocket: socket,
						EnrichmentModes: appconfig.EnrichmentModes{Kubernetes: appconfig.EnrichmentRequired, DRA: mode},
					}
					resolution, err := ResolveEnrichment(context.Background(), config, shortWait)
					if denied != "" && mode == appconfig.EnrichmentRequired {
						require.ErrorContains(t, err, denied)
						var required *RequiredEnrichmentError
						require.ErrorAs(t, err, &required)
						require.Equal(t, appconfig.EnrichmentDRA, required.Source)
					} else {
						require.NoError(t, err)
						require.True(t, resolution.KubernetesEnableDRA)
						if denied != "" {
							require.Len(t, resolution.Warnings, 1)
							assert.Contains(t, resolution.Warnings[0].Message, denied)
						} else {
							require.Empty(t, resolution.Warnings)
						}
					}

					readClaims, readPods := false, false
					for _, action := range client.Actions() {
						if action.GetVerb() == "list" && action.GetResource().Resource == "pods" {
							readPods = true
							list, ok := action.(k8stesting.ListAction)
							require.True(t, ok)
							require.Equal(t, fields.OneTermEqualSelector("spec.nodeName", "node-a").String(), list.GetListRestrictions().Fields.String())
						}
						if action.GetVerb() != "list" || action.GetResource().Resource != "resourceclaims" {
							continue
						}
						readClaims = true
						require.Equal(t, "", action.GetNamespace(), "the runtime watches claims across namespaces")
						require.Equal(t, version, action.GetResource().GroupVersion().String())
						list, ok := action.(k8stesting.ListAction)
						require.True(t, ok)
						require.Empty(t, list.GetListRestrictions().Fields.String(), "claims must not receive the ResourceSlice driver selector")
					}
					require.True(t, readClaims, "startup must verify ResourceClaim read access")
					require.Equal(t, denied != "resourceclaims", readPods, "startup must verify Pod metadata access after claim reads succeed")
				})
			}
		}
	}
}
