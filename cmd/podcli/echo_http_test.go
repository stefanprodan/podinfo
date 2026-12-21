// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	podinfo "github.com/stefanprodan/podinfo/v7/pkg/api/http"
)

func newTestHTTPSender(t *testing.T, address string, opts *echoOptions) *httpSender {
	t.Helper()
	sender, err := newHTTPSender(address, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sender.close)
	return sender
}

func sendOnce(t *testing.T, sender echoSender) (string, []backendFailure, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	return sender.send(ctx)
}

// eventually calls send until it succeeds, for at most five seconds.
func eventually(t *testing.T, sender echoSender) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, _, err := sendOnce(t, sender)
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("got %s %v, want traffic to resume", code, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHTTPSenderStatus(t *testing.T) {
	t.Parallel()
	var followed atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/echo", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	mux.HandleFunc("/backend", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/followed", http.StatusFound)
	})
	mux.HandleFunc("/followed", func(_ http.ResponseWriter, _ *http.Request) { followed.Store(true) })
	mux.HandleFunc("/fail", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	for _, tt := range []struct {
		path string
		code string
		ok   bool
	}{
		{"/echo", "202", true},
		{"/backend", "200", true},
		{"/redirect", "302", false},
		{"/fail", "500", false},
	} {
		t.Run(tt.code, func(t *testing.T) {
			code, _, err := sendOnce(t, newTestHTTPSender(t, srv.URL+tt.path, testEchoOptions()))
			if code != tt.code || (err == nil) != tt.ok {
				t.Errorf("got %s %v, want %s and success %v", code, err, tt.code, tt.ok)
			}
		})
	}
	if followed.Load() {
		t.Error("redirect followed")
	}
}

