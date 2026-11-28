// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package token

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestIssue(t *testing.T) {
	before := time.Now().Truncate(time.Second)
	signed, claims, err := NewService(static(t, firstKey)).Issue("test")
	if err != nil {
		t.Fatal(err)
	}

	if claims.Name != "test" || claims.Issuer != "podinfo" {
		t.Errorf("got name %q and issuer %q, want test and podinfo", claims.Name, claims.Issuer)
	}
	if exp := claims.ExpiresAt.Time; exp.Before(before.Add(Lifetime)) || exp.After(time.Now().Add(Lifetime)) {
		t.Errorf("got expiry %s, want %s from now", exp, Lifetime)
	}

	parts := strings.Split(signed, ".")
	if len(parts) != 3 {
		t.Fatalf("got %d token segments, want 3", len(parts))
	}
	var header, payload map[string]any
	for i, v := range []*map[string]any{&header, &payload} {
		raw, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, v); err != nil {
			t.Fatal(err)
		}
	}
	if want := map[string]any{"alg": "HS256", "typ": "JWT"}; !maps.Equal(header, want) {
		t.Errorf("got header %v, want %v", header, want)
	}
	if keys := slices.Sorted(maps.Keys(payload)); !slices.Equal(keys, []string{"exp", "iss", "name"}) {
		t.Errorf("got claims %v, want exp, iss and name", keys)
	}
}

func TestValidate(t *testing.T) {
	svc := NewService(static(t, firstKey))
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	future := jwt.NewNumericDate(time.Now().Add(time.Minute))
	valid := Claims{Name: "test", Issuer: issuer, ExpiresAt: future}
	with := func(edit func(*Claims)) Claims {
		c := valid
		edit(&c)
		return c
	}
	sign := func(method jwt.SigningMethod, key any, claims Claims) string {
		t.Helper()
		signed, err := jwt.NewWithClaims(method, claims).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}

	tests := []struct {
		name  string
		token string
		want  error
	}{
		{name: "valid", token: sign(jwt.SigningMethodHS256, []byte(firstKey), valid)},
		{name: "other key", token: sign(jwt.SigningMethodHS256, []byte(secondKey), valid), want: jwt.ErrTokenSignatureInvalid},
		{name: "HS384", token: sign(jwt.SigningMethodHS384, []byte(firstKey), valid), want: jwt.ErrTokenSignatureInvalid},
		{name: "HS512", token: sign(jwt.SigningMethodHS512, []byte(firstKey), valid), want: jwt.ErrTokenSignatureInvalid},
		{name: "RS256", token: sign(jwt.SigningMethodRS256, rsaKey, valid), want: jwt.ErrTokenSignatureInvalid},
		{name: "none", token: sign(jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, valid), want: jwt.ErrTokenSignatureInvalid},
		{
			name:  "expired",
			token: sign(jwt.SigningMethodHS256, []byte(firstKey), with(func(c *Claims) { c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Minute)) })),
			want:  jwt.ErrTokenExpired,
		},
		{
			name:  "no expiry",
			token: sign(jwt.SigningMethodHS256, []byte(firstKey), with(func(c *Claims) { c.ExpiresAt = nil })),
			want:  jwt.ErrTokenRequiredClaimMissing,
		},
		{
			name:  "other issuer",
			token: sign(jwt.SigningMethodHS256, []byte(firstKey), with(func(c *Claims) { c.Issuer = "other" })),
			want:  jwt.ErrTokenInvalidIssuer,
		},
		{
			name:  "no issuer",
			token: sign(jwt.SigningMethodHS256, []byte(firstKey), with(func(c *Claims) { c.Issuer = "" })),
			want:  jwt.ErrTokenRequiredClaimMissing,
		},
		{
			name:  "not valid yet",
			token: sign(jwt.SigningMethodHS256, []byte(firstKey), with(func(c *Claims) { c.NotBefore = future })),
			want:  jwt.ErrTokenNotValidYet,
		},
		{
			name:  "issued in the future",
			token: sign(jwt.SigningMethodHS256, []byte(firstKey), with(func(c *Claims) { c.IssuedAt = future })),
			want:  jwt.ErrTokenUsedBeforeIssued,
		},
		{name: "malformed", token: "token", want: jwt.ErrTokenMalformed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claims, err := svc.Validate(tt.token)
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if tt.want != nil {
				if claims != nil {
					t.Errorf("got claims %v with an error", claims)
				}
				return
			}
			if claims.Name != "test" || !claims.ExpiresAt.Equal(future.Time) {
				t.Errorf("got name %q and expiry %s, want test and %s", claims.Name, claims.ExpiresAt, future)
			}
		})
	}
}

func TestBearer(t *testing.T) {
	tests := []struct {
		header string
		want   string
		ok     bool
	}{
		{header: "Bearer abc", want: "abc", ok: true},
		{header: "bearer abc", want: "abc", ok: true},
		{header: ""},
		{header: "abc"},
		{header: "Basic abc"},
		{header: "Bearer "},
		{header: "Bearer abc def"},
	}
	for _, tt := range tests {
		if got, ok := Bearer(tt.header); got != tt.want || ok != tt.ok {
			t.Errorf("Bearer(%q) = %q, %t, want %q, %t", tt.header, got, ok, tt.want, tt.ok)
		}
	}
}
