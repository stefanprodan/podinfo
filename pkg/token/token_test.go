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
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func decode(t *testing.T, signed string) (header, payload map[string]any) {
	t.Helper()
	parts := strings.Split(signed, ".")
	if len(parts) != 3 {
		t.Fatalf("got %d token segments, want 3", len(parts))
	}
	for i, v := range []*map[string]any{&header, &payload} {
		raw, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, v); err != nil {
			t.Fatal(err)
		}
	}
	return header, payload
}

func TestIssue(t *testing.T) {
	before := time.Now().Truncate(time.Second)
	signed, claims, err := NewService(static(t, firstKey)).Issue(Request{})
	if err != nil {
		t.Fatal(err)
	}
	after := time.Now()

	if claims.Subject != "anonymous" || claims.Issuer != "podinfo" {
		t.Errorf("got subject %q and issuer %q, want anonymous and podinfo", claims.Subject, claims.Issuer)
	}
	if iat := claims.IssuedAt.Time; iat.Before(before) || iat.After(after) {
		t.Errorf("got issued at %s, want now", iat)
	}
	if ttl := claims.ExpiresAt.Sub(claims.IssuedAt.Time); ttl != defaultTTL {
		t.Errorf("got a validity of %s, want %s", ttl, defaultTTL)
	}

	header, payload := decode(t, signed)
	if want := map[string]any{"alg": "HS256", "typ": "JWT"}; !maps.Equal(header, want) {
		t.Errorf("got header %v, want %v", header, want)
	}
	if keys := slices.Sorted(maps.Keys(payload)); !slices.Equal(keys, []string{"exp", "iat", "iss", "sub"}) {
		t.Errorf("got claims %v, want exp, iat, iss and sub", keys)
	}
}

