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

package server

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	mockcollectorpkg "github.com/NVIDIA/dcgm-exporter/internal/mocks/pkg/collector"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/appconfig"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/collector"
	"github.com/NVIDIA/dcgm-exporter/internal/pkg/registry"
)

// TestHealthListenerStartup gates both probes on metrics serving even when
// the registry is already warm.
func TestHealthListenerStartup(t *testing.T) {
	ready := registry.NewRegistry()
	srv := newHealthTestServer(t, healthTestConfig(), ready)
	srv.recordDCGMSample(ready, []byte("DCGM_FI_DEV_GPU_TEMP"))
	startServing := srv.server.BaseContext
	entered := make(chan struct{})
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	srv.server.BaseContext = func(listener net.Listener) context.Context {
		close(entered)
		<-resume
		return startServing(listener)
	}

	run := startHealthTestServer(t, srv, nil)
	t.Cleanup(release)
	waitForSignal(t, entered)
	healthAddress := awaitHealthTestAddress(t, run.healthAddress)
	healthURL := "http://" + healthAddress
	client := healthTestClient(t, nil)
	waitForHealthProbe(t, client, healthURL, http.StatusServiceUnavailable)
	for _, path := range []string{"/healthz", "/readyz"} {
		assertStatusOnlyProbe(t, client, http.MethodGet, healthURL+path, http.StatusServiceUnavailable)
		assertStatusOnlyProbe(t, client, http.MethodHead, healthURL+path, http.StatusServiceUnavailable)
	}

	release()
	waitForHealthProbe(t, client, healthURL, http.StatusOK)
	for _, path := range []string{"/healthz", "/readyz"} {
		assertStatusOnlyProbe(t, client, http.MethodGet, healthURL+path, http.StatusOK)
		assertStatusOnlyProbe(t, client, http.MethodHead, healthURL+path, http.StatusOK)
	}
	metricsAddress := awaitHealthTestAddress(t, run.metricsAddress)
	assertMetricsListenerHasNoProbes(t, client, "http://"+metricsAddress)

	// A reset starts a separate warm-up window while liveness keeps passing.
	srv.ClearRegistry()
	warming := registry.NewRegistry()
	installed := time.Unix(100, 0)
	warming.MarkWatchesInstalled(installed, time.Hour)
	srv.Lock()
	srv.now = func() time.Time { return installed }
	srv.Unlock()
	srv.SetRegistry(warming)
	assertStatusOnlyProbe(t, client, http.MethodGet, healthURL+"/healthz", http.StatusOK)
	assertStatusOnlyProbe(t, client, http.MethodGet, healthURL+"/readyz", http.StatusServiceUnavailable)

	// The watch interval can finish before any client scrapes the registry.
	srv.Lock()
	srv.now = func() time.Time { return installed.Add(time.Hour) }
	srv.Unlock()
	assertStatusOnlyProbe(t, client, http.MethodGet, healthURL+"/readyz", http.StatusOK)

	close(run.stop)
	require.NoError(t, run.result(t))
	assertListenerReleased(t, metricsAddress)
	assertListenerReleased(t, healthAddress)
}

// TestHealthListenerDisabled starts only the normal listener when the YAML
// file omits the health address or sets it to an empty string.
func TestHealthListenerDisabled(t *testing.T) {
	for _, test := range []struct {
		name string
		yaml string
	}{
		{name: "omitted", yaml: "version: 2\n"},
		{name: "empty", yaml: "version: 2\nserver: {listen_health: \"\"}\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := appconfig.DefaultConfig()
			cfg.Address = "127.0.0.1:0"
			document, err := appconfig.ParseYAMLConfig([]byte(test.yaml))
			require.NoError(t, err)
			require.NoError(t, document.ApplyTo(cfg))

			srv := newHealthTestServer(t, cfg, registry.NewRegistry())
			require.Nil(t, srv.healthServer)
			run := startHealthTestServer(t, srv, nil)
			metricsAddress := awaitHealthTestAddress(t, run.metricsAddress)
			client := healthTestClient(t, nil)
			metricsURL := "http://" + metricsAddress
			status, _, body := readHealthTestResponse(t, client, http.MethodGet, metricsURL+"/")
			assert.Equal(t, http.StatusOK, status)
			assert.NotContains(t, body, "./health")
			assertMetricsListenerHasNoProbes(t, client, metricsURL)

			run.cancel()
			require.NoError(t, run.result(t))
			require.Empty(t, run.healthAddress)
			assertListenerReleased(t, metricsAddress)
		})
	}
}

