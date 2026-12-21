// Copyright 2023 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"fmt"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	echov1 "github.com/stefanprodan/podinfo/v7/pkg/api/grpc/echo/v1"
	"github.com/stefanprodan/podinfo/v7/pkg/api/limits"
	"github.com/stefanprodan/podinfo/v7/pkg/spiffe"
	"github.com/stefanprodan/podinfo/v7/pkg/spiffe/spiffetest"
	"github.com/stefanprodan/podinfo/v7/pkg/version"
)

// fakeEchoBackend answers with a prefixed body, the backends and an
// x-hostname header, or with err, and records the request metadata.
type fakeEchoBackend struct {
	echov1.UnimplementedEchoServiceServer
	block    bool
	hostname string
	backends []*echov1.Backend
	err      error

	mu sync.Mutex
	md metadata.MD
}

func (b *fakeEchoBackend) Echo(ctx context.Context, req *echov1.EchoRequest) (*echov1.EchoResponse, error) {
	if b.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	md, _ := metadata.FromIncomingContext(ctx)
	b.mu.Lock()
	b.md = md
	b.mu.Unlock()
	if b.hostname != "" {
		_ = grpc.SetHeader(ctx, metadata.Pairs("x-hostname", b.hostname))
	}
	if b.err != nil {
		return nil, b.err
	}
	return &echov1.EchoResponse{Body: "backend " + req.GetBody(), Backends: b.backends, Hostname: b.hostname}, nil
}

func (b *fakeEchoBackend) metadata(key string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Join(b.md.Get(key), ",")
}

func newEchoBackend(t *testing.T, url string, impl echov1.EchoServiceServer) echoBackend {
	t.Helper()
	srv := grpc.NewServer()
	echov1.RegisterEchoServiceServer(srv, impl)
	return echoBackend{url: url, client: echov1.NewEchoServiceClient(newBufconnClient(t, srv))}
}

func newEchoClient(t *testing.T, timeout time.Duration, backends ...echoBackend) echov1.EchoServiceClient {
	t.Helper()
	s := &Server{logger: zap.NewNop(), config: &Config{Hostname: "frontend", ClientTimeout: timeout}, backends: backends}
	srv, _ := s.newServer()
	return echov1.NewEchoServiceClient(newBufconnClient(t, srv))
}

// wantDuration fails the test unless the entry has a valid duration.
func wantDuration(t *testing.T, entry *echov1.Backend) {
	t.Helper()
	if err := entry.GetDuration().CheckValid(); err != nil || entry.GetDuration().AsDuration() <= 0 {
		t.Errorf("entry %v has duration %v, want a positive one", entry, entry.GetDuration())
	}
}

func TestGrpcEcho(t *testing.T) {
	client := newEchoClient(t, 0)

	var header metadata.MD
	res, err := client.Echo(context.Background(), &echov1.EchoRequest{Body: "test123-test"}, grpc.Header(&header))
	if err != nil {
		t.Fatalf("Echo returned error %v", err)
	}
	if res.GetBody() != "test123-test" {
		t.Errorf("body = %q, want %q", res.GetBody(), "test123-test")
	}
	if res.GetHostname() != "frontend" {
		t.Errorf("hostname = %q, want frontend", res.GetHostname())
	}
	if got := strings.Join(header.Get("x-hostname"), ","); got != "frontend" {
		t.Errorf("x-hostname header = %q, want frontend", got)
	}
	if len(res.GetBackends()) != 0 {
		t.Errorf("got backends %v without backends", res.GetBackends())
	}
}

func TestGrpcEchoBodyTooLarge(t *testing.T) {
	client := newEchoClient(t, 0)

	var header metadata.MD
	_, err := client.Echo(context.Background(), &echov1.EchoRequest{Body: strings.Repeat("a", limits.MaxBodySize+1)}, grpc.Header(&header))
	wantCode(t, "Echo", err, codes.ResourceExhausted)
	if msg := status.Convert(err).Message(); msg != "request body too large" {
		t.Errorf("Echo returned message %q, want %q", msg, "request body too large")
	}
	if got := strings.Join(header.Get("x-hostname"), ","); got != "frontend" {
		t.Errorf("x-hostname header = %q on error, want frontend", got)
	}
}

