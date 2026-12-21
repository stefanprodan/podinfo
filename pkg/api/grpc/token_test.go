// Copyright 2024 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"log"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	tokenv1 "github.com/stefanprodan/podinfo/v7/pkg/api/grpc/token/v1"
	"github.com/stefanprodan/podinfo/v7/pkg/fscache"
	"github.com/stefanprodan/podinfo/v7/pkg/token"
)

const (
	testSecret  = "test-secret-0123456789-0123456789"
	otherSecret = "other-secret-0123456789-0123456789"
)

func tokenService(t *testing.T, secret string, opts ...token.Option) *token.Service {
	t.Helper()
	key, err := token.NewStatic(secret)
	if err != nil {
		t.Fatal(err)
	}
	return token.NewService(key, opts...)
}

func bearer(signed string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+signed))
}

func TestGrpcToken(t *testing.T) {
	lis := bufconn.Listen(1024 * 1024)
	t.Cleanup(func() {
		_ = lis.Close()
	})

	srv := grpc.NewServer()
	t.Cleanup(func() {
		srv.Stop()
	})
	tokenv1.RegisterTokenServiceServer(srv, &tokenServer{tokens: tokenService(t, testSecret)})

	go func() {
		if err := srv.Serve(lis); err != nil {
			log.Fatalf("srv.Serve %v", err)
		}
	}()

	dialer := func(context.Context, string) (net.Conn, error) {
		return lis.Dial()
	}

	conn, err := grpc.NewClient("passthrough:///bufnet", grpc.WithContextDialer(dialer), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
	})

	client := tokenv1.NewTokenServiceClient(conn)
	res, err := client.TokenGenerate(context.Background(), &tokenv1.TokenGenerateRequest{
		Subject:    "alice",
		Audience:   []string{"frontend", "backend"},
		TtlSeconds: 30,
		Claims:     map[string]string{"role": "admin"},
	})
	if err != nil {
		t.Fatalf("TokenGenerate returned %v", err)
	}

	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+res.GetToken())
	validated, err := client.TokenValidate(ctx, &tokenv1.TokenValidateRequest{
		Audience: "backend",
		Claims:   map[string]string{"role": "admin"},
	})
	if err != nil {
		t.Fatalf("TokenValidate returned %v", err)
	}
	if validated.GetSubject() != "alice" || validated.GetToken() != "alice" || validated.GetIssuer() != "podinfo" {
		t.Errorf("got subject %q, token %q and issuer %q", validated.GetSubject(), validated.GetToken(), validated.GetIssuer())
	}
	if !slices.Equal(validated.GetAudience(), []string{"frontend", "backend"}) {
		t.Errorf("got audience %v", validated.GetAudience())
	}
	if !maps.Equal(validated.GetClaims(), map[string]string{"role": "admin"}) {
		t.Errorf("got claims %v", validated.GetClaims())
	}
	if issued := validated.GetIssuedAt(); issued == "" || issued == validated.GetExpiresAt() {
		t.Errorf("got issued at %q", issued)
	}
	if validated.GetExpiresAt() != res.GetExpiresAt() {
		t.Errorf("got expires at %q, want %q", validated.GetExpiresAt(), res.GetExpiresAt())
	}

	_, err = client.TokenValidate(ctx, &tokenv1.TokenValidateRequest{Audience: "other"})
	if code := status.Code(err); code != codes.PermissionDenied {
		t.Errorf("TokenValidate with a missing audience returned %s, want %s", code, codes.PermissionDenied)
	}
}

