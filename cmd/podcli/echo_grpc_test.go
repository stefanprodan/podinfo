// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	echov1 "github.com/stefanprodan/podinfo/v7/pkg/api/grpc/echo/v1"
)

// testEchoServer answers with code and backends, records the last request and counts the
// requests per client address.
type testEchoServer struct {
	echov1.UnimplementedEchoServiceServer
	code     codes.Code
	backends []*echov1.Backend

	mu    sync.Mutex
	md    metadata.MD
	body  string
	peers map[string]int
}

func (s *testEchoServer) Echo(ctx context.Context, req *echov1.EchoRequest) (*echov1.EchoResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	p, _ := peer.FromContext(ctx)
	s.mu.Lock()
	s.md, s.body = md, req.GetBody()
	if s.peers == nil {
		s.peers = map[string]int{}
	}
	s.peers[p.Addr.String()]++
	s.mu.Unlock()
	if s.code != codes.OK {
		return nil, status.Error(s.code, "test failure")
	}
	return &echov1.EchoResponse{Body: req.GetBody(), Backends: s.backends}, nil
}

func (s *testEchoServer) peerCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.peers)
}

// countingListener counts the accepted connections, and while hold is set
// keeps them from the server, so that their handshake does not complete.
type countingListener struct {
	net.Listener
	accepts atomic.Int32
	hold    atomic.Bool

	mu   sync.Mutex
	held []net.Conn
}

func (l *countingListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		l.accepts.Add(1)
		if !l.hold.Load() {
			return conn, nil
		}
		l.mu.Lock()
		l.held = append(l.held, conn)
		l.mu.Unlock()
	}
}

func (l *countingListener) closeHeld() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, conn := range l.held {
		_ = conn.Close()
	}
}

func startTestGRPCServer(t *testing.T, address string, impl echov1.EchoServiceServer, opts ...grpc.ServerOption) (*grpc.Server, *countingListener) {
	t.Helper()
	ln, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	cl := &countingListener{Listener: ln}
	srv := grpc.NewServer(opts...)
	echov1.RegisterEchoServiceServer(srv, impl)
	go func() { _ = srv.Serve(cl) }()
	t.Cleanup(srv.Stop)
	t.Cleanup(cl.closeHeld)
	return srv, cl
}

func newTestGRPCSender(t *testing.T, address string, opts *echoOptions) *grpcSender {
	t.Helper()
	params := grpc.ConnectParams{
		Backoff:           backoff.Config{BaseDelay: 10 * time.Millisecond, Multiplier: 1.6, MaxDelay: 50 * time.Millisecond},
		MinConnectTimeout: 200 * time.Millisecond,
	}
	sender, err := newGRPCSender(address, opts, params)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sender.close)
	return sender
}

func TestGRPCSenderStatus(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		code codes.Code
		want string
	}{
		{codes.OK, "OK"},
		{codes.ResourceExhausted, "ResourceExhausted"},
	} {
		t.Run(tt.want, func(t *testing.T) {
			_, ln := startTestGRPCServer(t, "127.0.0.1:0", &testEchoServer{code: tt.code})
			code, _, err := sendOnce(t, newTestGRPCSender(t, ln.Addr().String(), testEchoOptions()))
			if code != tt.want || (err == nil) != (tt.code == codes.OK) {
				t.Errorf("got %s %v, want %s", code, err, tt.want)
			}
		})
	}
}

func TestGRPCSenderRequest(t *testing.T) {
	t.Parallel()
	impl := &testEchoServer{}
	_, ln := startTestGRPCServer(t, "127.0.0.1:0", impl)
	opts := testEchoOptions()
	opts.body = "test-body"
	opts.headers = []string{"X-Test=a,b=c", "host=podinfo.test"}

	if _, _, err := sendOnce(t, newTestGRPCSender(t, ln.Addr().String(), opts)); err != nil {
		t.Fatal(err)
	}
	impl.mu.Lock()
	defer impl.mu.Unlock()
	if v := impl.md.Get("x-test"); len(v) != 1 || v[0] != "a,b=c" {
		t.Errorf("got x-test %q, want [a,b=c]", v)
	}
	if v := impl.md.Get(":authority"); len(v) != 1 || v[0] != "podinfo.test" {
		t.Errorf("got :authority %q, want [podinfo.test]", v)
	}
	if v := impl.md.Get("host"); len(v) != 0 {
		t.Errorf("got host metadata %q, want none", v)
	}
	if impl.body != "test-body" {
		t.Errorf("got body %q, want test-body", impl.body)
	}
}

