// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
	grpcstatus "google.golang.org/grpc/status"

	echov1 "github.com/stefanprodan/podinfo/v7/pkg/api/grpc/echo/v1"
	statusv1 "github.com/stefanprodan/podinfo/v7/pkg/api/grpc/status/v1"
	"github.com/stefanprodan/podinfo/v7/pkg/tracker"
)

type panicEchoServer struct {
	echov1.UnimplementedEchoServiceServer
}

func (panicEchoServer) Echo(context.Context, *echov1.EchoRequest) (*echov1.EchoResponse, error) {
	panic("boom")
}

type panicHealthServer struct {
	*health.Server
}

func (panicHealthServer) Watch(*grpc_health_v1.HealthCheckRequest, grpc_health_v1.Health_WatchServer) error {
	panic("boom")
}

func newInstrumentedServer(m *metrics) *grpc.Server {
	s := &Server{logger: zap.NewNop(), config: &Config{}}
	srv := grpc.NewServer(s.serverOptions(m)...)
	echov1.RegisterEchoServiceServer(srv, panicEchoServer{})
	statusv1.RegisterStatusServiceServer(srv, &statusServer{config: s.config, logger: s.logger})
	grpc_health_v1.RegisterHealthServer(srv, panicHealthServer{health.NewServer()})
	reflection.Register(srv)
	return srv
}

func histogram(t *testing.T, m *metrics, method string, code codes.Code) *dto.Histogram {
	t.Helper()

	h, ok := m.histogram.WithLabelValues(method, code.String()).(prometheus.Metric)
	if !ok {
		t.Fatal("histogram is not a prometheus.Metric")
	}
	var metric dto.Metric
	if err := h.Write(&metric); err != nil {
		t.Fatalf("histogram write %v", err)
	}
	return metric.GetHistogram()
}

func histogramCount(t *testing.T, m *metrics, method string, code codes.Code) uint64 {
	t.Helper()

	return histogram(t, m, method, code).GetSampleCount()
}

func TestGrpcMetrics(t *testing.T) {
	const method = "/status.v1.StatusService/Status"
	m := newMetrics(prometheus.NewRegistry())
	client := statusv1.NewStatusServiceClient(newBufconnClient(t, newInstrumentedServer(m)))

	_, err := client.Status(context.Background(), &statusv1.StatusRequest{Code: "NotFound"})
	if grpcstatus.Code(err) != codes.NotFound {
		t.Fatalf("Status returned %v, want %v", err, codes.NotFound)
	}

	if got := testutil.ToFloat64(m.counter.WithLabelValues(codes.NotFound.String())); got != 1 {
		t.Errorf("grpc_requests_total{status=NotFound} = %v, want 1", got)
	}
	if got := histogramCount(t, m, method, codes.NotFound); got != 1 {
		t.Errorf("grpc_request_duration_seconds{method=%s,status=NotFound} count = %v, want 1", method, got)
	}
}

func TestGrpcUnaryRecovery(t *testing.T) {
	const method = "/echo.v1.EchoService/Echo"
	m := newMetrics(prometheus.NewRegistry())
	conn := newBufconnClient(t, newInstrumentedServer(m))

	_, err := echov1.NewEchoServiceClient(conn).Echo(context.Background(), &echov1.EchoRequest{Body: "test"})
	if grpcstatus.Code(err) != codes.Internal {
		t.Fatalf("Echo returned %v, want %v", err, codes.Internal)
	}

	if got := histogramCount(t, m, method, codes.Internal); got != 1 {
		t.Errorf("grpc_request_duration_seconds{method=%s,status=Internal} count = %v, want 1", method, got)
	}

	assertHealth(t, grpc_health_v1.NewHealthClient(conn), "", grpc_health_v1.HealthCheckResponse_SERVING)
}

func TestGrpcStreamRecovery(t *testing.T) {
	const method = "/grpc.health.v1.Health/Watch"
	m := newMetrics(prometheus.NewRegistry())
	client := grpc_health_v1.NewHealthClient(newBufconnClient(t, newInstrumentedServer(m)))

	stream, err := client.Watch(context.Background(), &grpc_health_v1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("Watch returned error %v", err)
	}
	if _, err := stream.Recv(); grpcstatus.Code(err) != codes.Internal {
		t.Fatalf("Watch Recv returned %v, want %v", err, codes.Internal)
	}

	if got := histogramCount(t, m, method, codes.Internal); got != 1 {
		t.Errorf("grpc_request_duration_seconds{method=%s,status=Internal} count = %v, want 1", method, got)
	}

	assertHealth(t, client, "", grpc_health_v1.HealthCheckResponse_SERVING)
}

