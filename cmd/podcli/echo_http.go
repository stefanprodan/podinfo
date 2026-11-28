// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/tls"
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
// success.
func (s *httpSender) send(ctx context.Context) (string, error) {
	client, release := s.acquire()
	defer release()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.address, strings.NewReader(s.body))
	if err != nil {
		return "error", err
	}
	req.Header = s.header.Clone()
	req.Host = s.host

	resp, err := client.Do(req)
	if err != nil {
		return transportErrorCode(err), err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainedBody)); err != nil {
		return transportErrorCode(err), err
	}

	code := strconv.Itoa(resp.StatusCode)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return code, fmt.Errorf("status code %d", resp.StatusCode)
	}
	return code, nil
}

func transportErrorCode(err error) string {
	if netErr, ok := errors.AsType[net.Error](err); errors.Is(err, context.DeadlineExceeded) || ok && netErr.Timeout() {
		return "timeout"
	}
	return "error"
}
