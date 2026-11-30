// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"net/http"
	"sync/atomic"
)

// Healthz godoc
// @Summary Liveness check
// @Description used by Kubernetes liveness probe
// @Tags Kubernetes
// @Produce json
// @Router /healthz [get]
// @Success 200 {object} map[string]string
// @Failure 503 "unhealthy"
func (s *Server) healthzHandler(w http.ResponseWriter, r *http.Request) {
	if atomic.LoadInt32(&healthy) == 1 {
		s.JSONResponse(w, r, map[string]string{"status": "OK"})
		return
	}
	w.WriteHeader(http.StatusServiceUnavailable)
}

// Readyz godoc
// @Summary Readiness check
// @Description used by Kubernetes readiness probe
// @Tags Kubernetes
// @Produce json
// @Router /readyz [get]
// @Success 200 {object} map[string]string
// @Failure 503 "not ready"
func (s *Server) readyzHandler(w http.ResponseWriter, r *http.Request) {
	if atomic.LoadInt32(&ready) == 1 {
		s.JSONResponse(w, r, map[string]string{"status": "OK"})
		return
	}
	w.WriteHeader(http.StatusServiceUnavailable)
}

// EnableReady godoc
// @Summary Enable ready state
// @Description makes the readiness check pass, so Kubernetes sends traffic to this instance
// @Tags Kubernetes
// @Router /readyz/enable [post]
// @Success 202
func (s *Server) enableReadyHandler(w http.ResponseWriter, _ *http.Request) {
	s.setReady(true)
	w.WriteHeader(http.StatusAccepted)
}

// DisableReady godoc
// @Summary Disable ready state
// @Description makes the readiness check fail, so Kubernetes stops sending traffic to this instance
// @Tags Kubernetes
// @Router /readyz/disable [post]
// @Success 202
func (s *Server) disableReadyHandler(w http.ResponseWriter, _ *http.Request) {
	s.setReady(false)
	w.WriteHeader(http.StatusAccepted)
}

// setReady sets the ready state and reports it to the listener, in the same
// order when the endpoints are called concurrently.
func (s *Server) setReady(enabled bool) {
	s.readyMu.Lock()
	defer s.readyMu.Unlock()

	var state int32
	if enabled {
		state = 1
	}
	atomic.StoreInt32(&ready, state)
	if s.readyListener != nil {
		s.readyListener(enabled)
	}
}
