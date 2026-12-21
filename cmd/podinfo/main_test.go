// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"go.uber.org/zap"
	go_grpc "google.golang.org/grpc"
	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/stefanprodan/podinfo/v7/pkg/api/grpc"
	tokenv1 "github.com/stefanprodan/podinfo/v7/pkg/api/grpc/token/v1"
	podinfohttp "github.com/stefanprodan/podinfo/v7/pkg/api/http"
	"github.com/stefanprodan/podinfo/v7/pkg/telemetry"
	"github.com/stefanprodan/podinfo/v7/pkg/token"
)

const runMainEnv = "TEST_RUN_MAIN"

// TestMain runs main in place of the tests when the test binary is executed
// by runMain.
func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

func mainCmd(ctx context.Context, t *testing.T, env []string, args ...string) *exec.Cmd {
	t.Helper()
	dir := t.TempDir()
	args = append([]string{"--host=127.0.0.1", "--port=0", "--artifact-path=", "--data-path=" + dir, "--config-path=" + dir}, args...)
	cmd := exec.CommandContext(ctx, os.Args[0], args...) //nolint:gosec // re-executes the test binary
	cmd.Env = append([]string{runMainEnv + "=1", "OTEL_SDK_DISABLED=true"}, env...)
	return cmd
}

func runMain(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := mainCmd(ctx, t, env, args...).CombinedOutput()
	return string(out), err
}

