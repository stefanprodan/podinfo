// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// fakeSender calls onSend and then answers after latency, or with the
// request context error when the context is done first. Its reconnect
// returns the result of onReconnect.
type fakeSender struct {
	latency     time.Duration
	result      func(n int) (string, []backendFailure, error)
	onSend      func()
	onReconnect func(ctx context.Context) error

	mu                    sync.Mutex
	start                 time.Time
	calls                 []time.Duration
	reconnects            []time.Duration
	reconnecting          bool
	closed                bool
	closedWhileReconnects bool
}

func newFakeSender(latency time.Duration) *fakeSender {
	return &fakeSender{latency: latency, start: time.Now()}
}

func (s *fakeSender) send(ctx context.Context) (string, []backendFailure, error) {
	s.mu.Lock()
	n := len(s.calls)
	s.calls = append(s.calls, time.Since(s.start))
	s.mu.Unlock()
	if s.onSend != nil {
		s.onSend()
	}

	select {
	case <-time.After(s.latency):
	case <-ctx.Done():
		return "canceled", nil, ctx.Err()
	}
	if s.result != nil {
		return s.result(n)
	}
	return "200", nil, nil
}

func (s *fakeSender) reconnect(ctx context.Context) error {
	s.mu.Lock()
	s.reconnects = append(s.reconnects, time.Since(s.start))
	s.reconnecting = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.reconnecting = false
	}()
	if s.onReconnect != nil {
		return s.onReconnect(ctx)
	}
	return nil
}

func (s *fakeSender) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.closedWhileReconnects = s.reconnecting
}

func observeLogs(t *testing.T, opts ...zap.Option) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(zapcore.InfoLevel)
	prev := logger
	logger = zap.New(core, opts...)
	t.Cleanup(func() { logger = prev })
	return logs
}

func testEchoOptions() *echoOptions {
	return &echoOptions{
		rate:        10,
		maxInflight: 100,
		timeout:     5 * time.Second,
		interval:    time.Minute,
		connections: 1,
	}
}

// runEchoFor runs the echo loop for d, which is not a multiple of the 100ms
// ticker period of testEchoOptions, so that the last tick is not racing the
// end of the run.
func runEchoFor(t *testing.T, d time.Duration, opts *echoOptions, sender echoSender) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	runEcho(ctx, opts, sender)
}

func totalStats(t *testing.T, logs *observer.ObservedLogs) map[string]any {
	t.Helper()
	entries := logs.FilterMessage("total stats").All()
	if len(entries) != 1 {
		t.Fatalf("got %d total stats entries, want 1", len(entries))
	}
	return entries[0].ContextMap()
}

func assertCounts(t *testing.T, stats map[string]any, sent, ok, failed, dropped int64) {
	t.Helper()
	got := []any{stats["sent"], stats["ok"], stats["failed"], stats["dropped"]}
	want := []any{sent, ok, failed, dropped}
	if !slices.Equal(got, want) {
		t.Errorf("got sent, ok, failed, dropped %v, want %v", got, want)
	}
}

func TestRunEchoPacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := observeLogs(t)
		sender := newFakeSender(10 * time.Millisecond)
		start := time.Now()

		runEchoFor(t, 1050*time.Millisecond, testEchoOptions(), sender)

		if elapsed := time.Since(start); elapsed != 1050*time.Millisecond {
			t.Errorf("got run time %v, want 1.05s", elapsed)
		}
		want := make([]time.Duration, 0, 11)
		for i := range 11 {
			want = append(want, time.Duration(i)*100*time.Millisecond)
		}
		if !slices.Equal(sender.calls, want) {
			t.Errorf("got requests at %v, want %v", sender.calls, want)
		}
		if !sender.closed {
			t.Error("sender not closed")
		}
		stats := totalStats(t, logs)
		assertCounts(t, stats, 11, 11, 0, 0)
		if p50, _ := stats["p50"].(time.Duration); p50 < 10*time.Millisecond || p50 > 12*time.Millisecond {
			t.Errorf("got p50 %v, want the bucket bound of 10ms", stats["p50"])
		}
	})
}

func TestRunEchoContextCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := observeLogs(t)
		sender := newFakeSender(0)
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(550*time.Millisecond, cancel)
		start := time.Now()

		runEcho(ctx, testEchoOptions(), sender)

		if elapsed := time.Since(start); elapsed != 550*time.Millisecond {
			t.Errorf("got run time %v, want 550ms", elapsed)
		}
		assertCounts(t, totalStats(t, logs), 6, 6, 0, 0)
	})
}

func TestRunEchoDrops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := observeLogs(t)
		sender := newFakeSender(950 * time.Millisecond)
		opts := testEchoOptions()
		opts.maxInflight = 2

		runEchoFor(t, 1050*time.Millisecond, opts, sender)

		want := []time.Duration{0, 100 * time.Millisecond, time.Second}
		if !slices.Equal(sender.calls, want) {
			t.Errorf("got requests at %v, want %v", sender.calls, want)
		}
		assertCounts(t, totalStats(t, logs), 3, 3, 0, 8)
	})
}

func TestRunEchoDrainsInflight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := observeLogs(t)
		sender := newFakeSender(2 * time.Second)
		start := time.Now()

		runEchoFor(t, 1050*time.Millisecond, testEchoOptions(), sender)

		if elapsed := time.Since(start); elapsed != 3*time.Second {
			t.Errorf("got run time %v, want 3s", elapsed)
		}
		assertCounts(t, totalStats(t, logs), 11, 11, 0, 0)
	})
}

func TestRunEchoTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := observeLogs(t)
		sender := newFakeSender(2 * time.Second)
		opts := testEchoOptions()
		opts.timeout = time.Second

		runEchoFor(t, 1050*time.Millisecond, opts, sender)

		stats := totalStats(t, logs)
		assertCounts(t, stats, 11, 0, 11, 0)
		if _, ok := stats["p50"]; ok {
			t.Error("got p50 without successful requests")
		}
	})
}

func TestRunEchoReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := observeLogs(t)
		sender := newFakeSender(0)
		sender.result = func(n int) (string, []backendFailure, error) {
			if n%2 == 1 {
				return "Unavailable", nil, errors.New("connection refused")
			}
			return "OK", nil, nil
		}
		opts := testEchoOptions()
		opts.interval = 320 * time.Millisecond
		opts.reconnectInterval = 300 * time.Millisecond

		runEchoFor(t, 1050*time.Millisecond, opts, sender)

		intervals := logs.FilterMessage("interval stats").All()
		if len(intervals) != 4 {
			t.Fatalf("got %d interval stats entries, want 4", len(intervals))
		}
		var sent int64
		for _, e := range intervals {
			n, _ := e.ContextMap()["sent"].(int64)
			sent += n
		}
		if sent != 11 {
			t.Errorf("got %d requests sent in the intervals, want 11", sent)
		}

		stats := totalStats(t, logs)
		assertCounts(t, stats, 11, 6, 5, 0)
		codes, _ := stats["codes"].(map[string]int)
		if codes["OK"] != 6 || codes["Unavailable"] != 5 || len(codes) != 2 {
			t.Errorf("got codes %v, want 6 OK and 5 Unavailable", codes)
		}
		if first := intervals[0].ContextMap()["last_error"]; first != "connection refused" {
			t.Errorf("got last error %v in the first interval, want connection refused", first)
		}
		if last, ok := intervals[3].ContextMap()["last_error"]; ok {
			t.Errorf("got last error %v in the last interval without failures", last)
		}
		if _, ok := stats["last_error"]; ok {
			t.Error("got last error in the totals")
		}
		if len(sender.reconnects) != 3 {
			t.Errorf("got %d reconnects, want 3", len(sender.reconnects))
		}
	})
}

