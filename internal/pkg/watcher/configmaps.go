/*
 * Copyright (c) 2024, NVIDIA CORPORATION.  All rights reserved.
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

package watcher

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/NVIDIA/dcgm-exporter/internal/pkg/kubeclient"
)

// ConfigMapWatcher watches selected metric sources in configured namespaces.
type ConfigMapWatcher struct {
	selector   string
	namespaces []string
	client     func() (kubernetes.Interface, error)
	namespace  func() (string, error)
}

// NewConfigMapWatcher creates a reconnecting watcher using in-cluster credentials.
func NewConfigMapWatcher(selector string, namespaces ...string) *ConfigMapWatcher {
	result := &ConfigMapWatcher{
		selector:   selector,
		namespaces: append([]string(nil), namespaces...),
		client:     kubeclient.GetKubeClient,
		namespace:  kubeclient.CurrentNamespace,
	}
	return result
}

// Watch debounces relevant add, update and delete events, including the initial list.
// The informer reconnects and relists after watch failures or expired resource versions.
func (w *ConfigMapWatcher) Watch(ctx context.Context, onChange func()) error {
	selector, err := labels.Parse(w.selector)
	if err != nil || selector.Empty() {
		return fmt.Errorf("extra ConfigMaps require a nonempty valid label selector")
	}
	namespaces := w.namespaces
	if len(namespaces) == 0 {
		namespace, err := w.namespace()
		if err != nil {
			return err
		}
		namespaces = []string{namespace}
	}
	namespaces, err = kubeclient.ConfigMapNamespaces(namespaces)
	if err != nil {
		return err
	}
	client, err := w.client()
	if err != nil {
		return err
	}
	changed := make(chan struct{}, 1)
	signal := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	watchCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	for _, namespace := range namespaces {
		configMaps := client.CoreV1().ConfigMaps(namespace)
		informer := cache.NewSharedIndexInformer(cache.ToListWatcherWithWatchListSemantics(&cache.ListWatch{
			ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
				options.LabelSelector = selector.String()
				list, err := configMaps.List(ctx, options)
				if err == nil {
					// Also reconcile an empty initial list and deletions during a watch gap.
					signal()
				}
				return list, err
			},
			WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
				options.LabelSelector = selector.String()
				return configMaps.Watch(ctx, options)
			},
		}, client), &corev1.ConfigMap{}, 0, cache.Indexers{})
		_, err = informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    func(any) { signal() },
			DeleteFunc: func(any) { signal() },
			UpdateFunc: func(old, next any) {
				before := old.(*corev1.ConfigMap)
				after := next.(*corev1.ConfigMap)
				previous, had := before.Data["metrics"]
				current, has := after.Data["metrics"]
				if previous != current || had != has || !bytes.Equal(before.BinaryData["metrics"], after.BinaryData["metrics"]) {
					signal()
				}
			},
		})
		if err != nil {
			return fmt.Errorf("register extra ConfigMap watcher: %w", err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			informer.RunWithContext(watchCtx)
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			if cache.WaitForCacheSync(watchCtx.Done(), informer.HasSynced) {
				signal()
			}
		}()
	}

	var timer *time.Timer
	var deadline <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
			if timer == nil {
				timer = time.NewTimer(200 * time.Millisecond)
			} else {
				timer.Reset(200 * time.Millisecond)
			}
			deadline = timer.C
		case <-deadline:
			deadline = nil
			onChange()
		}
	}
}