func TestGrpcEchoBackends(t *testing.T) {
	nested := []*echov1.Backend{{Url: "nested:9999", Hostname: "nested"}}
	ok := &fakeEchoBackend{hostname: "backend-1", backends: nested}
	client := newEchoClient(t, waitTimeout,
		newEchoBackend(t, "backend-1:9999", ok),
		newEchoBackend(t, "backend-2:9999", echov1.UnimplementedEchoServiceServer{}))

	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-request-id", "req-123")
	res, err := client.Echo(ctx, &echov1.EchoRequest{Body: "ping"})
	if err != nil {
		t.Fatalf("Echo returned error %v", err)
	}
	if res.GetBody() != "ping" {
		t.Errorf("body = %q, want %q", res.GetBody(), "ping")
	}

	for key, want := range map[string]string{
		"x-request-id":   "req-123",
		"x-api-version":  version.VERSION,
		"x-api-revision": version.REVISION,
		"x-echo-depth":   "1",
	} {
		if got := ok.metadata(key); got != want {
			t.Errorf("backend metadata %s = %q, want %q", key, got, want)
		}
	}

	backends := res.GetBackends()
	if len(backends) != 2 {
		t.Fatalf("got %d backends, want 2: %v", len(backends), backends)
	}
	if b := backends[0]; b.GetUrl() != "backend-1:9999" || b.GetHostname() != "backend-1" || b.GetCode() != "" || b.GetError() != "" ||
		len(b.GetBackends()) != 1 || !proto.Equal(b.GetBackends()[0], nested[0]) {
		t.Errorf("backends[0] = %v, want backend-1 with its backends and no error", b)
	}
	if b := backends[1]; b.GetUrl() != "backend-2:9999" || b.GetCode() != "Unimplemented" ||
		b.GetError() == "" || strings.HasPrefix(b.GetError(), "rpc error") {
		t.Errorf("backends[1] = %v, want the backend-2 Unimplemented error without the rpc error prefix", b)
	}
	for _, b := range backends {
		wantDuration(t, b)
	}
}

func TestGrpcEchoBackendErrorHostname(t *testing.T) {
	client := newEchoClient(t, waitTimeout,
		newEchoBackend(t, "backend:9999", &fakeEchoBackend{hostname: "backend", err: status.Error(codes.Unavailable, "backend down")}))

	res, err := client.Echo(context.Background(), &echov1.EchoRequest{Body: "ping"})
	if err != nil {
		t.Fatalf("Echo returned error %v", err)
	}
	backends := res.GetBackends()
	if len(backends) != 1 {
		t.Fatalf("got %d backends, want 1", len(backends))
	}
	if b := backends[0]; b.GetHostname() != "backend" || b.GetCode() != "Unavailable" || b.GetError() != "backend down" {
		t.Errorf("backend = %v, want the hostname, Unavailable and the status message", b)
	}
	wantDuration(t, backends[0])
}

// newFaultedEchoBackend returns the Echo client of a podinfo server named
// backend, set up by configure.
func newFaultedEchoBackend(t *testing.T, configure func(*Server)) echoBackend {
	t.Helper()
	s := &Server{logger: zap.NewNop(), config: &Config{Hostname: "backend"}}
	configure(s)
	srv, _ := s.newServer()
	return echoBackend{url: "backend:9999", client: echov1.NewEchoServiceClient(newBufconnClient(t, srv))}
}

func TestGrpcEchoBackendFaults(t *testing.T) {
	t.Run("fault injection", func(t *testing.T) {
		client := newEchoClient(t, waitTimeout, newFaultedEchoBackend(t, func(s *Server) {
			s.SetFaultInjection(func() bool { return true })
		}))

		res, err := client.Echo(context.Background(), &echov1.EchoRequest{Body: "ping"})
		if err != nil {
			t.Fatalf("Echo returned error %v", err)
		}
		if b := res.GetBackends()[0]; b.GetHostname() != "backend" || b.GetCode() != "Internal" || b.GetError() != "fault injection enabled" {
			t.Errorf("backend = %v, want the hostname, Internal and fault injection enabled", b)
		}
	})

	t.Run("random error", func(t *testing.T) {
		client := newEchoClient(t, waitTimeout, newFaultedEchoBackend(t, func(s *Server) { s.config.RandomError = true }))

		for range 100 {
			res, err := client.Echo(context.Background(), &echov1.EchoRequest{Body: "ping"})
			if err != nil {
				t.Fatalf("Echo returned error %v", err)
			}
			b := res.GetBackends()[0]
			if b.GetError() == "" {
				continue
			}
			if b.GetHostname() != "backend" || b.GetError() != "random error" ||
				!slices.Contains([]string{"Internal", "InvalidArgument", "Aborted"}, b.GetCode()) {
				t.Errorf("backend = %v, want the hostname, a random error code and random error", b)
			}
			return
		}
		t.Fatal("no random error in 100 calls")
	})
}

