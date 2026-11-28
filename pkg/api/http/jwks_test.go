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

	"github.com/stefanprodan/podinfo/pkg/token"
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
