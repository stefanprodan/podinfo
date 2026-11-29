// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestUptimeHandler(t *testing.T) {
	srv := NewMockServer()
	srv.startedAt = time.Now().Add(-90 * time.Second)

	req := httptest.NewRequest(http.MethodGet, "/uptime", nil)
	rr := httptest.NewRecorder()
	http.HandlerFunc(srv.uptimeHandler).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("handler returned wrong status code: got %v want %v", rr.Code, http.StatusOK)
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("handler returned wrong content type: got %q", ct)
	}

	var got UptimeResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decoding %q: %v", rr.Body.String(), err)
	}
	if !got.StartedAt.Equal(srv.startedAt) {
		t.Errorf("started_at: got %v want %v", got.StartedAt, srv.startedAt)
	}
	if got.Seconds < 90 || got.Seconds > 95 {
		t.Errorf("seconds: got %d want about 90", got.Seconds)
	}
	if d, err := time.ParseDuration(got.Uptime); err != nil || d < 90*time.Second {
		t.Errorf("uptime: got %q want a duration of at least 1m30s", got.Uptime)
	}
}

func TestUptimeRoute(t *testing.T) {
	srv := NewMockServer()
	srv.registerHandlers()

	req := httptest.NewRequest(http.MethodPost, "/uptime", nil)
	rr := httptest.NewRecorder()
	srv.router.ServeHTTP(rr, req)
	if rr.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /uptime: got %v want %v", rr.Code, http.StatusMethodNotAllowed)
	}
}
