// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	echov1 "github.com/stefanprodan/podinfo/v7/pkg/api/grpc/echo/v1"
	"github.com/stefanprodan/podinfo/v7/pkg/api/limits"
)

// echoConnectParams are the connect parameters of the podinfo gRPC backend
// client, so that calls recover within 5s after the server comes back and
// fail within 2s when the server drops the connects.
var echoConnectParams = grpc.ConnectParams{
	Backoff:           backoff.Config{BaseDelay: time.Second, Multiplier: 1.6, Jitter: 0.2, MaxDelay: 5 * time.Second},
	MinConnectTimeout: 2 * time.Second,
}

type grpcSender struct {
	*connPool[*grpc.ClientConn]
	body string
	md   metadata.MD
}

// newGRPCSender returns a sender that calls echo.v1.EchoService/Echo on
// address. The connections start connecting before the first call, and a
// connection made on reconnect is used once it is ready, within the
// MinConnectTimeout of connectParams. Calls are not retried, and responses up
// to limits.MaxBackendResponseSize are read. A Host header sets the
// authority, which is also the TLS server name, instead of being sent as
// metadata.
func newGRPCSender(address string, opts *echoOptions, connectParams grpc.ConnectParams) (*grpcSender, error) {
	creds, err := grpcCredentials(opts.tls, opts.skipVerify, opts.cert, opts.key)
	if err != nil {
		return nil, err
	}
	header, err := parseEchoHeaders(opts.headers)
	if err != nil {
		return nil, err
	}
	dialOpts := []grpc.DialOption{
		creds,
		grpc.WithConnectParams(connectParams),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 10 * time.Second, Timeout: 5 * time.Second}),
		grpc.WithDisableRetry(),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(limits.MaxBackendResponseSize)),
	}
	if hosts := header.Values("Host"); len(hosts) > 0 {
		if hosts[0] == "" {
			return nil, errors.New("--header Host must not be empty")
		}
		dialOpts = append(dialOpts, grpc.WithAuthority(hosts[0]))
		header.Del("Host")
	}
	md := metadata.MD{}
	for key, values := range header {
		md.Append(key, values...)
	}
	pool, err := newConnPool(opts.connections, func() (*grpc.ClientConn, error) {
		conn, err := grpc.NewClient(address, dialOpts...)
		if err != nil {
			return nil, err
		}
		conn.Connect()
		return conn, nil
	}, func(ctx context.Context, conn *grpc.ClientConn) error {
		ctx, cancel := context.WithTimeout(ctx, connectParams.MinConnectTimeout)
		defer cancel()
		return waitReady(ctx, conn)
	}, func(conn *grpc.ClientConn) { _ = conn.Close() })
	if err != nil {
		return nil, err
	}
	return &grpcSender{connPool: pool, body: opts.body, md: md}, nil
}

// waitReady waits until conn is ready, or returns an error with its state
// when ctx is done first.
func waitReady(ctx context.Context, conn *grpc.ClientConn) error {
	for {
		state := conn.GetState()
		switch state {
		case connectivity.Ready:
			return nil
		case connectivity.Idle:
			conn.Connect()
		default:
		}
		if !conn.WaitForStateChange(ctx, state) {
			return fmt.Errorf("new connection not ready, state %s: %w", state, ctx.Err())
		}
	}
}

// send returns the name of the gRPC status code and the failed backend calls
// of the response. Only OK is a success.
func (s *grpcSender) send(ctx context.Context) (string, []backendFailure, error) {
	conn, release := s.acquire()
	defer release()

	ctx = metadata.NewOutgoingContext(ctx, s.md)
	res, err := echov1.NewEchoServiceClient(conn).Echo(ctx, &echov1.EchoRequest{Body: s.body})
	return status.Code(err).String(), appendGRPCFailures(nil, res.GetBackends()), err
}

// appendGRPCFailures appends the entries with an error, depth first.
func appendGRPCFailures(failures []backendFailure, backends []*echov1.Backend) []backendFailure {
	for _, b := range backends {
		if b.GetError() != "" {
			failures = append(failures, backendFailure{url: b.GetUrl(), err: b.GetError()})
		}
		failures = appendGRPCFailures(failures, b.GetBackends())
	}
	return failures
}