// TestRunEchoBackendFailures fails backend calls behind the first four
// requests, which are in the first interval, and behind the failed fifth one,
// which is not degraded.
func TestRunEchoBackendFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := observeLogs(t)
		payments := backendFailure{url: "http://payments:9898/echo", err: "connection refused"}
		orders := backendFailure{url: "http://orders:9898/echo", err: "timeout"}
		sender := newFakeSender(0)
		sender.result = func(n int) (string, []backendFailure, error) {
			switch {
			case n == 1:
				return "200", []backendFailure{orders, payments}, nil
			case n < 4:
				return "200", []backendFailure{payments, orders}, nil
			case n == 4:
				return "500", []backendFailure{payments}, errors.New("status code 500")
			}
			return "200", nil, nil
		}
		opts := testEchoOptions()
		opts.interval = 320 * time.Millisecond

		runEchoFor(t, 1050*time.Millisecond, opts, sender)

		intervals := logs.FilterMessage("interval stats").All()
		if len(intervals) != 4 {
			t.Fatalf("got %d interval stats entries, want 4", len(intervals))
		}
		first, second := intervals[0].ContextMap(), intervals[1].ContextMap()
		want := map[string]int{payments.url: 4, orders.url: 4}
		if failed, _ := first["backends_failed"].(map[string]int); first["degraded"] != int64(4) || !maps.Equal(failed, want) {
			t.Errorf("got degraded %v and backends failed %v in the first interval, want 4 and %v", first["degraded"], first["backends_failed"], want)
		}
		if got := first["last_backend_error"]; got != "http://orders:9898/echo: timeout" {
			t.Errorf("got last backend error %v in the first interval, want the orders timeout", got)
		}
		if second["degraded"] != int64(0) || second["last_error"] != "status code 500" {
			t.Errorf("got degraded %v and last error %v in the second interval, want 0 and status code 500", second["degraded"], second["last_error"])
		}
		for _, key := range []string{"backends_failed", "last_backend_error"} {
			if v, ok := second[key]; ok {
				t.Errorf("got %s %v in the second interval without failed backend calls", key, v)
			}
		}

		stats := totalStats(t, logs)
		assertCounts(t, stats, 11, 10, 1, 0)
		if failed, _ := stats["backends_failed"].(map[string]int); stats["degraded"] != int64(4) || !maps.Equal(failed, want) {
			t.Errorf("got degraded %v and backends failed %v in the totals, want 4 and %v", stats["degraded"], stats["backends_failed"], want)
		}
		if _, ok := stats["last_backend_error"]; ok {
			t.Error("got last backend error in the totals")
		}
	})
}

func TestRunEchoStaggeredReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		observeLogs(t)
		sender := newFakeSender(0)
		opts := testEchoOptions()
		opts.connections = 3
		opts.reconnectInterval = 300 * time.Millisecond

		runEchoFor(t, 1050*time.Millisecond, opts, sender)

		want := make([]time.Duration, 0, 10)
		for i := 1; i <= 10; i++ {
			want = append(want, time.Duration(i)*100*time.Millisecond)
		}
		if !slices.Equal(sender.reconnects, want) {
			t.Errorf("got reconnects at %v, want %v", sender.reconnects, want)
		}
	})
}

func TestRunEchoReconnectFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := observeLogs(t)
		sender := newFakeSender(0)
		sender.onReconnect = func(context.Context) error { return errors.New("not ready") }
		opts := testEchoOptions()
		opts.reconnectInterval = 300 * time.Millisecond

		runEchoFor(t, 1050*time.Millisecond, opts, sender)

		failures := logs.FilterMessage("reconnect failed").All()
		if len(failures) != 3 {
			t.Fatalf("got %d reconnect failures logged, want 3", len(failures))
		}
		for _, e := range failures {
			if e.Level != zapcore.InfoLevel || e.ContextMap()["error"] != "not ready" {
				t.Errorf("got %s %v, want info not ready", e.Level, e.ContextMap())
			}
		}
		assertCounts(t, totalStats(t, logs), 11, 11, 0, 0)
	})
}

// TestRunEchoReconnectAtShutdown blocks the first reconnect until the end of
// the run: the later reconnect ticks are skipped, and the run cancels it and
// waits for it before closing the sender.
func TestRunEchoReconnectAtShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := observeLogs(t)
		sender := newFakeSender(0)
		sender.onReconnect = func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}
		opts := testEchoOptions()
		opts.reconnectInterval = 100 * time.Millisecond
		start := time.Now()

		runEchoFor(t, 1050*time.Millisecond, opts, sender)

		if elapsed := time.Since(start); elapsed != 1050*time.Millisecond {
			t.Errorf("got run time %v, want 1.05s", elapsed)
		}
		if len(sender.reconnects) != 1 || sender.closedWhileReconnects {
			t.Errorf("got %d reconnects, closed while reconnecting %v, want 1 and false", len(sender.reconnects), sender.closedWhileReconnects)
		}
		if n := len(logs.FilterMessage("reconnect failed").All()); n != 0 {
			t.Errorf("got %d reconnect failures logged for the cancelled reconnect, want 0", n)
		}
	})
}

