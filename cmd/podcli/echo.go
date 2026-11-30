// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"
)

var echoCmd = &cobra.Command{
	Use:   `echo`,
	Short: "Echo load commands",
	Long:  "Commands that send requests to the echo endpoints at a fixed rate and log the results",
	Args:  cobra.NoArgs,
	RunE:  requireSubcommand,
}

func init() {
	echoCmd.AddCommand(newEchoHTTPCmd(), newEchoGRPCCmd())
	rootCmd.AddCommand(echoCmd)
}

// The bounds of --rate in requests per second.
const (
	minEchoRate = 0.001
	maxEchoRate = 10000
)

type echoOptions struct {
	rate              float64
	duration          time.Duration
	maxInflight       int
	timeout           time.Duration
	body              string
	headers           []string
	interval          time.Duration
	reconnectInterval time.Duration
	connections       int
	skipVerify        bool
	tls               bool
	cert              string
	key               string
}

func newEchoHTTPCmd() *cobra.Command {
	opts := &echoOptions{}
	cmd := &cobra.Command{
		Use:     `http [address]`,
		Short:   "Send HTTP POST requests to the echo endpoint at a fixed rate",
		Example: `  echo http http://localhost:9898/echo --rate=5 --duration=1m`,
		RunE: func(cmd *cobra.Command, args []string) error {
			address, err := echoAddress(args, "echo http http://localhost:9898/echo")
			if err != nil {
				return err
			}
			if err := opts.validate(); err != nil {
				return err
			}
			sender, err := newHTTPSender(address, opts)
			if err != nil {
				return err
			}
			return runEchoUntilSignal(cmd.Context(), opts, sender)
		},
	}
	addEchoFlags(cmd, opts)
	cmd.Flags().StringArrayVar(&opts.headers, "header", nil, "request header as key=value, a Host key sets the request host, can be repeated")
	cmd.Flags().BoolVar(&opts.skipVerify, "insecure-skip-verify", false, "skip the server certificate verification, requires an https:// address")
	return cmd
}

func newEchoGRPCCmd() *cobra.Command {
	opts := &echoOptions{}
	cmd := &cobra.Command{
		Use:     `grpc [address]`,
		Short:   "Send gRPC echo.v1.EchoService/Echo requests at a fixed rate",
		Example: `  echo grpc localhost:9999 --rate=5 --duration=1m`,
		RunE: func(cmd *cobra.Command, args []string) error {
			address, err := echoAddress(args, "echo grpc localhost:9999")
			if err != nil {
				return err
			}
			if err := opts.validate(); err != nil {
				return err
			}
			sender, err := newGRPCSender(address, opts, echoConnectParams)
			if err != nil {
				return err
			}
			return runEchoUntilSignal(cmd.Context(), opts, sender)
		},
	}
	addEchoFlags(cmd, opts)
	cmd.Flags().StringArrayVar(&opts.headers, "header", nil, "request metadata as key=value, can be repeated")
	cmd.Flags().BoolVar(&opts.tls, "tls", false, "use TLS for gRPC connection")
	cmd.Flags().BoolVar(&opts.skipVerify, "insecure-skip-verify", false, "skip the server certificate verification, requires --tls")
	cmd.Flags().StringVar(&opts.cert, "cert", "", "client certificate PEM file for mTLS, requires --tls")
	cmd.Flags().StringVar(&opts.key, "key", "", "client private key PEM file for mTLS, requires --tls")
	cmd.MarkFlagsRequiredTogether("cert", "key")
	return cmd
}

func addEchoFlags(cmd *cobra.Command, opts *echoOptions) {
	cmd.Flags().Float64Var(&opts.rate, "rate", 1, "requests per second, from 0.001 to 10000")
	cmd.Flags().DurationVar(&opts.duration, "duration", 0, "how long to send requests, 0 runs until interrupted")
	cmd.Flags().IntVar(&opts.maxInflight, "max-inflight", 10, "requests in flight at once, a request due while all are in flight is dropped")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", 5*time.Second, "timeout of each request")
	cmd.Flags().StringVar(&opts.body, "body", "podinfo", "request body")
	cmd.Flags().DurationVar(&opts.interval, "interval", 10*time.Second, "how often to log the stats")
	cmd.Flags().DurationVar(&opts.reconnectInterval, "reconnect-interval", 0, "how often to replace each connection, one at a time, 0 disables it")
	cmd.Flags().IntVar(&opts.connections, "connections", 1, "connections the requests are spread over, round-robin")
}

