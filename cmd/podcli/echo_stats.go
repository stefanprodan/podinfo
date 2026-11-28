// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"math"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"
)

// echoStats counts the requests of the current report interval and of the
// whole run, and keeps the last error and the last failed backend call of the
// interval.
type echoStats struct {
	mu             sync.Mutex
	interval       echoCounters
	total          echoCounters
	lastErr        error
	lastBackendErr *backendFailure
}

type echoCounters struct {
	sent           int
	ok             int
	failed         int
	dropped        int
	degraded       int
	codes          map[string]int
	backendsFailed map[string]int
	latency        latencyHistogram
}

func newEchoStats() *echoStats {
	return &echoStats{
		interval: echoCounters{codes: map[string]int{}},
		total:    echoCounters{codes: map[string]int{}},
	}
}

func (s *echoStats) addSent() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.interval.sent++
	s.total.sent++
}

func (s *echoStats) addDropped(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.interval.dropped += n
	s.total.dropped += n
}

func (s *echoStats) addResult(code string, latency time.Duration, failures []backendFailure, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.interval.addResult(code, latency, failures, err)
	s.total.addResult(code, latency, failures, err)
	if err != nil {
		s.lastErr = err
	} else if len(failures) > 0 {
		s.lastBackendErr = &failures[len(failures)-1]
	}
}

// logInterval logs the counters since the previous call and resets them, or
// does nothing when no request was sent, dropped or completed since then.
// The fields keep the maps of the interval, which are replaced and not
// written again, so the logging runs without holding the lock.
func (s *echoStats) logInterval() {
	s.mu.Lock()
	if c := s.interval; c.sent+c.dropped+c.ok+c.failed == 0 {
		s.mu.Unlock()
		return
	}
	fields := s.interval.fields()
	if s.lastErr != nil {
		fields = append(fields, zap.String("last_error", s.lastErr.Error()))
	}
	if f := s.lastBackendErr; f != nil {
		fields = append(fields, zap.String("last_backend_error", f.url+": "+f.err))
	}
	s.interval = echoCounters{codes: map[string]int{}}
	s.lastErr = nil
	s.lastBackendErr = nil
	s.mu.Unlock()
	logger.Info("interval stats", fields...)
}

// logTotal logs the counters of the run. It must be called after the last
// result is added.
func (s *echoStats) logTotal() {
	s.mu.Lock()
	fields := s.total.fields()
	s.mu.Unlock()
	logger.Info("total stats", fields...)
}

// addResult counts a request as failed when err is not nil, and only records
// the latency and the failed backend calls of successful requests.
func (c *echoCounters) addResult(code string, latency time.Duration, failures []backendFailure, err error) {
	c.codes[code]++
	if err != nil {
		c.failed++
		return
	}
	c.ok++
	c.latency.record(latency)
	if len(failures) == 0 {
		return
	}
	c.degraded++
	if c.backendsFailed == nil {
		c.backendsFailed = map[string]int{}
	}
	for _, f := range failures {
		c.backendsFailed[f.url]++
	}
}

func (c *echoCounters) fields() []zap.Field {
	fields := []zap.Field{
		zap.Int("sent", c.sent),
		zap.Int("ok", c.ok),
		zap.Int("failed", c.failed),
		zap.Int("dropped", c.dropped),
		zap.Int("degraded", c.degraded),
	}
	if c.ok > 0 {
		fields = append(fields,
			zap.Duration("p50", c.latency.percentile(0.50)),
			zap.Duration("p99", c.latency.percentile(0.99)))
	}
	fields = append(fields, zap.Any("codes", c.codes))
	if len(c.backendsFailed) > 0 {
		fields = append(fields, zap.Any("backends_failed", c.backendsFailed))
	}
	return fields
}

// latencyBounds are the upper bounds of the latencyHistogram buckets: 1µs
// times the powers of 2^(1/4), rounded to two significant digits, up to
// about one hour.
var latencyBounds = func() (bounds [128]time.Duration) {
	for i := range bounds {
		ns := float64(time.Microsecond) * math.Exp2(float64(i)/4)
		unit := math.Pow(10, math.Floor(math.Log10(ns))-1)
		bounds[i] = time.Duration(math.Round(ns/unit) * unit)
	}
	return bounds
}()

type latencyHistogram struct {
	counts [len(latencyBounds)]int
	n      int
}

// record adds d to the bucket with the lowest upper bound not below d, or
// to the last bucket when d is above all bounds.
func (h *latencyHistogram) record(d time.Duration) {
	i, _ := slices.BinarySearch(latencyBounds[:], d)
	h.counts[min(i, len(h.counts)-1)]++
	h.n++
}

// percentile returns the upper bound of the bucket that holds the q quantile,
// for q in (0, 1], or 0 when the histogram is empty.
func (h *latencyHistogram) percentile(q float64) time.Duration {
	if h.n == 0 {
		return 0
	}
	rank := int(math.Ceil(q * float64(h.n)))
	for i, c := range &h.counts {
		rank -= c
		if rank <= 0 {
			return latencyBounds[i]
		}
	}
	return latencyBounds[len(latencyBounds)-1]
}