// TestRunEchoIntervalBoundary reports on a multiple of the ticker period: a
// request sent on the boundary is counted in the next interval, and the empty
// interval at the end is not logged.
func TestRunEchoIntervalBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := observeLogs(t)
		opts := testEchoOptions()
		opts.interval = 500 * time.Millisecond

		runEchoFor(t, time.Second, opts, newFakeSender(0))

		intervals := logs.FilterMessage("interval stats").All()
		if len(intervals) != 2 {
			t.Fatalf("got %d interval stats entries, want 2", len(intervals))
		}
		for _, e := range intervals {
			assertCounts(t, e.ContextMap(), 5, 5, 0, 0)
		}
		assertCounts(t, totalStats(t, logs), 10, 10, 0, 0)
	})
}

// TestRunEchoStalledPastDeadline stalls the loop in the 850ms report until
// after the 1050ms deadline: the ticks at 900ms and 1s are dropped and no
// tick past the deadline is counted.
func TestRunEchoStalledPastDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stall := zap.Hooks(func(zapcore.Entry) error {
			time.Sleep(500 * time.Millisecond)
			return nil
		})
		logs := observeLogs(t, stall)
		opts := testEchoOptions()
		opts.interval = 850 * time.Millisecond

		runEchoFor(t, 1050*time.Millisecond, opts, newFakeSender(0))

		assertCounts(t, totalStats(t, logs), 9, 9, 0, 2)
	})
}

func TestRunEchoSkippedTicks(t *testing.T) {
	logs := observeLogs(t)
	opts := testEchoOptions()
	opts.rate = maxEchoRate
	opts.maxInflight = 1000

	runEchoFor(t, 300*time.Millisecond, opts, newFakeSender(0))

	stats := totalStats(t, logs)
	sent, _ := stats["sent"].(int64)
	dropped, _ := stats["dropped"].(int64)
	if due := sent + dropped; due < 2700 || due > 3300 {
		t.Errorf("got %d sent and %d dropped, want about 3000 ticks due in total", sent, dropped)
	}
}

func TestRunEchoUntilSignalDuration(t *testing.T) {
	logs := observeLogs(t)
	admitted := make(chan struct{}, 100)
	release := make(chan struct{})
	sender := newFakeSender(0)
	sender.onSend = func() {
		admitted <- struct{}{}
		<-release
	}
	opts := testEchoOptions()
	opts.duration = 100 * time.Millisecond
	returned := make(chan error)
	go func() { returned <- runEchoUntilSignal(t.Context(), opts, sender) }()

	<-admitted
	select {
	case err := <-returned:
		t.Fatalf("returned %v with a request in flight", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-returned; err != nil {
		t.Fatal(err)
	}
	stats := totalStats(t, logs)
	if stats["ok"] != stats["sent"] {
		t.Errorf("got %v sent and %v ok, want all ok", stats["sent"], stats["ok"])
	}
}

// TestRunEchoUntilSignalHelper is the process that TestRunEchoUntilSignal
// sends signals to. It prints ready once the first request is in flight.
func TestRunEchoUntilSignalHelper(t *testing.T) {
	if os.Getenv("PODCLI_ECHO_SIGNAL_HELPER") == "" {
		t.Skip("run by TestRunEchoUntilSignal")
	}
	logger = zap.NewNop()
	sender := newFakeSender(600 * time.Millisecond)
	var once sync.Once
	sender.onSend = func() { once.Do(func() { fmt.Println("ready") }) }
	_ = runEchoUntilSignal(t.Context(), testEchoOptions(), sender)
}

func TestRunEchoUntilSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signals cannot be sent on Windows")
	}
	for _, tt := range []struct {
		name     string
		signals  []os.Signal
		exitCode int
	}{
		{"one signal drains", []os.Signal{os.Interrupt}, 0},
		{"second signal exits", []os.Signal{syscall.SIGTERM, os.Interrupt}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRunEchoUntilSignalHelper$") //nolint:gosec // re-executes the test binary
			cmd.Env = append(os.Environ(), "PODCLI_ECHO_SIGNAL_HELPER=1")
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if line, err := bufio.NewReader(stdout).ReadString('\n'); line != "ready\n" {
				t.Fatalf("got %q %v from the helper, want ready", line, err)
			}
			start := time.Now()
			for _, sig := range tt.signals {
				if err := cmd.Process.Signal(sig); err != nil {
					t.Fatal(err)
				}
			}
			err = cmd.Wait()
			elapsed := time.Since(start)

			code := 0
			if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
				code = exitErr.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if code != tt.exitCode {
				t.Errorf("got exit code %d, want %d", code, tt.exitCode)
			}
			if drained := elapsed >= 300*time.Millisecond; drained != (tt.exitCode == 0) {
				t.Errorf("got exit after %v, want drained %v", elapsed, tt.exitCode == 0)
			}
		})
	}
}