// TestHealthStatusGPURequirement checks the opt-in GPU-presence liveness gate.
func TestHealthStatusGPURequirement(t *testing.T) {
	tests := []struct {
		name        string
		required    bool
		gpu         bool
		nonGPU      bool
		nilRegistry bool
		want        int
	}{
		{name: "optional without GPU", want: http.StatusOK},
		{name: "required without GPU", required: true, want: http.StatusServiceUnavailable},
		{name: "required with only non GPU collector", required: true, nonGPU: true, want: http.StatusServiceUnavailable},
		{name: "required with GPU", required: true, gpu: true, want: http.StatusOK},
		{name: "required during reload", required: true, nilRegistry: true, want: http.StatusOK},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reg := registry.NewRegistry()
			if test.gpu || test.nonGPU {
				ctrl := gomock.NewController(t)
				tuple := collector.EntityCollectorTuple{}
				if test.gpu {
					tuple.SetEntity(dcgm.FE_GPU)
				} else {
					tuple.SetEntity(dcgm.FE_CPU)
				}
				tuple.SetCollector(mockcollectorpkg.NewMockCollector(ctrl))
				reg.Register(tuple)
			}

			metricServer := &MetricsServer{config: &appconfig.Config{HealthRequireGPUs: test.required}}
			if !test.nilRegistry {
				metricServer.registry.Store(reg)
			}
			assert.Equal(t, test.want, metricServer.healthStatus())
		})
	}
}

// TestHealthListenerTLSIsolation checks both certificate-required modes and
// confirms that the dedicated port exposes exactly the two probe routes.
func TestHealthListenerTLSIsolation(t *testing.T) {
	serverPEM, serverKey, serverCert := healthTestCertificate(t, "exporter", x509.ExtKeyUsageServerAuth)
	trustedPEM, _, trusted := healthTestCertificate(t, "trusted", x509.ExtKeyUsageClientAuth)
	_, _, untrusted := healthTestCertificate(t, "untrusted", x509.ExtKeyUsageClientAuth)
	roots := x509.NewCertPool()
	roots.AddCert(serverCert.Leaf)
	dir := t.TempDir()
	certPath := writeHealthTestFile(t, dir, "server.crt", serverPEM)
	keyPath := writeHealthTestFile(t, dir, "server.key", serverKey)
	caPath := writeHealthTestFile(t, dir, "client-ca.crt", trustedPEM)

	for _, policy := range []string{"RequireAndVerifyClientCert", "RequireAnyClientCert"} {
		t.Run(policy, func(t *testing.T) {
			cfg := healthTestConfig()
			cfg.EnablePprof = true
			cfg.EnableExporterMetrics = true
			cfg.WebConfigFile = writeHealthTestFile(t, t.TempDir(), "web.yaml", fmt.Appendf(nil,
				"tls_server_config:\n  cert_file: %q\n  key_file: %q\n  client_ca_file: %q\n  client_auth_type: %s\n",
				certPath, keyPath, caPath, policy))
			srv := newHealthTestServer(t, cfg, registry.NewRegistry())
			run := startHealthTestServer(t, srv, nil)

			plain := healthTestClient(t, nil)
			healthAddress := awaitHealthTestAddress(t, run.healthAddress)
			healthURL := "http://" + healthAddress
			waitForHealthProbe(t, plain, healthURL, http.StatusOK)
			srv.recordDCGMSample(srv.registry.Load(), []byte("DCGM_FI_DEV_GPU_TEMP"))
			for _, path := range []string{"/healthz", "/readyz"} {
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					assertStatusOnlyProbe(t, plain, method, healthURL+path, http.StatusOK)
				}
				status, headers, _ := readHealthTestResponse(t, plain, http.MethodPost, healthURL+path)
				assert.Equal(t, http.StatusMethodNotAllowed, status, path)
				assert.Equal(t, "GET, HEAD", headers.Get("Allow"), path)
			}
			for _, path := range []string{"/", "/health", "/metrics", "/debug/pprof/", "/readyz/", "//healthz", "/./healthz", "/%68ealthz"} {
				status, _, _ := readHealthTestResponse(t, plain, http.MethodGet, healthURL+path)
				assert.Equal(t, http.StatusNotFound, status, path)
			}

			metricsAddress := awaitHealthTestAddress(t, run.metricsAddress)
			metricsURL := "https://" + metricsAddress
			client := healthTestClient(t, healthClientTLS(roots, &trusted))
			status, headers, body := readHealthTestResponse(t, client, http.MethodGet, metricsURL+"/metrics")
			assert.Equal(t, http.StatusOK, status)
			assert.Equal(t, prometheusTextContentType, headers.Get("Content-Type"))
			assert.Contains(t, body, "go_goroutines")
			assertMetricsListenerHasNoProbes(t, client, metricsURL)

			// A successful trusted scrape established the metrics server's identity and availability.
			noCert := healthTestClient(t, healthClientTLS(roots, nil))
			response, err := noCert.Get(metricsURL + "/metrics")
			require.ErrorContains(t, err, "tls: certificate required")
			require.Nil(t, response)

			foreign := healthTestClient(t, healthClientTLS(roots, &untrusted))
			if policy == "RequireAndVerifyClientCert" {
				response, err := foreign.Get(metricsURL + "/metrics")
				require.ErrorContains(t, err, "tls: unknown certificate authority")
				require.Nil(t, response)
			} else {
				status, _, _ := readHealthTestResponse(t, foreign, http.MethodGet, metricsURL+"/metrics")
				assert.Equal(t, http.StatusOK, status)
			}

			run.cancel()
			require.NoError(t, run.result(t))
			assertListenerReleased(t, metricsAddress)
			assertListenerReleased(t, healthAddress)
		})
	}
}