func TestGrpcTracing(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		_ = tp.Shutdown(context.Background())
	})

	srv := newInstrumentedServer(newMetrics(prometheus.NewRegistry()))
	conn := newBufconnClient(t, srv)
	assertHealth(t, grpc_health_v1.NewHealthClient(conn), "", grpc_health_v1.HealthCheckResponse_SERVING)
	if _, err := statusv1.NewStatusServiceClient(conn).Status(context.Background(), &statusv1.StatusRequest{Code: "Ok"}); err != nil {
		t.Fatalf("Status returned error %v", err)
	}
	srv.GracefulStop()

	spans := exporter.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("got %d spans, want 1", len(spans))
	}
	if got, want := spans[0].Name, "status.v1.StatusService/Status"; got != want {
		t.Errorf("span name %q, want %q", got, want)
	}
	if got := spans[0].SpanKind; got != trace.SpanKindServer {
		t.Errorf("span kind %v, want %v", got, trace.SpanKindServer)
	}
}

func histogramExemplars(t *testing.T, m *metrics, method string, code codes.Code) (uint64, []map[string]string) {
	t.Helper()

	h := histogram(t, m, method, code)
	var exemplars []map[string]string
	for _, b := range h.GetBucket() {
		if e := b.GetExemplar(); e != nil {
			labels := map[string]string{}
			for _, l := range e.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			exemplars = append(exemplars, labels)
		}
	}
	return h.GetSampleCount(), exemplars
}

func listServices(t *testing.T, conn *grpc.ClientConn) {
	t.Helper()
	stream, err := grpc_reflection_v1.NewServerReflectionClient(conn).ServerReflectionInfo(context.Background())
	if err != nil {
		t.Fatalf("ServerReflectionInfo returned error %v", err)
	}
	req := &grpc_reflection_v1.ServerReflectionRequest{
		MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_ListServices{},
	}
	if err := stream.Send(req); err != nil {
		t.Fatalf("ServerReflectionInfo Send returned %v", err)
	}
	if _, err := stream.Recv(); err != nil {
		t.Fatalf("ServerReflectionInfo Recv returned %v", err)
	}
	if err := stream.CloseSend(); err != nil {
		t.Fatalf("ServerReflectionInfo CloseSend returned %v", err)
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("ServerReflectionInfo Recv returned %v, want EOF", err)
	}
}

func TestGrpcExemplars(t *testing.T) {
	calls := []struct {
		method string
		code   codes.Code
		traced bool
	}{
		{method: "/status.v1.StatusService/Status", code: codes.OK, traced: true},
		{method: "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo", code: codes.OK},
		{method: "/grpc.health.v1.Health/Watch", code: codes.Internal},
	}
	tests := []struct {
		name         string
		sampler      sdktrace.Sampler
		wantExemplar bool
	}{
		{name: "sampled", sampler: sdktrace.ParentBased(sdktrace.AlwaysSample()), wantExemplar: true},
		{name: "not sampled", sampler: sdktrace.NeverSample()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exporter := tracetest.NewInMemoryExporter()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(tt.sampler), sdktrace.WithSyncer(exporter))
			reader := sdkmetric.NewManualReader()
			mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			prevTP, prevMP := otel.GetTracerProvider(), otel.GetMeterProvider()
			otel.SetTracerProvider(tp)
			otel.SetMeterProvider(mp)
			t.Cleanup(func() {
				otel.SetTracerProvider(prevTP)
				otel.SetMeterProvider(prevMP)
				_ = tp.Shutdown(context.Background())
				_ = mp.Shutdown(context.Background())
			})

			m := newMetrics(prometheus.NewRegistry())
			srv := newInstrumentedServer(m)
			conn := newBufconnClient(t, srv)
			if _, err := statusv1.NewStatusServiceClient(conn).Status(context.Background(), &statusv1.StatusRequest{Code: "Ok"}); err != nil {
				t.Fatalf("Status returned error %v", err)
			}
			stream, err := grpc_health_v1.NewHealthClient(conn).Watch(context.Background(), &grpc_health_v1.HealthCheckRequest{})
			if err != nil {
				t.Fatalf("Watch returned error %v", err)
			}
			if _, err := stream.Recv(); grpcstatus.Code(err) != codes.Internal {
				t.Fatalf("Watch Recv returned %v, want %v", err, codes.Internal)
			}
			listServices(t, conn)
			srv.GracefulStop()

			spans := map[string]trace.SpanContext{}
			for _, s := range exporter.GetSpans() {
				spans["/"+s.Name] = s.SpanContext
			}
			for _, c := range calls {
				count, exemplars := histogramExemplars(t, m, c.method, c.code)
				if count != 1 {
					t.Errorf("%s: sample count %d, want 1", c.method, count)
				}
				if _, ok := spans[c.method]; ok && !c.traced {
					t.Errorf("%s: got a span, want none", c.method)
				}
				if !tt.wantExemplar || !c.traced {
					if len(exemplars) != 0 {
						t.Errorf("%s: got exemplars %v, want none", c.method, exemplars)
					}
					continue
				}
				sc, ok := spans[c.method]
				if !ok || len(exemplars) != 1 {
					t.Fatalf("%s: got span %v and %d exemplars, want one each", c.method, ok, len(exemplars))
				}
				if got, want := exemplars[0]["trace_id"], sc.TraceID().String(); got != want {
					t.Errorf("%s: trace_id %q, want %q", c.method, got, want)
				}
				if got, want := exemplars[0]["span_id"], sc.SpanID().String(); got != want {
					t.Errorf("%s: span_id %q, want %q", c.method, got, want)
				}
			}

			var rm metricdata.ResourceMetrics
			if err := reader.Collect(context.Background(), &rm); err != nil {
				t.Fatal(err)
			}
			var methods []string
			for _, sm := range rm.ScopeMetrics {
				for _, metric := range sm.Metrics {
					if metric.Name != "rpc.server.call.duration" {
						continue
					}
					hist, ok := metric.Data.(metricdata.Histogram[float64])
					if !ok {
						t.Fatalf("metric data is %T, want a float64 histogram", metric.Data)
					}
					for _, dp := range hist.DataPoints {
						method, _ := dp.Attributes.Value("rpc.method")
						methods = append(methods, method.AsString())
					}
				}
			}
			if len(methods) != 1 || methods[0] != "status.v1.StatusService/Status" {
				t.Errorf("rpc.server.call.duration recorded for %v, want only status.v1.StatusService/Status", methods)
			}
		})
	}
}

