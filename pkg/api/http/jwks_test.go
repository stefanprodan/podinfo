// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/stefanprodan/podinfo/v7/pkg/token"
)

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

type joseHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

func tokenHeader(t *testing.T, signed string) joseHeader {
	t.Helper()
	segment, _, _ := strings.Cut(signed, ".")
	raw, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		t.Fatal(err)
	}
	var header joseHeader
	if err := json.Unmarshal(raw, &header); err != nil {
		t.Fatal(err)
	}
	return header
}

func TestJWKSHandler(t *testing.T) {
	tokens := ecTokenService(t)
	for _, prefix := range []string{"/", "/foo"} {
		t.Run(prefix, func(t *testing.T) {
			srv, err := NewServer(&Config{Prefix: prefix}, zap.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			srv.SetTokenService(tokens)
			srv.registerHandlers()
			base := strings.TrimSuffix(prefix, "/")
			do := func(method, route string) *httptest.ResponseRecorder {
				rr := httptest.NewRecorder()
				srv.router.ServeHTTP(rr, httptest.NewRequest(method, route, nil))
				return rr
			}

			var issued TokenResponse
			if err := json.Unmarshal(do(http.MethodPost, base+"/token").Body.Bytes(), &issued); err != nil {
				t.Fatal(err)
			}
			header := tokenHeader(t, issued.Token)

			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rr := do(method, base+"/.well-known/jwks.json")
				if rr.Code != http.StatusOK {
					t.Fatalf("%s returned %d, want %d", method, rr.Code, http.StatusOK)
				}
				if got := rr.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
					t.Errorf("%s Content-Type = %q", method, got)
				}
				if got := rr.Header().Get("Cache-Control"); got != "max-age=60" {
					t.Errorf("%s Cache-Control = %q, want max-age=60", method, got)
				}
			}

			var set token.JWKS
			if err := json.Unmarshal(do(http.MethodGet, base+"/.well-known/jwks.json").Body.Bytes(), &set); err != nil {
				t.Fatal(err)
			}
			if len(set.Keys) != 1 {
				t.Fatalf("got %d keys, want 1", len(set.Keys))
			}
			if jwk := set.Keys[0]; jwk.Kid == "" || jwk.Kid != header.Kid || jwk.Alg != header.Alg || jwk.Kty != "EC" {
				t.Errorf("got the key %+v for a token with the header %+v", jwk, header)
			}

			if rr := do(http.MethodPost, base+"/.well-known/jwks.json"); rr.Code != http.StatusMethodNotAllowed {
				t.Errorf("POST returned %d, want %d", rr.Code, http.StatusMethodNotAllowed)
			}
			if base != "" {
				if rr := do(http.MethodGet, "/.well-known/jwks.json"); rr.Code != http.StatusNotFound {
					t.Errorf("GET without the prefix returned %d, want %d", rr.Code, http.StatusNotFound)
				}
			}
		})
	}
}

func TestTokenHandlers_ECKey(t *testing.T) {
	srv := NewMockServer()
	srv.SetTokenService(ecTokenService(t))

	issued := issueToken(t, srv, "application/json", `{"sub":"alice","aud":["backend"],"claims":{"role":"admin"}}`)
	if header := tokenHeader(t, issued.Token); header.Alg != "ES256" || header.Kid == "" {
		t.Fatalf("got the token header %+v, want ES256 and a kid", header)
	}

	tests := []struct {
		name  string
		query url.Values
		want  int
	}{
		{name: "no requirement", want: http.StatusOK},
		{name: "audience and claim", query: url.Values{"aud": {"backend"}, "claim": {"role:admin", "sub:alice"}}, want: http.StatusOK},
		{name: "other audience", query: url.Values{"aud": {"frontend"}}, want: http.StatusForbidden},
		{name: "other claim value", query: url.Values{"aud": {"backend"}, "claim": {"role:user"}}, want: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := getValidate(srv, "Bearer "+issued.Token, tt.query)
			if rr.Code != tt.want {
				t.Fatalf("got status %d, want %d: %s", rr.Code, tt.want, rr.Body.String())
			}
			if tt.want != http.StatusOK {
				return
			}
			var resp TokenValidationResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Sub != "alice" || len(resp.Aud) != 1 || resp.Aud[0] != "backend" || resp.Claims["role"] != "admin" {
				t.Errorf("got %+v, want the claims of the request", resp)
			}
		})
	}
}

func TestJWKSHandler_HMAC(t *testing.T) {
	srv := NewMockServer()
	srv.SetTokenService(tokenService(t, testSecret))

	rr := httptest.NewRecorder()
	srv.jwksHandler(rr, httptest.NewRequest(http.MethodGet, "/.well-known/jwks.json", nil))

	var set map[string][]json.RawMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &set); err != nil {
		t.Fatal(err)
	}
	if keys, ok := set["keys"]; !ok || keys == nil || len(keys) != 0 || len(set) != 1 {
		t.Errorf("got %s, want an empty keys array", rr.Body.String())
	}
}

