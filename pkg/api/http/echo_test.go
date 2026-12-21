// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/stefanprodan/podinfo/v7/pkg/api/limits"
)

func TestEchoHandler(t *testing.T) {
	cases := []struct {
		url      string
		method   string
		expected string
	}{
		{url: "/api/echo", method: "POST", expected: `{"test": true}`},
		{url: "/api/echo", method: "PUT", expected: `{"test": true}`},
		{url: "/echo", method: "PUT", expected: `{"test": true}`},
		{url: "/echo/", method: "POST", expected: `{"test": true}`},
		{url: "/echo/test", method: "POST", expected: `{"test": true}`},
		{url: "/echo/test/", method: "POST", expected: `{"test": true}`},
		{url: "/echo/test/test123-test", method: "POST", expected: `{"test": true}`},
	}

	srv := NewMockServer()
	handler := http.HandlerFunc(srv.echoHandler)

	for _, c := range cases {
		req, err := http.NewRequest(c.method, c.url, strings.NewReader(c.expected))
		if err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		if status := rr.Code; status != http.StatusAccepted {
			t.Errorf("handler returned wrong status code: got %v want %v",
				status, http.StatusAccepted)
		}

		if rr.Body.String() != c.expected {
			t.Fatalf("handler returned unexpected body:\ngot \n%v \nwant \n%s",
				rr.Body.String(), c.expected)
		}
	}
}