func TestGrpcTrackInterceptors(t *testing.T) {
	m := miniredis.RunT(t)
	client := redis.NewUniversalClient(tracker.Options(&redis.UniversalOptions{Addrs: []string{m.Addr()}}))
	tr := tracker.New(client, "podinfo-0", zap.NewNop())
	t.Cleanup(func() { _ = tr.Close() })
	s := &Server{logger: zap.NewNop(), config: &Config{}, tracker: tr}
	srv, _ := s.newServer()
	conn := newBufconnClient(t, srv)
	ctx := context.Background()

	for range 2 {
		if _, err := echov1.NewEchoServiceClient(conn).Echo(ctx, &echov1.EchoRequest{Body: "test"}); err != nil {
			t.Fatalf("Echo returned %v", err)
		}
	}
	if _, err := grpc_health_v1.NewHealthClient(conn).Check(ctx, &grpc_health_v1.HealthCheckRequest{}); err != nil {
		t.Fatalf("Check returned %v", err)
	}
	stream, err := grpc_reflection_v1.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
	if err != nil {
		t.Fatalf("ServerReflectionInfo returned %v", err)
	}
	_ = stream.CloseSend()
	_, _ = stream.Recv()
	if err := tr.Close(); err != nil {
		t.Fatalf("Close returned %v", err)
	}

	fields, _ := m.HKeys("requests:podinfo-0")
	if len(fields) != 1 || m.HGet("requests:podinfo-0", "echo.v1.EchoService/Echo") != "2" {
		t.Errorf("request counts have fields %v with Echo at %q, want only Echo at 2",
			fields, m.HGet("requests:podinfo-0", "echo.v1.EchoService/Echo"))
	}
}

func TestGrpcFaultInjection(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewUniversalClient(tracker.Options(&redis.UniversalOptions{Addrs: []string{mr.Addr()}}))
	tr := tracker.New(client, "podinfo-0", zap.NewNop())
	t.Cleanup(func() { _ = tr.Close() })
	s := &Server{logger: zap.NewNop(), config: &Config{Hostname: "podinfo-0"}, tracker: tr}
	s.SetFaultInjection(func() bool { return true })
	m := newMetrics(prometheus.NewRegistry())
	srv := grpc.NewServer(s.serverOptions(m)...)
	echov1.RegisterEchoServiceServer(srv, &echoServer{config: s.config, logger: s.logger})
	healthSrv := health.NewServer()
	grpc_health_v1.RegisterHealthServer(srv, healthSrv)
	reflection.Register(srv)
	conn := newBufconnClient(t, srv)

	var header metadata.MD
	_, err := echov1.NewEchoServiceClient(conn).Echo(context.Background(), &echov1.EchoRequest{Body: "test"}, grpc.Header(&header))
	wantCode(t, "Echo", err, codes.Internal)
	if got := strings.Join(header.Get("x-hostname"), ","); got != "podinfo-0" {
		t.Errorf("x-hostname header = %q, want podinfo-0", got)
	}
	assertHealth(t, grpc_health_v1.NewHealthClient(conn), "", grpc_health_v1.HealthCheckResponse_SERVING)
	listServices(t, conn)
	if err := tr.Close(); err != nil {
		t.Fatalf("Close returned %v", err)
	}

	if got := testutil.ToFloat64(m.counter.WithLabelValues(codes.Internal.String())); got != 1 {
		t.Errorf("grpc_requests_total{status=Internal} = %v, want 1", got)
	}
	if got := mr.HGet("requests:podinfo-0", "echo.v1.EchoService/Echo"); got != "1" {
		t.Errorf("Echo request count %q, want 1", got)
	}
}
