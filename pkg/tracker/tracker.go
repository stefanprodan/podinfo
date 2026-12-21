// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

// Package tracker records in the cache the pods that share it and the API
// requests each one serves. A pod has two hashes that expire a minute after
// its last write: pod:<hostname> with its version and revision, and
// requests:<hostname> with the number of requests served per route.
package tracker

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/stefanprodan/podinfo/v7/pkg/telemetry"
	"github.com/stefanprodan/podinfo/v7/pkg/version"
)

const (
	ttl          = time.Minute
	queueSize    = 1024
	workers      = 4
	drainTimeout = 3 * time.Second
)

// PodKey returns the key of the hash with the version and revision of a pod.
func PodKey(hostname string) string {
	return "pod:" + hostname
}

// RequestsKey returns the key of the hash with the request counts of a pod.
func RequestsKey(hostname string) string {
	return "requests:" + hostname
}

// Options returns a copy of opts for the client of a Tracker: a failed
// command is not sent again, so that a request is never counted twice, all
// commands share one pool with a connection per worker and one for the
// heartbeat, and the dial errors are marked for Quiet.
func Options(opts *redis.UniversalOptions) *redis.UniversalOptions {
	o := *opts
	o.MaxRetries = -1
	o.MaxRedirects = -1
	o.DialerRetries = 1
	o.PoolSize = workers + 1
	// Without it the transactions use a pool of their own, and dial again
	// from the main pool when that one fails to connect.
	o.PipelinePoolSize = -1
	dial := o.Dialer
	if dial == nil {
		dial = redis.NewDialer(&redis.Options{TLSConfig: o.TLSConfig})
	}
	o.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, dialError{err}
		}
		return conn, nil
	}
	return &o
}

type dialError struct{ error }

func (e dialError) Unwrap() error { return e.error }

// Quiet reports whether the arguments of a go-redis log message hold a dial
// error of a Tracker client. The go-redis logger is shared by all clients,
// and a Tracker reports a cache outage through its heartbeat instead.
func Quiet(args ...any) bool {
	for _, arg := range args {
		if err, ok := arg.(error); ok && errors.As(err, &dialError{}) {
			return true
		}
	}
	return false
}

// Tracker writes the hashes of one pod. The requests are counted in the
// background, so a slow or unreachable cache never delays them.
type Tracker struct {
	client       redis.UniversalClient
	logger       *zap.Logger
	podKey       string
	requestsKey  string
	drainTimeout time.Duration
	cancel       context.CancelFunc

	mu        sync.RWMutex
	closed    bool
	heartbeat bool
	queue     chan request
	drained   chan struct{}
	stop      chan struct{}
	stopped   sync.WaitGroup
	done      chan struct{}
}

type request struct {
	span trace.SpanContext
	name string
}

// New returns a Tracker for the pod named hostname and starts its workers.
// The Tracker owns the client, which should be made with Options, and closes
// it in Close.
func New(client redis.UniversalClient, hostname string, logger *zap.Logger) *Tracker {
	ctx, cancel := context.WithCancel(context.Background())
	t := &Tracker{
		client:       client,
		logger:       logger,
		podKey:       PodKey(hostname),
		requestsKey:  RequestsKey(hostname),
		drainTimeout: drainTimeout,
		cancel:       cancel,
		queue:        make(chan request, queueSize),
		drained:      make(chan struct{}),
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
	}
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() { t.work(ctx) })
	}
	go func() {
		wg.Wait()
		close(t.drained)
	}()
	return t
}

// StartHeartbeat writes the version and revision of the pod now and at every
// interval, and renews the expiry of both hashes. A failure is logged as a
// warning. Only the first call starts the heartbeat, and none after Close.
func (t *Tracker) StartHeartbeat(interval time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.heartbeat {
		return
	}
	t.heartbeat = true
	// Close cancels the context to interrupt a heartbeat that is dialing.
	ctx, cancel := context.WithCancel(context.Background())
	cancelWorkers := t.cancel
	t.cancel = func() {
		cancelWorkers()
		cancel()
	}
	t.stopped.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			if err := t.beat(ctx); err != nil {
				select {
				case <-t.stop:
					return
				default:
					t.logger.Warn("cache server is offline", zap.Error(err))
				}
			}
			select {
			case <-ticker.C:
			case <-t.stop:
				return
			}
		}
	})
}

// beat sets the fields and the expiry of the pod hash in a transaction,
// so that the hash never exists without an expiry. The requests hash is on
// another key, which a cluster can keep on another node.
func (t *Tracker) beat(ctx context.Context) error {
	_, err := t.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.HSet(ctx, t.podKey, "version", version.VERSION, "revision", version.REVISION)
		pipe.Expire(ctx, t.podKey, ttl)
		return nil
	})
	if err != nil {
		return err
	}
	return t.client.Expire(ctx, t.requestsKey, ttl).Err()
}

// Track queues the count of a request named after its server span, such as
// "POST /echo" or "echo.v1.EchoService/Echo", and returns at once. The cache
// command joins the trace in ctx. The request is not counted when the queue
// is full, the command fails or the Tracker is closed.
func (t *Tracker) Track(ctx context.Context, name string) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.closed {
		return
	}
	select {
	case t.queue <- request{span: trace.SpanContextFromContext(ctx), name: name}:
	default:
		t.logger.Debug("request not tracked, the queue is full", zap.String("request", name), telemetry.Context(ctx))
	}
}

// Close stops the heartbeat and waits for the queued requests to be sent,
// for at most three seconds. It then drops the ones left, closes the client
// to interrupt the commands in flight and returns when the workers and the
// heartbeat are done. A later call waits for the first one and returns nil.
func (t *Tracker) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		<-t.done
		return nil
	}
	t.closed = true
	close(t.queue)
	close(t.stop)
	cancel := t.cancel
	t.mu.Unlock()
	defer close(t.done)

	select {
	case <-t.drained:
	case <-time.After(t.drainTimeout):
	}
	cancel()
	err := t.client.Close()
	<-t.drained
	t.stopped.Wait()
	return err
}

func (t *Tracker) work(ctx context.Context) {
	for req := range t.queue {
		if ctx.Err() != nil {
			continue
		}
		reqCtx := trace.ContextWithSpanContext(ctx, req.span)
		// A transaction, so that the hash never exists without an expiry.
		// The heartbeat renews the expiry too, but only every 20 seconds.
		_, err := t.client.TxPipelined(reqCtx, func(pipe redis.Pipeliner) error {
			pipe.HIncrBy(reqCtx, t.requestsKey, req.name, 1)
			pipe.Expire(reqCtx, t.requestsKey, ttl)
			return nil
		})
		if err != nil {
			t.logger.Debug("request not tracked", zap.Error(err), zap.String("request", req.name), telemetry.Context(reqCtx))
		}
	}
}