// echoAddress returns the address when it is the only argument, with the
// example in the error when it is missing.
func echoAddress(args []string, example string) (string, error) {
	switch {
	case len(args) < 1:
		return "", errors.New("address is required! example: " + example)
	case len(args) > 1:
		return "", fmt.Errorf("only one address is allowed, got %d arguments", len(args))
	}
	return args[0], nil
}

// validate checks the flags common to the echo subcommands.
func (o *echoOptions) validate() error {
	switch {
	case math.IsNaN(o.rate) || o.rate < minEchoRate || o.rate > maxEchoRate:
		return fmt.Errorf("--rate must be between %v and %v requests per second", minEchoRate, maxEchoRate)
	case o.duration < 0:
		return errors.New("--duration must not be negative")
	case o.maxInflight < 1:
		return errors.New("--max-inflight must be at least 1")
	case o.timeout <= 0:
		return errors.New("--timeout must be greater than 0")
	case o.interval <= 0:
		return errors.New("--interval must be greater than 0")
	case o.reconnectInterval < 0:
		return errors.New("--reconnect-interval must not be negative")
	case o.connections < 1:
		return errors.New("--connections must be at least 1")
	}
	return nil
}

// parseEchoHeaders splits each value on its first '=' into a header key and
// value. Keys are limited to letters, digits, '-', '_' and '.', which are
// valid both as HTTP header names and as gRPC metadata keys, and Host may be
// given once. The errors never contain a value, which may be a credential.
func parseEchoHeaders(values []string) (http.Header, error) {
	header := make(http.Header, len(values))
	for i, v := range values {
		key, value, ok := strings.Cut(v, "=")
		switch {
		case !ok || key == "":
			return nil, fmt.Errorf("invalid --header number %d, must be key=value", i+1)
		case strings.ContainsFunc(key, invalidHeaderKeyRune):
			return nil, fmt.Errorf("invalid --header key %q, must have only letters, digits, '-', '_' or '.'", key)
		}
		header.Add(key, value)
	}
	if len(header.Values("Host")) > 1 {
		return nil, errors.New("--header Host can be given once")
	}
	return header, nil
}

func invalidHeaderKeyRune(r rune) bool {
	return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' && r != '.'
}

// echoSender sends the echo requests of one run.
type echoSender interface {
	// send makes one request and returns its result code and the failed
	// backend calls listed in the response, at any depth. The error is
	// non-nil when the request failed.
	send(ctx context.Context) (string, []backendFailure, error)
	// reconnect replaces the next connection in turn for the requests sent
	// after it, and gives up when ctx is done.
	reconnect(ctx context.Context) error
	// close releases the connections, after the requests in flight return.
	close()
}

// backendFailure is a backend call that failed behind the echo target.
type backendFailure struct {
	url string
	err string
}

// runEchoUntilSignal runs the echo loop until SIGINT, SIGTERM or the end of
// --duration. A signal received while the requests in flight drain exits the
// process with 1.
func runEchoUntilSignal(ctx context.Context, opts *echoOptions, sender echoSender) error {
	if opts.duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.duration)
		defer cancel()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-signals:
			cancel()
		case <-ctx.Done():
		}
		select {
		case <-signals:
			os.Exit(1)
		case <-done:
		}
	}()

	runEcho(ctx, opts, sender)
	return nil
}

