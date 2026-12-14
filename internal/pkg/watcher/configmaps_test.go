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
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

// awaitConfigMapChange waits for one debounced reload notification.
func awaitConfigMapChange(t *testing.T, changes <-chan struct{}) {
	t.Helper()
	select {
	case <-changes:
	case <-time.After(5 * time.Second):
		t.Fatal("missing ConfigMap change notification")
	}
}

// TestConfigMapWatcher checks startup, batching, updates, deletion and watch reconnection.
func TestConfigMapWatcher(t *testing.T) {
	client := fake.NewSimpleClientset()
	streams := make(chan *watch.RaceFreeFakeWatcher, 10)
	client.PrependWatchReactor("configmaps", func(action ktesting.Action) (bool, watch.Interface, error) {
		stream := watch.NewRaceFreeFake()
		streams <- stream
		return true, stream, nil
	})
	w := NewConfigMapWatcher("dcgm-extra=true")
	w.client = func() (kubernetes.Interface, error) { return client, nil }
	w.namespace = func() (string, error) { return "monitoring", nil }
	ctx, cancel := context.WithCancel(context.Background())
	changes := make(chan struct{}, 20)
	done := make(chan error, 1)
	go func() { done <- w.Watch(ctx, func() { changes <- struct{}{} }) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Error("ConfigMap watcher did not stop")
		}
	})
	awaitConfigMapChange(t, changes) // Empty initial list still reconciles startup races.
	var stream *watch.RaceFreeFakeWatcher
	select {
	case stream = <-streams:
	case <-time.After(5 * time.Second):
		t.Fatal("watch was not established")
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: "monitoring", ResourceVersion: "1"},
		Data:       map[string]string{"metrics": "DCGM_FI_DEV_SM_CLOCK,gauge,clock"},
	}
	stream.Add(cm)
	awaitConfigMapChange(t, changes)
	next := cm.DeepCopy()
	next.ResourceVersion = "2"
	next.Annotations = map[string]string{"unrelated": "change"}
	stream.Modify(next)
	select {
	case <-changes:
		t.Fatal("metadata-only update caused a reload")
	case <-time.After(300 * time.Millisecond):
	}
	next = next.DeepCopy()
	next.ResourceVersion = "3"
	next.Data["metrics"] = "DCGM_FI_DEV_MEM_CLOCK,gauge,memory clock"
	stream.Modify(next)
	awaitConfigMapChange(t, changes)
	// A selector membership removal is delivered by Kubernetes as a deleted event.
	stream.Delete(next)
	awaitConfigMapChange(t, changes)
	stream.Stop()
	select {
	case stream = <-streams:
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not reconnect")
	}
	cm.ResourceVersion = "4"
	stream.Add(cm)
	next = cm.DeepCopy()
	next.ResourceVersion = "5"
	next.Data["metrics"] = "DCGM_FI_DEV_MEM_CLOCK,gauge,memory clock"
	stream.Modify(next)
	stream.Delete(next)
	awaitConfigMapChange(t, changes)
	select {
	case <-changes:
		t.Fatal("burst was not debounced")
	case <-time.After(300 * time.Millisecond):
	}
	for _, action := range client.Actions() {
		assert.Equal(t, "monitoring", action.GetNamespace())
		switch a := action.(type) {
		case ktesting.ListAction:
			assert.Equal(t, "dcgm-extra=true", a.GetListRestrictions().Labels.String())
		case ktesting.WatchAction:
			assert.Equal(t, "dcgm-extra=true", a.GetWatchRestrictions().Labels.String())
		}
	}
}

// TestConfigMapWatcherRejectsUnboundedSelection checks empty selectors cannot watch every ConfigMap.
func TestConfigMapWatcherRejectsUnboundedSelection(t *testing.T) {
	for _, selector := range []string{"", " ", "bad==="} {
		w := NewConfigMapWatcher(selector)
		require.Error(t, w.Watch(t.Context(), func() { t.Fatal("unexpected event") }))
	}
}

// TestConfigMapWatcherNamespaces watches each unique namespace and joins every informer on cancellation.
func TestConfigMapWatcherNamespaces(t *testing.T) {
	client := fake.NewSimpleClientset()
	w := NewConfigMapWatcher("extra=true", "team-a", "monitoring", "team-a")
	w.client = func() (kubernetes.Interface, error) { return client, nil }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	changes := make(chan struct{}, 20)
	done := make(chan error, 1)
	go func() { done <- w.Watch(ctx, func() { changes <- struct{}{} }) }()
	awaitConfigMapChange(t, changes)
	require.Eventually(t, func() bool {
		watches := 0
		for _, action := range client.Actions() {
			if action.GetVerb() == "watch" {
				watches++
			}
		}
		return watches == 2
	}, 5*time.Second, 10*time.Millisecond)
	for _, namespace := range []string{"monitoring", "team-a"} {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "extra", Namespace: namespace, Labels: map[string]string{"extra": "true"}},
			Data:       map[string]string{"metrics": "DCGM_FI_DEV_SM_CLOCK,gauge,clock"},
		}
		_, err := client.CoreV1().ConfigMaps(namespace).Create(ctx, cm, metav1.CreateOptions{})
		require.NoError(t, err)
		awaitConfigMapChange(t, changes)
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("namespace watchers did not stop")
	}
}