func TestGrpcTokenGenerate(t *testing.T) {
	srv := &tokenServer{logger: zap.NewNop(), tokens: tokenService(t, testSecret)}

	tests := []struct {
		name string
		req  *tokenv1.TokenGenerateRequest
		want codes.Code
		sub  string
		ttl  time.Duration
	}{
		{name: "empty request", req: &tokenv1.TokenGenerateRequest{}, sub: "anonymous", ttl: time.Minute},
		{name: "subject", req: &tokenv1.TokenGenerateRequest{Subject: "alice"}, sub: "alice", ttl: time.Minute},
		{name: "shortest ttl", req: &tokenv1.TokenGenerateRequest{TtlSeconds: 1}, sub: "anonymous", ttl: time.Second},
		{name: "longest ttl", req: &tokenv1.TokenGenerateRequest{TtlSeconds: 3600}, sub: "anonymous", ttl: time.Hour},
		{
			name: "audience and claims",
			req:  &tokenv1.TokenGenerateRequest{Audience: []string{"backend"}, Claims: map[string]string{"role": "admin", "level": "3"}},
			sub:  "anonymous",
			ttl:  time.Minute,
		},
		{name: "ttl above the maximum", req: &tokenv1.TokenGenerateRequest{TtlSeconds: 3601}, want: codes.InvalidArgument},
		{name: "negative ttl", req: &tokenv1.TokenGenerateRequest{TtlSeconds: -1}, want: codes.InvalidArgument},
		{name: "ttl overflow", req: &tokenv1.TokenGenerateRequest{TtlSeconds: math.MaxInt64/int64(time.Second) + 1}, want: codes.InvalidArgument},
		{name: "reserved claim", req: &tokenv1.TokenGenerateRequest{Claims: map[string]string{"exp": "9999999999"}}, want: codes.InvalidArgument},
		{name: "claim without a name", req: &tokenv1.TokenGenerateRequest{Claims: map[string]string{"": "value"}}, want: codes.InvalidArgument},
		{name: "reserved claim Aud", req: &tokenv1.TokenGenerateRequest{Claims: map[string]string{"Aud": "backend"}}, want: codes.InvalidArgument},
		{name: "reserved claim Exp", req: &tokenv1.TokenGenerateRequest{Claims: map[string]string{"Exp": "abc"}}, want: codes.InvalidArgument},
		{name: "reserved claim Nbf", req: &tokenv1.TokenGenerateRequest{Claims: map[string]string{"Nbf": "99999999999"}}, want: codes.InvalidArgument},
		{name: "reserved claim SUB", req: &tokenv1.TokenGenerateRequest{Claims: map[string]string{"SUB": "other"}}, want: codes.InvalidArgument},
		{name: "empty audience", req: &tokenv1.TokenGenerateRequest{Audience: []string{""}}, want: codes.InvalidArgument},
		{name: "empty audience element", req: &tokenv1.TokenGenerateRequest{Audience: []string{"backend", ""}}, want: codes.InvalidArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := srv.TokenGenerate(context.Background(), tt.req)
			if code := status.Code(err); code != tt.want {
				t.Fatalf("TokenGenerate returned %s (%v), want %s", code, err, tt.want)
			}
			if tt.want != codes.OK {
				return
			}
			claims, err := tokenService(t, testSecret).Validate(t.Context(), res.GetToken())
			if err != nil {
				t.Fatal(err)
			}
			if claims.Subject != tt.sub || claims.Issuer != "podinfo" {
				t.Errorf("got subject %q and issuer %q, want %q and podinfo", claims.Subject, claims.Issuer, tt.sub)
			}
			if !slices.Equal(claims.Audience, tt.req.GetAudience()) {
				t.Errorf("got audience %v, want %v", claims.Audience, tt.req.GetAudience())
			}
			if ttl := claims.ExpiresAt.Sub(claims.IssuedAt.Time); ttl != tt.ttl {
				t.Errorf("got a validity of %s, want %s", ttl, tt.ttl)
			}
			if res.GetExpiresAt() != claims.ExpiresAt.String() {
				t.Errorf("got expires at %q, want %q", res.GetExpiresAt(), claims.ExpiresAt.String())
			}
			for name, want := range tt.req.GetClaims() {
				if got := claims.Extra[name]; got != want {
					t.Errorf("got claim %s %v, want %q", name, got, want)
				}
			}
			if len(claims.Extra) != len(tt.req.GetClaims()) {
				t.Errorf("got extra claims %v, want %v", claims.Extra, tt.req.GetClaims())
			}
		})
	}
}

