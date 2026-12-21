// Copyright 2023 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	echov1 "github.com/stefanprodan/podinfo/v7/pkg/api/grpc/echo/v1"
	"github.com/stefanprodan/podinfo/v7/pkg/api/limits"
	"github.com/stefanprodan/podinfo/v7/pkg/telemetry"
	"github.com/stefanprodan/podinfo/v7/pkg/version"
)

type echoServer struct {
	echov1.UnimplementedEchoServiceServer
	config   *Config
	logger   *zap.Logger
	backends []echoBackend
}

// echoBackend is the Echo client of one --grpc-backend-url.
type echoBackend struct {
	url    string
	client echov1.EchoServiceClient
}

// Echo returns the body and the hostname, and calls Echo on every backend
// concurrently, reporting each call with the backends it called in
// --grpc-backend-url order. At limits.MaxEchoDepth of x-echo-depth it reports
// the backends as failed without calling them.
func (s *echoServer) Echo(ctx context.Context, req *echov1.EchoRequest) (*echov1.EchoResponse, error) {
	if err := checkBodySize(len(req.GetBody())); err != nil {
		return nil, err
	}
	s.logger.Debug("received message body from client", bodyField("body", req.GetBody()), telemetry.Context(ctx))
	res := &echov1.EchoResponse{Body: req.GetBody(), Hostname: s.config.Hostname}
	if len(s.backends) == 0 {
		return res, nil
	}

	depth := echoDepth(ctx)
	md := metadata.Pairs(
		"x-api-version", version.VERSION,
		"x-api-revision", version.REVISION,
		"x-echo-depth", strconv.Itoa(depth+1))
	if ids := metadata.ValueFromIncomingContext(ctx, "x-request-id"); len(ids) > 0 {
		md.Set("x-request-id", ids[0])
	}
	callCtx := metadata.NewOutgoingContext(ctx, md)
	if s.config.ClientTimeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(callCtx, s.config.ClientTimeout)
		defer cancel()
	}

	span := trace.SpanFromContext(ctx)
	res.Backends = make([]*echov1.Backend, len(s.backends))
	var wg sync.WaitGroup
	for i, b := range s.backends {
		entry := &echov1.Backend{Url: b.url}
		res.Backends[i] = entry
		if depth >= limits.MaxEchoDepth {
			s.logger.Error("backend call failed", zap.Error(errMaxEchoDepth), zap.String("url", b.url), telemetry.Context(ctx))
			span.RecordError(errMaxEchoDepth)
			entry.Error = errMaxEchoDepth.Error()
			continue
		}
		wg.Go(func() {
			var header metadata.MD
			start := time.Now()
			r, err := b.client.Echo(callCtx, &echov1.EchoRequest{Body: req.GetBody()}, grpc.Header(&header))
			entry.Duration = durationpb.New(time.Since(start))
			if hostnames := header.Get("x-hostname"); len(hostnames) > 0 {
				entry.Hostname = hostnames[0]
			}
			if err != nil {
				if ctx.Err() == nil {
					s.logger.Error("backend call failed", zap.Error(err), zap.String("url", b.url), telemetry.Context(ctx))
					span.RecordError(err)
				}
				st := status.Convert(err)
				entry.Code = st.Code().String()
				entry.Error = st.Message()
				return
			}
			s.logger.Debug(
				"payload received from backend",
				bodyField("response", r.GetBody()),
				zap.String("url", b.url),
				telemetry.Context(ctx))
			entry.Backends = r.GetBackends()
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	return res, nil
}

// unaryHostnameInterceptor sends the hostname as the x-hostname header of
// Echo, also when the call fails before the handler.
func (s *Server) unaryHostnameInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if info.FullMethod == echov1.EchoService_Echo_FullMethodName {
		_ = grpc.SetHeader(ctx, metadata.Pairs("x-hostname", s.config.Hostname))
	}
	return handler(ctx, req)
}

var errMaxEchoDepth = fmt.Errorf("max echo depth of %d exceeded", limits.MaxEchoDepth)

// echoDepth returns the x-echo-depth of the call, 0 when it is missing,
// invalid or negative.
func echoDepth(ctx context.Context) int {
	values := metadata.ValueFromIncomingContext(ctx, "x-echo-depth")
	if len(values) == 0 {
		return 0
	}
	depth, err := strconv.Atoi(values[0])
	if err != nil || depth < 0 {
		return 0
	}
	return depth
}

// bodyField returns the body as a log field, or only its size when it is
// over limits.MaxLoggedPayloadSize.
func bodyField(key, body string) zap.Field {
	if len(body) > limits.MaxLoggedPayloadSize {
		return zap.Int(key+"_size", len(body))
	}
	return zap.String(key, body)
}