func TestIssueClaims(t *testing.T) {
	svc := NewService(static(t, firstKey), WithIssuer("https://issuer.test"))
	signed, claims, err := svc.Issue(Request{
		Subject:  "alice",
		Audience: []string{"frontend", "backend"},
		TTL:      30 * time.Second,
		Claims:   map[string]any{"role": "admin", "level": 3, "groups": []string{"dev", "ops"}, "nested": map[string]any{"ok": true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ttl := claims.ExpiresAt.Sub(claims.IssuedAt.Time); ttl != 30*time.Second {
		t.Errorf("got a validity of %s, want 30s", ttl)
	}

	_, payload := decode(t, signed)
	want := map[string]any{
		"iss":    "https://issuer.test",
		"sub":    "alice",
		"aud":    []any{"frontend", "backend"},
		"iat":    float64(claims.IssuedAt.Unix()),
		"exp":    float64(claims.ExpiresAt.Unix()),
		"role":   "admin",
		"level":  float64(3),
		"groups": []any{"dev", "ops"},
		"nested": map[string]any{"ok": true},
	}
	if !reflect.DeepEqual(payload, want) {
		t.Errorf("got payload %v, want %v", payload, want)
	}

	got, err := svc.Validate(t.Context(), signed)
	if err != nil {
		t.Fatal(err)
	}
	if got.Subject != "alice" || got.Issuer != "https://issuer.test" || !slices.Equal(got.Audience, []string{"frontend", "backend"}) {
		t.Errorf("got subject %q, issuer %q and audience %v", got.Subject, got.Issuer, got.Audience)
	}
	if !got.IssuedAt.Equal(claims.IssuedAt.Time) || !got.ExpiresAt.Equal(claims.ExpiresAt.Time) {
		t.Errorf("got issued at %s and expiry %s, want %s and %s", got.IssuedAt, got.ExpiresAt, claims.IssuedAt, claims.ExpiresAt)
	}
	wantExtra := map[string]any{
		"role":   "admin",
		"level":  json.Number("3"),
		"groups": []any{"dev", "ops"},
		"nested": map[string]any{"ok": true},
	}
	if !reflect.DeepEqual(got.Extra, wantExtra) {
		t.Errorf("got extra claims %v, want %v", got.Extra, wantExtra)
	}
}

func TestIssueReservedClaims(t *testing.T) {
	svc := NewService(static(t, firstKey))
	for _, name := range []string{"iss", "sub", "aud", "exp", "nbf", "iat", "jti", "Aud", "Exp", "Nbf", "SUB", ""} {
		_, _, err := svc.Issue(Request{Claims: map[string]any{"role": "admin", name: "value"}})
		if !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("claim %q: got %v, want %v", name, err, ErrInvalidRequest)
		}
	}
}

func TestIssueTTL(t *testing.T) {
	tests := []struct {
		name string
		opts []Option
		ttl  time.Duration
		want time.Duration
	}{
		{name: "default", want: defaultTTL},
		{name: "minimum", ttl: MinTTL, want: MinTTL},
		{name: "maximum", ttl: DefaultMaxTTL, want: DefaultMaxTTL},
		{name: "below the minimum", ttl: MinTTL - time.Nanosecond},
		{name: "negative", ttl: -time.Minute},
		{name: "above the maximum", ttl: DefaultMaxTTL + time.Second},
		{name: "custom maximum", opts: []Option{WithMaxTTL(24 * time.Hour)}, ttl: 24 * time.Hour, want: 24 * time.Hour},
		{name: "above the custom maximum", opts: []Option{WithMaxTTL(10 * time.Minute)}, ttl: 11 * time.Minute},
		{name: "default capped by the maximum", opts: []Option{WithMaxTTL(10 * time.Second)}, want: 10 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, claims, err := NewService(static(t, firstKey), tt.opts...).Issue(Request{TTL: tt.ttl})
			if tt.want == 0 {
				if !errors.Is(err, ErrInvalidRequest) {
					t.Fatalf("got %v, want %v", err, ErrInvalidRequest)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if ttl := claims.ExpiresAt.Sub(claims.IssuedAt.Time); ttl != tt.want {
				t.Errorf("got a validity of %s, want %s", ttl, tt.want)
			}
		})
	}
}

func TestValidateIssuer(t *testing.T) {
	key := static(t, firstKey)
	custom := NewService(key, WithIssuer("https://issuer.test"))
	signed, _, err := custom.Issue(Request{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := custom.Validate(t.Context(), signed); err != nil {
		t.Errorf("the service rejected its own token: %v", err)
	}
	for name, other := range map[string]*Service{
		"default": NewService(key),
		"another": NewService(key, WithIssuer("https://other.test")),
	} {
		if _, err := other.Validate(t.Context(), signed); !errors.Is(err, jwt.ErrTokenInvalidIssuer) {
			t.Errorf("%s issuer: got %v, want %v", name, err, jwt.ErrTokenInvalidIssuer)
		}
	}
}

func TestValidateLeeway(t *testing.T) {
	svc := NewService(static(t, firstKey))
	const margin = 3 * time.Second
	at := func(offset time.Duration) *jwt.NumericDate { return jwt.NewNumericDate(time.Now().Add(offset)) }
	future := at(time.Minute)

	tests := []struct {
		name   string
		claims Claims
		want   error
	}{
		{name: "expired within the leeway", claims: Claims{ExpiresAt: at(margin - leeway)}},
		{name: "expired beyond the leeway", claims: Claims{ExpiresAt: at(-leeway - margin)}, want: jwt.ErrTokenExpired},
		{name: "not valid yet within the leeway", claims: Claims{ExpiresAt: future, NotBefore: at(leeway - margin)}},
		{name: "not valid yet beyond the leeway", claims: Claims{ExpiresAt: future, NotBefore: at(leeway + margin)}, want: jwt.ErrTokenNotValidYet},
		{name: "issued in the future within the leeway", claims: Claims{ExpiresAt: future, IssuedAt: at(leeway - margin)}},
		{name: "issued in the future beyond the leeway", claims: Claims{ExpiresAt: future, IssuedAt: at(leeway + margin)}, want: jwt.ErrTokenUsedBeforeIssued},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.claims.Issuer = DefaultIssuer
			signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, tt.claims).SignedString([]byte(firstKey))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.Validate(t.Context(), signed); !errors.Is(err, tt.want) {
				t.Errorf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestHasAudience(t *testing.T) {
	claims := &Claims{Audience: jwt.ClaimStrings{"frontend", "backend"}}
	for audience, want := range map[string]bool{"frontend": true, "backend": true, "front": false, "": false} {
		if got := claims.HasAudience(audience); got != want {
			t.Errorf("HasAudience(%q) = %t, want %t", audience, got, want)
		}
	}
}

func TestHasClaim(t *testing.T) {
	svc := NewService(static(t, firstKey))
	signed, _, err := svc.Issue(Request{
		Subject:  "alice",
		Audience: []string{"frontend", "backend"},
		Claims: map[string]any{
			"role":    "admin",
			"level":   3,
			"ratio":   0.5,
			"big":     json.Number("12345678901234567890"),
			"active":  true,
			"nothing": nil,
			"groups":  []string{"dev", "ops"},
			"ports":   []int{80, 443},
			"nested":  map[string]any{"b": 1, "a": "x"},
			"quoted":  `"admin"`,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	claims, err := svc.Validate(t.Context(), signed)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name, value string
		want        bool
	}{
		{name: "role", value: "admin", want: true},
		{name: "role", value: "Admin"},
		{name: "role", value: `"admin"`},
		{name: "quoted", value: `"admin"`, want: true},
		{name: "level", value: "3", want: true},
		{name: "level", value: "3.0"},
		{name: "ratio", value: "0.5", want: true},
		{name: "big", value: "12345678901234567890", want: true},
		{name: "active", value: "true", want: true},
		{name: "active", value: "false"},
		{name: "nothing", value: "null", want: true},
		{name: "nothing", value: ""},
		{name: "groups", value: "dev", want: true},
		{name: "groups", value: "ops", want: true},
		{name: "groups", value: "qa"},
		{name: "groups", value: `["dev","ops"]`},
		{name: "ports", value: "443", want: true},
		{name: "ports", value: "8080"},
		{name: "nested", value: `{"a":"x","b":1}`, want: true},
		{name: "missing", value: ""},
		{name: "missing", value: "null"},
		{name: "sub", value: "alice", want: true},
		{name: "sub", value: "bob"},
		{name: "iss", value: "podinfo", want: true},
		{name: "iss", value: "other"},
		{name: "aud", value: "backend", want: true},
		{name: "aud", value: "other"},
		{name: "jti", value: ""},
	}
	for _, tt := range tests {
		if got := claims.HasClaim(tt.name, tt.value); got != tt.want {
			t.Errorf("HasClaim(%q, %q) = %t, want %t", tt.name, tt.value, got, tt.want)
		}
	}
}

func TestIssueEmptyAudience(t *testing.T) {
	svc := NewService(static(t, firstKey))
	for _, audience := range [][]string{{""}, {"backend", ""}} {
		if _, _, err := svc.Issue(Request{Audience: audience}); !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("audience %q: got %v, want %v", audience, err, ErrInvalidRequest)
		}
	}
}

// signPayload signs a payload that Claims cannot produce.
func signPayload(t *testing.T, payload jwt.MapClaims) string {
	t.Helper()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, payload).SignedString([]byte(firstKey))
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestValidateClaimNameCase(t *testing.T) {
	exp := time.Now().Add(time.Minute).Unix()
	claims, err := NewService(static(t, firstKey)).Validate(t.Context(), signPayload(t, jwt.MapClaims{
		"iss": "podinfo",
		"exp": exp,
		"Aud": "backend",
		"SUB": "mallory",
		"Nbf": 99999999999,
		"Jti": "id",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(claims.Audience) != 0 || claims.Subject != "" || claims.NotBefore != nil || claims.ID != "" {
		t.Errorf("got registered claims %+v from keys in another letter case", claims.RegisteredClaims)
	}
	if claims.HasAudience("backend") || claims.HasClaim("aud", "backend") || claims.HasClaim("sub", "mallory") {
		t.Error("a key in another letter case satisfies a registered claim")
	}
	want := map[string]any{"Aud": "backend", "SUB": "mallory", "Nbf": json.Number("99999999999"), "Jti": "id"}
	if !reflect.DeepEqual(claims.Extra, want) {
		t.Errorf("got extra claims %v, want %v", claims.Extra, want)
	}

	svc := NewService(static(t, firstKey))
	if _, err := svc.Validate(t.Context(), signPayload(t, jwt.MapClaims{"iss": "podinfo", "Exp": exp})); !errors.Is(err, jwt.ErrTokenRequiredClaimMissing) {
		t.Errorf("Exp in place of exp: got %v, want %v", err, jwt.ErrTokenRequiredClaimMissing)
	}
	if _, err := svc.Validate(t.Context(), signPayload(t, jwt.MapClaims{"Iss": "podinfo", "exp": exp})); !errors.Is(err, jwt.ErrTokenRequiredClaimMissing) {
		t.Errorf("Iss in place of iss: got %v, want %v", err, jwt.ErrTokenRequiredClaimMissing)
	}
}

func TestValidateDateRange(t *testing.T) {
	svc := NewService(static(t, firstKey))
	exp := time.Now().Add(time.Minute).Unix()
	tests := map[string]jwt.MapClaims{
		"exp": {"iss": "podinfo", "exp": 1000000000000},
		"iat": {"iss": "podinfo", "exp": exp, "iat": -99999999999999},
		"nbf": {"iss": "podinfo", "exp": exp, "nbf": -99999999999999},
	}
	for name, payload := range tests {
		if _, err := svc.Validate(t.Context(), signPayload(t, payload)); !errors.Is(err, jwt.ErrTokenInvalidClaims) {
			t.Errorf("%s out of range: got %v, want %v", name, err, jwt.ErrTokenInvalidClaims)
		}
	}
}

func TestExtraStrings(t *testing.T) {
	claims, err := NewService(static(t, firstKey)).Validate(t.Context(), signPayload(t, jwt.MapClaims{
		"iss":    "podinfo",
		"exp":    time.Now().Add(time.Minute).Unix(),
		"role":   "admin",
		"level":  3,
		"groups": []string{"dev", "ops"},
		"nested": map[string]any{"ok": true},
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"role": "admin", "level": "3", "groups": `["dev","ops"]`, "nested": `{"ok":true}`}
	if got := claims.ExtraStrings(); !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestClaimsRegisteredWin(t *testing.T) {
	raw, err := json.Marshal(Claims{Subject: "alice", Extra: map[string]any{"sub": "mallory", "Aud": "backend", "EXP": 1, "role": "admin"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"role":"admin","sub":"alice"}`; string(raw) != want {
		t.Errorf("got %s, want %s", raw, want)
	}
}

func TestValidate(t *testing.T) {
	svc := NewService(static(t, firstKey))
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	future := jwt.NewNumericDate(time.Now().Add(time.Minute))
	valid := Claims{Subject: "test", Issuer: DefaultIssuer, ExpiresAt: future}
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
			claims, err := svc.Validate(t.Context(), tt.token)
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if tt.want != nil {
				if claims != nil {
					t.Errorf("got claims %v with an error", claims)
				}
				return
			}
			if claims.Subject != "test" || !claims.ExpiresAt.Equal(future.Time) {
				t.Errorf("got subject %q and expiry %s, want test and %s", claims.Subject, claims.ExpiresAt, future)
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