func TestEchoHandler_ContentType(t *testing.T) {
	srv := NewMockServer()
	handler := http.HandlerFunc(srv.echoHandler)

	payload := "<html><script>alert(1)</script></html>"
	req, err := http.NewRequest(http.MethodPost, "/echo", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if rr.Code != http.StatusAccepted {
		t.Fatalf("echo returned status %d, want %d", rr.Code, http.StatusAccepted)
	}

	expectedHeaders := map[string]string{
		"Content-Type":            "application/octet-stream",
		"X-Content-Type-Options":  "nosniff",
		"Content-Security-Policy": "default-src 'none'",
	}
	for header, want := range expectedHeaders {
		if got := rr.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
}

// newEchoServer starts a podinfo server that answers with hostname, after
// applying opts to it, and returns it with its echo URL.
func newEchoServer(t *testing.T, hostname string, backends []string, opts ...func(*Server)) (*Server, string) {
	t.Helper()
	srv := NewMockServer()
	srv.logger = zap.NewNop()
	srv.config.Hostname = hostname
	srv.config.BackendURL = backends
	for _, opt := range opts {
		opt(srv)
	}
	srv.setupHandler()
	ts := httptest.NewServer(srv.handler)
	t.Cleanup(ts.Close)
	return srv, ts.URL + "/echo"
}

// postEcho posts hello to the echo handler of srv and returns the decoded
// response, failing the test unless it is a JSON 200 without a body in the
// backend entries.
func postEcho(t *testing.T, srv *Server) EchoResponse {
	t.Helper()
	rr := httptest.NewRecorder()
	http.HandlerFunc(srv.echoHandler).ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader("hello")))
	if rr.Code != http.StatusOK {
		t.Fatalf("got status %d, want %d", rr.Code, http.StatusOK)
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	if got := rr.Header().Get("X-Color"); got != srv.config.UIColor {
		t.Errorf("X-Color = %q, want %q", got, srv.config.UIColor)
	}
	var raw struct {
		Backends []json.RawMessage `json:"backends"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	assertNoEntryBody(t, raw.Backends)
	var res EchoResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func assertNoEntryBody(t *testing.T, entries []json.RawMessage) {
	t.Helper()
	for _, e := range entries {
		var entry struct {
			Body     *json.RawMessage  `json:"body"`
			Backends []json.RawMessage `json:"backends"`
		}
		if err := json.Unmarshal(e, &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Body != nil {
			t.Errorf("backend entry has a body: %s", e)
		}
		assertNoEntryBody(t, entry.Backends)
	}
}

// assertDuration checks that d is the protojson form of a
// google.protobuf.Duration.
func assertDuration(t *testing.T, d string) {
	t.Helper()
	parsed, err := time.ParseDuration(d)
	if err != nil {
		t.Fatalf("duration %q: %v", d, err)
	}
	want, err := protojson.Marshal(durationpb.New(parsed))
	if err != nil {
		t.Fatal(err)
	}
	if `"`+d+`"` != string(want) {
		t.Errorf("duration %q, want %s", d, want)
	}
}

func TestEchoHandler_WithBackend(t *testing.T) {
	_, backend := newEchoServer(t, "backend", nil)
	srv := NewMockServer()
	srv.config.BackendURL = []string{backend}

	res := postEcho(t, srv)
	if res.Hostname != "localhost" || res.Body != "hello" {
		t.Errorf("got hostname %q and body %q, want localhost and hello", res.Hostname, res.Body)
	}
	if len(res.Backends) != 1 {
		t.Fatalf("got %d backends, want 1", len(res.Backends))
	}
	b := res.Backends[0]
	if b.URL != backend || b.Status != http.StatusAccepted || b.Hostname != "backend" || b.Error != "" || b.Backends != nil {
		t.Errorf("got %+v, want a 202 from backend at %s", b, backend)
	}
	assertDuration(t, b.Duration)
}

func TestEchoHandler_MultipleBackends(t *testing.T) {
	_, backend1 := newEchoServer(t, "backend1", nil)
	_, backend2 := newEchoServer(t, "backend2", nil)
	srv := NewMockServer()
	srv.config.BackendURL = []string{backend2, backend1}

	res := postEcho(t, srv)
	if len(res.Backends) != 2 {
		t.Fatalf("got %d backends, want 2", len(res.Backends))
	}
	for i, want := range []struct{ url, hostname string }{{backend2, "backend2"}, {backend1, "backend1"}} {
		if b := res.Backends[i]; b.URL != want.url || b.Hostname != want.hostname {
			t.Errorf("backend %d is %s from %s, want %s from %s", i, b.Hostname, b.URL, want.hostname, want.url)
		}
	}
}

func TestEchoHandler_BackendChain(t *testing.T) {
	_, leaf := newEchoServer(t, "leaf", nil)
	_, middle := newEchoServer(t, "middle", []string{leaf})
	srv := NewMockServer()
	srv.config.BackendURL = []string{middle}

	res := postEcho(t, srv)
	if res.Body != "hello" {
		t.Errorf("body %q, want hello", res.Body)
	}
	if len(res.Backends) != 1 || len(res.Backends[0].Backends) != 1 {
		t.Fatalf("got %+v, want the leaf under the middle backend", res.Backends)
	}
	if m := res.Backends[0]; m.URL != middle || m.Status != http.StatusOK || m.Hostname != "middle" || m.Error != "" {
		t.Errorf("got middle %+v", m)
	}
	l := res.Backends[0].Backends[0]
	if l.URL != leaf || l.Status != http.StatusAccepted || l.Hostname != "leaf" || l.Error != "" || l.Backends != nil {
		t.Errorf("got leaf %+v", l)
	}
	assertDuration(t, l.Duration)
}

func TestEchoHandler_FailureTwoHopsAway(t *testing.T) {
	_, middle := newEchoServer(t, "middle", []string{"http://127.0.0.1:1/echo"})
	srv := NewMockServer()
	srv.config.BackendURL = []string{middle}

	res := postEcho(t, srv)
	if len(res.Backends) != 1 || len(res.Backends[0].Backends) != 1 {
		t.Fatalf("got %+v, want the leaf under the middle backend", res.Backends)
	}
	if m := res.Backends[0]; m.Status != http.StatusOK || m.Error != "" {
		t.Errorf("got middle %+v, want a 200 without error", m)
	}
	l := res.Backends[0].Backends[0]
	if l.URL != "http://127.0.0.1:1/echo" || l.Status != 0 || l.Hostname != "" || !strings.Contains(l.Error, "connection refused") {
		t.Errorf("got leaf %+v, want a refused connection", l)
	}
	assertDuration(t, l.Duration)
}

func TestEchoHandler_NotPodinfoBackend(t *testing.T) {
	for _, tt := range []struct {
		name, contentType, hostname, body string
	}{
		{name: "JSON without hostname", contentType: "application/json", body: `{"backends":[{"url":"http://other"}]}`},
		{name: "not JSON", contentType: "text/plain", hostname: "other", body: `{"backends":[{"url":"http://other"}]}`},
		{name: "invalid JSON", contentType: "application/json; charset=utf-8", hostname: "other", body: `{"backends":[`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				if tt.hostname != "" {
					w.Header().Set(hostnameHeader, tt.hostname)
				}
				_, _ = io.WriteString(w, tt.body)
			}))
			defer backend.Close()
			srv := NewMockServer()
			srv.config.BackendURL = []string{backend.URL}

			b := postEcho(t, srv).Backends[0]
			if b.Status != http.StatusOK || b.Hostname != tt.hostname || b.Error != "" || b.Backends != nil {
				t.Errorf("got %+v, want a 200 from %q without backends", b, tt.hostname)
			}
			assertDuration(t, b.Duration)
		})
	}
}

func TestEchoHandler_BackendError(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(hostnameHeader, "backend")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer backend.Close()

	srv := NewMockServer()
	srv.config.BackendURL = []string{backend.URL}

	b := postEcho(t, srv).Backends[0]
	if b.Status != http.StatusInternalServerError || b.Hostname != "backend" || b.Error != "response status code 500" {
		t.Errorf("got %+v, want a 500 from backend", b)
	}
	assertDuration(t, b.Duration)
}

func TestEchoHandler_BackendFaults(t *testing.T) {
	t.Run("fault injection", func(t *testing.T) {
		_, backend := newEchoServer(t, "backend", nil)
		srv := NewMockServer()
		srv.config.BackendURL = []string{backend}
		faultInjection.Store(1)
		defer faultInjection.Store(0)

		b := postEcho(t, srv).Backends[0]
		if b.Status != http.StatusInternalServerError || b.Hostname != "backend" || b.Error != "response status code 500" {
			t.Errorf("got %+v, want a 500 from backend", b)
		}
	})

	t.Run("random error", func(t *testing.T) {
		_, backend := newEchoServer(t, "backend", nil, func(s *Server) { s.config.RandomError = true })
		srv := NewMockServer()
		srv.config.BackendURL = []string{backend}

		for range 100 {
			b := postEcho(t, srv).Backends[0]
			if b.Error == "" {
				continue
			}
			if b.Status < http.StatusBadRequest || b.Hostname != "backend" || b.Error != fmt.Sprintf("response status code %d", b.Status) {
				t.Errorf("got %+v, want an error status from backend", b)
			}
			return
		}
		t.Fatal("no random error in 100 calls")
	})
}

func TestEchoHandler_BackendRedirect(t *testing.T) {
	var calls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		calls.Add(1)
	}))
	defer target.Close()
	backend := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusFound))
	defer backend.Close()

	srv := NewMockServer()
	srv.config.BackendURL = []string{backend.URL}

	b := postEcho(t, srv).Backends[0]
	if b.Status != http.StatusFound || b.Error != "response status code 302" {
		t.Errorf("got %+v, want a 302", b)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("redirect target called %d times", n)
	}
}

func TestEchoHandler_NoRequestSent(t *testing.T) {
	srv := NewMockServer()
	srv.config.BackendURL = []string{"http://backend.test/echo\x7f"}

	b := postEcho(t, srv).Backends[0]
	if b.Error != "invalid URL" || b.Status != 0 || b.Duration != "" {
		t.Errorf("got %+v, want an invalid URL without duration", b)
	}
}

func TestEchoHandler_BackendUnreachable(t *testing.T) {
	srv := NewMockServer()
	srv.config.BackendURL = []string{"http://127.0.0.1:1"}

	b := postEcho(t, srv).Backends[0]
	if b.Status != 0 || !strings.Contains(b.Error, "connection refused") || strings.HasPrefix(b.Error, "backend") {
		t.Errorf("got %+v, want a refused connection without status", b)
	}
	assertDuration(t, b.Duration)
}

func TestEchoHandler_BackendDropsConnects(t *testing.T) {
	_, alive := newEchoServer(t, "alive", nil)
	_, dropped := newEchoServer(t, "dropped", nil)
	droppedAddr := strings.TrimSuffix(strings.TrimPrefix(dropped, "http://"), "/echo")

	// The connects to dropped never complete, like those to a Service
	// without endpoints whose packets are dropped.
	dialer := newBackendDialer(200 * time.Millisecond)
	dialer.ControlContext = func(ctx context.Context, _, address string, _ syscall.RawConn) error {
		if address == droppedAddr {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	srv := NewMockServer()
	srv.backend = newBackendClient(newBackendTransport(dialer))
	srv.config.BackendURL = []string{dropped, alive}

	res := postEcho(t, srv)
	b := res.Backends[0]
	took, err := time.ParseDuration(b.Duration)
	if err != nil {
		t.Fatal(err)
	}
	if b.Status != 0 || !strings.Contains(b.Error, "dial tcp "+droppedAddr) || took < 200*time.Millisecond || took > time.Second {
		t.Errorf("got %+v, want a connect that times out after 200ms", b)
	}
	if b := res.Backends[1]; b.Status != http.StatusAccepted || b.Hostname != "alive" || b.Error != "" {
		t.Errorf("got %+v, want a 202 from the backend that accepts the connects", b)
	}
}

func TestNewServer_BackendDialTimeout(t *testing.T) {
	_, backend := newEchoServer(t, "backend", nil)
	cases := []struct {
		name    string
		timeout time.Duration
		err     string
	}{
		{name: "expired", timeout: time.Nanosecond, err: "i/o timeout"},
		{name: "disabled", timeout: 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, err := NewServer(&Config{HTTPClientTimeout: 5 * time.Second, HTTPClientDialTimeout: c.timeout}, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			srv.config.BackendURL = []string{backend}

			b := postEcho(t, srv).Backends[0]
			if c.err == "" && (b.Status != http.StatusAccepted || b.Error != "") {
				t.Errorf("got %+v, want a 202 from backend", b)
			}
			if c.err != "" && !strings.Contains(b.Error, c.err) {
				t.Errorf("got %+v, want error %q", b, c.err)
			}
		})
	}
}

func TestEchoHandler_Hostname(t *testing.T) {
	srv := newInstrumentedServer("/podinfo")
	for _, tt := range []struct {
		path, body string
		code       int
		hostname   string
	}{
		{path: "/podinfo/echo", body: "hello", code: http.StatusAccepted, hostname: "localhost"},
		{path: "/podinfo/api/echo/test", body: "hello", code: http.StatusAccepted, hostname: "localhost"},
		{path: "/podinfo/api/echo", body: strings.Repeat("a", maxRequestBodySize+1), code: http.StatusRequestEntityTooLarge, hostname: "localhost"},
		{path: "/podinfo/env", code: http.StatusOK},
		{path: "/echo", code: http.StatusNotFound},
	} {
		rr := httptest.NewRecorder()
		srv.handler.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(tt.body)))
		if rr.Code != tt.code {
			t.Errorf("%s: got status %d, want %d", tt.path, rr.Code, tt.code)
		}
		if got := rr.Header().Get(hostnameHeader); got != tt.hostname {
			t.Errorf("%s: X-Hostname = %q, want %q", tt.path, got, tt.hostname)
		}
		if tt.code == http.StatusAccepted && rr.Body.String() != tt.body {
			t.Errorf("%s: body %q, want %q", tt.path, rr.Body.String(), tt.body)
		}
	}
}

func TestEchoHandler_Cycle(t *testing.T) {
	a, aURL := newEchoServer(t, "a", nil)
	b, bURL := newEchoServer(t, "b", nil)
	a.config.BackendURL = []string{bURL}
	b.config.BackendURL = []string{aURL}

	res := postEcho(t, a)
	entries := res.Backends
	for level := 1; level <= limits.MaxEchoDepth; level++ {
		if len(entries) != 1 {
			t.Fatalf("level %d has %d entries, want 1", level, len(entries))
		}
		if e := entries[0]; e.Status != http.StatusOK || e.Error != "" {
			t.Fatalf("level %d: got %+v, want a 200 without error", level, e)
		}
		entries = entries[0].Backends
	}
	if len(entries) != 1 {
		t.Fatalf("got %d entries below the max depth, want 1", len(entries))
	}
	want := EchoBackend{URL: entries[0].URL, Error: "max echo depth of 10 exceeded"}
	if !reflect.DeepEqual(entries[0], want) {
		t.Errorf("got %+v, want %+v", entries[0], want)
	}
}

func TestEchoHandler_Depth(t *testing.T) {
	backend, requests := newRecordingBackend(t)
	srv := NewMockServer()
	srv.config.BackendURL = []string{backend.URL}

	for _, tt := range []struct{ depth, want string }{
		{depth: "", want: "1"},
		{depth: "3", want: "4"},
		{depth: "9", want: "10"},
		{depth: "-2", want: "1"},
		{depth: "x", want: "1"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader("hello"))
		req.Header.Set(echoDepthHeader, tt.depth)
		http.HandlerFunc(srv.echoHandler).ServeHTTP(httptest.NewRecorder(), req)
		got := requests()
		if got := got[len(got)-1].header.Get(echoDepthHeader); got != tt.want {
			t.Errorf("depth %q forwarded as %q, want %q", tt.depth, got, tt.want)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader("hello"))
	req.Header.Set(echoDepthHeader, "10")
	rr := httptest.NewRecorder()
	http.HandlerFunc(srv.echoHandler).ServeHTTP(rr, req)
	if n := len(requests()); n != 5 {
		t.Errorf("backend got %d requests, want 5", n)
	}
	if !strings.Contains(rr.Body.String(), `"error": "max echo depth of 10 exceeded"`) {
		t.Errorf("got %s, want the max depth error", rr.Body.String())
	}
}

type fillReader struct{}

func (fillReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

func TestEchoHandler_BackendResponseTooLarge(t *testing.T) {
	srv := NewMockServer()
	srv.logger = zap.NewNop()
	srv.backend = newBackendClient(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		size := int64(limits.MaxBackendResponseSize)
		if strings.HasPrefix(r.URL.Host, "large") {
			size++
		}
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}
		if !strings.HasSuffix(r.URL.Host, "echo.test") {
			resp.Body = io.NopCloser(io.LimitReader(fillReader{}, size))
			return resp, nil
		}
		prefix, suffix := `{"backends":[{"url":"http://leaf.test/echo"}],"body":"`, `"}`
		resp.Header.Set("Content-Type", "application/json")
		resp.Header.Set(hostnameHeader, "backend")
		resp.Body = io.NopCloser(io.MultiReader(
			strings.NewReader(prefix),
			io.LimitReader(fillReader{}, size-int64(len(prefix)+len(suffix))),
			strings.NewReader(suffix)))
		return resp, nil
	}))

	for _, tt := range []struct {
		backend  string
		tooLarge bool
		backends int
	}{
		{backend: "http://max.test/echo"},
		{backend: "http://large.test/echo", tooLarge: true},
		{backend: "http://max.echo.test/echo", backends: 1},
		{backend: "http://large.echo.test/echo", tooLarge: true},
	} {
		srv.config.BackendURL = []string{tt.backend}
		b := postEcho(t, srv).Backends[0]
		if got := b.Error == "response body too large"; got != tt.tooLarge || b.Status != http.StatusOK || len(b.Backends) != tt.backends {
			t.Errorf("%s: got %+v, want response too large %v with %d backends", tt.backend, b, tt.tooLarge, tt.backends)
		}
	}
}

func TestEchoHandler_ClientGone(t *testing.T) {
	logs, observed := observer.New(zapcore.ErrorLevel)
	srv := NewMockServer()
	srv.logger = zap.New(logs)
	srv.backend = newBackendClient(roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return nil, r.Context().Err()
	}))
	srv.config.BackendURL = []string{"http://backend.test/echo"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	rr := httptest.NewRecorder()
	http.HandlerFunc(srv.echoHandler).ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader("hello")).WithContext(ctx))
	if rr.Code != statusClientClosedRequest {
		t.Errorf("got status %d, want %d", rr.Code, statusClientClosedRequest)
	}
	if n := observed.Len(); n != 0 {
		t.Errorf("got %d errors for a canceled request: %v", n, observed.All())
	}
}

func TestEchoHandler_LogPayload(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		payload any
	}{
		{
			name:    "JSON",
			body:    `{"reportingController":"source-controller","involvedObject":{"kind":"GitRepository"}}`,
			payload: map[string]any{"reportingController": "source-controller", "involvedObject": map[string]any{"kind": "GitRepository"}},
		},
		{name: "text", body: "hello", payload: "hello"},
		{name: "too large", body: strings.Repeat("a", maxLoggedPayloadSize+1)},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			srv := NewMockServer()
			srv.logger = zap.New(core)

			req := httptest.NewRequest(http.MethodPost, "/api/echo", strings.NewReader(c.body))
			http.HandlerFunc(srv.echoHandler).ServeHTTP(httptest.NewRecorder(), req)

			entries := logs.FilterMessage("payload received").All()
			if len(entries) != 1 {
				t.Fatalf("got %d payload log entries, want 1", len(entries))
			}

			// encode the entry as JSON the way podinfo logs it
			enc := zapcore.NewJSONEncoder(zapcore.EncoderConfig{MessageKey: "msg"})
			buf, err := enc.EncodeEntry(entries[0].Entry, entries[0].Context)
			if err != nil {
				t.Fatal(err)
			}
			var line map[string]any
			if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
				t.Fatalf("log line is not valid JSON: %v\n%s", err, buf.String())
			}
			if line["size"] != float64(len(c.body)) {
				t.Errorf("size = %v, want %d", line["size"], len(c.body))
			}
			if !reflect.DeepEqual(line["payload"], c.payload) {
				t.Errorf("payload = %#v, want %#v", line["payload"], c.payload)
			}
		})
	}
}

func TestEchoHandler_LogPayloadInfoLevel(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	srv := NewMockServer()
	srv.logger = zap.New(core)

	req := httptest.NewRequest(http.MethodPost, "/api/echo", strings.NewReader(`{"a":1}`))
	http.HandlerFunc(srv.echoHandler).ServeHTTP(httptest.NewRecorder(), req)

	if n := logs.FilterMessage("payload received").Len(); n != 0 {
		t.Fatalf("payload logged at info level")
	}
}

func TestEchoBackendFailureHidesCredentials(t *testing.T) {
	refused := roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})
	unavailable := roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	})
	ok := roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("pong"))}, nil
	})
	for _, c := range []struct {
		name, backend, want string
		transport           http.RoundTripper
	}{
		{"call failed", "http://podinfo:s3cret@backend.test:9898/echo?token=t0ken#frag", "http://backend.test:9898/echo", refused},
		{"invalid URL", "http://podinfo:s3cret@backend.test:9898/echo?token=t0ken\x7f", "[invalid]", refused},
		{"invalid escape", "http://podinfo:s3%zzcret@backend.test:9898/echo", "[invalid]", refused},
		{"no host", "http:podinfo:s3cret@backend.test/echo", "[invalid]", refused},
		{"error status", "http://podinfo:s3cret@backend.test:9898/echo?token=t0ken", "http://backend.test:9898/echo", unavailable},
		{"success", "http://podinfo:s3cret@backend.test:9898/echo?token=t0ken", "http://backend.test:9898/echo", ok},
	} {
		t.Run(c.name, func(t *testing.T) {
			core, logs := observer.New(zap.DebugLevel)
			srv := NewMockServer()
			srv.logger = zap.New(core)
			srv.config.BackendURL = []string{c.backend}
			srv.backend = newBackendClient(c.transport)

			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/echo", strings.NewReader("hello"))
			http.HandlerFunc(srv.echoHandler).ServeHTTP(rr, req)

			if !strings.Contains(rr.Body.String(), c.want) {
				t.Errorf("response %q does not contain %q", rr.Body.String(), c.want)
			}
			entries := logs.All()
			out := make([]string, 0, 1+2*len(entries))
			out = append(out, rr.Body.String())
			for _, e := range entries {
				out = append(out, e.Message, fmt.Sprint(e.ContextMap()))
			}
			for _, s := range out {
				if strings.Contains(s, "s3cret") || strings.Contains(s, "t0ken") || strings.Contains(s, "zz") {
					t.Errorf("credentials leaked: %s", s)
				}
			}
		})
	}
}

func TestEchoHandler_SlowBackendOutlastsServerTimeout(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(800 * time.Millisecond)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(backend.Close)

	srv := NewMockServer()
	srv.logger = zap.NewNop()
	srv.config.HTTPServerTimeout = 300 * time.Millisecond
	srv.config.HTTPClientTimeout = 3 * time.Second
	srv.config.BackendURL = []string{backend.URL}
	srv.setupHandler()
	ts := httptest.NewUnstartedServer(srv.handler)
	ts.Config.ReadTimeout = srv.config.HTTPServerTimeout
	ts.Config.WriteTimeout = srv.config.HTTPServerTimeout
	ts.Start()
	t.Cleanup(ts.Close)

	resp, err := http.Post(ts.URL+"/echo", "text/plain", strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var res EchoResponse
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || len(res.Backends) != 1 {
		t.Fatalf("got status %d and %d backends, want 200 and 1", resp.StatusCode, len(res.Backends))
	}
	if b := res.Backends[0]; b.Status != http.StatusAccepted || b.Error != "" {
		t.Errorf("got %+v, want a 202 without error", b)
	}
}

func TestEchoHandler_NoClientTimeout(t *testing.T) {
	_, backend := newEchoServer(t, "backend", nil)
	srv := NewMockServer()
	srv.config.HTTPClientTimeout = 0
	srv.config.BackendURL = []string{backend}

	res := postEcho(t, srv)
	if len(res.Backends) != 1 {
		t.Fatalf("got %d backends, want 1", len(res.Backends))
	}
	if b := res.Backends[0]; b.Status != http.StatusAccepted || b.Error != "" {
		t.Errorf("got %+v, want a 202 without error", b)
	}
}
