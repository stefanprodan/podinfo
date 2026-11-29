// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestFaultInjection_EnableDisable(t *testing.T) {
	defer faultInjection.Store(0)
	srv := NewMockServer()

	rr := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/fault_injection/enable", nil)
	http.HandlerFunc(srv.enableFaultInjectionHandler).ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("enable: got %d want %d", rr.Code, http.StatusAccepted)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("enable: Content-Type = %q, want application/json", ct)
	}
	if !strings.Contains(rr.Body.String(), `"enabled"`) {
		t.Errorf("enable: expected enabled in body, got: %s", rr.Body.String())
	}
	if faultInjection.Load() != 1 {
		t.Fatalf("faultInjection flag not set after enable")
	}

	rr = httptest.NewRecorder()
	req, _ = http.NewRequest(http.MethodPost, "/fault_injection/disable", nil)
	http.HandlerFunc(srv.disableFaultInjectionHandler).ServeHTTP(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("disable: got %d want %d", rr.Code, http.StatusAccepted)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("disable: Content-Type = %q, want application/json", ct)
	}
	if !strings.Contains(rr.Body.String(), `"disabled"`) {
		t.Errorf("disable: expected disabled in body, got: %s", rr.Body.String())
	}
	if faultInjection.Load() != 0 {
		t.Fatalf("faultInjection flag not cleared after disable")
	}
}

func TestFaultInjectionEnabled(t *testing.T) {
	defer faultInjection.Store(0)
	srv := NewMockServer()

	for _, tc := range []struct {
		handler http.HandlerFunc
		want    bool
	}{
		{srv.enableFaultInjectionHandler, true},
		{srv.disableFaultInjectionHandler, false},
	} {
		tc.handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil))
		if got := srv.FaultInjectionEnabled(); got != tc.want {
			t.Errorf("FaultInjectionEnabled() = %v, want %v", got, tc.want)
		}
	}
}

func TestFaultInjection_StatusHandler(t *testing.T) {
	defer faultInjection.Store(0)
	srv := NewMockServer()

	rr := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/fault_injection/status", nil)
	http.HandlerFunc(srv.faultInjectionStatusHandler).ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status: got %d want %d", rr.Code, http.StatusOK)
	}
	if !strings.Contains(rr.Body.String(), "disabled") {
		t.Errorf("expected disabled in body, got: %s", rr.Body.String())
	}

	faultInjection.Store(1)
	rr = httptest.NewRecorder()
	http.HandlerFunc(srv.faultInjectionStatusHandler).ServeHTTP(rr, req)
	if !strings.Contains(rr.Body.String(), "enabled") {
		t.Errorf("expected enabled in body, got: %s", rr.Body.String())
	}
}

func TestFaultInjectionMiddleware(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	h := faultInjectionMiddleware(ok)

	cases := []struct {
		name       string
		path       string
		injected   bool
		wantStatus int
	}{
		{"disabled passes through", "/", false, http.StatusOK},
		{"enabled returns 500 for app path", "/", true, http.StatusInternalServerError},
		{"enabled returns 500 for arbitrary path", "/api/info", true, http.StatusInternalServerError},
		{"enabled excludes healthz", "/healthz", true, http.StatusOK},
		{"enabled excludes readyz", "/readyz", true, http.StatusOK},
		{"enabled excludes metrics", "/metrics", true, http.StatusOK},
		{"enabled excludes debug pprof", "/debug/pprof/", true, http.StatusOK},
		{"enabled excludes fault_injection control", "/fault_injection/disable", true, http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.injected {
				faultInjection.Store(1)
			} else {
				faultInjection.Store(0)
			}
			defer faultInjection.Store(0)

			req, _ := http.NewRequest(http.MethodGet, tc.path, nil)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != tc.wantStatus {
				t.Fatalf("path %s: got %d want %d", tc.path, rr.Code, tc.wantStatus)
			}
		})
	}
}

func TestFaultInjectionMiddleware_Response(t *testing.T) {
	defer faultInjection.Store(0)
	faultInjection.Store(1)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	for name, h := range map[string]http.Handler{
		"function": faultInjectionMiddleware(next),
		"method":   NewMockServer().faultInjectionMiddleware(next),
	} {
		t.Run(name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/version", nil))

			if rr.Code != http.StatusInternalServerError {
				t.Errorf("got status %d, want %d", rr.Code, http.StatusInternalServerError)
			}
			if ct := rr.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
				t.Errorf("got Content-Type %q, want application/json; charset=utf-8", ct)
			}
			var body map[string]string
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
				t.Fatalf("body %q is not JSON: %v", rr.Body.String(), err)
			}
			if body["status"] != "fault injection enabled" {
				t.Errorf("got body %v, want status fault injection enabled", body)
			}
		})
	}
}