const probeBasicAuthConfig = "basic_auth_users:\n  alice: $2y$10$CWCEbs7mt8QFrToJR9OcG.tduEKpx9SROhWnaDHQgQX4Q6hqWNASa\n"

// TestHealthListenerWithBasicAuth verifies that the plaintext health listener
// serves probes while exporter-toolkit still challenges the metrics listener.
func TestHealthListenerWithBasicAuth(t *testing.T) {
	cfg := healthTestConfig()
	cfg.WebConfigFile = writeHealthTestFile(t, t.TempDir(), "web.yaml", []byte(probeBasicAuthConfig))
	srv := newHealthTestServer(t, cfg, registry.NewRegistry())
	srv.recordDCGMSample(srv.registry.Load(), []byte("DCGM_FI_DEV_GPU_TEMP"))
	run := startHealthTestServer(t, srv, nil)

	healthAddress := awaitHealthTestAddress(t, run.healthAddress)
	metricsAddress := awaitHealthTestAddress(t, run.metricsAddress)
	client := healthTestClient(t, nil)
	healthURL := "http://" + healthAddress
	waitForHealthProbe(t, client, healthURL, http.StatusOK)
	for _, path := range []string{"/healthz", "/readyz"} {
		assertStatusOnlyProbe(t, client, http.MethodGet, healthURL+path, http.StatusOK)
	}
	for _, path := range []string{"/metrics", "/health", "/healthz", "/readyz"} {
		code, headers, _ := readHealthTestResponse(t, client, http.MethodGet, "http://"+metricsAddress+path)
		assert.Equal(t, http.StatusUnauthorized, code, path)
		assert.NotEmpty(t, headers.Get("WWW-Authenticate"), path)
	}

	for path, want := range map[string]int{
		"/metrics": http.StatusOK,
		"/health":  http.StatusNotFound,
		"/healthz": http.StatusNotFound,
		"/readyz":  http.StatusNotFound,
	} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+metricsAddress+path, nil)
		require.NoError(t, err)
		request.SetBasicAuth("alice", "password")
		response, err := client.Do(request)
		require.NoError(t, err)
		assert.Equal(t, want, response.StatusCode, path)
		require.NoError(t, response.Body.Close())
	}
}

// assertMetricsListenerHasNoProbes checks that all probe paths are unregistered
// on the metrics HTTP server, including for authenticated clients.
func assertMetricsListenerHasNoProbes(t *testing.T, client *http.Client, metricsURL string) {
	t.Helper()
	for _, route := range []string{"/health", "/healthz", "/readyz"} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			status, _, _ := readHealthTestResponse(t, client, method, metricsURL+route)
			assert.Equal(t, http.StatusNotFound, status, "%s %s", method, route)
		}
	}
}