func TestGrpcTokenValidate(t *testing.T) {
	const secret = testSecret
	srv := &tokenServer{tokens: tokenService(t, secret)}

	sign := func(method jwt.SigningMethod, key any, claims jwt.Claims) string {
		t.Helper()
		signed, err := jwt.NewWithClaims(method, claims).SignedString(key)
		if err != nil {
			t.Fatalf("signing token: %v", err)
		}
		return "Bearer " + signed
	}
	future := time.Now().Add(time.Minute)
	valid := token.Claims{Subject: "test", Issuer: "podinfo", ExpiresAt: jwt.NewNumericDate(future)}
	with := func(edit func(*token.Claims)) token.Claims {
		c := valid
		edit(&c)
		return c
	}
	hmac := func(key string, claims token.Claims) string {
		return sign(jwt.SigningMethodHS256, []byte(key), claims)
	}
	rich := hmac(secret, with(func(c *token.Claims) {
		c.Audience = jwt.ClaimStrings{"frontend", "backend"}
		c.Extra = map[string]any{"role": "admin", "level": 3, "active": true, "groups": []string{"dev", "ops"}, "nested": map[string]any{"ok": true}}
	}))

	tests := []struct {
		name          string
		noMetadata    bool
		authorization []string
		req           *tokenv1.TokenValidateRequest
		want          codes.Code
		wantMsg       string
	}{
		{name: "valid", authorization: []string{hmac(secret, valid)}, want: codes.OK},
		{name: "no metadata", noMetadata: true, want: codes.Unauthenticated},
		{name: "missing header", want: codes.Unauthenticated},
		{name: "no bearer scheme", authorization: []string{strings.TrimPrefix(hmac(secret, valid), "Bearer ")}, want: codes.Unauthenticated},
		{name: "malformed", authorization: []string{"Bearer token"}, want: codes.Unauthenticated, wantMsg: "token is malformed"},
		{
			name:          "expired",
			authorization: []string{hmac(secret, with(func(c *token.Claims) { c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Minute)) }))},
			want:          codes.Unauthenticated,
			wantMsg:       "token is expired",
		},
		{name: "bad signature", authorization: []string{hmac(otherSecret, valid)}, want: codes.Unauthenticated, wantMsg: "signature is invalid"},
		{
			name:          "no expiry",
			authorization: []string{hmac(secret, with(func(c *token.Claims) { c.ExpiresAt = nil }))},
			want:          codes.Unauthenticated,
			wantMsg:       "exp claim is required",
		},
		{
			name:          "wrong issuer",
			authorization: []string{hmac(secret, with(func(c *token.Claims) { c.Issuer = "other" }))},
			want:          codes.Unauthenticated,
			wantMsg:       "token has invalid issuer",
		},
		{
			name:          "non-HMAC signing method",
			authorization: []string{sign(jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, valid)},
			want:          codes.Unauthenticated,
			wantMsg:       "signing method none is invalid",
		},
		{name: "HS384", authorization: []string{sign(jwt.SigningMethodHS384, []byte(secret), valid)}, want: codes.Unauthenticated, wantMsg: "signing method HS384 is invalid"},
		{name: "HS512", authorization: []string{sign(jwt.SigningMethodHS512, []byte(secret), valid)}, want: codes.Unauthenticated, wantMsg: "signing method HS512 is invalid"},
		{name: "required audience", authorization: []string{rich}, req: &tokenv1.TokenValidateRequest{Audience: "backend"}, want: codes.OK},
		{
			name:          "missing audience",
			authorization: []string{rich},
			req:           &tokenv1.TokenValidateRequest{Audience: "other"},
			want:          codes.PermissionDenied,
			wantMsg:       `the token lacks the audience "other"`,
		},
		{name: "audience of a token without one", authorization: []string{hmac(secret, valid)}, req: &tokenv1.TokenValidateRequest{Audience: "backend"}, want: codes.PermissionDenied},
		{
			name:          "required claims",
			authorization: []string{rich},
			req:           &tokenv1.TokenValidateRequest{Claims: map[string]string{"role": "admin", "level": "3", "active": "true", "groups": "ops", "sub": "test"}},
			want:          codes.OK,
		},
		{
			name:          "wrong claim value",
			authorization: []string{rich},
			req:           &tokenv1.TokenValidateRequest{Claims: map[string]string{"role": "viewer"}},
			want:          codes.PermissionDenied,
			wantMsg:       `the token lacks the claim role with the value "viewer"`,
		},
		{name: "missing claim", authorization: []string{rich}, req: &tokenv1.TokenValidateRequest{Claims: map[string]string{"team": "core"}}, want: codes.PermissionDenied},
		{name: "missing array element", authorization: []string{rich}, req: &tokenv1.TokenValidateRequest{Claims: map[string]string{"groups": "qa"}}, want: codes.PermissionDenied},
		{
			name:          "audience in another letter case",
			authorization: []string{sign(jwt.SigningMethodHS256, []byte(secret), jwt.MapClaims{"iss": "podinfo", "exp": future.Unix(), "Aud": "backend"})},
			req:           &tokenv1.TokenValidateRequest{Audience: "backend"},
			want:          codes.PermissionDenied,
		},
		{
			name:          "expiry out of range",
			authorization: []string{sign(jwt.SigningMethodHS256, []byte(secret), jwt.MapClaims{"iss": "podinfo", "exp": 1000000000000})},
			want:          codes.Unauthenticated,
			wantMsg:       "a date is outside the years 0 to 9999",
		},
		{
			name:          "issued at out of range",
			authorization: []string{sign(jwt.SigningMethodHS256, []byte(secret), jwt.MapClaims{"iss": "podinfo", "exp": future.Unix(), "iat": -99999999999999})},
			want:          codes.Unauthenticated,
			wantMsg:       "a date is outside the years 0 to 9999",
		},
		{
			name:          "required claim without a name",
			authorization: []string{rich},
			req:           &tokenv1.TokenValidateRequest{Claims: map[string]string{"": "x"}},
			want:          codes.InvalidArgument,
			wantMsg:       "a required claim has no name",
		},
		{name: "required claim without a name and no token", req: &tokenv1.TokenValidateRequest{Claims: map[string]string{"": "x"}}, want: codes.InvalidArgument},
		{
			name:          "audience present, claim missing",
			authorization: []string{rich},
			req:           &tokenv1.TokenValidateRequest{Audience: "backend", Claims: map[string]string{"role": "viewer"}},
			want:          codes.PermissionDenied,
		},
		{name: "requirements without a token", req: &tokenv1.TokenValidateRequest{Audience: "backend"}, want: codes.Unauthenticated},
		{
			name:          "requirements with a bad signature",
			authorization: []string{hmac(otherSecret, valid)},
			req:           &tokenv1.TokenValidateRequest{Claims: map[string]string{"sub": "test"}},
			want:          codes.Unauthenticated,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if !tt.noMetadata {
				md := metadata.MD{}
				if tt.authorization != nil {
					md.Set("authorization", tt.authorization...)
				}
				ctx = metadata.NewIncomingContext(ctx, md)
			}

			res, err := srv.TokenValidate(ctx, tt.req)
			if code := status.Code(err); code != tt.want {
				t.Fatalf("TokenValidate returned %s (%v), want %s", code, err, tt.want)
			}
			if tt.wantMsg != "" && !strings.Contains(status.Convert(err).Message(), tt.wantMsg) {
				t.Errorf("TokenValidate returned %q, want it to contain %q", status.Convert(err).Message(), tt.wantMsg)
			}
			if tt.want != codes.OK {
				return
			}
			if res.GetToken() != "test" || res.GetSubject() != "test" || res.GetIssuer() != "podinfo" {
				t.Errorf("TokenValidate returned token %q, subject %q and issuer %q", res.GetToken(), res.GetSubject(), res.GetIssuer())
			}
			if want := jwt.NewNumericDate(future).String(); res.GetExpiresAt() != want {
				t.Errorf("TokenValidate returned expires at %q, want %q", res.GetExpiresAt(), want)
			}
		})
	}

	t.Run("response claims", func(t *testing.T) {
		res, err := srv.TokenValidate(metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", rich)), &tokenv1.TokenValidateRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(res.GetAudience(), []string{"frontend", "backend"}) {
			t.Errorf("got audience %v", res.GetAudience())
		}
		if res.GetIssuedAt() != "" {
			t.Errorf("got issued at %q for a token without iat", res.GetIssuedAt())
		}
		want := map[string]string{"role": "admin", "level": "3", "active": "true", "groups": `["dev","ops"]`, "nested": `{"ok":true}`}
		if !maps.Equal(res.GetClaims(), want) {
			t.Errorf("got claims %v, want %v", res.GetClaims(), want)
		}
	})
}