func TestFaultInjectionExcluded(t *testing.T) {
	cases := map[string]bool{
		"/":                        false,
		"/api/info":                false,
		"/healthz":                 true,
		"/readyz":                  true,
		"/readyz/enable":           true,
		"/readyz/disable":          true,
		"/readyzz":                 false,
		"/metrics":                 true,
		"/debug/pprof/":            true,
		"/fault_injection/enable":  true,
		"/fault_injection/disable": true,
		"/fault_injection/status":  true,
		"/healthzz":                false,
		"/ui/podinfo.js":           true,
		"/ui/favicon.png":          true,
		"/uix":                     false,
		"/swagger":                 true,
		"/swagger/":                true,
		"/swagger/index.html":      true,
		"/swagger.json":            true,
		"/swaggerx":                false,
	}
	for p, want := range cases {
		if got := faultInjectionExcluded(p); got != want {
			t.Errorf("faultInjectionExcluded(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestExemptFaultExcluded(t *testing.T) {
	cases := []struct {
		prefix  string
		path    string
		browser bool
		faulted bool
	}{
		{"/", "/", false, true},
		{"/", "/", true, false},
		{"/", "/ui/podinfo.js", false, false},
		{"/", "/swagger/", true, false},
		{"/", "/api/info", true, true},
		{"/", "/api/echo", true, true},
		{"/", "/healthz", false, false},
		{"/", "/readyz", false, false},
		{"/", "/metrics", false, false},
		{"/", "/debug/pprof/", false, false},
		{"/", "/fault_injection/disable", false, false},
		{"/foo", "/foo", false, true},
		{"/foo", "/foo/api/info", false, true},
		{"/foo", "/foo/healthz", false, false},
		{"/foo", "/foo/readyz", false, false},
		{"/foo", "/foo/metrics", false, false},
		{"/foo", "/foo/fault_injection/status", false, false},
		{"/foo", "/foo", true, false},
		{"/foo", "/foo/", true, false},
		{"/foo", "/foo/", false, true},
		{"/foo", "/foo/ui/traffic.js", false, false},
		{"/foo", "/foo/api/info", true, true},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s %s browser=%v", tc.prefix, tc.path, tc.browser), func(t *testing.T) {
			srv := NewMockServer()
			srv.config.Prefix = tc.prefix
			m := NewRandomErrorMiddleware()
			m.intn = func(int) int { return 0 }
			h := srv.exemptFaultExcluded(m.Handler)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusAccepted)
			}))

			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.browser {
				req.Header.Set("User-Agent", "Mozilla/5.0")
			}
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)

			want := http.StatusAccepted
			if tc.faulted {
				want = http.StatusInternalServerError
			}
			if rr.Code != want {
				t.Errorf("got status %d, want %d", rr.Code, want)
			}
		})
	}
}

func TestRegisterMiddlewares_RandomDelayExempt(t *testing.T) {
	srv := NewMockServer()
	srv.config.RandomDelay = true
	srv.config.RandomDelayMin = 1
	srv.config.RandomDelayMax = 1
	srv.config.RandomDelayUnit = "s"
	srv.registerHandlers()
	srv.registerMiddlewares()

	for _, tc := range []struct {
		path    string
		browser bool
		want    time.Duration
	}{
		{"/version", false, time.Second},
		{"/healthz", false, 0},
		{"/readyz", false, 0},
		{"/metrics", false, 0},
		{"/ui/podinfo.js", false, 0},
		{"/api/info", true, time.Second},
		{"/", false, time.Second},
		{"/", true, 0},
	} {
		t.Run(fmt.Sprintf("%s browser=%v", tc.path, tc.browser), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, tc.path, nil)
				if tc.browser {
					req.Header.Set("User-Agent", "Mozilla/5.0")
				}
				start := time.Now()
				srv.router.ServeHTTP(httptest.NewRecorder(), req)
				if elapsed := time.Since(start); elapsed != tc.want {
					t.Errorf("got delay %v, want %v", elapsed, tc.want)
				}
			})
		})
	}
}

func TestRegisterMiddlewares_FaultInjectionExempt(t *testing.T) {
	defer faultInjection.Store(0)
	faultInjection.Store(1)
	srv := NewMockServer()
	srv.registerHandlers()
	srv.registerMiddlewares()

	for _, tc := range []struct {
		path       string
		userAgents []string
		wantStatus int
		wantHTML   bool
	}{
		{"/", []string{"Mozilla/5.0"}, http.StatusOK, true},
		{"/", []string{"curl/8.0"}, http.StatusInternalServerError, false},
		{"/", nil, http.StatusInternalServerError, false},
		{"/", []string{"curl/8.0", "Mozilla/5.0"}, http.StatusOK, true},
		{"/swagger.json", nil, http.StatusOK, false},
		{"/ui/podinfo.css", nil, http.StatusOK, false},
		{"/api/info", []string{"Mozilla/5.0"}, http.StatusInternalServerError, false},
	} {
		t.Run(fmt.Sprintf("%s %v", tc.path, tc.userAgents), func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			for _, ua := range tc.userAgents {
				req.Header.Add("User-Agent", ua)
			}
			rr := httptest.NewRecorder()
			srv.router.ServeHTTP(rr, req)
			if rr.Code != tc.wantStatus {
				t.Errorf("got status %d, want %d", rr.Code, tc.wantStatus)
			}
			if html := strings.HasPrefix(rr.Header().Get("Content-Type"), "text/html"); html != tc.wantHTML {
				t.Errorf("got Content-Type %q, want HTML %v", rr.Header().Get("Content-Type"), tc.wantHTML)
			}
		})
	}
}
