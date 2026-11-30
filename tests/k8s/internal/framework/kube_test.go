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

package framework

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/streaming/pkg/httpstream"
	streamspdy "k8s.io/streaming/pkg/httpstream/spdy"
)

// TestGetPodLogsLimitsResponseBytes checks the cap for full and tailed logs.
func TestGetPodLogsLimitsResponseBytes(t *testing.T) {
	t.Parallel()

	tailLines := int64(100)
	testCases := []struct {
		name          string
		tailLines     *int64
		wantTailLines string
	}{
		{name: "full logs", wantTailLines: ""},
		{name: "tailed logs", tailLines: &tailLines, wantTailLines: "100"},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			requests := make(chan string, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				requests <- request.URL.RequestURI()
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write(bytes.Repeat([]byte{'x'}, maxLogBytes+64))
			}))
			defer server.Close()

			client, err := NewKubeClient(&rest.Config{
				Host:          server.URL,
				ContentConfig: rest.ContentConfig{ContentType: "application/json"},
			})
			require.NoError(t, err)
			logs, err := client.GetPodLogs(context.Background(), "e2e-test", "exporter", "dcgm-exporter", testCase.tailLines)
			require.NoError(t, err)
			const warning = "\n\n[WARNING: Logs truncated due to size limit (10MB)]"
			require.Len(t, logs, maxLogBytes+len(warning))
			require.True(t, strings.HasPrefix(logs, strings.Repeat("x", maxLogBytes)))
			require.True(t, strings.HasSuffix(logs, warning))
			requestURI := <-requests
			path, query, hasQuery := strings.Cut(requestURI, "?")
			require.True(t, hasQuery)
			require.Equal(t, "/api/v1/namespaces/e2e-test/pods/exporter/log", path)
			queryValues, err := url.ParseQuery(query)
			require.NoError(t, err)
			require.Equal(t, testCase.wantTailLines, queryValues.Get("tailLines"))
			require.Len(t, requests, 0)
		})
	}
}

// TestDeleteNamespaceUsesConfiguredName verifies cleanup deletes only the
// checked namespace object, using its UID as a precondition.
func TestDeleteNamespaceUsesConfiguredName(t *testing.T) {
	var options metav1.DeleteOptions
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodDelete {
			t.Errorf("method = %s, want %s", request.Method, http.MethodDelete)
		}
		if request.URL.Path != "/api/v1/namespaces/e2e-test" {
			t.Errorf("path = %s, want namespace delete endpoint", request.URL.Path)
		}
		if err := json.NewDecoder(request.Body).Decode(&options); err != nil {
			t.Errorf("decode delete options: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Success"}`))
	}))
	defer server.Close()

	client, err := NewKubeClient(&rest.Config{Host: server.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json"}})
	if err != nil {
		t.Fatalf("NewKubeClient() error = %v", err)
	}
	if err := client.DeleteNamespace(context.Background(), "e2e-test", types.UID("test-uid")); err != nil {
		t.Fatalf("DeleteNamespace() error = %v", err)
	}
	if options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != types.UID("test-uid") {
		t.Fatalf("delete precondition = %#v, want checked namespace UID", options.Preconditions)
	}
}

// TestDeleteNamespaceIgnoresNotFound verifies repeated cleanup succeeds after
// another cleanup has already removed the configured environment.
func TestDeleteNamespaceIgnoresNotFound(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodDelete {
			t.Errorf("method = %s, want %s", request.Method, http.MethodDelete)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`))
	}))
	defer server.Close()

	client, err := NewKubeClient(&rest.Config{Host: server.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json"}})
	if err != nil {
		t.Fatalf("NewKubeClient() error = %v", err)
	}
	if err := client.DeleteNamespace(context.Background(), "e2e-test", types.UID("test-uid")); err != nil {
		t.Fatalf("DeleteNamespace() error = %v, want nil for an absent namespace", err)
	}
}

// TestCreatePodTurnsOffTheCUDARequirement verifies the sleeping workload pod
// asks the NVIDIA runtime to skip the image's CUDA version check, so the pod
// starts on a driver older than the image's CUDA version.
func TestCreatePodTurnsOffTheCUDARequirement(t *testing.T) {
	var pod corev1.Pod
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if err := json.NewDecoder(request.Body).Decode(&pod); err != nil {
			t.Errorf("decode pod: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(&pod)
	}))
	defer server.Close()

	client, err := NewKubeClient(&rest.Config{Host: server.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json"}})
	require.NoError(t, err)
	_, err = client.CreatePod(context.Background(), "e2e-test", nil, "workload", "cuda", "registry.example/cuda:dev",
		"nvidia", nil, NVIDIAGPUResourceName)
	require.NoError(t, err)

	require.Len(t, pod.Spec.Containers, 1)
	require.Contains(t, pod.Spec.Containers[0].Env, corev1.EnvVar{Name: "NVIDIA_DISABLE_REQUIRE", Value: "true"})
}

// TestPortForwardCancelsStalledUpgrade closes the actual HTTP upgrade connection on cancellation.
func TestPortForwardCancelsStalledUpgrade(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(fmt.Sprintf("deadline=%t", deadline), func(t *testing.T) {
			entered, disconnected, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.Method != http.MethodPost || request.URL.Path != "/api/v1/namespaces/test/pods/exporter/portforward" ||
					request.Header.Get("Authorization") != "Bearer test-token" || request.Header.Get("Upgrade") != "SPDY/3.1" {
					t.Errorf("unexpected upgrade request: %s %s headers=%v", request.Method, request.URL.Path, request.Header)
				}
				close(entered)
				select {
				case <-request.Context().Done():
					close(disconnected)
				case <-release:
				}
			}))
			defer server.Close()
			defer close(release)
			client, err := NewKubeClient(&rest.Config{Host: server.URL, BearerToken: "test-token", TLSClientConfig: rest.TLSClientConfig{Insecure: true}})
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			if deadline {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
			}
			defer cancel()
			result := make(chan error, 1)
			go func() { _, err := client.PortForward(ctx, "test", "exporter", 9400); result <- err }()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("upgrade did not reach server")
			}
			if !deadline {
				cancel()
			}
			select {
			case err := <-result:
				if !errors.Is(err, ctx.Err()) {
					t.Fatalf("error=%v, want %v", err, ctx.Err())
				}
			case <-time.After(3 * time.Second):
				t.Fatal("port forward ignored cancellation")
			}
			select {
			case <-disconnected:
			case <-time.After(3 * time.Second):
				t.Fatal("stalled handshake connection leaked")
			}
		})
	}
}

