// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// maxDrainedBody is how much of a response body is read before closing it,
// so that the HTTP/1.1 connection can be reused.
const maxDrainedBody = 64 << 10

type httpSender struct {
	*connPool[*http.Client]
	address string
	body    string
	header  http.Header
	host    string
}

// newHTTPSender returns a sender that posts the body to address, with
// http:// prepended when it has no scheme.
func newHTTPSender(address string, opts *echoOptions) (*httpSender, error) {
	if !strings.Contains(address, "://") {
		address = "http://" + address
	}
	u, err := url.Parse(address)
	if err != nil {
		return nil, err
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return nil, fmt.Errorf("address %q must start with http:// or https://", address)
	case u.Hostname() == "":
		return nil, fmt.Errorf("address %q has no host", address)
	}
	if opts.skipVerify && u.Scheme == "http" {
		return nil, errors.New("--insecure-skip-verify requires an https:// address")
	}

	header, err := parseEchoHeaders(opts.headers)
	if err != nil {
		return nil, err
	}
	host := header.Get("Host")
	header.Del("Host")
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "text/plain")
	}

	pool, err := newConnPool(opts.connections, func() (*http.Client, error) {
		return newEchoHTTPClient(opts), nil
	}, nil, (*http.Client).CloseIdleConnections)
	if err != nil {
		return nil, err
	}
	return &httpSender{connPool: pool, address: address, body: opts.body, header: header, host: host}, nil
}

// newEchoHTTPClient returns a client with its own connections that does not
// follow redirects. It keeps idle as many connections as its share of the
// requests in flight. HTTP/2 is used only over TLS.
func newEchoHTTPClient(opts *echoOptions) *http.Client {
	idle := (opts.maxInflight + opts.connections - 1) / opts.connections
	transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck // http.DefaultTransport is a *http.Transport
	transport.MaxIdleConnsPerHost = idle
	transport.MaxIdleConns = max(transport.MaxIdleConns, idle)
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: 10 * time.Second, PingTimeout: 5 * time.Second}
	if opts.skipVerify {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // set by the --insecure-skip-verify flag
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// send returns the response status code, or timeout or error when the
// response or its body could not be read. Only a 2xx status code is a
// success. The failed backend calls are read from a 2xx podinfo echo
// response, one with a JSON content type and an X-Hostname header.
func (s *httpSender) send(ctx context.Context) (string, []backendFailure, error) {
	client, release := s.acquire()
	defer release()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.address, strings.NewReader(s.body))
	if err != nil {
		return "error", nil, err
	}
	req.Header = s.header.Clone()
	req.Host = s.host

	resp, err := client.Do(req)
	if err != nil {
		return transportErrorCode(err), nil, err
	}
	defer resp.Body.Close()
	body := io.LimitReader(resp.Body, maxDrainedBody)
	success := resp.StatusCode >= 200 && resp.StatusCode <= 299
	var failures []backendFailure
	if success && isEchoResponse(resp.Header) {
		failures, err = decodeBackendFailures(body)
	}
	if err == nil {
		_, err = io.Copy(io.Discard, body)
	}
	if err != nil {
		return transportErrorCode(err), nil, err
	}

	code := strconv.Itoa(resp.StatusCode)
	if !success {
		return code, nil, fmt.Errorf("status code %d", resp.StatusCode)
	}
	return code, failures, nil
}

// echoBackend is the part of a backend entry of a podinfo echo response that
// podcli reads.
type echoBackend struct {
	URL      string        `json:"url"`
	Error    string        `json:"error"`
	Backends []echoBackend `json:"backends"`
}

// isEchoResponse reports whether header is the one of a podinfo echo
// response: an X-Hostname and an application/json Content-Type. It does not
// check the status code.
func isEchoResponse(header http.Header) bool {
	if header.Get("X-Hostname") == "" {
		return false
	}
	mediaType, _, _ := strings.Cut(header.Get("Content-Type"), ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "application/json")
}

// decodeBackendFailures returns the failed backend calls of an echo response,
// or none when the body is not valid JSON, which includes a body cut short by
// the drain limit. The error is the one of reading the body.
func decodeBackendFailures(body io.Reader) ([]backendFailure, error) {
	var res struct {
		Backends []echoBackend `json:"backends"`
	}
	err := json.NewDecoder(body).Decode(&res)
	if err == nil {
		return appendHTTPFailures(nil, res.Backends), nil
	}
	_, syntaxErr := errors.AsType[*json.SyntaxError](err)
	_, typeErr := errors.AsType[*json.UnmarshalTypeError](err)
	if syntaxErr || typeErr || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, nil
	}
	return nil, err
}

// appendHTTPFailures appends the entries with an error, depth first.
func appendHTTPFailures(failures []backendFailure, backends []echoBackend) []backendFailure {
	for _, b := range backends {
		if b.Error != "" {
			failures = append(failures, backendFailure{url: b.URL, err: b.Error})
		}
		failures = appendHTTPFailures(failures, b.Backends)
	}
	return failures
}

func transportErrorCode(err error) string {
	if netErr, ok := errors.AsType[net.Error](err); errors.Is(err, context.DeadlineExceeded) || ok && netErr.Timeout() {
		return "timeout"
	}
	return "error"
}