func TestTokenValidateHandler_RemoteJWKS(t *testing.T) {
	issuer := NewMockServer()
	issuer.SetTokenService(ecTokenService(t))
	jwks := httptest.NewServer(http.HandlerFunc(issuer.jwksHandler))
	t.Cleanup(jwks.Close)
	remote, err := token.NewRemoteKeys(jwks.URL, token.DefaultJWKSRefresh, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remote.Close)
	key, err := token.NewStatic(testSecret)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewMockServer()
	srv.SetTokenService(token.NewService(key, token.WithRemoteKeys(remote), token.WithAudience("backend")))

	stranger := NewMockServer()
	stranger.SetTokenService(ecTokenService(t))
	const body = `{"sub":"alice","aud":["backend"],"claims":{"role":"admin"}}`
	tests := []struct {
		name    string
		token   string
		query   url.Values
		want    int
		wantMsg string
	}{
		{name: "remote token", token: issueToken(t, issuer, "application/json", body).Token, want: http.StatusOK},
		{name: "own token", token: issueToken(t, srv, "application/json", body).Token, want: http.StatusOK},
		{name: "remote token with a required claim", token: issueToken(t, issuer, "application/json", body).Token, query: url.Values{"claim": {"role:admin"}}, want: http.StatusOK},
		{name: "token of another issuer", token: issueToken(t, stranger, "application/json", body).Token, want: http.StatusUnauthorized, wantMsg: "signature is invalid"},
		{name: "remote token without the audience", token: issueToken(t, issuer, "", "alice").Token, want: http.StatusForbidden, wantMsg: `the token lacks the audience "backend"`},
		{name: "own token without the audience", token: issueToken(t, srv, "", "alice").Token, want: http.StatusForbidden, wantMsg: `the token lacks the audience "backend"`},
		{
			name:    "remote token without a requested audience",
			token:   issueToken(t, issuer, "application/json", body).Token,
			query:   url.Values{"aud": {"frontend"}},
			want:    http.StatusForbidden,
			wantMsg: `the token lacks the audience "frontend"`,
		},
		{
			name:    "remote token without a required claim",
			token:   issueToken(t, issuer, "application/json", body).Token,
			query:   url.Values{"claim": {"role:viewer"}},
			want:    http.StatusForbidden,
			wantMsg: "the token lacks the claim role",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := getValidate(srv, "Bearer "+tt.token, tt.query)
			if rr.Code != tt.want {
				t.Fatalf("got status %d, want %d: %s", rr.Code, tt.want, rr.Body.String())
			}
			if got := rr.Header().Get("WWW-Authenticate"); (got == "Bearer") != (tt.want == http.StatusUnauthorized) {
				t.Errorf("got WWW-Authenticate %q with the status %d", got, tt.want)
			}
			if tt.want == http.StatusOK {
				var resp TokenValidationResponse
				if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				if resp.Sub != "alice" || resp.Claims["role"] != "admin" {
					t.Errorf("got %+v, want the claims of the token", resp)
				}
				return
			}
			var msg ErrorMessage
			if err := json.Unmarshal(rr.Body.Bytes(), &msg); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(msg.Message, tt.wantMsg) {
				t.Errorf("got the message %q, want %q", msg.Message, tt.wantMsg)
			}
		})
	}

	rr := httptest.NewRecorder()
	srv.jwksHandler(rr, httptest.NewRequest(http.MethodGet, "/.well-known/jwks.json", nil))
	var set token.JWKS
	if err := json.Unmarshal(rr.Body.Bytes(), &set); err != nil {
		t.Fatal(err)
	}
	if len(set.Keys) != 0 {
		t.Errorf("got the keys %+v in the JWKS, want none of the remote ones", set.Keys)
	}

	demo := NewMockServer()
	demo.SetTokenService(token.NewService(token.DemoKey(), token.WithRemoteKeys(remote), token.WithAudience("backend")))
	query := url.Values{"aud": {"backend"}, "claim": {"role:admin"}}
	if rr := getValidate(demo, "Bearer "+issueToken(t, issuer, "application/json", body).Token, query); rr.Code != http.StatusOK {
		t.Errorf("got status %d for a remote token on a server with the built-in key, want %d", rr.Code, http.StatusOK)
	}
	rr = getValidate(demo, "Bearer "+issueToken(t, demo, "application/json", body).Token, query)
	if rr.Code != http.StatusUnauthorized || rr.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Errorf("got status %d for a token signed with the built-in key, want %d and a challenge", rr.Code, http.StatusUnauthorized)
	}
}
