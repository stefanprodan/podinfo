// Copyright 2021 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"

	"github.com/stefanprodan/podinfo/pkg/fscache"
	"github.com/stefanprodan/podinfo/pkg/token"
)

const (
	testSecret  = "test-secret-0123456789-0123456789"
	otherSecret = "other-secret-0123456789-0123456789"
)

func tokenService(t *testing.T, secret string) *token.Service {
	t.Helper()
	key, err := token.NewStatic(secret)
	if err != nil {
		t.Fatal(err)
	}
	return token.NewService(key)
}

func TestTokenHandler(t *testing.T) {
	req, err := http.NewRequest(http.MethodPost, "/token", strings.NewReader("test-user"))
	if err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	srv := NewMockServer()
	handler := http.HandlerFunc(srv.tokenGenerateHandler)

	handler.ServeHTTP(rr, req)

	if status := rr.Code; status != http.StatusOK {
		t.Errorf("handler returned wrong status code: got %v want %v",
			status, http.StatusOK)
	}

	var result TokenResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Token == "" {
		t.Error("handler returned no token")
	}
}

func TestTokenGenerateHandler_EmptyBody(t *testing.T) {
	srv := NewMockServer()
	srv.SetTokenService(tokenService(t, testSecret))

	req, _ := http.NewRequest(http.MethodPost, "/token", strings.NewReader(""))
	rr := httptest.NewRecorder()
	http.HandlerFunc(srv.tokenGenerateHandler).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("got status %d, want %d", rr.Code, http.StatusOK)
	}

	var result TokenResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Token == "" {
		t.Error("expected non-empty token")
	}
}

func TestTokenValidateHandler(t *testing.T) {
	srv := NewMockServer()
	srv.SetTokenService(tokenService(t, testSecret))

	genReq, _ := http.NewRequest(http.MethodPost, "/token", strings.NewReader("test-user"))
	genRR := httptest.NewRecorder()
	http.HandlerFunc(srv.tokenGenerateHandler).ServeHTTP(genRR, genReq)

	var tokenResp TokenResponse
	if err := json.Unmarshal(genRR.Body.Bytes(), &tokenResp); err != nil {
		t.Fatal(err)
	}

	t.Run("valid token", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "/token/validate", nil)
		req.Header.Set("Authorization", "Bearer "+tokenResp.Token)
		rr := httptest.NewRecorder()
		http.HandlerFunc(srv.tokenValidateHandler).ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("got status %d, want %d", rr.Code, http.StatusOK)
		}
		var result TokenValidationResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.TokenName != "test-user" {
			t.Errorf("token_name = %q, want %q", result.TokenName, "test-user")
		}
	})

	t.Run("missing authorization header", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "/token/validate", nil)
		rr := httptest.NewRecorder()
		http.HandlerFunc(srv.tokenValidateHandler).ServeHTTP(rr, req)

		if !strings.Contains(rr.Body.String(), "authorization bearer header required") {
			t.Errorf("unexpected body: %s", rr.Body.String())
		}
	})

	t.Run("malformed authorization header", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "/token/validate", nil)
		req.Header.Set("Authorization", "InvalidFormat")
		rr := httptest.NewRecorder()
		http.HandlerFunc(srv.tokenValidateHandler).ServeHTTP(rr, req)

		if !strings.Contains(rr.Body.String(), "authorization bearer header required") {
			t.Errorf("unexpected body: %s", rr.Body.String())
		}
	})

	t.Run("invalid token", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, "/token/validate", nil)
		req.Header.Set("Authorization", "Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJuYW1lIjoiZmFrZSIsImlzcyI6InBvZGluZm8iLCJleHAiOjk5OTk5OTk5OTl9.invalidsig")
		rr := httptest.NewRecorder()
		http.HandlerFunc(srv.tokenValidateHandler).ServeHTTP(rr, req)

		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("got status %d, want %d", rr.Code, http.StatusUnauthorized)
		}
	})

	t.Run("token without expiry", func(t *testing.T) {
		unexpiring, err := jwt.NewWithClaims(jwt.SigningMethodHS256, token.Claims{
			Name:   "test-user",
			Issuer: "podinfo",
		}).SignedString([]byte(testSecret))
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodGet, "/token/validate", nil)
		req.Header.Set("Authorization", "Bearer "+unexpiring)
		rr := httptest.NewRecorder()
		http.HandlerFunc(srv.tokenValidateHandler).ServeHTTP(rr, req)

		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("got status %d, want %d", rr.Code, http.StatusUnauthorized)
		}
	})

	t.Run("token signed with HS384", func(t *testing.T) {
		hs384, err := jwt.NewWithClaims(jwt.SigningMethodHS384, token.Claims{
			Name:      "test-user",
			Issuer:    "podinfo",
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
		}).SignedString([]byte(testSecret))
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodGet, "/token/validate", nil)
		req.Header.Set("Authorization", "Bearer "+hs384)
		rr := httptest.NewRecorder()
		http.HandlerFunc(srv.tokenValidateHandler).ServeHTTP(rr, req)

		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("got status %d, want %d", rr.Code, http.StatusUnauthorized)
		}
	})

	t.Run("wrong signing secret", func(t *testing.T) {
		otherSrv := NewMockServer()
		otherSrv.SetTokenService(tokenService(t, otherSecret))

		req, _ := http.NewRequest(http.MethodGet, "/token/validate", nil)
		req.Header.Set("Authorization", "Bearer "+tokenResp.Token)
		rr := httptest.NewRecorder()
		http.HandlerFunc(otherSrv.tokenValidateHandler).ServeHTTP(rr, req)

		if !strings.Contains(rr.Body.String(), "signature is invalid") {
			t.Errorf("expected signature error, got: %s", rr.Body.String())
		}
	})
}

func TestTokenKeyRotation(t *testing.T) {
	file := filepath.Join(t.TempDir(), "jwt-secret")
	if err := os.WriteFile(file, []byte(testSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := token.NewFromFile(file, zap.NewNop(), fscache.WithDebounce(20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = key.Close() })

	srv := NewMockServer()
	srv.SetTokenService(token.NewService(key))

	generate := func() string {
		t.Helper()
		rr := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodPost, "/token", strings.NewReader("test-user"))
		http.HandlerFunc(srv.tokenGenerateHandler).ServeHTTP(rr, req)
		var resp TokenResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Token
	}
	validate := func(signed string) int {
		rr := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodGet, "/token/validate", nil)
		req.Header.Set("Authorization", "Bearer "+signed)
		http.HandlerFunc(srv.tokenValidateHandler).ServeHTTP(rr, req)
		return rr.Code
	}
	signedWith := func(signed, secret string) bool {
		_, err := tokenService(t, secret).Validate(signed)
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

	if code := validate(before); code != http.StatusOK {
		t.Errorf("token issued before the rotation: got status %d, want %d", code, http.StatusOK)
	}

	unrelated, _, err := tokenService(t, "unrelated-secret-0123456789-0123456789").Issue("test-user")
	if err != nil {
		t.Fatal(err)
	}
	if code := validate(unrelated); code != http.StatusUnauthorized {
		t.Errorf("token signed with an unrelated key: got status %d, want %d", code, http.StatusUnauthorized)
	}
}