// TestPortForwardReadyThenCanceled retains a usable listener until the caller cancels it.
func TestPortForwardReadyThenCanceled(t *testing.T) {
	disconnected := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		_, err := httpstream.Handshake(request, w, []string{"portforward.k8s.io"})
		if err != nil {
			t.Error(err)
			return
		}
		connection := streamspdy.NewResponseUpgrader().UpgradeResponse(w, request, httpstream.NoOpNewStreamHandler)
		if connection == nil {
			t.Error("SPDY upgrade failed")
			return
		}
		defer connection.Close()
		select {
		case <-connection.CloseChan():
		case <-release:
		}
		close(disconnected)
	}))
	defer server.Close()
	defer close(release)
	client, err := NewKubeClient(&rest.Config{Host: server.URL})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	port, err := client.PortForward(ctx, "test", "exporter", 9400)
	require.NoError(t, err)
	require.Positive(t, port)
	cancel()
	select {
	case <-disconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("ready forward was not closed after cancellation")
	}
}

// TestPortForwardRejectsFailedUpgrade retains the API server's rejection message.
func TestPortForwardRejectsFailedUpgrade(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		http.Error(w, "port forward forbidden", http.StatusForbidden)
	}))
	defer server.Close()
	client, err := NewKubeClient(&rest.Config{Host: server.URL})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	port, err := client.PortForward(ctx, "test", "exporter", 9400)
	require.Negative(t, port)
	require.ErrorContains(t, err, "port forward forbidden")
	require.NoError(t, ctx.Err(), "server rejection must return before the deadline")
}

// TestPortForwardCancelsStalledProxyConnect closes sockets blocked before the SPDY upgrade.
func TestPortForwardCancelsStalledProxyConnect(t *testing.T) {
	for _, secureProxy := range []bool{false, true} {
		t.Run(fmt.Sprintf("https_proxy=%t", secureProxy), func(t *testing.T) {
			entered, disconnected, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("proxy-user:proxy-password"))
				if request.Method != http.MethodConnect || request.Host != "kubernetes.invalid:443" || request.Header.Get("Proxy-Authorization") != wantAuth {
					t.Errorf("unexpected CONNECT request: %s host=%s headers=%v", request.Method, request.Host, request.Header)
				}
				close(entered)
				select {
				case <-request.Context().Done():
					close(disconnected)
				case <-release:
				}
			}))
			if secureProxy {
				server.StartTLS()
			} else {
				server.Start()
			}
			defer server.Close()
			defer close(release)
			proxyURL, err := url.Parse(server.URL)
			require.NoError(t, err)
			proxyURL.User = url.UserPassword("proxy-user", "proxy-password")
			client, err := NewKubeClient(&rest.Config{
				Host: "https://kubernetes.invalid", Proxy: http.ProxyURL(proxyURL),
				TLSClientConfig: rest.TLSClientConfig{Insecure: true},
			})
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() { _, err := client.PortForward(ctx, "test", "exporter", 9400); result <- err }()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("CONNECT did not reach configured proxy")
			}
			cancel()
			select {
			case err := <-result:
				require.ErrorIs(t, err, context.Canceled)
			case <-time.After(3 * time.Second):
				t.Fatal("stalled CONNECT ignored cancellation")
			}
			select {
			case <-disconnected:
			case <-time.After(3 * time.Second):
				t.Fatal("stalled CONNECT socket leaked")
			}
		})
	}
}