func TestEchoFlagValidation(t *testing.T) {
	tests := []struct {
		name string
		cmd  func() *cobra.Command
		args []string
		want string
	}{
		{"http missing address", newEchoHTTPCmd, nil, "address is required"},
		{"grpc missing address", newEchoGRPCCmd, nil, "address is required"},
		{"zero rate", newEchoHTTPCmd, []string{"--rate=0", "localhost"}, "--rate"},
		{"rate too low", newEchoHTTPCmd, []string{"--rate=0.0001", "localhost"}, "--rate must be between 0.001 and 10000"},
		{"rate too high", newEchoGRPCCmd, []string{"--rate=10001", "localhost"}, "--rate must be between 0.001 and 10000"},
		{"NaN rate", newEchoHTTPCmd, []string{"--rate=NaN", "localhost"}, "--rate"},
		{"negative duration", newEchoHTTPCmd, []string{"--duration=-1s", "localhost"}, "--duration"},
		{"zero max inflight", newEchoGRPCCmd, []string{"--max-inflight=0", "localhost"}, "--max-inflight"},
		{"zero timeout", newEchoHTTPCmd, []string{"--timeout=0", "localhost"}, "--timeout"},
		{"zero interval", newEchoHTTPCmd, []string{"--interval=0", "localhost"}, "--interval"},
		{"negative reconnect interval", newEchoGRPCCmd, []string{"--reconnect-interval=-1s", "localhost"}, "--reconnect-interval"},
		{"zero connections", newEchoHTTPCmd, []string{"--connections=0", "localhost"}, "--connections must be at least 1"},
		{"header without equals", newEchoHTTPCmd, []string{"--header=Authorization: Bearer s3cret", "localhost"}, "invalid --header number 1,"},
		{"header without key", newEchoGRPCCmd, []string{"--header=X-Test=1", "--header==s3cret", "localhost"}, "invalid --header number 2,"},
		{"header key with space", newEchoHTTPCmd, []string{"--header=Bad Key=s3cret", "localhost"}, `invalid --header key "Bad Key"`},
		{"header key with colon", newEchoGRPCCmd, []string{"--header=:authority=s3cret", "localhost"}, `invalid --header key ":authority"`},
		{"header Host twice", newEchoHTTPCmd, []string{"--header=Host=a", "--header=host=b", "localhost"}, "Host can be given once"},
		{"grpc empty Host", newEchoGRPCCmd, []string{"--header=Host=", "localhost"}, "Host must not be empty"},
		{"http extra argument", newEchoHTTPCmd, []string{"localhost", "extra"}, "only one address is allowed, got 2 arguments"},
		{"grpc extra argument", newEchoGRPCCmd, []string{"localhost", "extra"}, "only one address is allowed, got 2 arguments"},
		{"http unsupported scheme", newEchoHTTPCmd, []string{"ftp://localhost/echo"}, "must start with http:// or https://"},
		{"http without host", newEchoHTTPCmd, []string{"http://"}, "has no host"},
		{"http with port only", newEchoHTTPCmd, []string{"http://:19898/echo"}, "has no host"},
		{"http skip verify", newEchoHTTPCmd, []string{"--insecure-skip-verify", "http://localhost"}, "requires an https://"},
		{"http skip verify without scheme", newEchoHTTPCmd, []string{"--insecure-skip-verify", "localhost"}, "requires an https://"},
		{"grpc skip verify without tls", newEchoGRPCCmd, []string{"--insecure-skip-verify", "localhost"}, "require --tls"},
		{"grpc cert without key", newEchoGRPCCmd, []string{"--tls", "--cert=tls.crt", "localhost"}, "missing [key]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := tt.cmd()
			cmd.SetArgs(tt.args)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "s3cret") {
				t.Errorf("got error %v, want one containing %q and no header value", err, tt.want)
			}
		})
	}
}