func TestGrpcTokenIssuer(t *testing.T) {
	opts := []token.Option{token.WithIssuer("https://issuer.test"), token.WithMaxTTL(2 * time.Hour)}
	srv := &tokenServer{logger: zap.NewNop(), tokens: tokenService(t, testSecret, opts...)}

	res, err := srv.TokenGenerate(context.Background(), &tokenv1.TokenGenerateRequest{TtlSeconds: 7200})
	if err != nil {
		t.Fatal(err)
	}
	validated, err := srv.TokenValidate(bearer(res.GetToken()), &tokenv1.TokenValidateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if validated.GetIssuer() != "https://issuer.test" {
		t.Errorf("got issuer %q", validated.GetIssuer())
	}

	other, _, err := tokenService(t, testSecret).Issue(token.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.TokenValidate(bearer(other), &tokenv1.TokenValidateRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Errorf("token of the default issuer: got %v, want %s", err, codes.Unauthenticated)
	}
	if _, err := srv.TokenGenerate(context.Background(), &tokenv1.TokenGenerateRequest{TtlSeconds: 7201}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("ttl above the maximum: got %v, want %s", err, codes.InvalidArgument)
	}
}

func TestGrpcTokenKeyRotation(t *testing.T) {
	file := filepath.Join(t.TempDir(), "jwt-secret")
	if err := os.WriteFile(file, []byte(testSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := token.NewFromFile(file, zap.NewNop(), fscache.WithDebounce(20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = key.Close() })
	srv := &tokenServer{logger: zap.NewNop(), tokens: token.NewService(key)}

	generate := func() string {
		t.Helper()
		res, err := srv.TokenGenerate(context.Background(), &tokenv1.TokenGenerateRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return res.GetToken()
	}
	validate := func(signed string) codes.Code {
		_, err := srv.TokenValidate(bearer(signed), &tokenv1.TokenValidateRequest{})
		return status.Code(err)
	}
	signedWith := func(signed, secret string) bool {
		_, err := tokenService(t, secret).Validate(t.Context(), signed)
		return err == nil
	}

	before := generate()
	if !signedWith(before, testSecret) {
		t.Fatal("the token was not signed with the key file content")
	}

	if err := os.WriteFile(file, []byte(otherSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for !signedWith(generate(), otherSecret) {
		if time.Now().After(deadline) {
			t.Fatal("the rewritten key was not loaded")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if code := validate(before); code != codes.OK {
		t.Errorf("token issued before the rotation: got %s, want %s", code, codes.OK)
	}

	unrelated, _, err := tokenService(t, "unrelated-secret-0123456789-0123456789").Issue(token.Request{Subject: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if code := validate(unrelated); code != codes.Unauthenticated {
		t.Errorf("token signed with an unrelated key: got %s, want %s", code, codes.Unauthenticated)
	}
}

func ecTokenService(t *testing.T) *token.Service {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "tls.key")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := token.NewFromFile(file, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = key.Close() })
	return token.NewService(key)
}

func TestGrpcTokenValidateRemoteJWKS(t *testing.T) {
	issuer, stranger := ecTokenService(t), ecTokenService(t)
	body, err := json.Marshal(issuer.JWKS())
	if err != nil {
		t.Fatal(err)
	}
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(jwks.Close)
	remote, err := token.NewRemoteKeys(jwks.URL, token.DefaultJWKSRefresh, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remote.Close)
	tokens := tokenService(t, testSecret, token.WithRemoteKeys(remote), token.WithAudience("backend"))
	srv := &tokenServer{logger: zap.NewNop(), tokens: tokens}

	issue := func(svc *token.Service, audience ...string) string {
		t.Helper()
		signed, _, err := svc.Issue(token.Request{Subject: "alice", Audience: audience, Claims: map[string]any{"role": "admin"}})
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	tests := []struct {
		name    string
		token   string
		req     *tokenv1.TokenValidateRequest
		want    codes.Code
		wantMsg string
	}{
		{name: "remote token", token: issue(issuer, "backend"), want: codes.OK},
		{name: "own token", token: issue(tokens, "backend"), want: codes.OK},
		{name: "remote token with a required claim", token: issue(issuer, "backend"), req: &tokenv1.TokenValidateRequest{Claims: map[string]string{"role": "admin"}}, want: codes.OK},
		{name: "token of another issuer", token: issue(stranger, "backend"), want: codes.Unauthenticated, wantMsg: "signature is invalid"},
		{name: "remote token without the audience", token: issue(issuer), want: codes.PermissionDenied, wantMsg: `the token lacks the audience "backend"`},
		{name: "own token without the audience", token: issue(tokens, "frontend"), want: codes.PermissionDenied, wantMsg: `the token lacks the audience "backend"`},
		{
			name:    "remote token without a requested audience",
			token:   issue(issuer, "backend"),
			req:     &tokenv1.TokenValidateRequest{Audience: "frontend"},
			want:    codes.PermissionDenied,
			wantMsg: `the token lacks the audience "frontend"`,
		},
		{
			name:    "remote token without a required claim",
			token:   issue(issuer, "backend"),
			req:     &tokenv1.TokenValidateRequest{Claims: map[string]string{"role": "viewer"}},
			want:    codes.PermissionDenied,
			wantMsg: "the token lacks the claim role",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := srv.TokenValidate(bearer(tt.token), tt.req)
			if code := status.Code(err); code != tt.want {
				t.Fatalf("TokenValidate returned %s (%v), want %s", code, err, tt.want)
			}
			if !strings.Contains(status.Convert(err).Message(), tt.wantMsg) {
				t.Errorf("TokenValidate returned %q, want it to contain %q", status.Convert(err).Message(), tt.wantMsg)
			}
			if tt.want == codes.OK && (res.GetSubject() != "alice" || res.GetClaims()["role"] != "admin") {
				t.Errorf("got subject %q and claims %v, want the ones of the token", res.GetSubject(), res.GetClaims())
			}
		})
	}

	builtIn := token.NewService(token.DemoKey(), token.WithRemoteKeys(remote), token.WithAudience("backend"))
	demo := &tokenServer{logger: zap.NewNop(), tokens: builtIn}
	req := &tokenv1.TokenValidateRequest{Audience: "backend", Claims: map[string]string{"role": "admin"}}
	if _, err := demo.TokenValidate(bearer(issue(issuer, "backend")), req); err != nil {
		t.Errorf("got %v for a remote token on a server with the built-in key", err)
	}
	if _, err := demo.TokenValidate(bearer(issue(builtIn, "backend")), req); status.Code(err) != codes.Unauthenticated {
		t.Errorf("got %v for a token signed with the built-in key, want %s", err, codes.Unauthenticated)
	}
}
