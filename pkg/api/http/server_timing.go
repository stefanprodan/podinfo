// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/felixge/httpsnoop"
)

const serverTimingHeader = "Server-Timing"

// serverTimingMiddleware sets Server-Timing on the API responses to the time
// from the request reaching it to the response headers being written, which
// includes the middlewares registered after it. It skips /ws/echo and the
// requests of faultExcluded.
func (s *Server) serverTimingMiddleware(next http.Handler) http.Handler {
	wsEcho := s.prefixedPath("/ws/echo")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == wsEcho || s.faultExcluded(r) {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		done := false
		// An informational status is sent with the headers set so far, and
		// the final one follows with the time of its own.
		stamp := func(code int) {
			if done {
				return
			}
			done = code >= http.StatusOK || code == http.StatusSwitchingProtocols
			ms := float64(time.Since(start)) / float64(time.Millisecond)
			w.Header().Set(serverTimingHeader, "app;dur="+strconv.FormatFloat(ms, 'f', 1, 64))
		}
		next.ServeHTTP(httpsnoop.Wrap(w, httpsnoop.Hooks{
			WriteHeader: func(f httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
				return func(code int) {
					stamp(code)
					f(code)
				}
			},
			Write: func(f httpsnoop.WriteFunc) httpsnoop.WriteFunc {
				return func(b []byte) (int, error) {
					stamp(http.StatusOK)
					return f(b)
				}
			},
			ReadFrom: func(f httpsnoop.ReadFromFunc) httpsnoop.ReadFromFunc {
				return func(src io.Reader) (int64, error) {
					stamp(http.StatusOK)
					return f(src)
				}
			},
			// A flush before the first write sends the headers.
			Flush: func(f httpsnoop.FlushFunc) httpsnoop.FlushFunc {
				return func() {
					stamp(http.StatusOK)
					f()
				}
			},
		}), r)
		// A handler that wrote nothing answers 200 when it returns.
		stamp(http.StatusOK)
	})
}