// TestHealthListenerRejectsGeneralOptions covers the asterisk request target,
// which net/http can handle before handing a request to the router.
func TestHealthListenerRejectsGeneralOptions(t *testing.T) {
	srv := newHealthTestServer(t, healthTestConfig(), registry.NewRegistry())
	run := startHealthTestServer(t, srv, nil)
	address := awaitHealthTestAddress(t, run.healthAddress)
	waitForHealthProbe(t, healthTestClient(t, nil), "http://"+address, http.StatusOK)

	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(t.Context(), "tcp", address)
	require.NoError(t, err)
	defer conn.Close()

	require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
	_, err = fmt.Fprintf(conn, "OPTIONS * HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", address)
	require.NoError(t, err)
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodOptions})
	require.NoError(t, err)
	defer response.Body.Close()

	assert.Equal(t, http.StatusNotFound, response.StatusCode)
}

// TestHealthListenerOccupiedPorts checks each bind error and a metrics bind
// error racing with an already closed stop channel.
func TestHealthListenerOccupiedPorts(t *testing.T) {
	for _, test := range []struct {
		name, listener string
		occupied, stop bool
	}{
		{"metrics port", "metrics", true, false},
		{"health port", "health", false, false},
		{"metrics port and stop", "metrics", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			occupied := openHealthTestListener(t)
			defer occupied.Close()

			cfg := healthTestConfig()
			address := occupied.Addr().String()
			if test.occupied {
				cfg.Address = address
			} else {
				cfg.ListenHealth = address
			}

			srv := newHealthTestServer(t, cfg, nil)
			stop := make(chan struct{})
			if test.stop {
				close(stop)
			}

			run := startHealthTestServer(t, srv, stop)
			err := run.result(t)
			require.ErrorContains(t, err, fmt.Sprintf("%s listener on %q", test.listener, address))
			require.ErrorIs(t, err, syscall.EADDRINUSE)

			peer := run.metricsAddress
			if test.occupied {
				peer = run.healthAddress
			}

			// The other listener might be stopped before entering Serve.
			select {
			case address := <-peer:
				assertListenerReleased(t, address)
			default:
			}
		})
	}
}

