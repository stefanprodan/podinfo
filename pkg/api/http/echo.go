// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/stefanprodan/podinfo/v7/pkg/api/limits"
	"github.com/stefanprodan/podinfo/v7/pkg/telemetry"
	"github.com/stefanprodan/podinfo/v7/pkg/version"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
)

// EchoResponse is the response of an echo service with backends.
type EchoResponse struct {
	// Hostname is the pod that answered.
	Hostname string `json:"hostname"`
	// Body is the posted content.
	Body string `json:"body"`
	// Backends has one entry per backend, in the order of --backend-url.
	Backends []EchoBackend `json:"backends,omitempty"`
}

// EchoBackend is a call to an echo backend and, when the backend is podinfo,
// the calls it made to its own backends.
type EchoBackend struct {
	// URL is the backend address without userinfo, query and fragment.
	URL string `json:"url"`
	// Status is the response status code, absent when there was no response.
	Status int `json:"status,omitempty"`
	// Duration is how long the call took in seconds, like "0.002134s",
	// absent when no request was sent.
	Duration string `json:"duration,omitempty"`
	// Hostname is the X-Hostname of the backend response.
	Hostname string `json:"hostname,omitempty"`
	// Error is why the call failed, absent on success.
	Error string `json:"error,omitempty"`
	// Backends are the calls made by the backend, in its order.
	Backends []EchoBackend `json:"backends,omitempty"`
}

const (
	hostnameHeader  = "X-Hostname"
	echoDepthHeader = "X-Echo-Depth"
)

// Echo godoc
// @Summary Echo
// @Description echos the posted content, or when backend URLs are set posts it to each backend and returns the calls made by every service below this one
// @Tags HTTP API
// @Accept json,plain,octet-stream
// @Produce octet-stream,json
// @Param payload body string false "content to echo"
// @Param X-Echo-Depth header integer false "depth of the call from the first echo service, at 10 or more the backends are not called"
// @Router /echo [post]
// @Router /api/echo [post]
// @Success 202 {file} file "the posted content, without backends"
// @Success 200 {object} http.EchoResponse "the posted content and the call to each backend"
// @Failure 400 {object} http.ErrorMessage "invalid request body"
// @Failure 413 {object} http.ErrorMessage "request body too large"
// @Failure 499 {object} http.ErrorMessage "client closed request"
// @Header 200,202,400,413,499 {string} X-Hostname "pod that answered"
// @Header 200,202 {string} X-Color "value of --ui-color"
func (s *Server) echoHandler(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readLimitedBody(w, r)
	if !ok {
		return
	}
	defer r.Body.Close()

	if len(s.config.BackendURL) > 0 {
		depth := echoDepth(r)
		result := EchoResponse{
			Hostname: s.config.Hostname,
			Body:     string(body),
			Backends: make([]EchoBackend, len(s.config.BackendURL)),
		}
		if s.config.HTTPClientTimeout > 0 {
			s.extendDeadlinesBy(w, s.config.HTTPClientTimeout)
		}
		var wg sync.WaitGroup
		for i, backend := range s.config.BackendURL {
			wg.Go(func() {
				result.Backends[i] = s.callBackend(r, backend, body, depth)
			})
		}
		wg.Wait()
		if r.Context().Err() != nil {
			s.ErrorResponse(w, r, "client closed request", statusClientClosedRequest)
			return
		}

		w.Header().Set("X-Color", s.config.UIColor)
		s.JSONResponse(w, r, result)
	} else {
		s.logPayload(r.Context(), body)
		setRawResponseHeaders(w)
		w.Header().Set("X-Color", s.config.UIColor)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write(body)
	}
}

// callBackend posts body to the backend with depth+1 in X-Echo-Depth. A
// server at limits.MaxEchoDepth or deeper reports the backend as failed
// without calling it.
func (s *Server) callBackend(r *http.Request, backend string, body []byte, depth int) EchoBackend {
	ctx := r.Context()
	span := trace.SpanFromContext(ctx)
	display, ok := backendURL(backend)
	var attrs []attribute.KeyValue
	if ok {
		attrs = append(attrs, semconv.URLFull(display))
	}
	urlAttr := trace.WithAttributes(attrs...)

	entry := EchoBackend{URL: display}
	failed := func(err error) EchoBackend {
		if ctx.Err() == nil {
			s.logger.Error("backend call failed", zap.Error(err), zap.String("url", display), telemetry.Context(ctx))
			span.RecordError(errBackendCall, urlAttr)
		}
		entry.Error = err.Error()
		return entry
	}

	if depth >= limits.MaxEchoDepth {
		return failed(errMaxEchoDepth)
	}

	callCtx := ctx
	if s.config.HTTPClientTimeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, s.config.HTTPClientTimeout)
		defer cancel()
	}
	backendReq, err := http.NewRequestWithContext(callCtx, http.MethodPost, backend, bytes.NewReader(body))
	if err != nil {
		return failed(redactURLError(err, display))
	}

	if id := r.Header.Get("X-Request-ID"); id != "" {
		backendReq.Header.Set("X-Request-ID", id)
	}
	backendReq.Header.Set("X-Api-Version", version.VERSION)
	backendReq.Header.Set("X-Api-Revision", version.REVISION)
	backendReq.Header.Set(echoDepthHeader, strconv.Itoa(depth+1))

	client, err := s.backendClient(backend)
	if err != nil {
		return failed(redactURLError(err, display))
	}

	start := time.Now()
	resp, err := client.Do(backendReq)
	if err != nil {
		entry.Duration = echoDuration(time.Since(start))
		return failed(redactURLError(err, display))
	}
	defer resp.Body.Close()
	entry.Status = resp.StatusCode
	entry.Hostname = resp.Header.Get(hostnameHeader)

	if resp.StatusCode >= 300 {
		entry.Duration = echoDuration(time.Since(start))
		s.logger.Error("backend call failed", zap.Int("status", resp.StatusCode), zap.String("url", display), telemetry.Context(ctx))
		span.RecordError(fmt.Errorf("backend response status code %v", resp.StatusCode), urlAttr)
		entry.Error = fmt.Sprintf("response status code %v", resp.StatusCode)
		return entry
	}

	size, backends, err := readBackendBody(resp)
	entry.Duration = echoDuration(time.Since(start))
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Error(
				"reading the backend response body failed",
				zap.Error(err),
				zap.String("url", display),
				telemetry.Context(ctx))
			span.RecordError(errBackendRead, urlAttr)
		}
		entry.Error = err.Error()
		return entry
	}
	s.logger.Debug("payload received from backend", zap.Int64("size", size), zap.String("url", display), telemetry.Context(ctx))
	entry.Backends = backends
	return entry
}

