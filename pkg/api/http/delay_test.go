// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/felixge/httpsnoop"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestWaitHandlersReturnOnDisconnect(t *testing.T) {
	srv := NewMockServer()
	srv.router.HandleFunc("/delay/{wait}", srv.delayHandler)
	srv.router.HandleFunc("/chunked/{wait}", srv.chunkedHandler)
	started := make(chan struct{}, 1)
	done := make(chan int, 1)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		done <- httpsnoop.CaptureMetrics(srv.router, w, r).Code
	}))
	defer ts.Close()

	for _, tc := range []struct {
		name, method, path string
		length, code       int
	}{
		{"delay partial body", "GET", "/delay/60", 100, http.StatusBadRequest},
		{"delay full body", "GET", "/delay/60", 1, statusClientClosedRequest},
		{"chunked partial body", "POST", "/chunked/60", 100, http.StatusBadRequest},
		{"chunked full body", "POST", "/chunked/60", 1, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, err := net.Dial("tcp", ts.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: podinfo\r\nContent-Length: %d\r\n\r\nx", tc.method, tc.path, tc.length); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(10 * time.Second):
				t.Fatal("handler not started")
			}
			if err := conn.Close(); err != nil {
				t.Fatal(err)
			}

			select {
			case code := <-done:
				if code != tc.code {
					t.Errorf("got status %d, want %d", code, tc.code)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("handler still waiting after the client disconnected")
			}
		})
	}
}

func TestDelayHandler(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "/delay/0", nil)
	if err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	srv := NewMockServer()

	srv.router.HandleFunc("/delay/{wait}", srv.delayHandler)
	srv.router.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v",
			status, http.StatusOK)
	}

	expected := ".*delay.*0.*"
	r := regexp.MustCompile(expected)
	if !r.MatchString(rr.Body.String()) {
		t.Fatalf("handler returned unexpected body:\ngot \n%v \nwant \n%s",
			rr.Body.String(), expected)
	}
}

