// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestHealthzHandler(t *testing.T) {
	atomic.StoreInt32(&healthy, 0)

	req, err := http.NewRequest(http.MethodGet, "/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	srv := NewMockServer()
	handler := http.HandlerFunc(srv.healthzHandler)

	handler.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusServiceUnavailable {
		t.Errorf("handler returned wrong status code: got %v want %v",
			status, http.StatusServiceUnavailable)
	}
	assertErrorMessage(t, rr, http.StatusServiceUnavailable, "unhealthy")
}

func TestReadyzHandler(t *testing.T) {
	atomic.StoreInt32(&ready, 0)

	req, err := http.NewRequest(http.MethodGet, "/readyz", nil)
	if err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	srv := NewMockServer()
	handler := http.HandlerFunc(srv.readyzHandler)

	handler.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusServiceUnavailable {
		t.Errorf("handler returned wrong status code: got %v want %v",
			status, http.StatusServiceUnavailable)
	}
	assertErrorMessage(t, rr, http.StatusServiceUnavailable, "not ready")
}

func TestHealthzHandler_Healthy(t *testing.T) {
	srv := NewMockServer()
	atomic.StoreInt32(&healthy, 1)
	defer atomic.StoreInt32(&healthy, 0)

	req, _ := http.NewRequest(http.MethodGet, "/healthz", nil)
	rr := httptest.NewRecorder()
	http.HandlerFunc(srv.healthzHandler).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("got status %d, want %d", rr.Code, http.StatusOK)
	}
	if !strings.Contains(rr.Body.String(), "OK") {
		t.Errorf("expected OK in body, got: %s", rr.Body.String())
	}
}

func TestReadyzHandler_Ready(t *testing.T) {
	srv := NewMockServer()
	atomic.StoreInt32(&ready, 1)
	defer atomic.StoreInt32(&ready, 0)

	req, _ := http.NewRequest(http.MethodGet, "/readyz", nil)
	rr := httptest.NewRecorder()
	http.HandlerFunc(srv.readyzHandler).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("got status %d, want %d", rr.Code, http.StatusOK)
	}
}

func TestEnableReadyHandler(t *testing.T) {
	srv := NewMockServer()
	atomic.StoreInt32(&ready, 0)

	req, _ := http.NewRequest(http.MethodPost, "/readyz/enable", nil)
	rr := httptest.NewRecorder()
	http.HandlerFunc(srv.enableReadyHandler).ServeHTTP(rr, req)

	if rr.Code != http.StatusAccepted {
		t.Fatalf("got status %d, want %d", rr.Code, http.StatusAccepted)
	}
	if atomic.LoadInt32(&ready) != 1 {
		t.Error("ready flag not set to 1")
	}
	atomic.StoreInt32(&ready, 0)
}

func TestDisableReadyHandler(t *testing.T) {
	srv := NewMockServer()
	atomic.StoreInt32(&ready, 1)

	req, _ := http.NewRequest(http.MethodPost, "/readyz/disable", nil)
	rr := httptest.NewRecorder()
	http.HandlerFunc(srv.disableReadyHandler).ServeHTTP(rr, req)

	if rr.Code != http.StatusAccepted {
		t.Fatalf("got status %d, want %d", rr.Code, http.StatusAccepted)
	}
	if atomic.LoadInt32(&ready) != 0 {
		t.Error("ready flag not set to 0")
	}
}

func TestMetricsServerProbes(t *testing.T) {
	handler := NewMockServer().metricsServer().Handler
	t.Cleanup(func() {
		atomic.StoreInt32(&healthy, 0)
		atomic.StoreInt32(&ready, 0)
	})

	for _, tc := range []struct {
		path  string
		state *int32
	}{
		{"/healthz", &healthy},
		{"/readyz", &ready},
	} {
		for state, want := range map[int32]int{0: http.StatusServiceUnavailable, 1: http.StatusOK} {
			atomic.StoreInt32(&healthy, 1-state)
			atomic.StoreInt32(&ready, 1-state)
			atomic.StoreInt32(tc.state, state)

			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if rr.Code != want {
				t.Errorf("%s with state %d: got status %d, want %d", tc.path, state, rr.Code, want)
			}
			if want == http.StatusOK && !strings.Contains(rr.Body.String(), `"status": "OK"`) {
				t.Errorf("%s: got body %q, want the OK status", tc.path, rr.Body.String())
			}
		}
	}

	for path, want := range map[string]int{
		"/healthz":                 http.StatusMethodNotAllowed,
		"/readyz":                  http.StatusMethodNotAllowed,
		"/readyz/enable":           http.StatusNotFound,
		"/readyz/disable":          http.StatusNotFound,
		"/fault_injection/enable":  http.StatusNotFound,
		"/fault_injection/disable": http.StatusNotFound,
		"/fault_injection/status":  http.StatusNotFound,
	} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, path, nil))
		if rr.Code != want {
			t.Errorf("POST %s: got status %d, want %d", path, rr.Code, want)
		}
	}
}

func TestReadyListener(t *testing.T) {
	t.Cleanup(func() { atomic.StoreInt32(&ready, 0) })
	var got []bool
	srv := NewMockServer()
	srv.SetReadyListener(func(ready bool) { got = append(got, ready) })

	srv.disableReadyHandler(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil))
	srv.enableReadyHandler(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil))
	if want := []bool{false, true}; !slices.Equal(got, want) {
		t.Errorf("got states %v, want %v", got, want)
	}
}

func TestReadyStaysOffAfterStop(t *testing.T) {
	t.Cleanup(func() { atomic.StoreInt32(&ready, 0) })
	calls := 0
	srv := NewMockServer()
	srv.SetReadyListener(func(bool) { calls++ })
	srv.readiness.start()
	if atomic.LoadInt32(&ready) != 1 {
		t.Fatal("not ready after start")
	}

	srv.Stop()
	srv.enableReadyHandler(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil))
	if atomic.LoadInt32(&ready) != 0 || calls != 0 {
		t.Errorf("got ready %d and %d listener calls after the shutdown started, want 0", atomic.LoadInt32(&ready), calls)
	}
}