// TestHealthListenerInvalidMetricsTLS stalls the initial TLS certificate read
// to observe the health server before the metrics setup error shuts it down.
func TestHealthListenerInvalidMetricsTLS(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "pending.crt")
	require.NoError(t, syscall.Mkfifo(certPath, 0o600))
	keyPath := writeHealthTestFile(t, dir, "bad.key", []byte("invalid private key"))
	cfg := healthTestConfig()
	cfg.WebConfigFile = writeHealthTestFile(t, dir, "web.yaml", fmt.Appendf(nil,
		"tls_server_config:\n  cert_file: %q\n  key_file: %q\n", certPath, keyPath))
	srv := newHealthTestServer(t, cfg, registry.NewRegistry())
	run := startHealthTestServer(t, srv, nil)

	// A nonblocking open succeeds only once the toolkit opens the FIFO to read.
	var writer *os.File
	require.Eventually(t, func() bool {
		var err error
		writer, err = os.OpenFile(certPath, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	defer writer.Close()

	client := healthTestClient(t, nil)
	healthAddress := awaitHealthTestAddress(t, run.healthAddress)
	healthURL := "http://" + healthAddress
	waitForHealthProbe(t, client, healthURL, http.StatusServiceUnavailable)
	assertStatusOnlyProbe(t, client, http.MethodGet, healthURL+"/readyz", http.StatusServiceUnavailable)
	_, err := writer.WriteString("invalid TLS certificate")
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	err = run.result(t)
	require.ErrorContains(t, err, fmt.Sprintf("metrics listener on %q", srv.server.Addr))
	require.ErrorContains(t, err, "failed to load X509KeyPair")
	assertListenerReleased(t, healthAddress)
}

// healthServerRun lets a test stop or cancel the exporter and read its result.
type healthServerRun struct {
	stop           chan struct{}
	cancel         context.CancelFunc
	done           chan struct{}
	err            error
	metricsAddress chan string
	healthAddress  chan string
}

// result waits for the listeners and any scrape work to stop.
func (r *healthServerRun) result(t *testing.T) error {
	t.Helper()
	waitForSignal(t, r.done)
	return r.err
}

// startHealthTestServer runs the normal lifecycle and reports addresses once
// the listeners bind. Pass an already closed stop channel to test a startup race.
func startHealthTestServer(t *testing.T, srv *MetricsServer, stop chan struct{}) *healthServerRun {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	run := &healthServerRun{
		stop:           stop,
		cancel:         cancel,
		done:           make(chan struct{}),
		metricsAddress: make(chan string, 1),
		healthAddress:  make(chan string, 1),
	}
	if run.stop == nil {
		run.stop = make(chan struct{})
	}

	reportHealthTestAddress(srv.server, run.metricsAddress)
	if srv.healthServer != nil {
		reportHealthTestAddress(srv.healthServer, run.healthAddress)
	}

	go func() {
		defer close(run.done)
		run.err = srv.Run(ctx, run.stop)
	}()
	t.Cleanup(func() {
		cancel()
		waitForSignal(t, run.done)
	})
	return run
}

// reportHealthTestAddress records the bound address before continuing startup.
func reportHealthTestAddress(server *http.Server, address chan<- string) {
	baseContext := server.BaseContext
	server.BaseContext = func(listener net.Listener) context.Context {
		address <- listener.Addr().String()
		if baseContext != nil {
			return baseContext(listener)
		}

		return context.Background()
	}
}

// awaitHealthTestAddress waits for a server to enter Serve on a loopback port.
func awaitHealthTestAddress(t *testing.T, address <-chan string) string {
	t.Helper()
	select {
	case bound := <-address:
		return bound
	case <-time.After(coordinatorTestTimeout):
		t.Fatal("listener did not report a bound address")
		return ""
	}
}

// healthTestConfig lets the OS bind both listeners to free loopback ports.
func healthTestConfig() *appconfig.Config {
	cfg := appconfig.DefaultConfig()
	cfg.Address = "127.0.0.1:0"
	cfg.ListenHealth = "127.0.0.1:0"
	return cfg
}

// newHealthTestServer makes a real HTTP server without any DCGM providers.
func newHealthTestServer(t *testing.T, cfg *appconfig.Config, current *registry.Registry) *MetricsServer {
	t.Helper()
	srv, cleanup, err := NewMetricsServer(cfg, nil, current)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	return srv
}

// openHealthTestListener reserves a loopback address until the caller closes it.
func openHealthTestListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return listener
}

// assertListenerReleased verifies the address can be rebound after shutdown.
func assertListenerReleased(t *testing.T, address string) {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	require.NoError(t, err, address)
	require.NoError(t, listener.Close())
}

// healthTestClient keeps test requests bounded and exposes redirects to assertions.
func healthTestClient(t *testing.T, tlsConfig *tls.Config) *http.Client {
	t.Helper()
	transport := &http.Transport{TLSClientConfig: tlsConfig}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{
		Transport: transport,
		Timeout:   time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// waitForHealthProbe waits for the listener to return the expected startup response.
func waitForHealthProbe(t *testing.T, client *http.Client, base string, code int) {
	t.Helper()
	require.Eventually(t, func() bool {
		response, err := client.Get(base + "/healthz")
		if err != nil {
			return false
		}

		defer response.Body.Close()
		return response.StatusCode == code
	}, 5*time.Second, 10*time.Millisecond, "GET %s/healthz did not return %d", base, code)
}

// readHealthTestResponse sends one loopback HTTP request and reads its body.
func readHealthTestResponse(t *testing.T, client *http.Client, method, url string) (int, http.Header, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, url, nil)
	require.NoError(t, err)
	response, err := client.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, response.Header, string(body)
}

// assertStatusOnlyProbe accepts standard HTTP framing headers and no diagnostics.
func assertStatusOnlyProbe(t *testing.T, client *http.Client, method, url string, code int) {
	t.Helper()
	status, headers, body := readHealthTestResponse(t, client, method, url)
	assert.Equal(t, code, status, "%s %s", method, url)
	assert.Empty(t, body, "%s %s", method, url)
	for key := range headers {
		assert.Contains(t, []string{"Content-Length", "Date"}, key, "%s %s", method, url)
	}
}

// healthClientTLS validates the server and presents the given client certificate
// even if it differs from the list of authorities the server trusts.
func healthClientTLS(roots *x509.CertPool, client *tls.Certificate) *tls.Config {
	cfg := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}
	if client != nil {
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return client, nil
		}
	}
	return cfg
}

// healthTestCertificate creates a self-signed test certificate and PEM key.
func healthTestCertificate(t *testing.T, name string, usage x509.ExtKeyUsage) ([]byte, []byte, tls.Certificate) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{usage},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	require.NoError(t, err)
	key, err := x509.MarshalPKCS8PrivateKey(private)
	require.NoError(t, err)
	certificatePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})
	pair, err := tls.X509KeyPair(certificatePEM, keyPEM)
	require.NoError(t, err)
	return certificatePEM, keyPEM, pair
}

// writeHealthTestFile writes a TLS or toolkit fixture and returns its path.
func writeHealthTestFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}