// runEcho sends a request at the start and then one per 1/rate, without
// waiting for the previous ones, until ctx is done. Ticks that the loop was
// too late to send, counted up to the ctx deadline when it has passed, are
// dropped. Every reconnect-interval/connections it replaces one connection
// in the background, skipping the tick while a replacement is in progress.
// When ctx is done it waits for the replacement, which ctx cancels, and for
// the requests in flight, which are not cancelled, closes the sender and logs
// the last interval and the totals.
func runEcho(ctx context.Context, opts *echoOptions, sender echoSender) {
	stats := newEchoStats()
	slots := make(chan struct{}, opts.maxInflight)
	reqCtx := context.WithoutCancel(ctx)
	var inflight sync.WaitGroup
	fire := func() {
		select {
		case slots <- struct{}{}:
		default:
			stats.addDropped(1)
			return
		}
		stats.addSent()
		inflight.Go(func() {
			defer func() { <-slots }()
			callCtx, cancel := context.WithTimeout(reqCtx, opts.timeout)
			defer cancel()
			start := time.Now()
			code, failures, err := sender.send(callCtx)
			stats.addResult(code, time.Since(start), failures, err)
		})
	}

	period := time.Duration(float64(time.Second) / opts.rate)
	start := time.Now()
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	report := time.NewTicker(opts.interval)
	defer report.Stop()
	var reconnect <-chan time.Time
	if opts.reconnectInterval > 0 {
		t := time.NewTicker(max(opts.reconnectInterval/time.Duration(opts.connections), 1))
		defer t.Stop()
		reconnect = t.C
	}
	reconnecting := make(chan struct{}, 1)
	var reconnects sync.WaitGroup

	dueTicks := func() (int, bool) {
		now := time.Now()
		if deadline, ok := ctx.Deadline(); ok && !now.Before(deadline) {
			return int((deadline.Sub(start) - 1) / period), true
		}
		return int(now.Sub(start) / period), ctx.Err() != nil
	}

	// A tick on an interval boundary belongs to the next interval, so the
	// report is logged from the tick when it gets there before report.C.
	reported := 0
	logInterval := func(at time.Time) {
		if n := int(at.Sub(start) / opts.interval); n > reported {
			reported = n
			stats.logInterval()
		}
	}

	fire()
	ticks := 0
	for {
		select {
		case <-ticker.C:
			due, ended := dueTicks()
			if ended || due <= ticks {
				continue
			}
			stats.addDropped(due - ticks - 1)
			logInterval(start.Add(time.Duration(due) * period))
			ticks = due
			fire()
		case <-report.C:
			logInterval(time.Now())
		case <-reconnect:
			select {
			case reconnecting <- struct{}{}:
			default:
				continue
			}
			reconnects.Go(func() {
				defer func() { <-reconnecting }()
				if err := sender.reconnect(ctx); err != nil && ctx.Err() == nil {
					logger.Info("reconnect failed", zap.Error(err))
				}
			})
		case <-ctx.Done():
			if due, _ := dueTicks(); due > ticks {
				stats.addDropped(due - ticks)
			}
			reconnects.Wait()
			inflight.Wait()
			sender.close()
			stats.logInterval()
			stats.logTotal()
			return
		}
	}
}

// connPool holds the connections of a sender and hands them out in turn. On
// reconnect it replaces one connection, the next one in turn, and closes the
// replaced one once the requests that acquired it have released it.
type connPool[T any] struct {
	dial    func() (T, error)
	ready   func(ctx context.Context, conn T) error
	closeFn func(T)

	mu      sync.Mutex
	conns   []*pooledConn[T]
	next    int
	rotate  int
	closing sync.WaitGroup
}

type pooledConn[T any] struct {
	conn     T
	inflight sync.WaitGroup
}

// newConnPool dials n connections without waiting for them to be ready. On
// reconnect, a new connection replaces the old one only after ready, when it
// is not nil, returns nil for it.
func newConnPool[T any](n int, dial func() (T, error), ready func(context.Context, T) error, closeFn func(T)) (*connPool[T], error) {
	p := &connPool[T]{dial: dial, ready: ready, closeFn: closeFn}
	for range n {
		conn, err := dial()
		if err != nil {
			p.close()
			return nil, err
		}
		p.conns = append(p.conns, &pooledConn[T]{conn: conn})
	}
	return p, nil
}

// acquire returns the next connection in turn and the func that releases it.
func (p *connPool[T]) acquire() (T, func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := p.conns[p.next]
	p.next = (p.next + 1) % len(p.conns)
	c.inflight.Add(1)
	return c.conn, c.inflight.Done
}

// reconnect replaces the next connection in turn, or keeps it when the new
// one cannot be dialed or is not ready.
func (p *connPool[T]) reconnect(ctx context.Context) error {
	conn, err := p.dial()
	if err != nil {
		return err
	}
	if p.ready != nil {
		if err := p.ready(ctx, conn); err != nil {
			p.closeFn(conn)
			return err
		}
	}
	p.mu.Lock()
	old := p.conns[p.rotate]
	p.conns[p.rotate] = &pooledConn[T]{conn: conn}
	p.rotate = (p.rotate + 1) % len(p.conns)
	p.mu.Unlock()
	p.retire(old)
	return nil
}

// close closes all connections and waits for them to be released. No
// acquire or reconnect may run concurrently with it or after it.
func (p *connPool[T]) close() {
	for _, c := range p.conns {
		p.retire(c)
	}
	p.closing.Wait()
}

func (p *connPool[T]) retire(c *pooledConn[T]) {
	p.closing.Go(func() {
		c.inflight.Wait()
		p.closeFn(c.conn)
	})
}