func TestHTTPSenderTimeout(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mux.HandleFunc("/headers", func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})
	mux.HandleFunc("/body", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	reset := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"backends": [`)
		rc := http.NewResponseController(w)
		_ = rc.Flush()
		if conn, _, err := rc.Hijack(); err == nil {
			_ = conn.Close()
		}
	}
	mux.HandleFunc("/reset", reset)
	mux.HandleFunc("/echo-body", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Hostname", "frontend")
		_, _ = io.WriteString(w, `{"backends": [`)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	mux.HandleFunc("/echo-reset", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Hostname", "frontend")
		reset(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	for _, tt := range []struct {
		path string
		code string
	}{
		{"/headers", "timeout"},
		{"/body", "timeout"},
		{"/reset", "error"},
		{"/echo-body", "timeout"},
		{"/echo-reset", "error"},
	} {
		t.Run(tt.path[1:], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			if code, _, err := newTestHTTPSender(t, srv.URL+tt.path, testEchoOptions()).send(ctx); code != tt.code || err == nil {
				t.Errorf("got %s %v, want %s", code, err, tt.code)
			}
		})
	}
}

func TestHTTPSenderTLS(t *testing.T) {
	t.Parallel()
	var proto atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto.Store(int64(r.ProtoMajor))
		w.WriteHeader(http.StatusAccepted)
	}))
	srv.EnableHTTP2 = true
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)

	opts := testEchoOptions()
	if code, _, err := sendOnce(t, newTestHTTPSender(t, srv.URL, opts)); code != "error" || err == nil {
		t.Errorf("got %s %v for an untrusted certificate, want error", code, err)
	}
	opts.skipVerify = true
	if code, _, err := sendOnce(t, newTestHTTPSender(t, "HTTPS"+strings.TrimPrefix(srv.URL, "https"), opts)); err != nil {
		t.Fatalf("got %s %v with --insecure-skip-verify, want 202", code, err)
	}
	if p := proto.Load(); p != 2 {
		t.Errorf("got HTTP/%d, want HTTP/2", p)
	}
}

func TestHTTPSenderRequest(t *testing.T) {
	t.Parallel()
	var (
		mu  sync.Mutex
		req *http.Request
		got string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		req, got = r.Clone(r.Context()), string(b)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(srv.Close)

	opts := testEchoOptions()
	opts.body = "test-body"
	if _, _, err := sendOnce(t, newTestHTTPSender(t, srv.Listener.Addr().String(), opts)); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if req.Method != http.MethodPost || got != "test-body" || req.Header.Get("Content-Type") != "text/plain" {
		t.Errorf("got %s %q with Content-Type %q, want POST test-body as text/plain", req.Method, got, req.Header.Get("Content-Type"))
	}
	mu.Unlock()

	opts.headers = []string{"X-Test=a,b=c", "Host=podinfo.test", "Content-Type=application/json"}
	if _, _, err := sendOnce(t, newTestHTTPSender(t, srv.URL, opts)); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if v := req.Header.Values("X-Test"); len(v) != 1 || v[0] != "a,b=c" {
		t.Errorf("got X-Test %q, want [a,b=c]", v)
	}
	if req.Host != "podinfo.test" {
		t.Errorf("got Host %q, want podinfo.test", req.Host)
	}
	if ct := req.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("got Content-Type %q, want application/json", ct)
	}
}

func TestHTTPSenderReconnect(t *testing.T) {
	t.Parallel()
	var opened, closed atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "podinfo")
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			opened.Add(1)
		case http.StateClosed:
			closed.Add(1)
		default:
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	sender := newTestHTTPSender(t, srv.URL, testEchoOptions())
	for range 3 {
		if _, _, err := sendOnce(t, sender); err != nil {
			t.Fatal(err)
		}
	}
	if n := opened.Load(); n != 1 {
		t.Errorf("got %d connections without reconnect, want 1", n)
	}

	for range 3 {
		if err := sender.reconnect(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, _, err := sendOnce(t, sender); err != nil {
			t.Fatal(err)
		}
	}
	if n := opened.Load(); n != 4 {
		t.Errorf("got %d connections after 3 reconnects, want 4", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for closed.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("got %d connections closed after 3 reconnects, want 3", closed.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHTTPSenderConnections(t *testing.T) {
	t.Parallel()
	var opened atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	opts := testEchoOptions()
	opts.connections = 3
	sender := newTestHTTPSender(t, srv.URL, opts)
	for range 6 {
		if _, _, err := sendOnce(t, sender); err != nil {
			t.Fatal(err)
		}
	}
	if n := opened.Load(); n != 3 {
		t.Errorf("got %d connections for sequential requests over 3 clients, want 3", n)
	}
}

// TestHTTPSenderServerRestart is not parallel, so that no other test can
// listen on the address while the server is stopped.
func TestHTTPSenderServerRestart(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	srv := httptest.NewServer(handler)
	addr := srv.Listener.Addr().String()
	sender := newTestHTTPSender(t, srv.URL, testEchoOptions())
	if _, _, err := sendOnce(t, sender); err != nil {
		t.Fatal(err)
	}

	srv.Close()
	if code, _, err := sendOnce(t, sender); code != "error" || err == nil {
		t.Errorf("got %s %v with the server stopped, want error", code, err)
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	srv = httptest.NewUnstartedServer(handler)
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	eventually(t, sender)
}

// testEchoTree is a podinfo echo response with a failed backend call two
// levels down.
const testEchoTree = `{
  "hostname": "frontend",
  "body": "podinfo",
  "backends": [
    {
      "url": "http://orders:9898/echo",
      "status": 200,
      "duration": "0.002134s",
      "hostname": "orders",
      "backends": [
        {
          "url": "http://payments:9898/echo",
          "duration": "0.001207s",
          "error": "connection refused"
        }
      ]
    },
    {
      "url": "http://catalog:9898/echo",
      "status": 202,
      "duration": "0.000712s",
      "hostname": "catalog"
    }
  ]
}`

func TestHTTPSenderBackendFailures(t *testing.T) {
	t.Parallel()
	respond := func(contentType, hostname, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			if hostname != "" {
				w.Header().Set("X-Hostname", hostname)
			}
			_, _ = io.WriteString(w, body)
		}
	}
	tooLarge := `{"body": "` + strings.Repeat("a", maxDrainedBody) + `", "backends": [{"url": "http://payments:9898/echo", "error": "connection refused"}]}`
	mux := http.NewServeMux()
	mux.HandleFunc("/tree", respond("application/json; charset=utf-8", "frontend", testEchoTree))
	mux.HandleFunc("/no-hostname", respond("application/json", "", testEchoTree))
	mux.HandleFunc("/text", respond("text/plain", "frontend", testEchoTree))
	mux.HandleFunc("/invalid", respond("application/json", "frontend", `{"backends": [{"url": `))
	mux.HandleFunc("/too-large", respond("application/json", "frontend", tooLarge))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	for _, tt := range []struct {
		path string
		want []backendFailure
	}{
		{"/tree", []backendFailure{{url: "http://payments:9898/echo", err: "connection refused"}}},
		{"/no-hostname", nil},
		{"/text", nil},
		{"/invalid", nil},
		{"/too-large", nil},
	} {
		t.Run(tt.path[1:], func(t *testing.T) {
			code, failures, err := sendOnce(t, newTestHTTPSender(t, srv.URL+tt.path, testEchoOptions()))
			if code != "200" || err != nil || !slices.Equal(failures, tt.want) {
				t.Errorf("got %s %v %v, want 200 and failures %v", code, failures, err, tt.want)
			}
		})
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "TLS handshake timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }

func TestTransportErrorCode(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("read body: %w", context.DeadlineExceeded), "timeout"},
		{&url.Error{Op: "Post", URL: "https://podinfo", Err: timeoutError{}}, "timeout"},
		{&url.Error{Op: "Post", URL: "http://podinfo", Err: io.ErrUnexpectedEOF}, "error"},
		{errors.New("connection refused"), "error"},
	} {
		if got := transportErrorCode(tt.err); got != tt.want {
			t.Errorf("got %s for %v, want %s", got, tt.err, tt.want)
		}
	}
}

func TestRunEchoHTTP(t *testing.T) {
	logs := observeLogs(t)
	var opened atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)

	opts := testEchoOptions()
	opts.rate = 100
	opts.reconnectInterval = 100 * time.Millisecond
	sender, err := newHTTPSender(srv.URL, opts)
	if err != nil {
		t.Fatal(err)
	}

	runEchoFor(t, 300*time.Millisecond, opts, sender)

	stats := totalStats(t, logs)
	if ok, _ := stats["ok"].(int64); ok < 10 || ok > 31 || stats["failed"] != int64(0) {
		t.Errorf("got %v ok and %v failed, want 10 to 31 ok and none failed", stats["ok"], stats["failed"])
	}
	if n := opened.Load(); n < 2 {
		t.Errorf("got %d connections with reconnects, want at least 2", n)
	}
}

// freePort returns a local TCP port that nothing listens on.
func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(l.Addr().String())
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

// startPodinfo starts a podinfo HTTP server on a local port with hostname and
// backends, waits for it to be healthy and returns its echo URL.
func startPodinfo(t *testing.T, hostname string, backends ...string) string {
	t.Helper()
	port := freePort(t)
	srv, err := podinfo.NewServer(&podinfo.Config{
		Host:                  "127.0.0.1",
		Port:                  port,
		SecurePort:            "0",
		BackendURL:            backends,
		Hostname:              hostname,
		DataPath:              t.TempDir(),
		ConfigPath:            filepath.Join(t.TempDir(), "config"),
		HTTPClientTimeout:     5 * time.Second,
		HTTPServerTimeout:     5 * time.Second,
		ServerShutdownTimeout: 5 * time.Second,
	}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	httpSrv, _, _, _ := srv.ListenAndServe()
	t.Cleanup(func() {
		_ = httpSrv.Close()
		_ = srv.Close()
	})

	base := "http://127.0.0.1:" + port
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get(base + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return base + "/echo"
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("podinfo %s is not healthy: %v", hostname, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRunEchoHTTPBackendFailures(t *testing.T) {
	logs := observeLogs(t)
	leaf := "http://127.0.0.1:" + freePort(t) + "/echo"
	frontend := startPodinfo(t, "frontend", startPodinfo(t, "orders", leaf))

	opts := testEchoOptions()
	opts.rate = 100
	sender, err := newHTTPSender(frontend, opts)
	if err != nil {
		t.Fatal(err)
	}

	runEchoFor(t, 300*time.Millisecond, opts, sender)

	stats := totalStats(t, logs)
	ok, _ := stats["ok"].(int64)
	if ok < 10 || stats["failed"] != int64(0) || stats["degraded"] != ok {
		t.Errorf("got %v ok, %v failed and %v degraded, want at least 10 ok, none failed, all degraded", stats["ok"], stats["failed"], stats["degraded"])
	}
	failed, _ := stats["backends_failed"].(map[string]int)
	if failed[leaf] != int(ok) || len(failed) != 1 {
		t.Errorf("got backends failed %v, want %d for %s", failed, ok, leaf)
	}
}
