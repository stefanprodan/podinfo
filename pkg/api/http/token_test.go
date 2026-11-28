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

	"github.com/golang-jwt/jwt/v4"
	"go.uber.org/zap"

	"github.com/stefanprodan/podinfo/pkg/fscache"
	"github.com/stefanprodan/podinfo/pkg/jwtkey"
)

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

	var token TokenResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &token); err != nil {
		t.Fatal(err)
	}
	if token.Token == "" {
		t.Error("handler returned no token")
	}
}

func TestTokenGenerateHandler_EmptyBody(t *testing.T) {
	srv := NewMockServer()
	srv.SetJWTKey(jwtkey.NewStatic("test-secret"))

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
	srv.SetJWTKey(jwtkey.NewStatic("test-secret"))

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
		unexpiring, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwtCustomClaims{
			Name:   "test-user",
			Issuer: "podinfo",
		}).SignedString([]byte("test-secret"))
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

	t.Run("wrong signing secret", func(t *testing.T) {
		otherSrv := NewMockServer()
		otherSrv.SetJWTKey(jwtkey.NewStatic("different-secret"))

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
	if err := os.WriteFile(file, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := jwtkey.NewFromFile(file, zap.NewNop(), fscache.WithDebounce(20*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = key.Close() })

	srv := NewMockServer()
	srv.SetJWTKey(key)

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
	validate := func(token string) int {
		rr := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodGet, "/token/validate", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		http.HandlerFunc(srv.tokenValidateHandler).ServeHTTP(rr, req)
		return rr.Code
	}
	signedWith := func(token, secret string) bool {
		_, err := jwtkey.NewStatic(secret).Parse(token, &jwtCustomClaims{})
		return err == nil
	}

	before := generate()
	if !signedWith(before, "first") {
		t.Fatal("the token was not signed with the key file content")
	}

	if err := os.WriteFile(file, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for !signedWith(generate(), "second") {
		if time.Now().After(deadline) {
			t.Fatal("the rewritten key was not loaded")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if code := validate(before); code != http.StatusOK {
		t.Errorf("token issued before the rotation: got status %d, want %d", code, http.StatusOK)
	}

	unrelated, err := jwtkey.NewStatic("unrelated").Sign(jwtCustomClaims{
		Name:      "test-user",
		Issuer:    "podinfo",
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if code := validate(unrelated); code != http.StatusUnauthorized {
		t.Errorf("token signed with an unrelated key: got status %d, want %d", code, http.StatusUnauthorized)
	}
}
