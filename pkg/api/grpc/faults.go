// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"math/rand"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// faults delays and fails the traced calls as the runtime fault injection,
// --random-delay and --random-error do on the HTTP server.
type faults struct {
	enabled     func() bool
	delay       bool
	unit        time.Duration
	minDelay    int
	maxDelay    int
	randomError bool
	intn        func(n int) int
}

var randomErrorCodes = []codes.Code{codes.Internal, codes.InvalidArgument, codes.Aborted}

func (s *Server) newFaults() *faults {
	unit := time.Second
	if s.config.RandomDelayUnit == "ms" {
		unit = time.Millisecond
	}
	return &faults{
		enabled:     s.faultInjection,
		delay:       s.config.RandomDelay,
		unit:        unit,
		minDelay:    s.config.RandomDelayMin,
		maxDelay:    s.config.RandomDelayMax,
		randomError: s.config.RandomError,
		intn:        rand.Intn,
	}
}

// inject returns the error that fails the call, or nil when the call goes
// on. The delay ends early when ctx is done.
func (f *faults) inject(ctx context.Context, fullMethod string) error {
	if !traced(fullMethod) {
		return nil
	}
	if f.enabled != nil && f.enabled() {
		return status.Error(codes.Internal, "fault injection enabled")
	}
	if f.delay {
		if err := f.wait(ctx); err != nil {
			return err
		}
	}
	if f.randomError && f.intn(3) == 0 {
		return status.Error(randomErrorCodes[f.intn(len(randomErrorCodes))], "random error")
	}
	return nil
}

func (f *faults) wait(ctx context.Context) error {
	delay := f.minDelay
	if f.maxDelay > f.minDelay {
		delay += f.intn(f.maxDelay - f.minDelay)
	}
	timer := time.NewTimer(time.Duration(delay) * f.unit)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return status.FromContextError(ctx.Err()).Err()
	}
}

func (f *faults) unaryInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if err := f.inject(ctx, info.FullMethod); err != nil {
		return nil, err
	}
	return handler(ctx, req)
}

func (f *faults) streamInterceptor(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if err := f.inject(ss.Context(), info.FullMethod); err != nil {
		return err
	}
	return handler(srv, ss)
}