// TestPortForwardCarriesHTTPAfterUpgrade checks real bidirectional SPDY traffic
// after the upgrade dial returns, before cancellation closes the owned socket.
func TestPortForwardCarriesHTTPAfterUpgrade(t *testing.T) {
	observed := make(chan string, 2)
	disconnected := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("upgrade lost bearer authentication")
		}
		if _, err := httpstream.Handshake(request, w, []string{"portforward.k8s.io"}); err != nil {
			t.Error(err)
			return
		}
		connection := streamspdy.NewResponseUpgrader().UpgradeResponse(w, request, func(stream httpstream.Stream, replySent <-chan struct{}) error {
			return handleForwardedHTTPStream(t, stream, replySent, observed)
		})
		if connection == nil {
			t.Error("SPDY upgrade failed")
			return
		}
		defer connection.Close()
		select {
		case <-connection.CloseChan():
		case <-release:
		}
		close(disconnected)
	}))
	defer server.Close()
	defer close(release)
	client, err := NewKubeClient(&rest.Config{Host: server.URL, BearerToken: "test-token", TLSClientConfig: rest.TLSClientConfig{Insecure: true}})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	port, err := client.PortForward(ctx, "test", "exporter", 9400)
	require.NoError(t, err)
	localClient := &http.Client{Timeout: 3 * time.Second}
	for _, payload := range []string{"first tunnel request", "second tunnel request"} {
		response, err := localClient.Post(fmt.Sprintf("http://127.0.0.1:%d/metrics?probe=1", port), "text/plain", strings.NewReader(payload))
		require.NoError(t, err, "ready tunnel must survive the upgrade dialer's deferred response close")
		body, readErr := io.ReadAll(response.Body)
		closeErr := response.Body.Close()
		require.NoError(t, readErr)
		require.NoError(t, closeErr)
		require.Equal(t, http.StatusOK, response.StatusCode)
		require.Equal(t, "response: "+payload, string(body))
		select {
		case request := <-observed:
			require.Equal(t, "POST /metrics?probe=1 "+payload, request)
		case <-ctx.Done():
			t.Fatal("server did not observe forwarded request")
		}
	}
	cancel()
	select {
	case <-disconnected:
	case <-time.After(3 * time.Second):
		t.Fatal("upgraded socket leaked after cancellation")
	}
}

// handleForwardedHTTPStream accepts the error and data streams for the test's target port.
func handleForwardedHTTPStream(t *testing.T, stream httpstream.Stream, replySent <-chan struct{}, observed chan<- string) error {
	if stream.Headers().Get(corev1.PortHeader) != "9400" {
		return fmt.Errorf("unexpected target port %q", stream.Headers().Get(corev1.PortHeader))
	}

	switch stream.Headers().Get(corev1.StreamType) {
	case corev1.StreamTypeError:
		go func() { <-replySent; defer stream.Close() }()
	case corev1.StreamTypeData:
		go serveForwardedHTTPRequest(t, stream, replySent, observed)
	default:
		return fmt.Errorf("unexpected stream type %q", stream.Headers().Get(corev1.StreamType))
	}

	return nil
}

// serveForwardedHTTPRequest records a tunneled request and sends its payload back.
func serveForwardedHTTPRequest(t *testing.T, stream httpstream.Stream, replySent <-chan struct{}, observed chan<- string) {
	<-replySent
	defer stream.Close()

	forwarded, err := http.ReadRequest(bufio.NewReader(stream))
	if err != nil {
		t.Errorf("read forwarded request: %v", err)
		return
	}

	defer forwarded.Body.Close()
	body, err := io.ReadAll(forwarded.Body)
	if err != nil {
		t.Errorf("read forwarded payload: %v", err)
		return
	}

	observed <- forwarded.Method + " " + forwarded.RequestURI + " " + string(body)
	response := "response: " + string(body)
	if _, err := fmt.Fprintf(stream, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(response), response); err != nil {
		t.Errorf("write forwarded response: %v", err)
	}
}
