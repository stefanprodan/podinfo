// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"strconv"
	"time"

	"github.com/gorilla/mux"
	"github.com/stefanprodan/podinfo/pkg/api/limits"
)

// RandomDelayMiddleware delays every request by a random duration between
// min and max, in seconds or milliseconds. The server leaves out the paths
// excluded from fault injection.
type RandomDelayMiddleware struct {
	min  int
	max  int
	unit string
}

// NewRandomDelayMiddleware returns a middleware that sleeps between minDelay
// and maxDelay. delayUnit is "s" or "ms", any other value counts as seconds.
func NewRandomDelayMiddleware(minDelay, maxDelay int, delayUnit string) *RandomDelayMiddleware {
	return &RandomDelayMiddleware{
		min:  minDelay,
		max:  maxDelay,
		unit: delayUnit,
	}
}

// Handler returns next wrapped so that every request sleeps first. The body is
// read before the sleep, so a client that goes away is noticed; its request
// gets a 499 and never reaches next.
func (m *RandomDelayMiddleware) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !bufferBody(w, r) {
			return
		}

		var unit time.Duration
		switch m.unit {
		case "s":
			unit = time.Second
		case "ms":
			unit = time.Millisecond
		default:
			unit = time.Second
		}

		delay := m.min
		if m.max > m.min {
			delay += rand.Intn(m.max - m.min) //nolint:gosec // the delay needs no secure randomness
		}
		timer := time.NewTimer(time.Duration(delay) * unit)
		defer timer.Stop()

		select {
		case <-timer.C:
			next.ServeHTTP(w, r)
		case <-r.Context().Done():
			_ = writeErrorMessage(w, "client closed request", statusClientClosedRequest)
		}
	})
}

// bufferBody reads the request body up to maxRequestBodySize and gives r a
// copy of it. Until the body is read the server does not notice a client
// that closed the connection. It answers 400 or 413 and reports false when
// the body cannot be read.
func bufferBody(w http.ResponseWriter, r *http.Request) bool {
	if r.Body == nil || r.Body == http.NoBody {
		return true
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodySize))
	if err != nil {
		code := http.StatusBadRequest
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			code = http.StatusRequestEntityTooLarge
		}
		_ = writeErrorMessage(w, err.Error(), code)
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return true
}

// Delay godoc
// @Summary Delay
// @Description waits for the specified period
// @Tags HTTP API
// @Produce json
// @Param seconds path int true "seconds to wait for"
// @Router /delay/{seconds} [get]
// @Success 200 {object} map[string]int "the delay in seconds"
// @Failure 400 {object} http.ErrorMessage "invalid or too large delay, or invalid request body"
// @Failure 413 {object} http.ErrorMessage "request body too large"
// @Failure 499 {object} http.ErrorMessage "client closed request"
func (s *Server) delayHandler(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)

	delay, err := parseDelay(vars["wait"])
	if err != nil {
		s.ErrorResponse(w, r, err.Error(), http.StatusBadRequest)
		return
	}

	if !s.drainBody(w, r) {
		return
	}
	s.extendDeadlines(w, delay)
	if !wait(r.Context(), delay) {
		s.ErrorResponse(w, r, "client closed request", statusClientClosedRequest)
		return
	}

	s.JSONResponse(w, r, map[string]int{"delay": delay})
}

// parseDelay parses a delay in seconds and rejects values above
// limits.MaxDelaySeconds, which would overflow a time.Duration.
func parseDelay(s string) (int, error) {
	delay, err := strconv.Atoi(s)
	if err != nil {
		return 0, err
	}
	if delay < 0 || int64(delay) > limits.MaxDelaySeconds {
		return 0, fmt.Errorf("delay %d is out of range, the maximum is %d seconds", delay, limits.MaxDelaySeconds)
	}
	return delay, nil
}

// extendDeadlines moves the read and write deadlines of the connection past a
// wait in seconds, so that the server timeout counts from the end of the wait.
func (s *Server) extendDeadlines(w http.ResponseWriter, seconds int) {
	s.extendDeadlinesBy(w, time.Duration(seconds)*time.Second)
}

// extendDeadlinesBy is extendDeadlines for a wait given as a duration.
func (s *Server) extendDeadlinesBy(w http.ResponseWriter, delay time.Duration) {
	if s.config.HTTPServerTimeout <= 0 {
		return
	}
	deadline := time.Now().Add(max(delay, 0)).Add(s.config.HTTPServerTimeout)
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)
}

// drainBody reads the request body to the end, so the server notices a
// client disconnect while the handler waits.
func (s *Server) drainBody(w http.ResponseWriter, r *http.Request) bool {
	if r.Body == nil {
		return true
	}
	_, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxRequestBodySize))
	if err == nil {
		return true
	}
	code := http.StatusBadRequest
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		code = http.StatusRequestEntityTooLarge
	}
	s.ErrorResponse(w, r, err.Error(), code)
	return false
}

// wait sleeps for the given seconds and reports whether they elapsed before
// ctx was done.
func wait(ctx context.Context, seconds int) bool {
	timer := time.NewTimer(time.Duration(seconds) * time.Second)
	defer timer.Stop()

	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
