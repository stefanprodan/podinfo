// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/gorilla/websocket"
)

func TestServerTimingMiddleware(t *testing.T) {
	defer faultInjection.Store(0)
	format := regexp.MustCompile(`^app;dur=\d+\.\d$`)

	for _, tc := range []struct {
		prefix  string
		method  string
		path    string
		browser bool
		fault   bool
		code    int
		timed   bool
	}{
		{"/", http.MethodGet, "/api/info", false, false, http.StatusOK, true},
		{"/", http.MethodGet, "/api/info", true, false, http.StatusOK, true},
		{"/", http.MethodPost, "/api/echo", true, false, http.StatusAccepted, true},
		{"/", http.MethodHead, "/.well-known/jwks.json", false, false, http.StatusOK, true},
		{"/", http.MethodGet, "/token/validate", false, false, http.StatusUnauthorized, true},
		{"/", http.MethodGet, "/status/503", false, false, http.StatusServiceUnavailable, true},
		{"/", http.MethodGet, "/api/info", false, true, http.StatusInternalServerError, true},
		{"/", http.MethodGet, "/chunked/0", false, false, http.StatusOK, true},
		{"/", http.MethodGet, "/", false, false, http.StatusOK, true},
		{"/", http.MethodGet, "/", true, false, http.StatusOK, false},
		{"/", http.MethodGet, "/healthz", false, false, http.StatusServiceUnavailable, false},
		{"/", http.MethodGet, "/readyz", false, false, http.StatusServiceUnavailable, false},
		{"/", http.MethodPost, "/readyz/enable", false, false, http.StatusAccepted, false},
		{"/", http.MethodGet, "/metrics", false, false, http.StatusOK, false},
		{"/", http.MethodGet, "/fault_injection/status", false, true, http.StatusOK, false},
		{"/", http.MethodGet, "/ui/podinfo.css", false, false, http.StatusOK, false},
		{"/", http.MethodGet, "/swagger.json", false, false, http.StatusOK, false},
		{"/", http.MethodGet, "/swagger/", false, false, http.StatusOK, false},
		{"/", http.MethodGet, "/ws/echo", false, false, http.StatusBadRequest, false},
		{"/foo", http.MethodGet, "/foo/api/info", false, false, http.StatusOK, true},
		{"/foo", http.MethodGet, "/foo/api/info", false, true, http.StatusInternalServerError, true},
		{"/foo", http.MethodGet, "/foo", false, false, http.StatusOK, true},
		{"/foo", http.MethodGet, "/foo", true, false, http.StatusOK, false},
		{"/foo", http.MethodGet, "/foo/healthz", false, false, http.StatusServiceUnavailable, false},
		{"/foo", http.MethodGet, "/foo/metrics", false, false, http.StatusOK, false},
		{"/foo", http.MethodGet, "/foo/ui/podinfo.css", false, false, http.StatusOK, false},
		{"/foo", http.MethodGet, "/foo/swagger.json", false, false, http.StatusOK, false},
		{"/foo", http.MethodGet, "/foo/ws/echo", false, false, http.StatusBadRequest, false},
	} {
		t.Run(fmt.Sprintf("%s %s %s browser=%v fault=%v", tc.prefix, tc.method, tc.path, tc.browser, tc.fault), func(t *testing.T) {
			faultInjection.Store(0)
			if tc.fault {
				faultInjection.Store(1)
			}
			srv := newInstrumentedServer(tc.prefix)

			req := httptest.NewRequest(tc.method, tc.path, nil)
			if tc.browser {
				req.Header.Set("User-Agent", "Mozilla/5.0")
			}
			rr := httptest.NewRecorder()
			srv.handler.ServeHTTP(rr, req)

			if rr.Code != tc.code {
				t.Errorf("got status %d, want %d", rr.Code, tc.code)
			}
			got := rr.Result().Header.Values(serverTimingHeader)
			switch {
			case !tc.timed && len(got) > 0:
				t.Errorf("got Server-Timing %q, want none", got)
			case tc.timed && (len(got) != 1 || !format.MatchString(got[0])):
				t.Errorf("got Server-Timing %q, want one app;dur=<ms>", got)
			}
		})
	}
}

func TestServerTimingMiddleware_Duration(t *testing.T) {
	defer faultInjection.Store(0)
	srv := NewMockServer()
	srv.config.RandomDelay = true
	srv.config.RandomDelayMin = 1
	srv.config.RandomDelayMax = 1
	srv.config.RandomDelayUnit = "s"
	srv.registerHandlers()
	srv.registerMiddlewares()

	for _, tc := range []struct {
		name  string
		path  string
		fault bool
		want  string
	}{
		{"random delay", "/api/info", false, "app;dur=1000.0"},
		{"delay handler", "/delay/2", false, "app;dur=3000.0"},
		{"fault before the delay", "/api/info", true, "app;dur=0.0"},
		{"headers before the body", "/chunked/5", false, "app;dur=1000.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				faultInjection.Store(0)
				if tc.fault {
					faultInjection.Store(1)
				}
				rr := httptest.NewRecorder()
				srv.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, tc.path, nil))
				if got := rr.Result().Header.Get(serverTimingHeader); got != tc.want {
					t.Errorf("got Server-Timing %q, want %q", got, tc.want)
				}
			})
		})
	}
}

func TestServerTimingMiddleware_Hijack(t *testing.T) {
	srv := NewMockServer()
	server := httptest.NewServer(srv.serverTimingMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("hijack failed: %v", err)
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n"))
	})))
	defer server.Close()

	resp, err := server.Client().Get(server.URL + "/api/info")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("got status %d, want %d", resp.StatusCode, http.StatusNoContent)
	}
}

func TestServerTimingMiddleware_WebSocket(t *testing.T) {
	srv := newInstrumentedServer("/")
	server := httptest.NewServer(srv.handler)
	defer server.Close()

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/ws/echo"
	ws, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("websocket dial failed: %v", err)
	}
	defer resp.Body.Close()
	defer ws.Close()

	if got := resp.Header.Values(serverTimingHeader); len(got) > 0 {
		t.Errorf("got Server-Timing %q, want none", got)
	}
	if err := ws.WriteMessage(websocket.TextMessage, []byte("hello")); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	if _, _, err := ws.ReadMessage(); err != nil {
		t.Fatalf("read failed: %v", err)
	}
}
