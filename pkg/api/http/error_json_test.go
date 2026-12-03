// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// assertErrorMessage fails unless rr is a JSON ErrorMessage response with the given status code and message.
func assertErrorMessage(t *testing.T, rr *httptest.ResponseRecorder, code int, msg string) {
	t.Helper()
	if rr.Code != code {
		t.Errorf("got status %d, want %d", rr.Code, code)
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("got Content-Type %q, want application/json; charset=utf-8", ct)
	}
	var got ErrorMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("body %q is not JSON: %v", rr.Body.String(), err)
	}
	if want := (ErrorMessage{Code: code, Message: msg}); got != want {
		t.Errorf("got body %+v, want %+v", got, want)
	}
}

func TestJSONResponse_MarshalFailure(t *testing.T) {
	srv := NewMockServer()
	req := httptest.NewRequest(http.MethodGet, "/", nil)

	rr := httptest.NewRecorder()
	srv.JSONResponse(rr, req, make(chan int))
	assertErrorMessage(t, rr, http.StatusInternalServerError, "JSON marshal failed")

	rr = httptest.NewRecorder()
	srv.JSONResponseCode(rr, req, make(chan int), http.StatusAccepted)
	assertErrorMessage(t, rr, http.StatusInternalServerError, "JSON marshal failed")
}

func TestRouter_NotFoundAndMethodNotAllowed(t *testing.T) {
	srv := NewMockServer()
	srv.registerHandlers()

	for _, tt := range []struct {
		method, path string
		code         int
		msg          string
	}{
		{http.MethodGet, "/no/such/path", http.StatusNotFound, "not found"},
		{http.MethodPost, "/version", http.StatusMethodNotAllowed, "method not allowed"},
	} {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			rr := httptest.NewRecorder()
			srv.router.ServeHTTP(rr, httptest.NewRequest(tt.method, tt.path, nil))
			assertErrorMessage(t, rr, tt.code, tt.msg)
		})
	}
}