func TestGRPCSenderBackendFailures(t *testing.T) {
	t.Parallel()
	_, ln := startTestGRPCServer(t, "127.0.0.1:0", &testEchoServer{backends: []*echov1.Backend{
		{Url: "grpc://orders:9999", Hostname: "orders", Backends: []*echov1.Backend{
			{Url: "grpc://payments:9999", Code: "Unavailable", Error: "connection refused"},
		}},
		{Url: "grpc://catalog:9999", Hostname: "catalog"},
	}})

	code, failures, err := sendOnce(t, newTestGRPCSender(t, ln.Addr().String(), testEchoOptions()))
	want := []backendFailure{{url: "grpc://payments:9999", err: "connection refused"}}
	if code != "OK" || err != nil || !slices.Equal(failures, want) {
		t.Errorf("got %s %v %v, want OK and failures %v", code, failures, err, want)
	}
}

func TestGRPCSenderTLS(t *testing.T) {
	t.Parallel()
	certs := httptest.NewTLSServer(http.NotFoundHandler())
	certs.Close()
	creds := credentials.NewTLS(&tls.Config{Certificates: certs.TLS.Certificates, MinVersion: tls.VersionTLS12})
	_, ln := startTestGRPCServer(t, "127.0.0.1:0", &testEchoServer{}, grpc.Creds(creds))

	opts := testEchoOptions()
	opts.tls = true
	if code, _, err := sendOnce(t, newTestGRPCSender(t, ln.Addr().String(), opts)); code != "Unavailable" {
		t.Errorf("got %s %v for an untrusted certificate, want Unavailable", code, err)
	}
	opts.skipVerify = true
	if code, _, err := sendOnce(t, newTestGRPCSender(t, ln.Addr().String(), opts)); err != nil {
		t.Errorf("got %s %v with --insecure-skip-verify, want OK", code, err)
	}
}

func TestGRPCSenderReconnect(t *testing.T) {
	t.Parallel()
	_, ln := startTestGRPCServer(t, "127.0.0.1:0", &testEchoServer{})
	sender := newTestGRPCSender(t, ln.Addr().String(), testEchoOptions())
	if _, _, err := sendOnce(t, sender); err != nil {
		t.Fatal(err)
	}

	for range 3 {
		if err := sender.reconnect(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, _, err := sendOnce(t, sender); err != nil {
			t.Fatal(err)
		}
	}
	if n := ln.accepts.Load(); n < 4 {
		t.Errorf("got %d connections after 3 reconnects, want at least 4", n)
	}
}

func TestGRPCSenderConnections(t *testing.T) {
	t.Parallel()
	impl := &testEchoServer{}
	_, ln := startTestGRPCServer(t, "127.0.0.1:0", impl)
	opts := testEchoOptions()
	opts.connections = 3
	sender := newTestGRPCSender(t, ln.Addr().String(), opts)

	for range 6 {
		if _, _, err := sendOnce(t, sender); err != nil {
			t.Fatal(err)
		}
	}
	if n := impl.peerCount(); n != 3 {
		t.Errorf("got requests from %d connections, want 3", n)
	}
}

// TestGRPCSenderReconnectNotReady keeps the handshake of the new connections
// from completing: reconnect gives up after MinConnectTimeout or when its
// context is cancelled, and the old connection keeps serving the requests.
func TestGRPCSenderReconnectNotReady(t *testing.T) {
	t.Parallel()
	impl := &testEchoServer{}
	_, ln := startTestGRPCServer(t, "127.0.0.1:0", impl)
	sender := newTestGRPCSender(t, ln.Addr().String(), testEchoOptions())
	if _, _, err := sendOnce(t, sender); err != nil {
		t.Fatal(err)
	}
	ln.hold.Store(true)

	if err := sender.reconnect(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v, want a reconnect that is not ready before the deadline", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)
	if err := sender.reconnect(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want a cancelled reconnect", err)
	}
	for range 3 {
		if _, _, err := sendOnce(t, sender); err != nil {
			t.Fatal(err)
		}
	}
	if n := impl.peerCount(); n != 1 {
		t.Errorf("got requests from %d connections, want only the old one", n)
	}
	if n := ln.accepts.Load(); n < 3 {
		t.Errorf("got %d connections accepted, want the old one and at least 2 held", n)
	}
}

// TestGRPCSenderServerRestart is not parallel, so that no other test can
// listen on the address while the server is stopped.
func TestGRPCSenderServerRestart(t *testing.T) {
	impl := &testEchoServer{}
	srv, ln := startTestGRPCServer(t, "127.0.0.1:0", impl)
	addr := ln.Addr().String()
	sender := newTestGRPCSender(t, addr, testEchoOptions())
	if _, _, err := sendOnce(t, sender); err != nil {
		t.Fatal(err)
	}

	srv.Stop()
	if code, _, err := sendOnce(t, sender); code != "Unavailable" {
		t.Errorf("got %s %v with the server stopped, want Unavailable", code, err)
	}
	startTestGRPCServer(t, addr, impl)
	eventually(t, sender)
}
