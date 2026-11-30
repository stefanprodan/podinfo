// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEnvHandler(t *testing.T) {
	t.Setenv("PODINFO_CACHE_PASSWORD", "s3cret-value")
	srv := NewMockServer()
	req, _ := http.NewRequest(http.MethodGet, "/env", nil)
	rr := httptest.NewRecorder()
	http.HandlerFunc(srv.envHandler).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("got status %d, want %d", rr.Code, http.StatusOK)
	}
	if rr.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want application/json", rr.Header().Get("Content-Type"))
	}
	body := rr.Body.String()
	if !strings.Contains(body, "PODINFO_CACHE_PASSWORD=[REDACTED]") {
		t.Errorf("body does not contain redacted PODINFO_CACHE_PASSWORD:\n%s", body)
	}
	if strings.Contains(body, "s3cret-value") {
		t.Error("body leaks PODINFO_CACHE_PASSWORD value")
	}
}
