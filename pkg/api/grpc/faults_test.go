// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const faultedMethod = "/status.v1.StatusService/Status"

// draws returns an intn that answers with the given values in order and
// fails the test on an extra draw or a draw out of a range other than n.
func draws(t *testing.T, n int, values ...int) func(int) int {
	t.Helper()
	t.Cleanup(func() {
		if len(values) != 0 {
			t.Errorf("%d draws left unused", len(values))
		}
	})
	return func(got int) int {
		if len(values) == 0 {
			t.Fatal("unexpected draw")
		}
		if got != n {
			t.Errorf("draw out of %d, want %d", got, n)
		}
		v := values[0]
		values = values[1:]
		return v
	}
}

// callUnary calls the unary interceptor of f and reports whether the handler
// ran and the error.
func callUnary(ctx context.Context, f *faults, method string) (bool, error) {
	called := false
	_, err := f.unaryInterceptor(ctx, nil, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) {
		called = true
		return nil, nil
	})
	return called, err
}

type fakeServerStream struct {
	grpc.ServerStream
	t *testing.T
}

func (s fakeServerStream) Context() context.Context {
	return s.t.Context()
}

// callStream calls the stream interceptor of f with the test context and
// reports whether the handler ran and the error.
func callStream(t *testing.T, f *faults, method string) (bool, error) {
	t.Helper()
	called := false
	err := f.streamInterceptor(nil, fakeServerStream{t: t}, &grpc.StreamServerInfo{FullMethod: method}, func(any, grpc.ServerStream) error {
		called = true
		return nil
	})
	return called, err
}

func TestFaultsDelay(t *testing.T) {
	tests := []struct {
		name     string
		config   Config
		draws    []int
		wantWait time.Duration
	}{
		{name: "seconds", config: Config{RandomDelayUnit: "s", RandomDelayMin: 1, RandomDelayMax: 4}, draws: []int{2}, wantWait: 3 * time.Second},
		{name: "milliseconds", config: Config{RandomDelayUnit: "ms", RandomDelayMin: 100, RandomDelayMax: 300}, draws: []int{50}, wantWait: 150 * time.Millisecond},
		{name: "min equal to max", config: Config{RandomDelayUnit: "s", RandomDelayMin: 2, RandomDelayMax: 2}, wantWait: 2 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tt.config.RandomDelay = true
				f := (&Server{config: &tt.config}).newFaults()
				f.intn = draws(t, tt.config.RandomDelayMax-tt.config.RandomDelayMin, tt.draws...)
				start := time.Now()

				called, err := callUnary(t.Context(), f, faultedMethod)

				if err != nil || !called {
					t.Fatalf("got error %v and handler called %v, want the handler", err, called)
				}
				if elapsed := time.Since(start); elapsed != tt.wantWait {
					t.Errorf("got delay %v, want %v", elapsed, tt.wantWait)
				}
			})
		})
	}
}

func TestFaultsDelayContext(t *testing.T) {
	tests := []struct {
		name     string
		ctx      func(context.Context) (context.Context, context.CancelFunc)
		want     codes.Code
		wantWait time.Duration
	}{
		{
			name: "deadline exceeded",
			ctx: func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithTimeout(ctx, 500*time.Millisecond)
			},
			want:     codes.DeadlineExceeded,
			wantWait: 500 * time.Millisecond,
		},
		{
			name: "canceled",
			ctx: func(ctx context.Context) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(ctx)
				time.AfterFunc(300*time.Millisecond, cancel)
				return ctx, cancel
			},
			want:     codes.Canceled,
			wantWait: 300 * time.Millisecond,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &faults{delay: true, unit: time.Second, minDelay: 1, maxDelay: 1}
				ctx, cancel := tt.ctx(t.Context())
				defer cancel()
				start := time.Now()

				called, err := callUnary(ctx, f, faultedMethod)

				if elapsed := time.Since(start); elapsed != tt.wantWait {
					t.Errorf("returned after %v, want %v", elapsed, tt.wantWait)
				}
				wantCode(t, "interceptor", err, tt.want)
				if called {
					t.Error("handler called")
				}
			})
		})
	}
}

func TestFaultsRandomError(t *testing.T) {
	tests := []struct {
		name  string
		draws []int
		want  codes.Code
	}{
		{name: "internal", draws: []int{0, 0}, want: codes.Internal},
		{name: "invalid argument", draws: []int{0, 1}, want: codes.InvalidArgument},
		{name: "aborted", draws: []int{0, 2}, want: codes.Aborted},
		{name: "passed through", draws: []int{1}, want: codes.OK},
		{name: "passed through on the last draw", draws: []int{2}, want: codes.OK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &faults{delay: true, unit: time.Second, minDelay: 1, maxDelay: 1, randomError: true, intn: draws(t, 3, tt.draws...)}
				start := time.Now()

				called, err := callUnary(t.Context(), f, faultedMethod)

				if elapsed := time.Since(start); elapsed != time.Second {
					t.Errorf("returned after %v, want the delay of 1s", elapsed)
				}
				wantCode(t, "interceptor", err, tt.want)
				if called != (tt.want == codes.OK) {
					t.Errorf("handler called %v with %v", called, err)
				}
				if msg := status.Convert(err).Message(); err != nil && msg != "random error" {
					t.Errorf("got message %q, want random error", msg)
				}
			})
		})
	}
}

func TestFaultsInjection(t *testing.T) {
	tests := []struct {
		name    string
		enabled func() bool
		want    codes.Code
	}{
		{name: "enabled", enabled: func() bool { return true }, want: codes.Internal},
		{name: "disabled", enabled: func() bool { return false }, want: codes.OK},
		{name: "unset", want: codes.OK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &faults{enabled: tt.enabled, delay: true, unit: time.Second, minDelay: 1, maxDelay: 1}
				start := time.Now()

				called, err := callUnary(t.Context(), f, faultedMethod)

				wantCode(t, "interceptor", err, tt.want)
				if called != (tt.want == codes.OK) {
					t.Errorf("handler called %v with %v", called, err)
				}
				if tt.want == codes.OK {
					return
				}
				if msg := status.Convert(err).Message(); msg != "fault injection enabled" {
					t.Errorf("got message %q, want fault injection enabled", msg)
				}
				if elapsed := time.Since(start); elapsed != 0 {
					t.Errorf("returned after %v, want at once", elapsed)
				}
			})
		})
	}
}

func TestFaultsExempt(t *testing.T) {
	methods := []string{
		"/grpc.health.v1.Health/Check",
		"/grpc.health.v1.Health/Watch",
		"/grpc.reflection.v1.ServerReflection/ServerReflectionInfo",
	}
	f := &faults{
		enabled:     func() bool { return true },
		delay:       true,
		unit:        time.Hour,
		minDelay:    1,
		maxDelay:    1,
		randomError: true,
		intn:        func(int) int { return 0 },
	}
	for _, method := range methods {
		t.Run(method, func(t *testing.T) {
			if called, err := callUnary(t.Context(), f, method); err != nil || !called {
				t.Errorf("unary: got error %v and handler called %v, want the handler", err, called)
			}
			if called, err := callStream(t, f, method); err != nil || !called {
				t.Errorf("stream: got error %v and handler called %v, want the handler", err, called)
			}
		})
	}
}

func TestFaultsStream(t *testing.T) {
	f := &faults{enabled: func() bool { return true }}

	called, err := callStream(t, f, faultedMethod)

	wantCode(t, "interceptor", err, codes.Internal)
	if called {
		t.Error("handler called")
	}
}
