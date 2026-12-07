// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"net/http"
	"sync"
	"sync/atomic"
)

// Healthz godoc
// @Summary Liveness check
// @Description used by Kubernetes liveness probe
// @Tags Kubernetes
// @Produce json
// @Router /healthz [get]
// @Success 200 {object} map[string]string
// @Failure 503 {object} http.ErrorMessage "unhealthy"
func (s *Server) healthzHandler(w http.ResponseWriter, r *http.Request) {
	if atomic.LoadInt32(&healthy) == 1 {
		s.JSONResponse(w, r, map[string]string{"status": "OK"})
		return
	}
	_ = writeErrorMessage(w, "unhealthy", http.StatusServiceUnavailable)
}

// Readyz godoc
// @Summary Readiness check
// @Description used by Kubernetes readiness probe
// @Tags Kubernetes
// @Produce json
// @Router /readyz [get]
// @Success 200 {object} map[string]string
// @Failure 503 {object} http.ErrorMessage "not ready"
func (s *Server) readyzHandler(w http.ResponseWriter, r *http.Request) {
	if atomic.LoadInt32(&ready) == 1 {
		s.JSONResponse(w, r, map[string]string{"status": "OK"})
		return
	}
	_ = writeErrorMessage(w, "not ready", http.StatusServiceUnavailable)
}

// EnableReady godoc
// @Summary Enable ready state
// @Description makes the readiness check pass, also in the gRPC health of the --grpc-service-name service, so Kubernetes sends traffic to this instance
// @Tags Kubernetes
// @Router /readyz/enable [post]
// @Success 202
func (s *Server) enableReadyHandler(w http.ResponseWriter, _ *http.Request) {
	s.readiness.set(true)
	w.WriteHeader(http.StatusAccepted)
}

// DisableReady godoc
// @Summary Disable ready state
// @Description makes the readiness check fail, also in the gRPC health of the --grpc-service-name service, so Kubernetes stops sending traffic to this instance
// @Tags Kubernetes
// @Router /readyz/disable [post]
// @Success 202
func (s *Server) disableReadyHandler(w http.ResponseWriter, _ *http.Request) {
	s.readiness.set(false)
	w.WriteHeader(http.StatusAccepted)
}

// readiness derives the ready state from what can hold it back.
type readiness struct {
	mu sync.Mutex
	// disabled by --unready or /readyz/disable.
	disabled bool
	// waiting for the SPIFFE SVID.
	waiting bool
	// stopped for good by the shutdown.
	stopped bool
	// listener is called with every state set by the endpoints until stopped.
	listener func(ready bool)
}

// store sets the ready state. The caller holds mu.
func (r *readiness) store() {
	var state int32
	if !r.disabled && !r.waiting && !r.stopped {
		state = 1
	}
	atomic.StoreInt32(&ready, state)
}

// init sets what holds the ready state back at startup, without changing it.
func (r *readiness) init(disabled, waiting bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.disabled, r.waiting = disabled, waiting
}

func (r *readiness) start() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.store()
}

func (r *readiness) set(enabled bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped {
		return
	}
	r.disabled = !enabled
	r.store()
	if r.listener != nil {
		r.listener(enabled)
	}
}

func (r *readiness) svidIssued() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.waiting = false
	r.store()
}

func (r *readiness) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = true
	r.store()
}