func freeAddr(t *testing.T) (addr, port string) {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, err = net.SplitHostPort(l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return l.Addr().String(), port
}

// startMain runs main with an HTTP and a gRPC port until the test ends, and
// returns their addresses once podinfo is ready.
func startMain(t *testing.T, args ...string) (httpAddr, grpcAddr string) {
	t.Helper()
	httpAddr, grpcAddr, _ = startMainLogs(t, nil, args...)
	return httpAddr, grpcAddr
}

// startMainLogs is startMain with a function that returns what podinfo has
// logged so far.
func startMainLogs(t *testing.T, env []string, args ...string) (httpAddr, grpcAddr string, logs func() string) {
	t.Helper()
	httpAddr, httpPort := freeAddr(t)
	grpcAddr, grpcPort := freeAddr(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)

	out, err := os.Create(filepath.Join(t.TempDir(), "podinfo.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	logs = func() string {
		t.Helper()
		content, err := os.ReadFile(out.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	cmd := mainCmd(ctx, t, env, append([]string{"--port=" + httpPort, "--grpc-port=" + grpcPort, "--level=debug"}, args...)...)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	stop := func() {
		http.DefaultClient.CloseIdleConnections()
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			cancel()
			<-exited
		}
	}
	t.Cleanup(stop)

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+httpAddr+"/readyz", nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return httpAddr, grpcAddr, logs
			}
		}
		select {
		case <-exited:
			t.Fatalf("podinfo exited before it was ready: %s", logs())
		case <-ctx.Done():
			stop()
			t.Fatalf("podinfo was not ready in time: %s", logs())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func TestGRPCTLSRequiresPort(t *testing.T) {
	out, err := runMain(t, nil, "--grpc-tls")
	if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 1 {
		t.Errorf("got error %v, want exit code 1", err)
	}
	if want := "--grpc-tls requires --grpc-port"; !strings.Contains(out, want) {
		t.Errorf("got output %q, want %q", out, want)
	}
}

func TestJWTKeyFileInvalid(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{filepath.Join(t.TempDir(), "missing"), empty} {
		out, err := runMain(t, nil, "--jwt-key-file="+file)
		if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 1 {
			t.Errorf("%s: got error %v, want exit code 1", file, err)
		}
		if want := "loading the JWT signing key failed"; !strings.Contains(out, want) {
			t.Errorf("%s: got output %q, want %q", file, out, want)
		}
	}
}

func TestJWTKeyTooShort(t *testing.T) {
	const short = "0123456789-0123456789-012345678"
	dir := t.TempDir()
	file := filepath.Join(dir, "jwt-key")
	if err := os.WriteFile(file, []byte(short), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("jwt-secret: "+short+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		source string
		env    []string
		args   []string
	}{
		{source: "--jwt-key-file", args: []string{"--jwt-key-file=" + file}},
		{source: "PODINFO_JWT_SECRET", env: []string{"PODINFO_JWT_SECRET=" + short}},
		{source: "jwt-secret in the config file", args: []string{"--config-path=" + dir}},
	}
	for _, tt := range tests {
		t.Run(tt.source, func(t *testing.T) {
			out, err := runMain(t, tt.env, tt.args...)
			if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 1 {
				t.Errorf("got error %v, want exit code 1", err)
			}
			for _, want := range []string{"loading the JWT signing key failed", tt.source, "the minimum is 32"} {
				if !strings.Contains(out, want) {
					t.Errorf("got output %q, want %q", out, want)
				}
			}
			if strings.Contains(out, short) {
				t.Errorf("the output contains the key: %q", out)
			}
		})
	}
}

func TestJWTFlagsInvalid(t *testing.T) {
	tests := []struct {
		name string
		env  []string
		args []string
		code int
		want string
	}{
		{name: "empty issuer", args: []string{"--jwt-issuer="}, code: 1, want: "--jwt-issuer must not be empty"},
		{name: "zero max ttl", args: []string{"--jwt-max-ttl=0"}, code: 1, want: "--jwt-max-ttl must be at least 1s"},
		{name: "max ttl below one second", args: []string{"--jwt-max-ttl=999ms"}, code: 1, want: "--jwt-max-ttl must be at least 1s"},
		{name: "negative max ttl", args: []string{"--jwt-max-ttl=-1h"}, code: 1, want: "--jwt-max-ttl must be at least 1s"},
		{name: "max ttl in the environment", env: []string{"PODINFO_JWT_MAX_TTL=soon"}, code: 1, want: "--jwt-max-ttl is not a valid duration"},
		{name: "max ttl not a duration", args: []string{"--jwt-max-ttl=soon"}, code: 2, want: `invalid argument "soon" for "--jwt-max-ttl"`},
		{name: "JWKS URL of another scheme", args: []string{"--jwt-jwks-url=ftp://issuer.test/jwks.json"}, code: 1, want: "--jwt-jwks-url is not valid"},
		{name: "JWKS URL without a scheme", args: []string{"--jwt-jwks-url=issuer.test:9898/jwks.json"}, code: 1, want: "--jwt-jwks-url is not valid"},
		{name: "JWKS URL without a host", args: []string{"--jwt-jwks-url=https:///jwks.json"}, code: 1, want: "is not an http or https URL with a host"},
		{name: "JWKS URL with a port and no host", args: []string{"--jwt-jwks-url=http://:9898/jwks.json"}, code: 1, want: "is not an http or https URL with a host"},
		{name: "JWKS URL that cannot be parsed", env: []string{"PODINFO_JWT_JWKS_URL=http://issuer.test:port/"}, code: 1, want: "--jwt-jwks-url is not valid"},
		{name: "JWKS refresh below the minimum", args: []string{"--jwt-jwks-url=http://issuer.test/jwks.json", "--jwt-jwks-refresh=9s"}, code: 1, want: "--jwt-jwks-refresh must be at least 10s"},
		{name: "zero JWKS refresh", args: []string{"--jwt-jwks-url=http://issuer.test/jwks.json", "--jwt-jwks-refresh=0"}, code: 1, want: "--jwt-jwks-refresh must be at least 10s"},
		{
			name: "JWKS refresh in the environment",
			env:  []string{"PODINFO_JWT_JWKS_URL=http://issuer.test/jwks.json", "PODINFO_JWT_JWKS_REFRESH=soon"},
			code: 1,
			want: "--jwt-jwks-refresh is not a valid duration",
		},
		{name: "JWKS refresh not a duration", args: []string{"--jwt-jwks-refresh=soon"}, code: 2, want: `invalid argument "soon" for "--jwt-jwks-refresh"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runMain(t, tt.env, tt.args...)
			if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != tt.code {
				t.Errorf("got error %v, want exit code %d", err, tt.code)
			}
			if !strings.Contains(out, tt.want) {
				t.Errorf("got output %q, want %q", out, tt.want)
			}
		})
	}
}

func TestJWTIssuerAndMaxTTL(t *testing.T) {
	const issuer = "https://issuer.test"
	httpAddr, grpcAddr := startMain(t, "--jwt-issuer="+issuer, "--jwt-max-ttl=2h")

	conn, err := go_grpc.NewClient(grpcAddr, go_grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := tokenv1.NewTokenServiceClient(conn)

	post := func(body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://"+httpAddr+"/token", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, out
	}

	code, body := post(`{"sub":"alice","ttl":"2h"}`)
	if code != http.StatusOK {
		t.Fatalf("got status %d from /token with the longest ttl", code)
	}
	var issued podinfohttp.TokenResponse
	if err := json.Unmarshal(body, &issued); err != nil {
		t.Fatal(err)
	}
	if code, _ := post(`{"ttl":"2h1s"}`); code != http.StatusBadRequest {
		t.Errorf("got status %d from /token with a ttl above the maximum, want %d", code, http.StatusBadRequest)
	}

	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+issued.Token)
	validated, err := client.TokenValidate(ctx, &tokenv1.TokenValidateRequest{})
	if err != nil {
		t.Fatalf("the gRPC server rejected the token issued over HTTP: %v", err)
	}
	if validated.GetSubject() != "alice" || validated.GetIssuer() != issuer {
		t.Errorf("got subject %q and issuer %q, want alice and %s", validated.GetSubject(), validated.GetIssuer(), issuer)
	}

	generated, err := client.TokenGenerate(context.Background(), &tokenv1.TokenGenerateRequest{TtlSeconds: 7200})
	if err != nil {
		t.Fatalf("the gRPC server refused the longest ttl: %v", err)
	}
	if _, err := client.TokenGenerate(context.Background(), &tokenv1.TokenGenerateRequest{TtlSeconds: 7201}); status.Code(err) != grpccodes.InvalidArgument {
		t.Errorf("gRPC ttl above the maximum: got %v, want %s", err, grpccodes.InvalidArgument)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+httpAddr+"/token/validate", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+generated.GetToken())
	validateResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer validateResp.Body.Close()
	if validateResp.StatusCode != http.StatusOK {
		t.Fatalf("the HTTP server rejected the token issued over gRPC: status %d", validateResp.StatusCode)
	}
	var claims podinfohttp.TokenValidationResponse
	if err := json.NewDecoder(validateResp.Body).Decode(&claims); err != nil {
		t.Fatal(err)
	}
	if claims.Iss != issuer || claims.ExpiresAt.Sub(claims.IssuedAt) != 2*time.Hour {
		t.Errorf("got issuer %q and a validity of %s, want %s and 2h", claims.Iss, claims.ExpiresAt.Sub(claims.IssuedAt), issuer)
	}

	defaults := token.NewService(token.DemoKey())
	if _, err := defaults.Validate(t.Context(), issued.Token); !errors.Is(err, jwt.ErrTokenInvalidIssuer) {
		t.Errorf("a service with the default issuer: got %v, want %v", err, jwt.ErrTokenInvalidIssuer)
	}
}

func TestJWTKeyFile(t *testing.T) {
	const secret = "key-file-0123456789-0123456789-0123456789"
	file := filepath.Join(t.TempDir(), "jwt-key")
	if err := os.WriteFile(file, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	httpAddr, grpcAddr := startMain(t, "--jwt-key-file="+file)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://"+httpAddr+"/token", strings.NewReader("test"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("got status %d from /token", resp.StatusCode)
	}
	var issued podinfohttp.TokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&issued); err != nil {
		t.Fatal(err)
	}

	key, err := token.NewStatic(secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := token.NewService(key).Validate(t.Context(), issued.Token); err != nil {
		t.Errorf("the HTTP server did not sign with the key file content: %v", err)
	}

	conn, err := go_grpc.NewClient(grpcAddr, go_grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+issued.Token)
	validated, err := tokenv1.NewTokenServiceClient(conn).TokenValidate(ctx, &tokenv1.TokenValidateRequest{})
	if err != nil {
		t.Fatalf("the gRPC server rejected the token issued over HTTP: %v", err)
	}
	if validated.GetToken() != "test" {
		t.Errorf("got token name %q, want test", validated.GetToken())
	}
}

func writePEM(t *testing.T, blockType string, der []byte) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "tls.key")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestJWTKeyFilePEM(t *testing.T) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	const issuer = "https://issuer.test"
	httpAddr, grpcAddr := startMain(t, "--jwt-key-file="+writePEM(t, "EC PRIVATE KEY", der), "--jwt-issuer="+issuer)

	get := func(method, route string, into any) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), method, "http://"+httpAddr+route, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("got status %d from %s", resp.StatusCode, route)
		}
		if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
			t.Fatal(err)
		}
	}
	var issued struct {
		Token string `json:"token"`
	}
	get(http.MethodPost, "/token", &issued)
	var set token.JWKS
	get(http.MethodGet, "/.well-known/jwks.json", &set)

	segment, _, _ := strings.Cut(issued.Token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		t.Fatal(err)
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		t.Fatal(err)
	}
	if header.Alg != "ES256" || header.Kid == "" {
		t.Fatalf("got token header %+v, want ES256 and a kid", header)
	}
	if len(set.Keys) != 1 || set.Keys[0].Kid != header.Kid {
		t.Errorf("got JWKS %+v, want the key %s of the token", set, header.Kid)
	}

	conn, err := go_grpc.NewClient(grpcAddr, go_grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+issued.Token)
	validated, err := tokenv1.NewTokenServiceClient(conn).TokenValidate(ctx, &tokenv1.TokenValidateRequest{})
	if err != nil {
		t.Fatalf("the gRPC server rejected the token issued over HTTP: %v", err)
	}
	if got := validated.GetIssuer(); got != issuer {
		t.Errorf("got issuer %q, want %q", got, issuer)
	}
}

func TestJWTKeyFilePEMInvalid(t *testing.T) {
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p384DER, err := x509.MarshalECPrivateKey(p384)
	if err != nil {
		t.Fatal(err)
	}
	public, err := x509.MarshalPKIXPublicKey(&p384.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		file string
		want string
	}{
		{name: "P-384", file: writePEM(t, "EC PRIVATE KEY", p384DER), want: "only P-256 is supported"},
		{name: "public key", file: writePEM(t, "PUBLIC KEY", public), want: "is not a private key"},
		{name: "garbage", file: writePEM(t, "PRIVATE KEY", []byte("not a key")), want: "parsing the PEM private key failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runMain(t, nil, "--jwt-key-file="+tt.file)
			if exitErr, ok := errors.AsType[*exec.ExitError](err); !ok || exitErr.ExitCode() != 1 {
				t.Errorf("got error %v, want exit code 1", err)
			}
			for _, want := range []string{"loading the JWT signing key failed", "--jwt-key-file", tt.want} {
				if !strings.Contains(out, want) {
					t.Errorf("got output %q, want %q", out, want)
				}
			}
		})
	}
}

func TestJWTRemoteJWKS(t *testing.T) {
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	// The refresh below the minimum is ignored without a JWKS URL.
	issuerAddr, issuerGRPC, issuerLogs := startMainLogs(t, nil, "--jwt-key-file="+writePEM(t, "EC PRIVATE KEY", der), "--jwt-jwks-refresh=1s")
	backendAddr, backendGRPC, backendLogs := startMainLogs(t, nil, "--jwt-jwks-url=http://"+issuerAddr+"/.well-known/jwks.json", "--jwt-audience=backend")

	const remoteOnly = "tokens signed with the built-in JWT key are not accepted because a remote JWKS is set"
	if got := strings.Count(backendLogs(), remoteOnly); got != 1 {
		t.Errorf("got %d log lines about the built-in key with a JWKS URL and no key, want 1", got)
	}
	if strings.Contains(issuerLogs(), remoteOnly) {
		t.Error("got the log line about the built-in key without a JWKS URL")
	}
	forged, _, err := token.NewService(token.DemoKey()).Issue(token.Request{Subject: "alice", Audience: []string{"backend"}})
	if err != nil {
		t.Fatal(err)
	}

	issue := func(addr, body string) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+"/token", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var issued podinfohttp.TokenResponse
		if err := json.NewDecoder(resp.Body).Decode(&issued); err != nil || issued.Token == "" {
			t.Fatalf("got status %d and error %v from /token", resp.StatusCode, err)
		}
		return issued.Token
	}
	validateHTTP := func(addr, signed string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/token/validate", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+signed)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	validateGRPC := func(addr, signed string) grpccodes.Code {
		t.Helper()
		conn, err := go_grpc.NewClient(addr, go_grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+signed)
		_, err = tokenv1.NewTokenServiceClient(conn).TokenValidate(ctx, &tokenv1.TokenValidateRequest{})
		return status.Code(err)
	}

	tests := []struct {
		name     string
		token    string
		http     string
		grpc     string
		wantHTTP int
		wantGRPC grpccodes.Code
	}{
		{
			name: "token of the issuer on the backend", token: issue(issuerAddr, `{"sub":"alice","aud":"backend"}`),
			http: backendAddr, grpc: backendGRPC, wantHTTP: http.StatusOK, wantGRPC: grpccodes.OK,
		},
		{
			name: "token of the issuer without the audience on the backend", token: issue(issuerAddr, `{"sub":"alice"}`),
			http: backendAddr, grpc: backendGRPC, wantHTTP: http.StatusForbidden, wantGRPC: grpccodes.PermissionDenied,
		},
		{
			name: "token of the backend on the backend", token: issue(backendAddr, `{"aud":"backend"}`),
			http: backendAddr, grpc: backendGRPC, wantHTTP: http.StatusUnauthorized, wantGRPC: grpccodes.Unauthenticated,
		},
		{
			name: "token forged with the built-in key on the backend", token: forged,
			http: backendAddr, grpc: backendGRPC, wantHTTP: http.StatusUnauthorized, wantGRPC: grpccodes.Unauthenticated,
		},
		{
			name: "token of the backend on the issuer", token: issue(backendAddr, `{"aud":"backend"}`),
			http: issuerAddr, grpc: issuerGRPC, wantHTTP: http.StatusUnauthorized, wantGRPC: grpccodes.Unauthenticated,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validateHTTP(tt.http, tt.token); got != tt.wantHTTP {
				t.Errorf("got status %d over HTTP, want %d", got, tt.wantHTTP)
			}
			if got := validateGRPC(tt.grpc, tt.token); got != tt.wantGRPC {
				t.Errorf("got %s over gRPC, want %s", got, tt.wantGRPC)
			}
		})
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+backendAddr+"/.well-known/jwks.json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var set token.JWKS
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		t.Fatal(err)
	}
	if len(set.Keys) != 0 {
		t.Errorf("got the keys %+v in the JWKS of the backend, want none of the remote ones", set.Keys)
	}
}

func TestJWTRemoteJWKSBuiltInKeyAsSecret(t *testing.T) {
	const builtIn = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9"
	forged, _, err := token.NewService(token.DemoKey()).Issue(token.Request{})
	if err != nil {
		t.Fatal(err)
	}
	secret, err := token.NewStatic(builtIn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := token.NewService(secret).Validate(t.Context(), forged); err != nil {
		t.Fatalf("the secret of the test is not the built-in key: %v", err)
	}
	file := filepath.Join(t.TempDir(), "jwt-key")
	if err := os.WriteFile(file, []byte(builtIn), 0o600); err != nil {
		t.Fatal(err)
	}
	jwksAddr, _ := freeAddr(t)
	jwksURL := "--jwt-jwks-url=http://" + jwksAddr + "/.well-known/jwks.json"

	tests := []struct {
		name string
		env  []string
		args []string
	}{
		{name: "PODINFO_JWT_SECRET", env: []string{"PODINFO_JWT_SECRET=" + builtIn}, args: []string{jwksURL}},
		{name: "key file", args: []string{jwksURL, "--jwt-key-file=" + file}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			httpAddr, _, logs := startMainLogs(t, tt.env, tt.args...)
			if got := strings.Count(logs(), "tokens signed with the built-in JWT key are not accepted because a remote JWKS is set"); got != 1 {
				t.Errorf("got %d log lines about the built-in key, want 1", got)
			}

			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+httpAddr+"/token", http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var issued podinfohttp.TokenResponse
			if err := json.NewDecoder(resp.Body).Decode(&issued); err != nil || issued.Token == "" {
				t.Fatalf("got status %d and error %v from /token", resp.StatusCode, err)
			}
			for _, signed := range []string{issued.Token, forged} {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+httpAddr+"/token/validate", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+signed)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusUnauthorized {
					t.Errorf("got status %d for a token signed with the built-in key, want %d", resp.StatusCode, http.StatusUnauthorized)
				}
			}
		})
	}
}

func TestJWTRemoteJWKSUnreachable(t *testing.T) {
	jwksAddr, _ := freeAddr(t)
	file := filepath.Join(t.TempDir(), "jwt-key")
	if err := os.WriteFile(file, []byte("key-file-0123456789-0123456789-0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	httpAddr, _, logs := startMainLogs(t, nil, "--jwt-jwks-url=http://"+jwksAddr+"/.well-known/jwks.json", "--jwt-key-file="+file)
	if strings.Contains(logs(), "tokens signed with the built-in JWT key") {
		t.Error("got the log line about the built-in key with a key file")
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+httpAddr+"/token", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var issued podinfohttp.TokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&issued); err != nil {
		t.Fatal(err)
	}

	stranger, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	claims := jwt.RegisteredClaims{Issuer: token.DefaultIssuer, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute))}
	forged, err := jwt.NewWithClaims(jwt.SigningMethodES256, claims).SignedString(stranger)
	if err != nil {
		t.Fatal(err)
	}
	for signed, want := range map[string]int{issued.Token: http.StatusOK, forged: http.StatusUnauthorized} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+httpAddr+"/token/validate", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+signed)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("got status %d without the remote JWKS, want %d", resp.StatusCode, want)
		}
	}
}

func TestResetInvalidPorts(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	t.Setenv("PODINFO_PORT", "tcp://10.0.0.1:9898")
	t.Setenv("PODINFO_SECURE_PORT", "9899")
	t.Setenv("PODINFO_GRPC_PORT", "tcp://10.0.0.1:9999")
	t.Setenv("PODINFO_PORT_METRICS", "tcp://10.0.0.1:9797")

	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	fs.Int("port", 9898, "")
	fs.Int("secure-port", 0, "")
	fs.Int("grpc-port", 0, "")
	fs.Int("port-metrics", 0, "")
	if err := fs.Parse([]string{"--port-metrics=9797"}); err != nil {
		t.Fatal(err)
	}
	if err := viper.BindPFlags(fs); err != nil {
		t.Fatal(err)
	}
	viper.SetEnvPrefix("PODINFO")
	viper.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	viper.AutomaticEnv()

	resetInvalidPorts(fs, "port", "secure-port", "grpc-port", "port-metrics")

	var grpcCfg grpc.Config
	if err := viper.Unmarshal(&grpcCfg); err != nil {
		t.Fatal(err)
	}
	var srvCfg podinfohttp.Config
	if err := viper.Unmarshal(&srvCfg); err != nil {
		t.Fatal(err)
	}
	if srvCfg.Port != "9898" {
		t.Errorf("port: got %q, want 9898", srvCfg.Port)
	}
	if srvCfg.SecurePort != "9899" {
		t.Errorf("secure-port: got %q, want 9899", srvCfg.SecurePort)
	}
	if grpcCfg.Port != 0 {
		t.Errorf("grpc-port: got %d, want 0", grpcCfg.Port)
	}
	if srvCfg.PortMetrics != 9797 {
		t.Errorf("port-metrics: got %d, want 9797", srvCfg.PortMetrics)
	}
}

func TestParseLevel(t *testing.T) {
	for _, level := range []string{"debug", "info", "warn", "error", "fatal", "panic"} {
		if _, err := parseLevel(level); err != nil {
			t.Errorf("parseLevel(%q) returned %v", level, err)
		}
	}

	if _, err := parseLevel("verbose"); err == nil {
		t.Error("parseLevel(\"verbose\") returned no error")
	}
}

type logRecorder struct {
	mu      sync.Mutex
	records []sdklog.Record
}

func (r *logRecorder) Enabled(context.Context, sdklog.EnabledParameters) bool { return true }

func (r *logRecorder) OnEmit(_ context.Context, record *sdklog.Record) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records = append(r.records, record.Clone())
	return nil
}

func (r *logRecorder) Shutdown(context.Context) error { return nil }

func (r *logRecorder) ForceFlush(context.Context) error { return nil }

func (r *logRecorder) get() []sdklog.Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.records)
}

func mustParseLevel(t *testing.T, level string) zap.AtomicLevel {
	t.Helper()
	l, err := parseLevel(level)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func captureStderr(t *testing.T, build func() *zap.Logger) (*zap.Logger, func() []byte) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	stderr := os.Stderr
	os.Stderr = f
	logger := build()
	os.Stderr = stderr

	return logger, func() []byte {
		t.Helper()
		out, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
}

func jsonLines(t *testing.T, out []byte) []map[string]any {
	t.Helper()
	var lines []map[string]any
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		var line map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("invalid JSON log line %q: %v", scanner.Text(), err)
		}
		lines = append(lines, line)
	}
	return lines
}

func newTestLogger(t *testing.T, level string) (*zap.Logger, *logRecorder, func() []map[string]any) {
	t.Helper()
	recorder := &logRecorder{}
	lp := sdklog.NewLoggerProvider(sdklog.WithProcessor(recorder))
	t.Cleanup(func() { _ = lp.Shutdown(context.Background()) })

	l := mustParseLevel(t, level)
	logger, out := captureStderr(t, func() *zap.Logger { return initZap(l, lp) })
	return logger, recorder, func() []map[string]any { return jsonLines(t, out()) }
}

func TestInitZapLevel(t *testing.T) {
	tests := []struct {
		level string
		want  []string
	}{
		{level: "debug", want: []string{"debug", "info", "error"}},
		{level: "info", want: []string{"info", "error"}},
		{level: "error", want: []string{"error"}},
	}
	for _, tt := range tests {
		t.Run(tt.level, func(t *testing.T) {
			logger, recorder, lines := newTestLogger(t, tt.level)
			logger.Debug("debug")
			logger.Info("info")
			logger.Error("error")

			var stderr, exported []string
			for _, line := range lines() {
				msg, _ := line["msg"].(string)
				stderr = append(stderr, msg)
			}
			for _, r := range recorder.get() {
				exported = append(exported, r.Body().AsString())
			}
			if !slices.Equal(stderr, tt.want) {
				t.Errorf("stderr: got %v, want %v", stderr, tt.want)
			}
			if !slices.Equal(exported, tt.want) {
				t.Errorf("exported: got %v, want %v", exported, tt.want)
			}
		})
	}
}

func TestInitZapSampling(t *testing.T) {
	logger, recorder, lines := newTestLogger(t, "info")
	for i := range 200 {
		logger.Info("sampled", zap.Int("i", i))
	}

	records := lines()
	stderr := make([]int64, 0, len(records))
	var exported []int64
	for _, line := range records {
		n, _ := line["i"].(float64)
		stderr = append(stderr, int64(n))
	}
	for _, r := range recorder.get() {
		r.WalkAttributes(func(kv attribute.KeyValue) bool {
			if kv.Key == "i" {
				exported = append(exported, kv.Value.AsInt64())
			}
			return true
		})
	}
	want := make([]int64, 0, 101)
	for i := range int64(100) {
		want = append(want, i)
	}
	want = append(want, 199)
	if !slices.Equal(stderr, want) {
		t.Errorf("stderr: got %v, want %v", stderr, want)
	}
	if !slices.Equal(exported, want) {
		t.Errorf("exported: got %v, want %v", exported, want)
	}
}

type fixedClock time.Time

func (c fixedClock) Now() time.Time { return time.Time(c) }

func (fixedClock) NewTicker(d time.Duration) *time.Ticker { return time.NewTicker(d) }

func TestInitZapFormat(t *testing.T) {
	logger, out := captureStderr(t, func() *zap.Logger { return initZap(mustParseLevel(t, "info"), nil) })
	logger = logger.WithOptions(zap.WithClock(fixedClock(time.Date(2026, 11, 26, 10, 0, 0, 123e6, time.UTC))))

	logger.Info("hello", zap.String("key", "value"), zap.Duration("took", 1500*time.Millisecond), zap.Error(errors.New("boom")))

	want := `{"level":"info","ts":"2026-11-26T10:00:00.123Z","caller":"podinfo/main_test.go:L","msg":"hello","key":"value","took":1.5,"error":"boom"}` + "\n"
	if got := regexp.MustCompile(`main_test\.go:\d+`).ReplaceAllString(string(out()), "main_test.go:L"); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestWithTelemetryFatal(t *testing.T) {
	var mu sync.Mutex
	var exported []string
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req collogspb.ExportLogsServiceRequest
		if r.URL.Path == "/v1/logs" && proto.Unmarshal(body, &req) == nil {
			mu.Lock()
			for _, rl := range req.GetResourceLogs() {
				for _, sl := range rl.GetScopeLogs() {
					for _, lr := range sl.GetLogRecords() {
						exported = append(exported, lr.GetBody().GetStringValue())
					}
				}
			}
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	t.Cleanup(collector.Close)
	for _, k := range []string{
		"OTEL_SDK_DISABLED", "OTEL_LOGS_EXPORTER", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", collector.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	t.Setenv("OTEL_METRICS_EXPORTER", "none")
	eh, p, lp := otel.GetErrorHandler(), otel.GetTextMapPropagator(), otel.GetLoggerProvider()
	t.Cleanup(func() {
		otel.SetErrorHandler(eh)
		otel.SetTextMapPropagator(p)
		otel.SetLoggerProvider(lp)
	})

	tel, err := telemetry.Setup(context.Background(), "", zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	var codes []int
	logger, out := captureStderr(t, func() *zap.Logger { //nolint:staticcheck // logger.Fatal returns, the fatal hook does not exit
		return withTelemetry(mustParseLevel(t, "info"), tel, time.Minute, func(code int) { codes = append(codes, code) })
	})

	logger.Fatal("fatal")

	if !slices.Equal(codes, []int{1}) {
		t.Errorf("exit codes: got %v, want [1]", codes)
	}
	mu.Lock()
	if !slices.Equal(exported, []string{"fatal"}) {
		t.Errorf("exported: got %v, want [fatal]", exported)
	}
	mu.Unlock()
	if tel.LoggerProvider().Logger("test").Enabled(context.Background(), log.EnabledParameters{}) {
		t.Error("logger provider not shut down")
	}
	if lines := jsonLines(t, out()); len(lines) != 1 || lines[0]["level"] != "fatal" {
		t.Errorf("stderr: got %v, want the fatal record", lines)
	}
}
func TestInitZapTraceContext(t *testing.T) {
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	spanCtx, span := tp.Tracer("test").Start(context.Background(), "test")
	defer span.End()

	remoteCtx := propagation.TraceContext{}.Extract(context.Background(), propagation.HeaderCarrier{
		"Traceparent": []string{"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"},
	})
	remoteCtx, remoteSpan := noop.NewTracerProvider().Tracer("test").Start(remoteCtx, "test")
	defer remoteSpan.End()
	field := zap.String("key", "value")

	tests := []struct {
		name string
		log  func(*zap.Logger)
		want trace.SpanContext
	}{
		{
			name: "no context",
			log:  func(l *zap.Logger) { l.Info("msg", field) },
		},
		{
			name: "context without span",
			log:  func(l *zap.Logger) { l.Info("msg", field, telemetry.Context(context.Background())) },
		},
		{
			name: "recording span",
			log:  func(l *zap.Logger) { l.Info("msg", field, telemetry.Context(spanCtx)) },
			want: span.SpanContext(),
		},
		{
			name: "recording span with logger.With",
			log:  func(l *zap.Logger) { l.With(telemetry.Context(spanCtx)).Info("msg", field) },
			want: span.SpanContext(),
		},
		{
			name: "remote span without tracer provider",
			log:  func(l *zap.Logger) { l.Info("msg", field, telemetry.Context(remoteCtx)) },
			want: trace.SpanContextFromContext(remoteCtx),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger, recorder, lines := newTestLogger(t, "info")
			tt.log(logger)

			records := recorder.get()
			if len(records) != 1 {
				t.Fatalf("got %d exported records, want 1", len(records))
			}
			r := records[0]
			if r.TraceID() != tt.want.TraceID() || r.SpanID() != tt.want.SpanID() || r.TraceFlags() != tt.want.TraceFlags() {
				t.Errorf("exported span context: got %s %s %s, want %s %s %s",
					r.TraceID(), r.SpanID(), r.TraceFlags(), tt.want.TraceID(), tt.want.SpanID(), tt.want.TraceFlags())
			}
			var attrs []string
			r.WalkAttributes(func(kv attribute.KeyValue) bool {
				attrs = append(attrs, string(kv.Key))
				return true
			})
			if !slices.Contains(attrs, "key") || slices.ContainsFunc(attrs, func(k string) bool {
				return k == "trace_id" || k == "span_id" || k == "context"
			}) {
				t.Errorf("exported attributes: got %v", attrs)
			}

			got := lines()
			if len(got) != 1 {
				t.Fatalf("got %d stderr lines, want 1", len(got))
			}
			line := got[0]
			wantKeys := []string{"caller", "key", "level", "msg", "ts"}
			if tt.want.IsValid() {
				wantKeys = append(wantKeys, "span_id", "trace_id")
				if line["trace_id"] != tt.want.TraceID().String() || line["span_id"] != tt.want.SpanID().String() {
					t.Errorf("stderr trace_id %v span_id %v, want %s %s", line["trace_id"], line["span_id"], tt.want.TraceID(), tt.want.SpanID())
				}
			}
			if keys := slices.Sorted(maps.Keys(line)); !slices.Equal(keys, slices.Sorted(slices.Values(wantKeys))) {
				t.Errorf("stderr keys: got %v, want %v", keys, wantKeys)
			}
		})
	}
}