func TestWaitHandlersOutlastServerTimeout(t *testing.T) {
	srv := NewMockServer()
	srv.config.HTTPServerTimeout = 250 * time.Millisecond
	srv.setupHandler()

	for _, proto := range []string{"HTTP/1.1", "HTTP/2.0"} {
		ts := httptest.NewUnstartedServer(srv.handler)
		ts.Config.ReadTimeout = srv.config.HTTPServerTimeout
		ts.Config.WriteTimeout = srv.config.HTTPServerTimeout
		ts.EnableHTTP2 = proto == "HTTP/2.0"
		ts.StartTLS()
		t.Cleanup(ts.Close)

		for _, tc := range []struct{ method, path, body string }{
			{http.MethodGet, "/delay/1", ""},
			{http.MethodGet, "/delay/1", "body"},
			{http.MethodGet, "/chunked/1", ""},
		} {
			t.Run(fmt.Sprintf("%s %s %q", proto, tc.path, tc.body), func(t *testing.T) {
				req, err := http.NewRequest(tc.method, ts.URL+tc.path, strings.NewReader(tc.body))
				if err != nil {
					t.Fatal(err)
				}
				resp, err := ts.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = resp.Body.Close() }()
				if resp.Proto != proto {
					t.Errorf("got %s, want %s", resp.Proto, proto)
				}
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"delay": 1`) {
					t.Errorf("got status %d and body %q, want 200 and the delay", resp.StatusCode, body)
				}
			})
		}
	}
}

func TestDelayHandlerCanceled(t *testing.T) {
	logs, observed := observer.New(zapcore.ErrorLevel)
	srv := NewMockServer()
	srv.logger = zap.New(logs)
	srv.router.HandleFunc("/delay/{wait}", srv.delayHandler)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	req := httptest.NewRequest(http.MethodGet, "/delay/60", nil).WithContext(ctx)
	rr := httptest.NewRecorder()

	start := time.Now()
	srv.router.ServeHTTP(rr, req)

	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("handler took %s after cancellation, want prompt return", elapsed)
	}
	if rr.Code != statusClientClosedRequest {
		t.Errorf("got status %d, want %d", rr.Code, statusClientClosedRequest)
	}
	if !strings.Contains(rr.Body.String(), "client closed request") {
		t.Errorf("got body %q, want client closed request", rr.Body.String())
	}
	if n := observed.Len(); n != 0 {
		t.Errorf("got %d errors for a canceled request: %v", n, observed.All())
	}
}

func TestRandomDelayMiddleware(t *testing.T) {
	m := NewRandomDelayMiddleware(0, 1, "ms")
	called := false
	handler := m.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))

	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if !called {
		t.Error("next handler was not called")
	}
	if rr.Code != http.StatusOK {
		t.Errorf("got status %d, want %d", rr.Code, http.StatusOK)
	}
}

func TestRandomDelayMiddleware_Milliseconds(t *testing.T) {
	m := NewRandomDelayMiddleware(0, 1, "ms")
	handler := m.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("got status %d, want %d", rr.Code, http.StatusOK)
	}
}

func TestRandomDelayMiddleware_FixedDelay(t *testing.T) {
	m := NewRandomDelayMiddleware(1, 1, "ms")
	handler := m.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req, _ := http.NewRequest(http.MethodGet, "/", nil)
	rr := httptest.NewRecorder()
	start := time.Now()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("got status %d, want %d", rr.Code, http.StatusOK)
	}
	if elapsed := time.Since(start); elapsed < time.Millisecond {
		t.Errorf("got delay %s, want at least 1ms", elapsed)
	}
}

func TestRandomErrorMiddleware(t *testing.T) {
	tests := []struct {
		name   string
		draws  []int
		want   int
		passed bool
	}{
		{name: "internal server error", draws: []int{0, 0}, want: http.StatusInternalServerError},
		{name: "bad request", draws: []int{0, 1}, want: http.StatusBadRequest},
		{name: "conflict", draws: []int{0, 2}, want: http.StatusConflict},
		{name: "passed through", draws: []int{1}, want: http.StatusAccepted, passed: true},
		{name: "passed through on the last draw", draws: []int{2}, want: http.StatusAccepted, passed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewRandomErrorMiddleware()
			draws := tt.draws
			m.intn = func(n int) int {
				if len(draws) == 0 {
					t.Fatal("unexpected draw")
				}
				if n != 3 {
					t.Errorf("draw out of %d, want 3", n)
				}
				d := draws[0]
				draws = draws[1:]
				return d
			}
			passed := false
			handler := m.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				passed = true
				w.WriteHeader(http.StatusAccepted)
			}))

			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))

			if rr.Code != tt.want {
				t.Errorf("got status %d, want %d", rr.Code, tt.want)
			}
			if !tt.passed {
				assertErrorMessage(t, rr, tt.want, "random error")
			}
			if passed != tt.passed {
				t.Errorf("next handler called: %v, want %v", passed, tt.passed)
			}
			if len(draws) != 0 {
				t.Errorf("%d draws left unused", len(draws))
			}
		})
	}
}

func TestRandomErrorMiddleware_DefaultSource(t *testing.T) {
	handler := NewRandomErrorMiddleware().Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/", nil))

	codes := []int{http.StatusAccepted, http.StatusInternalServerError, http.StatusBadRequest, http.StatusConflict}
	if !slices.Contains(codes, rr.Code) {
		t.Errorf("got status %d, want one of %v", rr.Code, codes)
	}
}

func TestDelayHandlerOutOfRange(t *testing.T) {
	srv := NewMockServer()
	srv.router.HandleFunc("/delay/{wait}", srv.delayHandler)
	srv.router.HandleFunc("/chunked/{wait}", srv.chunkedHandler)

	for _, path := range []string{"/delay/9223372037", "/chunked/9223372037", "/delay/-1", "/chunked/abc"} {
		t.Run(path, func(t *testing.T) {
			rr := httptest.NewRecorder()
			start := time.Now()
			srv.router.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))

			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Errorf("handler took %s, want an immediate answer", elapsed)
			}
			if rr.Code != http.StatusBadRequest {
				t.Errorf("got status %d, want %d", rr.Code, http.StatusBadRequest)
			}
			if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("got Content-Type %q, want JSON", ct)
			}
		})
	}
}

func TestDelayHandlerBodyLimit(t *testing.T) {
	srv := NewMockServer()
	srv.router.HandleFunc("/delay/{wait}", srv.delayHandler)

	for _, tc := range []struct {
		name string
		size int
		code int
	}{
		{"2 MiB body", 2 << 20, http.StatusOK},
		{"over the limit", maxRequestBodySize + 1, http.StatusRequestEntityTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/delay/0", bytes.NewReader(make([]byte, tc.size)))
			rr := httptest.NewRecorder()
			srv.router.ServeHTTP(rr, req)
			if rr.Code != tc.code {
				t.Errorf("got status %d, want %d", rr.Code, tc.code)
			}
		})
	}
}

func TestRandomDelayMiddleware_Canceled(t *testing.T) {
	m := NewRandomDelayMiddleware(60, 60, "s")
	called := false
	handler := m.Handler(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		called = true
	}))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	rr := httptest.NewRecorder()

	start := time.Now()
	handler.ServeHTTP(rr, req)

	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("middleware took %s after cancellation, want prompt return", elapsed)
	}
	if called {
		t.Error("next handler was called for a canceled request")
	}
	if rr.Code != statusClientClosedRequest {
		t.Errorf("got status %d, want %d", rr.Code, statusClientClosedRequest)
	}
}

// TestRandomDelayMiddleware_ClientGoneWithBody closes a real HTTP/1 connection
// after sending a body: the wait must end and the status seen by the outer
// middlewares must be 499.
func TestRandomDelayMiddleware_ClientGoneWithBody(t *testing.T) {
	m := NewRandomDelayMiddleware(60, 60, "s")
	codes := make(chan int, 1)
	called := false
	inner := m.Handler(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		called = true
	}))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		codes <- httpsnoop.CaptureMetrics(inner, w, r).Code
	}))
	defer server.Close()

	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "POST / HTTP/1.1\r\nHost: podinfo\r\nContent-Length: 5\r\n\r\nhello"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	_ = conn.Close()

	select {
	case code := <-codes:
		if code != statusClientClosedRequest {
			t.Errorf("got status %d, want %d", code, statusClientClosedRequest)
		}
		if called {
			t.Error("next handler was called after the client left")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("middleware kept waiting after the client closed the connection")
	}
}

func TestRandomDelayMiddleware_Body(t *testing.T) {
	m := NewRandomDelayMiddleware(0, 0, "ms")
	var got []byte
	handler := m.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("hello")))
	if rr.Code != http.StatusOK || string(got) != "hello" {
		t.Errorf("got status %d and body %q, want %d and %q", rr.Code, got, http.StatusOK, "hello")
	}

	called := false
	handler = m.Handler(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		called = true
	}))
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(make([]byte, maxRequestBodySize+1))))
	if rr.Code != http.StatusRequestEntityTooLarge || called {
		t.Errorf("got status %d and called %t, want %d and false", rr.Code, called, http.StatusRequestEntityTooLarge)
	}
}
