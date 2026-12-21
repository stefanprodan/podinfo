// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package tracker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/stefanprodan/podinfo/v7/pkg/version"
)

func newTracker(t *testing.T, addr string, logger *zap.Logger) *Tracker {
	t.Helper()
	client := redis.NewUniversalClient(Options(&redis.UniversalOptions{Addrs: []string{addr}}))
	tr := New(client, "podinfo-0", logger)
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestOptions(t *testing.T) {
	opts := &redis.UniversalOptions{Addrs: []string{"cache:6379"}, MaxRetries: 3}
	got := Options(opts)

	if got.MaxRetries != -1 || got.MaxRedirects != -1 || got.DialerRetries != 1 || got.PoolSize != workers+1 || got.PipelinePoolSize != -1 {
		t.Errorf("got options %+v, want no retries and a pool of %d", got, workers+1)
	}
	if got.Addrs[0] != "cache:6379" || opts.MaxRetries != 3 || opts.Dialer != nil {
		t.Errorf("the options were not copied: got %+v from %+v", got, opts)
	}
}

func TestQuiet(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()

	_, err = Options(&redis.UniversalOptions{}).Dialer(context.Background(), "tcp", addr)
	if err == nil {
		t.Fatal("the dial of a closed port succeeded")
	}
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		t.Errorf("the dial error %v does not unwrap to a net.OpError", err)
	}
	if !Quiet(1, err) || !Quiet(fmt.Errorf("pool: %w", err)) {
		t.Error("a tracker dial error is not quiet")
	}
	if Quiet(1, opErr) || Quiet("dial failed") || Quiet() {
		t.Error("a message without a tracker dial error is quiet")
	}
}

func TestHeartbeat(t *testing.T) {
	m := miniredis.RunT(t)
	tr := newTracker(t, m.Addr(), zap.NewNop())
	m.HSet("requests:podinfo-0", "POST /echo", "1")

	if err := tr.beat(context.Background()); err != nil {
		t.Fatalf("beat returned %v", err)
	}

	for field, want := range map[string]string{"version": version.VERSION, "revision": version.REVISION} {
		if got := m.HGet("pod:podinfo-0", field); got != want {
			t.Errorf("pod %s is %q, want %q", field, got, want)
		}
	}
	for _, key := range []string{"pod:podinfo-0", "requests:podinfo-0"} {
		if got := m.TTL(key); got != time.Minute {
			t.Errorf("%s TTL is %v, want %v", key, got, time.Minute)
		}
	}
	if m.Exists("podinfo-0") {
		t.Error("the heartbeat wrote the bare hostname key")
	}
}

func TestHeartbeat_NoRequests(t *testing.T) {
	m := miniredis.RunT(t)
	tr := newTracker(t, m.Addr(), zap.NewNop())

	if err := tr.beat(context.Background()); err != nil {
		t.Fatalf("beat returned %v", err)
	}
	if m.Exists("requests:podinfo-0") {
		t.Error("the heartbeat created the requests key")
	}
}

func TestStartHeartbeat(t *testing.T) {
	m := miniredis.RunT(t)
	tr := newTracker(t, m.Addr(), zap.NewNop())

	tr.StartHeartbeat(20 * time.Millisecond)
	waitFor(t, "the first heartbeat", func() bool { return m.Exists("pod:podinfo-0") })
	m.Del("pod:podinfo-0")
	waitFor(t, "the next heartbeat", func() bool { return m.Exists("pod:podinfo-0") })

	if err := tr.Close(); err != nil {
		t.Fatalf("Close returned %v", err)
	}
	m.Del("pod:podinfo-0")
	time.Sleep(60 * time.Millisecond)
	if m.Exists("pod:podinfo-0") {
		t.Error("the heartbeat is running after Close")
	}
	tr.StartHeartbeat(20 * time.Millisecond)
	time.Sleep(60 * time.Millisecond)
	if m.Exists("pod:podinfo-0") {
		t.Error("StartHeartbeat started a heartbeat after Close")
	}
}

