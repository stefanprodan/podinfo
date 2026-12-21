// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/mux"

	"github.com/stefanprodan/podinfo/v7/pkg/store"
	"github.com/stefanprodan/podinfo/v7/pkg/telemetry"
)

func TestStoreReadHandler_ContentType(t *testing.T) {
	dataDir := t.TempDir()
	srv := NewMockServer()
	srv.store = store.New(dataDir, telemetry.Tracer())

	writeReq, err := http.NewRequest(http.MethodPost, "/store", strings.NewReader("<html><script>alert(1)</script></html>"))
	if err != nil {
		t.Fatal(err)
	}
	writeRR := httptest.NewRecorder()
	http.HandlerFunc(srv.storeWriteHandler).ServeHTTP(writeRR, writeReq)

	if writeRR.Code != http.StatusAccepted {
		t.Fatalf("store write returned status %d, want %d", writeRR.Code, http.StatusAccepted)
	}

	hash := store.Hash([]byte("<html><script>alert(1)</script></html>"))
	readReq, err := http.NewRequest(http.MethodGet, "/store/"+hash, nil)
	if err != nil {
		t.Fatal(err)
	}
	readReq = mux.SetURLVars(readReq, map[string]string{"hash": hash})

	readRR := httptest.NewRecorder()
	http.HandlerFunc(srv.storeReadHandler).ServeHTTP(readRR, readReq)

	if readRR.Code != http.StatusOK {
		t.Fatalf("store read returned status %d, want %d", readRR.Code, http.StatusOK)
	}

	expectedHeaders := map[string]string{
		"Content-Type":            "application/octet-stream",
		"X-Content-Type-Options":  "nosniff",
		"Content-Security-Policy": "default-src 'none'",
	}
	for header, want := range expectedHeaders {
		if got := readRR.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
}

func TestStoreReadHandler_PathTraversal(t *testing.T) {
	srv := NewMockServer()
	srv.store = store.New(t.TempDir(), telemetry.Tracer())

	traversalPaths := []string{
		"../../../../etc/passwd",
		"../../../etc/shadow",
		"..%2f..%2f..%2fetc%2fpasswd",
		"abc123",
		"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzg", // 40 chars but not hex
	}

	for _, tp := range traversalPaths {
		req, err := http.NewRequest(http.MethodGet, "/store/"+tp, nil)
		if err != nil {
			t.Fatal(err)
		}
		req = mux.SetURLVars(req, map[string]string{"hash": tp})

		rr := httptest.NewRecorder()
		http.HandlerFunc(srv.storeReadHandler).ServeHTTP(rr, req)

		if !strings.Contains(rr.Body.String(), "invalid hash") {
			t.Errorf("path %q: expected 'invalid hash' error, got %q", tp, rr.Body.String())
		}
	}
}

func TestStoreWriteHandler(t *testing.T) {
	srv := NewMockServer()
	srv.store = store.New(t.TempDir(), telemetry.Tracer())

	payload := "hello world"
	req, _ := http.NewRequest(http.MethodPost, "/store", strings.NewReader(payload))
	rr := httptest.NewRecorder()
	http.HandlerFunc(srv.storeWriteHandler).ServeHTTP(rr, req)

	if rr.Code != http.StatusAccepted {
		t.Fatalf("got status %d, want %d", rr.Code, http.StatusAccepted)
	}

	var result map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result["hash"] != store.Hash([]byte(payload)) {
		t.Errorf("hash = %q, want %q", result["hash"], store.Hash([]byte(payload)))
	}
}

func TestStoreWriteHandler_InvalidPath(t *testing.T) {
	srv := NewMockServer()
	srv.store = store.New("/nonexistent/path/that/does/not/exist", telemetry.Tracer())

	req, _ := http.NewRequest(http.MethodPost, "/store", strings.NewReader("data"))
	rr := httptest.NewRecorder()
	http.HandlerFunc(srv.storeWriteHandler).ServeHTTP(rr, req)

	if !strings.Contains(rr.Body.String(), "writing file failed") {
		t.Errorf("expected write error, got: %s", rr.Body.String())
	}
}

func TestStoreReadHandler_NotFound(t *testing.T) {
	srv := NewMockServer()
	srv.store = store.New(t.TempDir(), telemetry.Tracer())
	srv.router.HandleFunc("/store/{hash}", srv.storeReadHandler)

	req, _ := http.NewRequest(http.MethodGet, "/store/aabbccddee11223344556677889900aabbccddee", nil)
	rr := httptest.NewRecorder()
	srv.router.ServeHTTP(rr, req)

	if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "file not found") {
		t.Errorf("got %d %s, want %d with file not found", rr.Code, rr.Body.String(), http.StatusNotFound)
	}
}

func TestStoreReadHandler_ReadError(t *testing.T) {
	dataDir := t.TempDir()
	hash := strings.Repeat("b", 40)
	if err := os.Mkdir(filepath.Join(dataDir, hash), 0o750); err != nil {
		t.Fatal(err)
	}
	srv := NewMockServer()
	srv.store = store.New(dataDir, telemetry.Tracer())
	srv.router.HandleFunc("/store/{hash}", srv.storeReadHandler)

	rr := httptest.NewRecorder()
	srv.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/store/"+hash, nil))

	if rr.Code != http.StatusInternalServerError || !strings.Contains(rr.Body.String(), "reading file failed") {
		t.Errorf("got %d %s, want %d with reading file failed", rr.Code, rr.Body.String(), http.StatusInternalServerError)
	}
}
