// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc/filters"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"

	"github.com/stefanprodan/podinfo/v7/pkg/api/limits"
	"github.com/stefanprodan/podinfo/v7/pkg/telemetry"
)

type metrics struct {
	histogram *prometheus.HistogramVec
	counter   *prometheus.CounterVec
}

func newMetrics(reg prometheus.Registerer) *metrics {
	m := &metrics{
		histogram: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Subsystem: "grpc",
			Name:      "request_duration_seconds",
			Help:      "Seconds spent serving gRPC requests.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"method", "status"}),
		counter: prometheus.NewCounterVec(prometheus.CounterOpts{
			Subsystem: "grpc",
			Name:      "requests_total",
			Help:      "The total number of gRPC requests.",
		}, []string{"status"}),
	}
	reg.MustRegister(m.histogram, m.counter)
	return m
}

var defaultMetrics = sync.OnceValue(func() *metrics {
	return newMetrics(prometheus.DefaultRegisterer)
})

func (m *metrics) observe(ctx context.Context, method string, start time.Time, err error) {
	code := status.Code(err).String()
	telemetry.Observe(ctx, m.histogram.WithLabelValues(method, code), time.Since(start).Seconds())
	m.counter.WithLabelValues(code).Inc()
}

func (m *metrics) unaryInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	start := time.Now()
	resp, err := handler(ctx, req)
	m.observe(ctx, info.FullMethod, start, err)
	return resp, err
}

func (m *metrics) streamInterceptor(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	start := time.Now()
	err := handler(srv, ss)
	m.observe(ss.Context(), info.FullMethod, start, err)
	return err
}

func (s *Server) panicError(ctx context.Context, method string, r any) error {
	s.logger.Error("gRPC handler panic",
		zap.String("method", method),
		zap.Any("panic", r),
		zap.Stack("stack"),
		telemetry.Context(ctx))
	return status.Error(codes.Internal, "internal server error")
}

func (s *Server) unaryRecoveryInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = s.panicError(ctx, info.FullMethod, r)
		}
	}()
	return handler(ctx, req)
}

func (s *Server) streamRecoveryInterceptor(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = s.panicError(ss.Context(), info.FullMethod, r)
		}
	}()
	return handler(srv, ss)
}

// maxRecvMsgSize applies to all services. It leaves room for the largest
// body with the longest cache key and the message framing; the handlers
// enforce the exact limits.
const maxRecvMsgSize = limits.MaxBodySize + limits.MaxCacheKeySize + 1<<10

// checkBodySize returns ResourceExhausted for a body over limits.MaxBodySize,
// which the HTTP API rejects with 413.
func checkBodySize(size int) error {
	if size > limits.MaxBodySize {
		return status.Error(codes.ResourceExhausted, "request body too large")
	}
	return nil
}

// traced reports whether the method gets a server span, is counted in the
// cache and is faulted, which leaves out the health checks and reflection.
func traced(fullMethod string) bool {
	return tracedFilter(&stats.RPCTagInfo{FullMethodName: fullMethod})
}

var tracedFilter = filters.None(filters.HealthCheck(), filters.ServicePrefix("grpc.reflection."))

// track counts a traced call in the cache under the name of its server
// span, without waiting for the cache.
func (s *Server) track(ctx context.Context, fullMethod string) {
	if traced(fullMethod) {
		s.tracker.Track(ctx, strings.TrimPrefix(fullMethod, "/"))
	}
}

func (s *Server) unaryTrackInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	s.track(ctx, info.FullMethod)
	return handler(ctx, req)
}

func (s *Server) streamTrackInterceptor(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	s.track(ss.Context(), info.FullMethod)
	return handler(srv, ss)
}

func (s *Server) serverOptions(m *metrics) []grpc.ServerOption {
	unary := []grpc.UnaryServerInterceptor{m.unaryInterceptor, s.unaryRecoveryInterceptor}
	stream := []grpc.StreamServerInterceptor{m.streamInterceptor, s.streamRecoveryInterceptor}
	if s.tracker != nil {
		unary = append(unary, s.unaryTrackInterceptor)
		stream = append(stream, s.streamTrackInterceptor)
	}
	f := s.newFaults()
	unary = append(unary, s.unaryHostnameInterceptor, f.unaryInterceptor)
	stream = append(stream, f.streamInterceptor)
	return []grpc.ServerOption{
		grpc.MaxRecvMsgSize(maxRecvMsgSize),
		grpc.StatsHandler(otelgrpc.NewServerHandler(otelgrpc.WithFilter(tracedFilter))),
		grpc.ChainUnaryInterceptor(unary...),
		grpc.ChainStreamInterceptor(stream...),
	}
}