func TestGrpcEchoDepth(t *testing.T) {
	maxDepthErr := fmt.Sprintf("max echo depth of %d exceeded", limits.MaxEchoDepth)
	tests := []struct {
		name  string
		depth string
		want  string
	}{
		{name: "missing", want: "1"},
		{name: "valid", depth: "3", want: "4"},
		{name: "invalid", depth: "abc", want: "1"},
		{name: "negative", depth: "-2", want: "1"},
		{name: "below max", depth: strconv.Itoa(limits.MaxEchoDepth - 1), want: strconv.Itoa(limits.MaxEchoDepth)},
		{name: "max", depth: strconv.Itoa(limits.MaxEchoDepth)},
		{name: "over max", depth: strconv.Itoa(limits.MaxEchoDepth + 5)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := &fakeEchoBackend{}
			client := newEchoClient(t, waitTimeout, newEchoBackend(t, "backend:9999", backend))
			ctx := context.Background()
			if tt.depth != "" {
				ctx = metadata.AppendToOutgoingContext(ctx, "x-echo-depth", tt.depth)
			}
			res, err := client.Echo(ctx, &echov1.EchoRequest{Body: "ping"})
			if err != nil {
				t.Fatalf("Echo returned error %v", err)
			}
			if got := backend.metadata("x-echo-depth"); got != tt.want {
				t.Errorf("backend x-echo-depth = %q, want %q", got, tt.want)
			}
			b := res.GetBackends()[0]
			if tt.want != "" {
				if b.GetError() != "" {
					t.Errorf("backend = %v, want no error", b)
				}
				return
			}
			if b.GetError() != maxDepthErr || b.GetDuration() != nil || b.GetCode() != "" {
				t.Errorf("backend = %v, want only the error %q", b, maxDepthErr)
			}
		})
	}
}

func TestGrpcEchoBackends_NoRequestID(t *testing.T) {
	ok := &fakeEchoBackend{}
	client := newEchoClient(t, waitTimeout, newEchoBackend(t, "backend:9999", ok))

	if _, err := client.Echo(context.Background(), &echov1.EchoRequest{Body: "ping"}); err != nil {
		t.Fatalf("Echo returned error %v", err)
	}
	if got := ok.metadata("x-request-id"); got != "" {
		t.Errorf("x-request-id %q forwarded without a request ID", got)
	}
}

func TestGrpcEchoBackends_Timeout(t *testing.T) {
	client := newEchoClient(t, 50*time.Millisecond, newEchoBackend(t, "backend:9999", &fakeEchoBackend{block: true}))

	res, err := client.Echo(context.Background(), &echov1.EchoRequest{Body: "ping"})
	if err != nil {
		t.Fatalf("Echo returned error %v", err)
	}
	backends := res.GetBackends()
	if len(backends) != 1 || backends[0].GetCode() != "DeadlineExceeded" {
		t.Errorf("backends %v, want one DeadlineExceeded error", backends)
	}
}