// readBackendBody reads the body of resp to the end and returns its size and,
// when resp is a podinfo echo response, the backends it reports. Bodies over
// limits.MaxBackendResponseSize fail with errBackendTooLarge.
func readBackendBody(resp *http.Response) (int64, []EchoBackend, error) {
	lr := &io.LimitedReader{R: resp.Body, N: limits.MaxBackendResponseSize + 1}
	var backends []EchoBackend
	if isEchoResponse(resp) {
		var node struct {
			Backends []EchoBackend `json:"backends"`
		}
		if json.NewDecoder(lr).Decode(&node) == nil {
			backends = node.Backends
		}
	}
	if _, err := io.Copy(io.Discard, lr); err != nil {
		return 0, nil, err
	}
	if lr.N == 0 {
		return 0, nil, errBackendTooLarge
	}
	return limits.MaxBackendResponseSize + 1 - lr.N, backends, nil
}

// isEchoResponse reports whether resp is the JSON response of a podinfo echo
// service with backends.
func isEchoResponse(resp *http.Response) bool {
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return resp.StatusCode == http.StatusOK && err == nil && mediaType == "application/json" &&
		resp.Header.Get(hostnameHeader) != ""
}

// echoDepth returns the X-Echo-Depth of the request, 0 when it is missing,
// invalid or negative.
func echoDepth(r *http.Request) int {
	depth, err := strconv.Atoi(r.Header.Get(echoDepthHeader))
	if err != nil || depth < 0 {
		return 0
	}
	return depth
}

// echoDuration formats d as protojson formats a google.protobuf.Duration, so
// the HTTP and gRPC echo responses show the same value.
func echoDuration(d time.Duration) string {
	b, _ := protojson.Marshal(durationpb.New(d))
	return strings.Trim(string(b), `"`)
}

// hostnameMiddleware sets X-Hostname on the responses of the echo routes,
// including the errors of the middlewares registered after it.
func (s *Server) hostnameMiddleware(next http.Handler) http.Handler {
	echo, apiEcho := s.prefixedPath("/echo"), s.prefixedPath("/api/echo")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p := r.URL.Path; p == echo || p == apiEcho || strings.HasPrefix(p, echo+"/") || strings.HasPrefix(p, apiEcho+"/") {
			w.Header().Set(hostnameHeader, s.config.Hostname)
		}
		next.ServeHTTP(w, r)
	})
}

var (
	errBackendCall     = errors.New("backend call failed")
	errBackendRead     = errors.New("reading the backend response failed")
	errBackendTooLarge = errors.New("response body too large")
	errInvalidURL      = errors.New("invalid URL")
	errMaxEchoDepth    = fmt.Errorf("max echo depth of %d exceeded", limits.MaxEchoDepth)
)

// backendURL returns the URL without userinfo, query and fragment, the form
// shown in logs, responses and traces.
func backendURL(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "[invalid]", false
	}
	return displayURL(u)
}

func displayURL(u *url.URL) (string, bool) {
	if u.Opaque != "" || u.Host == "" {
		return "[invalid]", false
	}
	d := *u
	d.User, d.RawQuery, d.ForceQuery, d.Fragment, d.RawFragment = nil, "", false, "", ""
	return d.String(), true
}

// redactURLError replaces the URL that net/url and net/http errors embed with
// the display URL. Parse errors can quote part of the URL, so they become
// errInvalidURL.
func redactURLError(err error, display string) error {
	ue, ok := errors.AsType[*url.Error](err)
	if !ok {
		return err
	}
	if ue.Op == "parse" {
		return errInvalidURL
	}
	return &url.Error{Op: ue.Op, URL: display, Err: ue.Err}
}

// maxLoggedPayloadSize is the largest payload logged at debug level.
const maxLoggedPayloadSize = limits.MaxLoggedPayloadSize

// logPayload logs the request body at debug level. JSON bodies are embedded
// as JSON objects in the log line, other bodies as strings. Bodies over
// maxLoggedPayloadSize are logged with their size only.
func (s *Server) logPayload(ctx context.Context, body []byte) {
	if ce := s.logger.Check(zap.DebugLevel, "payload received"); ce != nil {
		fields := []zap.Field{zap.Int("size", len(body)), telemetry.Context(ctx)}
		switch {
		case len(body) > maxLoggedPayloadSize:
		case json.Valid(body):
			fields = append(fields, zap.Reflect("payload", json.RawMessage(body)))
		default:
			fields = append(fields, zap.String("payload", string(body)))
		}
		ce.Write(fields...)
	}
}
