// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/gorilla/mux"
)

// faultInjection is 1 while the server answers 500 on the application
// endpoints, to test client-side circuit breakers and outlier detection
// against a single failing replica.
var faultInjection atomic.Int32

// faultInjectionExcluded reports whether the path bypasses fault injection,
// --random-delay and --random-error. The probes, metrics, pprof and the
// control endpoints, /readyz/* included, keep working, so Kubernetes does not
// restart the pod while a circuit breaker detects the fault. The assets of the
// web UI and the Swagger UI with its spec are static and keep loading, so the
// UI can show the API failing.
func faultInjectionExcluded(p string) bool {
	switch {
	case strings.HasPrefix(p, "/fault_injection"):
		return true
	case p == "/healthz", p == "/readyz", strings.HasPrefix(p, "/readyz/"):
		return true
	case p == "/metrics":
		return true
	case strings.HasPrefix(p, "/debug/"):
		return true
	case strings.HasPrefix(p, "/ui/"):
		return true
	case p == "/swagger", p == "/swagger.json", strings.HasPrefix(p, "/swagger/"):
		return true
	}
	return false
}

func writeInjectedFault(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = io.WriteString(w, `{"status":"fault injection enabled"}`+"\n")
}

func faultInjectionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if faultInjection.Load() == 1 && !faultInjectionExcluded(r.URL.Path) {
			writeInjectedFault(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// faultExcluded reports whether the request path, with the --prefix
// stripped, is in the exclusion list of faultInjectionExcluded, or whether the
// request is for the web UI page that / serves to browsers. / for other
// clients is the runtime information and stays subject to the faults.
func (s *Server) faultExcluded(r *http.Request) bool {
	p := r.URL.Path
	if prefix := s.config.Prefix; prefix != "" && prefix != "/" {
		if trimmed, ok := strings.CutPrefix(p, prefix); ok {
			if trimmed == "" {
				trimmed = "/"
			}
			p = trimmed
		}
	}
	return faultInjectionExcluded(p) || (p == "/" && servesUI(r))
}

// faultInjectionMiddleware answers with the injected fault unless faultExcluded
// exempts the request: a path on the exclusion list, checked with the --prefix
// stripped, or the web UI page that / serves to browsers.
func (s *Server) faultInjectionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if faultInjection.Load() == 1 && !s.faultExcluded(r) {
			writeInjectedFault(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// exemptFaultExcluded returns mw with the paths of faultExcluded sent
// straight to the next handler.
func (s *Server) exemptFaultExcluded(mw mux.MiddlewareFunc) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		faulted := mw(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if s.faultExcluded(r) {
				next.ServeHTTP(w, r)
				return
			}
			faulted.ServeHTTP(w, r)
		})
	}
}

// FaultInjectionEnabled reports whether fault injection is on. The state is
// shared by all the servers of the process.
func (s *Server) FaultInjectionEnabled() bool {
	return faultInjection.Load() == 1
}

// EnableFaultInjection godoc
// @Summary Enable fault injection
// @Description makes the server respond with HTTP 500 and a JSON body on all endpoints except the probes, the metrics, pprof, the fault injection ones, the web UI and the Swagger UI
// @Tags Fault Injection
// @Produce json
// @Router /fault_injection/enable [post]
// @Success 202 {object} map[string]string
func (s *Server) enableFaultInjectionHandler(w http.ResponseWriter, r *http.Request) {
	faultInjection.Store(1)
	s.JSONResponseCode(w, r, map[string]string{"fault_injection": "enabled"}, http.StatusAccepted)
}

// DisableFaultInjection godoc
// @Summary Disable fault injection
// @Description restores normal responses
// @Tags Fault Injection
// @Produce json
// @Router /fault_injection/disable [post]
// @Success 202 {object} map[string]string
func (s *Server) disableFaultInjectionHandler(w http.ResponseWriter, r *http.Request) {
	faultInjection.Store(0)
	s.JSONResponseCode(w, r, map[string]string{"fault_injection": "disabled"}, http.StatusAccepted)
}

// FaultInjectionStatus godoc
// @Summary Get fault injection status
// @Tags Fault Injection
// @Produce json
// @Router /fault_injection/status [get]
// @Success 200 {object} map[string]string
func (s *Server) faultInjectionStatusHandler(w http.ResponseWriter, r *http.Request) {
	state := "disabled"
	if s.FaultInjectionEnabled() {
		state = "enabled"
	}
	s.JSONResponse(w, r, map[string]string{"fault_injection": state})
}