func TestGrpcEchoBackends_ClientGone(t *testing.T) {
	logs, observed := observer.New(zapcore.ErrorLevel)
	s := &echoServer{
		config:   &Config{},
		logger:   zap.New(logs),
		backends: []echoBackend{newEchoBackend(t, "backend:9999", &fakeEchoBackend{})},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := s.Echo(ctx, &echov1.EchoRequest{Body: "ping"})
	wantCode(t, "Echo", err, codes.Canceled)
	if n := observed.Len(); n != 0 {
		t.Errorf("got %d errors for a canceled request: %v", n, observed.All())
	}
}

// largeEchoBackend answers with a body one byte over the backend response limit.
type largeEchoBackend struct {
	echov1.UnimplementedEchoServiceServer
}

func (largeEchoBackend) Echo(context.Context, *echov1.EchoRequest) (*echov1.EchoResponse, error) {
	return &echov1.EchoResponse{Body: strings.Repeat("a", limits.MaxBackendResponseSize+1)}, nil
}

func TestGrpcEchoBackendResponseTooLarge(t *testing.T) {
	ln := listen(t)
	backend := grpc.NewServer()
	echov1.RegisterEchoServiceServer(backend, largeEchoBackend{})
	go func() { _ = backend.Serve(ln) }()
	t.Cleanup(backend.Stop)

	s := NewServer(&Config{BackendURL: []string{"grpc://" + ln.Addr().String()}}, zap.NewNop())
	if err := s.dialBackends(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	srv, _ := s.newServer()

	res, err := echov1.NewEchoServiceClient(newBufconnClient(t, srv)).Echo(context.Background(), &echov1.EchoRequest{Body: "ping"})
	if err != nil {
		t.Fatalf("Echo returned error %v", err)
	}
	backends := res.GetBackends()
	if len(backends) != 1 || backends[0].GetCode() != "ResourceExhausted" {
		t.Errorf("backends %v, want one ResourceExhausted error", backends)
	}
}

// listenAndServe starts the server on a free port and returns its address.
func listenAndServe(t *testing.T, s *Server) (string, *grpc.Server) {
	t.Helper()
	ln := listen(t)
	return ln.Addr().String(), serveListener(t, s, ln)
}

// serveListener starts the server on the listener.
func serveListener(t *testing.T, s *Server, ln net.Listener) *grpc.Server {
	t.Helper()
	srv, _ := s.serve(ln)
	t.Cleanup(func() {
		srv.Stop()
		_ = s.Close()
	})
	return srv
}

func TestGrpcEchoBackendURL(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previousProvider, previousPropagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(previousProvider)
		otel.SetTextMapPropagator(previousPropagator)
		_ = tp.Shutdown(context.Background())
	})

	backendAddr, backendSrv := listenAndServe(t, NewServer(&Config{Hostname: "backend"}, zap.NewNop()))
	frontendAddr, frontendSrv := listenAndServe(t, NewServer(&Config{
		BackendURL:    []string{"grpc://" + backendAddr},
		ClientTimeout: waitTimeout,
	}, zap.NewNop()))

	conn, err := grpc.NewClient(frontendAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	res, err := echov1.NewEchoServiceClient(conn).Echo(context.Background(), &echov1.EchoRequest{Body: "ping"})
	if err != nil {
		t.Fatalf("Echo returned error %v", err)
	}
	backends := res.GetBackends()
	if len(backends) != 1 {
		t.Fatalf("got %d backends, want 1", len(backends))
	}
	if b := backends[0]; b.GetUrl() != "grpc://"+backendAddr || b.GetHostname() != "backend" || b.GetError() != "" {
		t.Errorf("backend = %v, want grpc://%s answered by backend", b, backendAddr)
	}
	wantDuration(t, backends[0])

	frontendSrv.GracefulStop()
	backendSrv.GracefulStop()

	spans := exporter.GetSpans()
	kinds := map[trace.SpanKind]int{}
	for _, span := range spans {
		kinds[span.SpanKind]++
		if span.Name != "echo.v1.EchoService/Echo" {
			t.Errorf("span name %q, want echo.v1.EchoService/Echo", span.Name)
		}
		if span.SpanContext.TraceID() != spans[0].SpanContext.TraceID() {
			t.Errorf("span %s is in trace %s, want %s", span.SpanKind, span.SpanContext.TraceID(), spans[0].SpanContext.TraceID())
		}
	}
	if kinds[trace.SpanKindServer] != 2 || kinds[trace.SpanKindClient] != 1 {
		t.Errorf("span kinds %v, want 2 server spans and 1 client span", kinds)
	}
}

func TestGrpcEchoBackendSPIFFE(t *testing.T) {
	ca := spiffetest.NewCA(t)
	socket := spiffetest.SocketPath(t)
	spiffetest.StartWorkloadAPI(t, socket, ca, ca.NewSVID(t, serverID))
	source := spiffe.NewSource("unix://"+socket, nil, zap.NewNop(), spiffetest.FastBackoff())
	t.Cleanup(func() { _ = source.Close() })

	backend := NewServer(&Config{TLS: true, Hostname: "backend"}, zap.NewNop())
	backend.SetSPIFFESource(source)
	backendAddr, _ := listenAndServe(t, backend)
	if _, err := source.Wait(); err != nil {
		t.Fatal(err)
	}

	echo := func(t *testing.T, scheme string, config *Config) *echov1.Backend {
		t.Helper()
		config.BackendURL = []string{scheme + "://" + backendAddr}
		config.ClientTimeout = waitTimeout
		s := NewServer(config, zap.NewNop())
		s.SetSPIFFESource(source)
		if err := s.dialBackends(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		srv, _ := s.newServer()
		res, err := echov1.NewEchoServiceClient(newBufconnClient(t, srv)).Echo(context.Background(), &echov1.EchoRequest{Body: "ping"})
		if err != nil {
			t.Fatalf("Echo returned error %v", err)
		}
		if len(res.GetBackends()) != 1 {
			t.Fatalf("got %d backends, want 1", len(res.GetBackends()))
		}
		return res.GetBackends()[0]
	}

	t.Run("trust domain", func(t *testing.T) {
		if b := echo(t, "grpcs", &Config{SPIFFEBackendMTLS: true}); b.GetHostname() != "backend" || b.GetError() != "" {
			t.Errorf("backend = %v, want an answer from backend", b)
		}
	})

	t.Run("backend ID", func(t *testing.T) {
		b := echo(t, "grpcs", &Config{SPIFFEBackendMTLS: true, SPIFFEBackendIDs: []string{serverID.String()}})
		if b.GetHostname() != "backend" || b.GetError() != "" {
			t.Errorf("backend = %v, want an answer from backend", b)
		}
	})

	failures := []struct {
		name   string
		scheme string
		config Config
		want   string
	}{
		{
			name:   "other backend ID",
			scheme: "grpcs",
			config: Config{SPIFFEBackendMTLS: true, SPIFFEBackendIDs: []string{otherID.String()}},
			want:   "unexpected ID",
		},
		{name: "system roots", scheme: "grpcs", want: "failed to verify certificate"},
		{name: "plaintext", scheme: "grpc", config: Config{SPIFFEBackendMTLS: true}, want: "server preface"},
	}
	for _, tt := range failures {
		t.Run(tt.name, func(t *testing.T) {
			if b := echo(t, tt.scheme, &tt.config); b.GetCode() != "Unavailable" || !strings.Contains(b.GetError(), tt.want) {
				t.Errorf("backend = %v, want Unavailable with %q", b, tt.want)
			}
		})
	}
}

func TestGrpcEchoBackendChain(t *testing.T) {
	leafAddr, _ := listenAndServe(t, NewServer(&Config{Hostname: "leaf"}, zap.NewNop()))
	middleAddr, _ := listenAndServe(t, NewServer(&Config{Hostname: "middle", BackendURL: []string{"grpc://" + leafAddr}}, zap.NewNop()))
	frontendAddr, _ := listenAndServe(t, NewServer(&Config{Hostname: "frontend", BackendURL: []string{"grpc://" + middleAddr}}, zap.NewNop()))

	conn, err := grpc.NewClient(frontendAddr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(math.MaxInt32)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	body := strings.Repeat("a", limits.MaxBodySize)
	res, err := echov1.NewEchoServiceClient(conn).Echo(context.Background(), &echov1.EchoRequest{Body: body})
	if err != nil {
		t.Fatalf("Echo returned error %v", err)
	}
	if size := proto.Size(res); size > len(body)+1<<10 {
		t.Errorf("response is %d bytes, want one body of %d", size, len(body))
	}
	middle := res.GetBackends()
	if len(middle) != 1 || middle[0].GetHostname() != "middle" || middle[0].GetError() != "" {
		t.Fatalf("backends = %v, want an answer from middle", middle)
	}
	leaf := middle[0].GetBackends()
	if len(leaf) != 1 || leaf[0].GetUrl() != "grpc://"+leafAddr || leaf[0].GetHostname() != "leaf" ||
		leaf[0].GetError() != "" || len(leaf[0].GetBackends()) != 0 {
		t.Fatalf("middle backends = %v, want an answer from leaf", leaf)
	}
	wantDuration(t, middle[0])
	wantDuration(t, leaf[0])
}

func TestGrpcEchoBackendCycle(t *testing.T) {
	lnA, lnB := listen(t), listen(t)
	serveListener(t, NewServer(&Config{Hostname: "a", BackendURL: []string{"grpc://" + lnB.Addr().String()}}, zap.NewNop()), lnA)
	serveListener(t, NewServer(&Config{Hostname: "b", BackendURL: []string{"grpc://" + lnA.Addr().String()}}, zap.NewNop()), lnB)

	conn, err := grpc.NewClient(lnA.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	res, err := echov1.NewEchoServiceClient(conn).Echo(context.Background(), &echov1.EchoRequest{Body: "ping"})
	if err != nil {
		t.Fatalf("Echo returned error %v", err)
	}
	backends := res.GetBackends()
	for depth := 1; depth <= limits.MaxEchoDepth; depth++ {
		want := "b"
		if depth%2 == 0 {
			want = "a"
		}
		if len(backends) != 1 || backends[0].GetHostname() != want || backends[0].GetError() != "" {
			t.Fatalf("backends at depth %d = %v, want an answer from %s", depth, backends, want)
		}
		backends = backends[0].GetBackends()
	}
	maxDepthErr := fmt.Sprintf("max echo depth of %d exceeded", limits.MaxEchoDepth)
	if len(backends) != 1 || backends[0].GetError() != maxDepthErr || backends[0].GetDuration() != nil || backends[0].GetBackends() != nil {
		t.Errorf("deepest backends = %v, want the error %q", backends, maxDepthErr)
	}
}

func TestGrpcBackendConfig(t *testing.T) {
	const wantURL = "want grpc://host:port or grpcs://host:port"
	tests := []struct {
		name   string
		config Config
		want   string
	}{
		{
			name:   "SPIFFE mTLS without a source",
			config: Config{BackendURL: []string{"grpcs://backend:9999"}, SPIFFEBackendMTLS: true},
			want:   "--spiffe-backend-mtls requires --spiffe-endpoint-socket",
		},
		{
			name:   "invalid SPIFFE ID",
			config: Config{BackendURL: []string{"grpcs://backend:9999"}, SPIFFEBackendMTLS: true, SPIFFEBackendIDs: []string{"backend"}},
			want:   "--spiffe-backend-ids",
		},
		{name: "no scheme", config: Config{BackendURL: []string{"backend:9999"}}, want: wantURL},
		{name: "http scheme", config: Config{BackendURL: []string{"http://backend:9999"}}, want: wantURL},
		{name: "no host", config: Config{BackendURL: []string{"grpc://:9999"}}, want: wantURL},
		{name: "no port", config: Config{BackendURL: []string{"grpc://backend"}}, want: wantURL},
		{name: "port out of range", config: Config{BackendURL: []string{"grpc://backend:99999"}}, want: wantURL},
		{name: "path", config: Config{BackendURL: []string{"grpc://backend:9999/echo"}}, want: wantURL},
		{name: "credentials", config: Config{BackendURL: []string{"grpc://user:s3cret@backend:9999"}}, want: wantURL},
		{name: "query", config: Config{BackendURL: []string{"grpc://backend:9999?token=s3cret"}}, want: wantURL},
		{name: "second URL", config: Config{BackendURL: []string{"grpc://backend:9999", "s3cret"}}, want: "at index 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewServer(&tt.config, zap.NewNop())
			if tt.config.SPIFFEBackendIDs != nil {
				s.SetSPIFFESource(spiffe.NewSource("unix:///nonexistent.sock", nil, zap.NewNop()))
				t.Cleanup(func() { _ = s.spiffe.Close() })
			}
			err := s.dialBackends()
			t.Cleanup(func() { _ = s.Close() })
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got error %v, want %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("error %q holds the URL", err)
			}
		})
	}
}

func TestGrpcBackendTarget(t *testing.T) {
	// Hosts named like a gRPC resolver scheme must stay hosts.
	for backend, want := range map[string]string{
		"grpc://dns:9999":        "dns:///dns:9999",
		"grpc://unix:9999":       "dns:///unix:9999",
		"GRPCS://Backend.ns:443": "dns:///Backend.ns:443",
		"grpc://[::1]:9999":      "dns:///[::1]:9999",
	} {
		s := NewServer(&Config{BackendURL: []string{backend}}, zap.NewNop())
		if err := s.dialBackends(); err != nil {
			t.Errorf("%s: %v", backend, err)
			continue
		}
		if got := s.backendConns[0].Target(); got != want {
			t.Errorf("%s: target %q, want %q", backend, got, want)
		}
		_ = s.Close()
	}
}