func TestLatencyHistogram(t *testing.T) {
	for i := 1; i < len(latencyBounds); i++ {
		if latencyBounds[i] <= latencyBounds[i-1] {
			t.Fatalf("got bound %v after %v, want increasing bounds", latencyBounds[i], latencyBounds[i-1])
		}
	}
	if latencyBounds[0] != time.Microsecond || latencyBounds[len(latencyBounds)-1] < time.Hour {
		t.Errorf("got bounds from %v to %v, want from 1µs to over 1h", latencyBounds[0], latencyBounds[len(latencyBounds)-1])
	}

	var h latencyHistogram
	if got := h.percentile(0.5); got != 0 {
		t.Errorf("got p50 %v of an empty histogram, want 0", got)
	}
	for range 98 {
		h.record(time.Millisecond)
	}
	h.record(100 * time.Millisecond)
	h.record(2 * time.Hour)

	for _, tt := range []struct {
		q    float64
		want time.Duration
	}{
		{0.5, time.Millisecond},
		{0.98, time.Millisecond},
		{0.99, 110 * time.Millisecond},
		{1, latencyBounds[len(latencyBounds)-1]},
	} {
		if got := h.percentile(tt.q); got != tt.want {
			t.Errorf("got percentile %v = %v, want %v", tt.q, got, tt.want)
		}
	}
}

func TestConnPoolDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu     sync.Mutex
			dialed int
			closed []int
		)
		pool, err := newConnPool(1, func() (int, error) {
			dialed++
			return dialed, nil
		}, nil, func(conn int) {
			mu.Lock()
			defer mu.Unlock()
			closed = append(closed, conn)
		})
		if err != nil {
			t.Fatal(err)
		}

		conn, release := pool.acquire()
		if err := pool.reconnect(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(closed) != 0 {
			t.Errorf("got %v closed while conn %d is acquired", closed, conn)
		}

		release()
		synctest.Wait()
		if !slices.Equal(closed, []int{1}) {
			t.Errorf("got %v closed after release, want [1]", closed)
		}
		if conn, release := pool.acquire(); conn != 2 {
			t.Errorf("got conn %d after reconnect, want 2", conn)
		} else {
			release()
		}

		pool.close()
		if !slices.Equal(closed, []int{1, 2}) {
			t.Errorf("got %v closed after close, want [1 2]", closed)
		}
	})
}

func TestConnPoolRotation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu     sync.Mutex
			dialed int
			closed []int
		)
		notReady := errors.New("not ready")
		ready := func(_ context.Context, conn int) error {
			if conn == 6 {
				return notReady
			}
			return nil
		}
		pool, err := newConnPool(3, func() (int, error) {
			dialed++
			return dialed, nil
		}, ready, func(conn int) {
			mu.Lock()
			defer mu.Unlock()
			closed = append(closed, conn)
		})
		if err != nil {
			t.Fatal(err)
		}
		acquired := func(n int) []int {
			conns := make([]int, 0, n)
			for range n {
				conn, release := pool.acquire()
				release()
				conns = append(conns, conn)
			}
			return conns
		}

		if got := acquired(4); !slices.Equal(got, []int{1, 2, 3, 1}) {
			t.Errorf("got conns %v, want them in turn", got)
		}
		for range 2 {
			if err := pool.reconnect(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if err := pool.reconnect(t.Context()); !errors.Is(err, notReady) {
			t.Errorf("got %v for a connection that is not ready, want %v", err, notReady)
		}
		synctest.Wait()
		if got := acquired(3); !slices.Equal(got, []int{5, 3, 4}) {
			t.Errorf("got conns %v after replacing the first two, want [5 3 4]", got)
		}
		if got := slices.Sorted(slices.Values(closed)); !slices.Equal(got, []int{1, 2, 6}) {
			t.Errorf("got %v closed, want the replaced 1 and 2 and the not ready 6", closed)
		}
	})
}