func TestClose_HeartbeatDialing(t *testing.T) {
	opts := Options(&redis.UniversalOptions{
		Addrs: []string{"cache.test:6379"},
		Dialer: func(ctx context.Context, _, _ string) (net.Conn, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	tr := New(redis.NewUniversalClient(opts), "podinfo-0", zap.NewNop())
	tr.drainTimeout = 300 * time.Millisecond
	tr.StartHeartbeat(time.Hour)
	tr.Track(context.Background(), "POST /echo")
	time.Sleep(50 * time.Millisecond)

	first := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(first)
		_ = tr.Close()
	}()
	waitFor(t, "the first Close to start", func() bool {
		tr.mu.RLock()
		defer tr.mu.RUnlock()
		return tr.closed
	})
	_ = tr.Close()
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Errorf("the second Close returned after %v, before the first one was done", elapsed)
	}
	<-first
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Close took %v with a heartbeat and a worker that are dialing", elapsed)
	}
}

func TestTrack_OneDial(t *testing.T) {
	var dials atomic.Int32
	opts := Options(&redis.UniversalOptions{
		Addrs: []string{"cache.test:6379"},
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			return nil, errors.New("refused")
		},
	})
	tr := New(redis.NewUniversalClient(opts), "podinfo-0", zap.NewNop())

	tr.Track(context.Background(), "POST /echo")
	_ = tr.Close()
	if n := dials.Load(); n != 1 {
		t.Errorf("a failed count dialed %d times, want 1", n)
	}
}

func TestStartHeartbeat_CacheDown(t *testing.T) {
	m := miniredis.RunT(t)
	core, observed := observer.New(zapcore.WarnLevel)
	tr := newTracker(t, m.Addr(), zap.New(core))
	m.Close()

	tr.StartHeartbeat(time.Hour)
	waitFor(t, "the offline warning", func() bool {
		return observed.FilterMessage("cache server is offline").Len() == 1
	})
}

func TestTrack(t *testing.T) {
	m := miniredis.RunT(t)
	tr := newTracker(t, m.Addr(), zap.NewNop())

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	tr.Track(context.Background(), "POST /echo")
	tr.Track(canceled, "POST /echo")
	tr.Track(context.Background(), "echo.v1.EchoService/Echo")
	if err := tr.Close(); err != nil {
		t.Fatalf("Close returned %v", err)
	}

	for field, want := range map[string]string{"POST /echo": "2", "echo.v1.EchoService/Echo": "1"} {
		if got := m.HGet("requests:podinfo-0", field); got != want {
			t.Errorf("%q count is %q, want %q", field, got, want)
		}
	}
	if got := m.TTL("requests:podinfo-0"); got != time.Minute {
		t.Errorf("requests TTL is %v, want %v", got, time.Minute)
	}

	tr.Track(context.Background(), "POST /echo")
	if err := tr.Close(); err != nil {
		t.Fatalf("the second Close returned %v", err)
	}
}

func TestTrack_CacheDown(t *testing.T) {
	m := miniredis.RunT(t)
	core, observed := observer.New(zapcore.DebugLevel)
	tr := newTracker(t, m.Addr(), zap.New(core))
	m.Close()

	tr.Track(context.Background(), "POST /echo")
	_ = tr.Close()

	logs := observed.All()
	if len(logs) != 1 || logs[0].Level != zapcore.DebugLevel || logs[0].Message != "request not tracked" {
		t.Errorf("got logs %v, want one debug entry for the failed command", logs)
	}
}

func TestTrack_CacheHangs(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	conns := make(chan net.Conn, 64)
	go func() {
		defer close(conns)
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			conns <- conn
		}
	}()
	t.Cleanup(func() {
		_ = lis.Close()
		for conn := range conns {
			_ = conn.Close()
		}
	})

	core, observed := observer.New(zapcore.DebugLevel)
	tr := newTracker(t, lis.Addr().String(), zap.New(core))
	tr.drainTimeout = 50 * time.Millisecond

	start := time.Now()
	for range queueSize + workers + 1 {
		tr.Track(context.Background(), "POST /echo")
	}
	_ = tr.Close()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Track and Close took %v with a cache that does not answer", elapsed)
	}

	// Close returned, so the workers are done: the commands in flight were
	// interrupted and the queued requests were dropped without a command.
	if failed := observed.FilterMessage("request not tracked").Len(); failed > workers {
		t.Errorf("%d commands failed, want at most one per worker", failed)
	}
	if n := accepted.Load(); n > workers {
		t.Errorf("%d connections were opened, want at most one per worker", n)
	}
	if observed.FilterMessage("request not tracked, the queue is full").Len() == 0 {
		t.Error("no request was dropped with a full queue")
	}
	for _, entry := range observed.All() {
		if entry.Level > zapcore.DebugLevel {
			t.Errorf("got a %v log: %s", entry.Level, entry.Message)
		}
	}
}
