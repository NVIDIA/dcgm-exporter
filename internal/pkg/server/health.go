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
	"context"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/NVIDIA/go-dcgm/pkg/dcgm"
	"github.com/gorilla/mux"
)

const healthTimeout = 3 * time.Second

// newHealthServer serves only status codes for the two probe paths.
func (s *MetricsServer) newHealthServer(address string) *http.Server {
	// Keep the probe paths exact, including the escaped form of the request.
	router := mux.NewRouter().SkipClean(true).UseEncodedPath()
	router.HandleFunc("/healthz", s.healthProbe(s.healthStatus)).Methods(http.MethodGet, http.MethodHead)
	router.HandleFunc("/readyz", s.healthProbe(s.readinessStatus)).Methods(http.MethodGet, http.MethodHead)
	router.MethodNotAllowedHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
	})

	return &http.Server{
		Addr:                         address,
		Handler:                      router,
		ReadHeaderTimeout:            healthTimeout,
		ReadTimeout:                  healthTimeout,
		WriteTimeout:                 healthTimeout,
		DisableGeneralOptionsHandler: true, // Let the router handle OPTIONS *.
		BaseContext: func(listener net.Listener) context.Context {
			bound := listener.Addr().String()
			s.healthAddress.Store(&bound)
			slog.Info("HTTP health listener bound", "address", bound)
			return context.Background()
		},
	}
}

// HealthAddress returns the bound health address, or an empty string if the
// health listener has not started.
func (s *MetricsServer) HealthAddress() string {
	if address := s.healthAddress.Load(); address != nil {
		return *address
	}

	return ""
}

// healthProbe gates the probe decision on successful metrics listener startup.
func (s *MetricsServer) healthProbe(status func() int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if !s.metricsServing.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		w.WriteHeader(status())
	}
}

// healthStatus reports liveness, including the optional GPU-presence gate.
func (s *MetricsServer) healthStatus() int {
	if s.runtimeStatus().CoordinatorStopped {
		return http.StatusServiceUnavailable
	}

	if s.config != nil && s.config.HealthRequireGPUs {
		reg := s.registry.Load()
		if reg != nil && reg.CollectorCount(dcgm.FE_GPU) == 0 {
			return http.StatusServiceUnavailable
		}
	}

	return http.StatusOK
}
