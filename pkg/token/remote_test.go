// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package token

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// remoteClock is a clock the test moves while the refresher reads it.
type remoteClock struct {
	mu sync.Mutex
	t  time.Time
}

func newRemoteClock() *remoteClock { return &remoteClock{t: time.Now()} }

func (c *remoteClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *remoteClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// jwksServer serves a key set that the test can replace, and counts the
// requests.
type jwksServer struct {
	*httptest.Server

	mu     sync.Mutex
	status int
	body   []byte
	hits   int
	query  string
	// gate, when set, holds every request until the test sends on it.
	gate chan struct{}
}

func (s *jwksServer) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	s.mu.Lock()
	s.hits++
	s.query = req.URL.RawQuery
	gate := s.gate
	s.mu.Unlock()

	if gate != nil {
		select {
		case <-gate:
		case <-req.Context().Done():
			return
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	w.WriteHeader(s.status)
	_, _ = w.Write(s.body)
}

func (s *jwksServer) respond(status int, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.body = status, body
}

// serve makes the server answer with the keys, JWK values or maps.
func (s *jwksServer) serve(t *testing.T, keys ...any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"keys": append([]any{}, keys...)})
	if err != nil {
		t.Fatal(err)
	}
	s.respond(http.StatusOK, body)
}

// hold makes the server keep every request until release is called for it.
func (s *jwksServer) hold() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate = make(chan struct{})
}

func (s *jwksServer) release() { s.gate <- struct{}{} }

func (s *jwksServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits
}

func newJWKSServer(t *testing.T, keys ...any) *jwksServer {
	t.Helper()
	s := &jwksServer{}
	s.serve(t, keys...)
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

// publicJWK returns the JWK of the public half of an RSA or EC key, with kid
// in place of the thumbprint unless it is empty.
func publicJWK(t *testing.T, key any, kid string) JWK {
	t.Helper()
	var jwk *JWK
	switch key := key.(type) {
	case *rsa.PrivateKey:
		jwk = rsaJWK(&key.PublicKey)
	case *ecdsa.PrivateKey:
		var err error
		if jwk, err = ecJWK(&key.PublicKey); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("no JWK for %T", key)
	}
	if kid != "" {
		jwk.Kid = kid
	}
	return *jwk
}

// members returns a JWK as a map, to add or replace members.
func members(t *testing.T, jwk JWK, extra map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(jwk)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	maps.Copy(out, extra)
	return out
}

// unstarted returns the keys of the JWKS at rawURL before their first fetch,
// with a clock and recorded logs. A failed first fetch is not tried again.
func unstarted(t *testing.T, rawURL string, c *remoteClock) (*RemoteKeys, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zap.DebugLevel)
	r, err := newRemoteKeys(rawURL, zap.New(core))
	if err != nil {
		t.Fatal(err)
	}
	r.now = c.now
	r.after = func(time.Duration) <-chan time.Time { return nil }
	// A validation that waits for a held fetch is told from one that does
	// not by rejectedAtOnce.
	r.wait = time.Minute
	return r, logs
}

// forgeHeader signs valid claims with an EC key and the given header members.
func forgeHeader(t *testing.T, key *ecdsa.PrivateKey, members map[string]any) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.RegisteredClaims{Issuer: "podinfo", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute))})
	maps.Copy(token.Header, members)
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// start makes r fetch the set, and again each time the test sends on ticks.
func start(t *testing.T, r *RemoteKeys, ticks <-chan time.Time) {
	t.Helper()
	r.start(ticks, func() {})
	t.Cleanup(r.Close)
}

// fetched waits for the fetch in progress to end.
func fetched(t *testing.T, r *RemoteKeys) {
	t.Helper()
	eventually(t, "the fetch of the remote JWKS did not end", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.fetching == nil
	})
}

// tick makes the refresher fetch the set as its ticker would, and waits for
// the fetch to end.
func tick(t *testing.T, srv *jwksServer, r *RemoteKeys, ticks chan<- time.Time) {
	t.Helper()
	before := srv.count()
	ticks <- time.Time{}
	eventually(t, "the tick did not start a fetch", func() bool { return srv.count() > before })
	fetched(t, r)
}

// remoteKeys returns the keys of the JWKS at rawURL once the first fetch has
// ended. No tick follows it.
func remoteKeys(t *testing.T, rawURL string, c *remoteClock) (*RemoteKeys, *observer.ObservedLogs) {
	t.Helper()
	r, logs := unstarted(t, rawURL, c)
	start(t, r, nil)
	fetched(t, r)
	return r, logs
}

func remoteKids(r *RemoteKeys) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	kids := make([]string, 0, len(r.keys))
	for _, k := range r.keys {
		kids = append(kids, k.kid)
	}
	return kids
}

func validate(t *testing.T, svc *Service, token string) error {
	t.Helper()
	_, err := svc.Validate(t.Context(), token)
	return err
}

// rejectedAtOnce validates a token no key verifies and fails the test when
// the validation waited for a fetch.
func rejectedAtOnce(t *testing.T, svc *Service, token string) {
	t.Helper()
	began := time.Now()
	if err := validate(t, svc, token); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v, want %v", err, jwt.ErrTokenSignatureInvalid)
	}
	if waited := time.Since(began); waited > 5*time.Second {
		t.Errorf("the validation waited %s for a fetch", waited)
	}
}

func TestRemoteKeys(t *testing.T) {
	rsaKey, ec, otherEC := testRSAKey(), ecKey(t, elliptic.P256()), ecKey(t, elliptic.P256())
	srv := newJWKSServer(t, publicJWK(t, rsaKey, "rsa"), publicJWK(t, ec, "ec"))
	r, _ := remoteKeys(t, srv.URL, newRemoteClock())
	own := static(t, firstKey)
	svc := NewService(own, WithRemoteKeys(r))

	rs256, es256, hs256 := jwt.SigningMethodRS256, jwt.SigningMethodES256, jwt.SigningMethodHS256
	rsaPublic, ecPublic := spki(t, &rsaKey.PublicKey), spki(t, &ec.PublicKey)
	tests := []struct {
		name   string
		method jwt.SigningMethod
		key    any
		kid    string
		ok     bool
	}{
		{name: "RSA key under its kid", method: rs256, key: rsaKey, kid: "rsa", ok: true},
		{name: "RSA key without a kid", method: rs256, key: rsaKey, ok: true},
		{name: "EC key under its kid", method: es256, key: ec, kid: "ec", ok: true},
		{name: "EC key without a kid", method: es256, key: ec, ok: true},
		{name: "own key", method: hs256, key: []byte(firstKey), ok: true},
		{name: "RSA key under the EC kid", method: rs256, key: rsaKey, kid: "ec"},
		{name: "EC key under the RSA kid", method: es256, key: ec, kid: "rsa"},
		{name: "EC key under an unknown kid", method: es256, key: ec, kid: "unknown"},
		{name: "another EC key under the EC kid", method: es256, key: otherEC, kid: "ec"},
		{name: "another EC key without a kid", method: es256, key: otherEC},
		{name: "another RSA key under the RSA kid", method: rs256, key: otherRSAKey(), kid: "rsa"},
		{name: "another HMAC key", method: hs256, key: []byte(secondKey)},
		{name: "HMAC with the RSA public key", method: hs256, key: rsaPublic, kid: "rsa"},
		{name: "HMAC with the RSA public key and no kid", method: hs256, key: rsaPublic},
		{name: "HMAC with the EC public key", method: hs256, key: ecPublic, kid: "ec"},
		{name: "HMAC with the EC public key and no kid", method: hs256, key: ecPublic},
		{name: "own key under a remote kid", method: hs256, key: []byte(firstKey), kid: "ec"},
		{name: "none", method: jwt.SigningMethodNone, key: jwt.UnsafeAllowNoneSignatureType, kid: "ec"},
		{name: "RS384", method: jwt.SigningMethodRS384, key: rsaKey, kid: "rsa"},
		{name: "PS256", method: jwt.SigningMethodPS256, key: rsaKey, kid: "rsa"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validate(t, svc, forge(t, tt.method, tt.key, tt.kid))
			if tt.ok && err != nil {
				t.Errorf("got %v, want a valid token", err)
			}
			if !tt.ok && !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
				t.Errorf("got %v, want %v", err, jwt.ErrTokenSignatureInvalid)
			}
		})
	}

	if err := parse(own, forge(t, es256, ec, "ec")); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v for a remote token without the remote keys, want %v", err, jwt.ErrTokenSignatureInvalid)
	}
	if got := kids(svc.JWKS()); len(got) != 0 {
		t.Errorf("got the keys %v in the JWKS of the service, want none of the remote ones", got)
	}
	if got := srv.count(); got != 1 {
		t.Errorf("got %d fetches, want 1", got)
	}
}

func TestRemoteKeysDemoKey(t *testing.T) {
	ec := ecKey(t, elliptic.P256())
	srv := newJWKSServer(t, publicJWK(t, ec, "ec"))
	r, _ := remoteKeys(t, srv.URL, newRemoteClock())
	remote := forge(t, jwt.SigningMethodES256, ec, "ec")
	demo := sign(t, DemoKey())
	file, _ := pemKey(t, sec1(t, ecKey(t, elliptic.P256())), &clock{t: time.Now()})
	rotated := sign(t, file)
	file.rotate([]byte(secondKey))

	tests := []struct {
		name       string
		svc        *Service
		remoteOnly bool
		own        string
		demo       bool
		remote     bool
	}{
		{name: "built-in key and remote keys", svc: NewService(DemoKey(), WithRemoteKeys(r)), remoteOnly: true, remote: true},
		{name: "HMAC key and remote keys", svc: NewService(static(t, firstKey), WithRemoteKeys(r)), own: sign(t, static(t, firstKey)), remote: true},
		{name: "rotated key file and remote keys", svc: NewService(file, WithRemoteKeys(r)), own: rotated, remote: true},
		{name: "built-in key as a secret and remote keys", svc: NewService(static(t, demoSecret), WithRemoteKeys(r)), remoteOnly: true, remote: true},
		{name: "built-in key as a secret", svc: NewService(static(t, demoSecret)), own: demo, demo: true},
		{name: "built-in key", svc: NewService(DemoKey()), own: demo, demo: true},
		{name: "built-in key and no remote keys", svc: NewService(DemoKey(), WithRemoteKeys(nil)), own: demo, demo: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.svc.RemoteOnly(); got != tt.remoteOnly {
				t.Errorf("got RemoteOnly %t, want %t", got, tt.remoteOnly)
			}
			if tt.own != "" {
				if err := validate(t, tt.svc, tt.own); err != nil {
					t.Errorf("got %v for a token of the own key", err)
				}
			}
			issued, _, err := tt.svc.Issue(Request{})
			if err != nil {
				t.Fatal(err)
			}
			if err := validate(t, tt.svc, issued); (err == nil) == tt.remoteOnly {
				t.Errorf("got %v for a token the service issued", err)
			}
			for signed, ok := range map[string]bool{demo: tt.demo, remote: tt.remote} {
				err := validate(t, tt.svc, signed)
				if ok && err != nil {
					t.Errorf("got %v, want a valid token", err)
				}
				if !ok && !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
					t.Errorf("got %v, want %v", err, jwt.ErrTokenSignatureInvalid)
				}
			}
		})
	}
	if err := validate(t, NewService(DemoKey(), WithRemoteKeys(r)), "malformed"); !errors.Is(err, jwt.ErrTokenMalformed) {
		t.Errorf("got %v for a malformed token, want %v", err, jwt.ErrTokenMalformed)
	}

	// A key file that holds the built-in key, then another key, then the
	// built-in key again: the built-in key never verifies with remote keys,
	// not even as a replaced key.
	k, _ := pemKey(t, []byte(demoSecret), &clock{t: time.Now()})
	svc, alone := NewService(k, WithRemoteKeys(r)), NewService(k)
	other := sign(t, static(t, firstKey))
	stages := []struct {
		content    string
		remoteOnly bool
		other      bool
	}{
		{content: demoSecret, remoteOnly: true},
		{content: firstKey, other: true},
		{content: demoSecret, remoteOnly: true, other: true},
	}
	for i, stage := range stages {
		k.rotate([]byte(stage.content))
		if got := svc.RemoteOnly(); got != stage.remoteOnly {
			t.Errorf("stage %d: got RemoteOnly %t, want %t", i, got, stage.remoteOnly)
		}
		if err := validate(t, svc, demo); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
			t.Errorf("stage %d: got %v for a token of the built-in key, want %v", i, err, jwt.ErrTokenSignatureInvalid)
		}
		if err := validate(t, alone, demo); err != nil {
			t.Errorf("stage %d: got %v for a token of the built-in key without remote keys", i, err)
		}
		if err := validate(t, svc, remote); err != nil {
			t.Errorf("stage %d: got %v for a remote token", i, err)
		}
		if err := validate(t, svc, other); (err == nil) != stage.other {
			t.Errorf("stage %d: got %v for a token of the other key", i, err)
		}
	}
}

func TestRemoteKeysOwnFirst(t *testing.T) {
	srv := newJWKSServer(t)
	srv.respond(http.StatusInternalServerError, nil)
	c := newRemoteClock()
	r, _ := remoteKeys(t, srv.URL, c)
	k, _ := pemKey(t, sec1(t, ecKey(t, elliptic.P256())), &clock{t: time.Now()})
	svc := NewService(k, WithRemoteKeys(r))

	c.advance(kidRefreshInterval)
	if err := validate(t, svc, sign(t, k)); err != nil {
		t.Errorf("got %v for a token of the own key", err)
	}
	if got := srv.count(); got != 1 {
		t.Errorf("got %d fetches, want none for a token of the own key", got-1)
	}
}

func TestRemoteKeysClaims(t *testing.T) {
	ec := ecKey(t, elliptic.P256())
	srv := newJWKSServer(t, publicJWK(t, ec, "ec"))
	r, _ := remoteKeys(t, srv.URL, newRemoteClock())
	svc := NewService(static(t, firstKey), WithRemoteKeys(r), WithIssuer("https://issuer.test"))

	const margin = 3 * time.Second
	now := time.Now()
	in := func(d time.Duration) int64 { return now.Add(d).Unix() }
	tests := []struct {
		name   string
		claims jwt.MapClaims
		want   error
	}{
		{name: "valid", claims: jwt.MapClaims{"iss": "https://issuer.test", "exp": in(time.Minute), "sub": "alice"}},
		{name: "another issuer", claims: jwt.MapClaims{"iss": "podinfo", "exp": in(time.Minute)}, want: jwt.ErrTokenInvalidIssuer},
		{name: "no issuer", claims: jwt.MapClaims{"exp": in(time.Minute)}, want: jwt.ErrTokenRequiredClaimMissing},
		{name: "no expiry", claims: jwt.MapClaims{"iss": "https://issuer.test"}, want: jwt.ErrTokenRequiredClaimMissing},
		{name: "expired", claims: jwt.MapClaims{"iss": "https://issuer.test", "exp": in(-time.Minute)}, want: jwt.ErrTokenExpired},
		{name: "expired within the leeway", claims: jwt.MapClaims{"iss": "https://issuer.test", "exp": in(-leeway + margin)}},
		{name: "issued in the future", claims: jwt.MapClaims{"iss": "https://issuer.test", "exp": in(time.Hour), "iat": in(time.Minute)}, want: jwt.ErrTokenUsedBeforeIssued},
		{name: "issued within the leeway", claims: jwt.MapClaims{"iss": "https://issuer.test", "exp": in(time.Hour), "iat": in(leeway - margin)}},
		{name: "not valid yet", claims: jwt.MapClaims{"iss": "https://issuer.test", "exp": in(time.Hour), "nbf": in(time.Minute)}, want: jwt.ErrTokenNotValidYet},
		{name: "expiry out of range", claims: jwt.MapClaims{"iss": "https://issuer.test", "exp": 1000000000000}, want: errDateRange},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			token := jwt.NewWithClaims(jwt.SigningMethodES256, tt.claims)
			token.Header["kid"] = "ec"
			signed, err := token.SignedString(ec)
			if err != nil {
				t.Fatal(err)
			}
			claims, err := svc.Validate(t.Context(), signed)
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if tt.want == nil && tt.claims["sub"] != nil && claims.Subject != "alice" {
				t.Errorf("got subject %q, want alice", claims.Subject)
			}
		})
	}
}

func TestRemoteKeysUnsupported(t *testing.T) {
	ec, private, p384 := ecKey(t, elliptic.P256()), ecKey(t, elliptic.P256()), ecKey(t, elliptic.P384())
	small, err := rsa.GenerateKey(rand.Reader, 1024) //nolint:gosec // a key that must be skipped
	if err != nil {
		t.Fatal(err)
	}
	edit := func(jwk JWK, change func(*JWK)) JWK {
		change(&jwk)
		return jwk
	}
	secret := base64.RawURLEncoding.EncodeToString([]byte(secondKey))
	scalar, err := private.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	longKid := strings.Repeat("k", maxKidLength+1)
	// raw returns the JWK of the EC key with a member set to a JSON value.
	raw := func(kid, name, value string) json.RawMessage {
		jwk := publicJWK(t, ec, kid)
		return json.RawMessage(fmt.Sprintf(`{"kty":"EC","crv":"P-256","kid":%q,"x":%q,"y":%q,%q:%s}`, kid, jwk.X, jwk.Y, name, value))
	}

	keys := []any{
		raw("empty-use", "use", `""`),
		raw("null-use", "use", `null`),
		raw("number-use", "use", `1`),
		raw("empty-alg", "alg", `""`),
		raw("null-alg", "alg", `null`),
		raw("null-ops", "key_ops", `null`),
		raw("null-in-ops", "key_ops", `[null]`),
		raw("number-in-ops", "key_ops", `["verify",1]`),
		raw("null-kty", "kty", `null`),
		raw("null-crv", "crv", `null`),
		raw("null-x", "x", `null`),
		json.RawMessage(`{"kty":"EC","crv":"P-256","kid":null,"x":"` + publicJWK(t, ec, "").X + `","y":"` + publicJWK(t, ec, "").Y + `"}`),
		json.RawMessage(`null`),
		map[string]any{"kty": "oct", "kid": "oct", "alg": "HS256", "k": secret},
		map[string]any{"kty": "oct", "kid": "oct-as-rsa", "alg": "RS256", "k": secret, "n": secret, "e": "AQAB"},
		edit(publicJWK(t, p384, "p384"), func(j *JWK) { j.Crv = "P-384" }),
		publicJWK(t, p384, "p384-as-p256"),
		publicJWK(t, small, "rsa-1024"),
		edit(publicJWK(t, ec, "enc"), func(j *JWK) { j.Use = "enc" }),
		edit(publicJWK(t, ec, "es384"), func(j *JWK) { j.Alg = "ES384" }),
		edit(publicJWK(t, testRSAKey(), "rs512"), func(j *JWK) { j.Alg = "RS512" }),
		edit(publicJWK(t, testRSAKey(), "rsa-as-es256"), func(j *JWK) { j.Alg = "ES256" }),
		edit(publicJWK(t, testRSAKey(), "even-exponent"), func(j *JWK) { j.E = "Ag" }),
		edit(publicJWK(t, ec, "off-curve"), func(j *JWK) { j.Y = j.X }),
		edit(publicJWK(t, ec, "padded"), func(j *JWK) { j.X += "=" }),
		map[string]any{"kty": "OKP", "crv": "Ed25519", "kid": "okp", "x": secret},
		map[string]any{"kty": "EC", "crv": "P-256", "kid": 7},
		"not an object",
		members(t, publicJWK(t, ec, "sign-only"), map[string]any{"key_ops": []string{"sign"}}),
		members(t, publicJWK(t, ec, "no-ops"), map[string]any{"key_ops": []string{}}),
		members(t, publicJWK(t, ec, "ops-not-an-array"), map[string]any{"key_ops": "verify"}),
		members(t, edit(publicJWK(t, ec, "use-twice"), func(j *JWK) { j.Use = "enc" }), map[string]any{"USE": "sig"}),
		members(t, publicJWK(t, ec, "upper-case"), map[string]any{"KTY": "EC", "kty": "oct"}),
		publicJWK(t, ec, longKid),
		members(t, publicJWK(t, private, "private"), map[string]any{"d": base64.RawURLEncoding.EncodeToString(scalar)}),
		map[string]any{"kty": "RSA", "kid": "bare", "n": publicJWK(t, testRSAKey(), "").N, "e": "AQAB"},
		members(t, publicJWK(t, ec, "ops"), map[string]any{"key_ops": []string{"sign", "verify"}, "KEY_OPS": []string{"sign"}}),
		publicJWK(t, ec, "ec"),
	}
	srv := newJWKSServer(t, keys...)
	r, logs := remoteKeys(t, srv.URL, newRemoteClock())
	svc := NewService(static(t, firstKey), WithRemoteKeys(r))

	kept := []string{"private", "bare", "ops", "ec"}
	if got := remoteKids(r); !slices.Equal(got, kept) {
		t.Errorf("got the keys %v, want %v", got, kept)
	}
	skipped := logs.FilterMessage("skipping a key of the remote JWKS")
	if got, want := skipped.Len(), len(keys)-len(kept); got != want {
		t.Errorf("got %d skipped keys in the logs, want %d", got, want)
	}
	if got := skipped.FilterLevelExact(zap.DebugLevel).Len(); got != skipped.Len() {
		t.Errorf("got %d skipped keys logged at debug, want %d", got, skipped.Len())
	}
	if got := logs.FilterLevelExact(zap.WarnLevel).Len(); got != 0 {
		t.Errorf("got %d warnings for a set with unsupported keys, want none", got)
	}
	for _, entry := range logs.All() {
		if line := fmt.Sprint(entry.Message, entry.ContextMap()); strings.Contains(line, longKid) {
			t.Errorf("the log has a kid of %d bytes", len(longKid))
		}
	}

	accepted := []struct {
		method jwt.SigningMethod
		key    any
		kid    string
	}{
		{jwt.SigningMethodES256, private, "private"},
		{jwt.SigningMethodRS256, testRSAKey(), "bare"},
		{jwt.SigningMethodES256, ec, "ops"},
		{jwt.SigningMethodES256, ec, "ec"},
	}
	for _, tt := range accepted {
		if err := validate(t, svc, forge(t, tt.method, tt.key, tt.kid)); err != nil {
			t.Errorf("got %v for a token of the key %s", err, tt.kid)
		}
	}
	rejected := []struct {
		method jwt.SigningMethod
		key    any
		kid    string
	}{
		{jwt.SigningMethodHS256, []byte(secondKey), "oct"},
		{jwt.SigningMethodHS256, []byte(secondKey), ""},
		{jwt.SigningMethodES384, p384, "p384"},
		{jwt.SigningMethodRS256, small, "rsa-1024"},
		{jwt.SigningMethodES256, ec, "enc"},
		{jwt.SigningMethodES256, ec, "es384"},
		{jwt.SigningMethodRS256, testRSAKey(), "rs512"},
		{jwt.SigningMethodES256, ec, "sign-only"},
		{jwt.SigningMethodES256, ec, "no-ops"},
		{jwt.SigningMethodES256, ec, "use-twice"},
		{jwt.SigningMethodES256, ec, "upper-case"},
		{jwt.SigningMethodES256, ec, longKid},
	}
	for _, tt := range rejected {
		if err := validate(t, svc, forge(t, tt.method, tt.key, tt.kid)); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
			t.Errorf("got %v for a token of the key %.20s, want %v", err, tt.kid, jwt.ErrTokenSignatureInvalid)
		}
	}
}

func TestRemoteKeysMemberCase(t *testing.T) {
	ec := ecKey(t, elliptic.P256())
	good, err := json.Marshal(publicJWK(t, ec, "ec"))
	if err != nil {
		t.Fatal(err)
	}
	token := forge(t, jwt.SigningMethodES256, ec, "ec")

	srv := newJWKSServer(t)
	srv.respond(http.StatusOK, fmt.Appendf(nil, `{"keys":[%s],"KEYS":[],"Keys":[]}`, good))
	r, _ := remoteKeys(t, srv.URL, newRemoteClock())
	if err := validate(t, NewService(static(t, firstKey), WithRemoteKeys(r)), token); err != nil {
		t.Errorf("got %v for the key of a set followed by KEYS", err)
	}

	srv = newJWKSServer(t)
	srv.respond(http.StatusOK, fmt.Appendf(nil, `{"KEYS":[%s]}`, good))
	r, logs := remoteKeys(t, srv.URL, newRemoteClock())
	if err := validate(t, NewService(static(t, firstKey), WithRemoteKeys(r)), token); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v for the key of a set named KEYS, want %v", err, jwt.ErrTokenSignatureInvalid)
	}
	if got := logs.FilterMessage("fetching the remote JWKS failed, keeping the current keys").Len(); got != 1 {
		t.Errorf("got %d warnings for a set named KEYS, want 1", got)
	}
}

func TestRemoteKeysUnknownKid(t *testing.T) {
	first, second, third := ecKey(t, elliptic.P256()), ecKey(t, elliptic.P256()), ecKey(t, elliptic.P256())
	srv := newJWKSServer(t, publicJWK(t, first, "first"))
	c := newRemoteClock()
	r, logs := remoteKeys(t, srv.URL, c)
	svc := NewService(static(t, firstKey), WithRemoteKeys(r))
	es256 := jwt.SigningMethodES256

	srv.serve(t, publicJWK(t, first, "first"), publicJWK(t, second, "second"))
	c.advance(kidRefreshInterval - time.Second)
	if err := validate(t, svc, forge(t, es256, second, "second")); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v for an unknown kid right after a fetch, want %v", err, jwt.ErrTokenSignatureInvalid)
	}
	if got := srv.count(); got != 1 {
		t.Fatalf("got %d fetches, want 1: the unknown kid came too soon after the first", got)
	}

	c.advance(time.Second)
	if err := validate(t, svc, forge(t, es256, second, "")); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v for an unknown key without a kid, want %v", err, jwt.ErrTokenSignatureInvalid)
	}
	if err := validate(t, svc, forge(t, jwt.SigningMethodHS256, []byte(secondKey), "second")); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v for an HMAC token with an unknown kid, want %v", err, jwt.ErrTokenSignatureInvalid)
	}
	if got := srv.count(); got != 1 {
		t.Fatalf("got %d fetches, want 1: only an asymmetric token with a kid starts one", got)
	}
	if err := validate(t, svc, forge(t, es256, second, "second")); err != nil {
		t.Errorf("got %v for the key added to the set", err)
	}
	if got := srv.count(); got != 2 {
		t.Fatalf("got %d fetches, want 2", got)
	}

	for range 3 {
		if err := validate(t, svc, forge(t, es256, third, "third")); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
			t.Errorf("got %v for a kid that is not in the set, want %v", err, jwt.ErrTokenSignatureInvalid)
		}
	}
	if got := srv.count(); got != 2 {
		t.Errorf("got %d fetches, want 2: unknown kids start one fetch in %s", got, kidRefreshInterval)
	}
	c.advance(kidRefreshInterval)
	for range 3 {
		if err := validate(t, svc, forge(t, es256, third, "third")); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
			t.Errorf("got %v for a kid that is not in the set, want %v", err, jwt.ErrTokenSignatureInvalid)
		}
	}
	if got := srv.count(); got != 3 {
		t.Errorf("got %d fetches, want 3", got)
	}

	c.advance(kidRefreshInterval)
	if err := validate(t, svc, forge(t, jwt.SigningMethodRS256, testRSAKey(), "first")); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v for an RSA token under the kid of an EC key, want %v", err, jwt.ErrTokenSignatureInvalid)
	}
	if got := srv.count(); got != 3 {
		t.Errorf("got %d fetches, want 3: the kid is in the set", got)
	}

	loaded := make([]string, 0, 2)
	for _, entry := range logs.FilterMessage("loaded the remote JWKS").All() {
		fields := entry.ContextMap()
		if fields["url"] != srv.URL || entry.Level != zap.InfoLevel {
			t.Errorf("got the log entry %v at %s", fields, entry.Level)
		}
		loaded = append(loaded, fmt.Sprint(fields["kids"]))
	}
	if want := []string{"[first]", "[first second]"}; !slices.Equal(loaded, want) {
		t.Errorf("got the logged sets %v, want %v", loaded, want)
	}
	x := publicJWK(t, first, "").X
	for _, entry := range logs.All() {
		if line := fmt.Sprint(entry.Message, entry.ContextMap()); strings.Contains(line, x) {
			t.Errorf("the log has key material: %s", line)
		}
	}
}

func TestRemoteKeysRotation(t *testing.T) {
	first, second := ecKey(t, elliptic.P256()), ecKey(t, elliptic.P256())
	srv := newJWKSServer(t, publicJWK(t, first, "first"))
	r, _ := unstarted(t, srv.URL, newRemoteClock())
	ticks := make(chan time.Time)
	start(t, r, ticks)
	fetched(t, r)
	svc := NewService(static(t, firstKey), WithRemoteKeys(r))
	valid := func(key *ecdsa.PrivateKey) bool {
		return validate(t, svc, forge(t, jwt.SigningMethodES256, key, "")) == nil
	}

	if !valid(first) || valid(second) {
		t.Error("the first set is not the one that validates")
	}
	srv.serve(t, publicJWK(t, second, "second"))
	if !valid(first) || valid(second) {
		t.Error("the set changed before the refresh")
	}
	tick(t, srv, r, ticks)
	if valid(first) || !valid(second) {
		t.Error("the refresh did not replace the set")
	}
	if got := srv.count(); got != 2 {
		t.Errorf("got %d fetches, want 2", got)
	}
}

func TestRemoteKeysUnknownKidAfterRefresh(t *testing.T) {
	ec := ecKey(t, elliptic.P256())
	srv := newJWKSServer(t, publicJWK(t, ec, "ec"))
	c := newRemoteClock()
	r, _ := unstarted(t, srv.URL, c)
	ticks := make(chan time.Time)
	start(t, r, ticks)
	fetched(t, r)
	svc := NewService(static(t, firstKey), WithRemoteKeys(r))
	unknown := forge(t, jwt.SigningMethodES256, ec, "unknown")

	c.advance(kidRefreshInterval)
	tick(t, srv, r, ticks)
	rejectedAtOnce(t, svc, unknown)
	c.advance(kidRefreshInterval - time.Second)
	rejectedAtOnce(t, svc, unknown)
	if got := srv.count(); got != 2 {
		t.Fatalf("got %d fetches, want 2: the unknown kid came too soon after the refresh", got)
	}

	c.advance(time.Second)
	rejectedAtOnce(t, svc, unknown)
	if got := srv.count(); got != 3 {
		t.Errorf("got %d fetches, want 3", got)
	}
}

func TestRemoteKeysFailedFetch(t *testing.T) {
	ec, other := ecKey(t, elliptic.P256()), ecKey(t, elliptic.P256())
	good := publicJWK(t, ec, "ec")
	many := make([]any, jwksMaxKeys+1)
	for i := range many {
		many[i] = good
	}
	tooMany, err := json.Marshal(map[string]any{"keys": many})
	if err != nil {
		t.Fatal(err)
	}
	oversized := append(bytes.Repeat([]byte(" "), jwksMaxSize), `{"keys":[]}`...)

	tests := []struct {
		name   string
		status int
		body   []byte
		want   string
	}{
		{name: "server error", status: http.StatusInternalServerError, want: "the response status is 500"},
		{name: "not found", status: http.StatusNotFound, body: []byte(`{"keys":[]}`), want: "the response status is 404"},
		{name: "not JSON", status: http.StatusOK, body: []byte("<html>"), want: "decoding the key set failed"},
		{name: "truncated", status: http.StatusOK, body: []byte(`{"keys":[{"kty":"EC"`), want: "decoding the key set failed"},
		{name: "keys not an array", status: http.StatusOK, body: []byte(`{"keys":{}}`), want: "decoding the key set failed"},
		{name: "an array", status: http.StatusOK, body: []byte(`[]`), want: "decoding the key set failed"},
		{name: "no keys", status: http.StatusOK, body: []byte(`{}`), want: "the response has no keys array"},
		{name: "null keys", status: http.StatusOK, body: []byte(`{"keys":null}`), want: "the response has no keys array"},
		{name: "empty", status: http.StatusOK, want: "decoding the key set failed"},
		{name: "too many keys", status: http.StatusOK, body: tooMany, want: "the key set has 101 keys, the maximum is 100"},
		{name: "oversized", status: http.StatusOK, body: oversized, want: "the response is larger than 1048576 bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newJWKSServer(t, good)
			c := newRemoteClock()
			r, logs := remoteKeys(t, srv.URL, c)
			svc := NewService(static(t, firstKey), WithRemoteKeys(r))

			srv.respond(tt.status, tt.body)
			c.advance(kidRefreshInterval)
			if err := validate(t, svc, forge(t, jwt.SigningMethodES256, other, "other")); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
				t.Errorf("got %v for a kid that is not in the set, want %v", err, jwt.ErrTokenSignatureInvalid)
			}
			if got := srv.count(); got != 2 {
				t.Fatalf("got %d fetches, want 2", got)
			}
			if err := validate(t, svc, forge(t, jwt.SigningMethodES256, ec, "ec")); err != nil {
				t.Errorf("got %v for a key of the last good set", err)
			}

			warnings := logs.FilterLevelExact(zap.WarnLevel).All()
			if len(warnings) != 1 || warnings[0].Message != "fetching the remote JWKS failed, keeping the current keys" {
				t.Fatalf("got the warnings %v, want one for the failed fetch", warnings)
			}
			if got := fmt.Sprint(warnings[0].ContextMap()["error"]); !strings.Contains(got, tt.want) {
				t.Errorf("got the error %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRemoteKeysRedirect(t *testing.T) {
	ec := ecKey(t, elliptic.P256())
	target := newJWKSServer(t, publicJWK(t, ec, "ec"))
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		redirect := httptest.NewServer(http.RedirectHandler(target.URL, status))
		t.Cleanup(redirect.Close)
		r, logs := remoteKeys(t, redirect.URL, newRemoteClock())

		warnings := logs.FilterMessage("fetching the remote JWKS failed, keeping the current keys").All()
		if want := fmt.Sprintf("the response status is %d", status); len(warnings) != 1 || warnings[0].ContextMap()["error"] != want {
			t.Errorf("got the warnings %v, want one with the error %q", warnings, want)
		}
		if err := validate(t, NewService(static(t, firstKey), WithRemoteKeys(r)), forge(t, jwt.SigningMethodES256, ec, "")); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
			t.Errorf("got %v for a key behind a redirect, want %v", err, jwt.ErrTokenSignatureInvalid)
		}
	}
	if got := target.count(); got != 0 {
		t.Errorf("got %d requests to the target of the redirects, want none", got)
	}
}

func TestRemoteKeysEmptySet(t *testing.T) {
	ec := ecKey(t, elliptic.P256())
	srv := newJWKSServer(t, publicJWK(t, ec, "ec"))
	c := newRemoteClock()
	r, logs := remoteKeys(t, srv.URL, c)
	svc := NewService(static(t, firstKey), WithRemoteKeys(r))

	srv.serve(t)
	c.advance(kidRefreshInterval)
	if err := validate(t, svc, forge(t, jwt.SigningMethodES256, ec, "other")); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v, want %v", err, jwt.ErrTokenSignatureInvalid)
	}
	if err := validate(t, svc, forge(t, jwt.SigningMethodES256, ec, "")); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v for a key removed from the set, want %v", err, jwt.ErrTokenSignatureInvalid)
	}
	if got := logs.FilterMessage("loaded the remote JWKS").Len(); got != 2 {
		t.Errorf("got %d logged sets, want 2", got)
	}
}

func TestRemoteKeysServerDownAtStartup(t *testing.T) {
	ec := ecKey(t, elliptic.P256())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	c := newRemoteClock()
	r, logs := remoteKeys(t, "http://"+addr+"/jwks.json", c)
	svc := NewService(static(t, firstKey), WithRemoteKeys(r))
	token := forge(t, jwt.SigningMethodES256, ec, "ec")
	rejectedAtOnce(t, svc, token)
	if err := validate(t, svc, sign(t, static(t, firstKey))); err != nil {
		t.Errorf("got %v for a token of the own key", err)
	}
	if got := logs.FilterMessage("fetching the remote JWKS failed, keeping the current keys").Len(); got != 1 {
		t.Errorf("got %d warnings, want 1", got)
	}

	listener, err = net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("the port of the test was taken: %v", err)
	}
	srv := &jwksServer{}
	srv.serve(t, publicJWK(t, ec, "ec"))
	srv.hold()
	srv.Server = httptest.NewUnstartedServer(srv)
	if err := srv.Listener.Close(); err != nil {
		t.Fatal(err)
	}
	srv.Listener = listener
	srv.Start()
	t.Cleanup(srv.Close)

	// The token that starts the fetch after a failed one is rejected while
	// the server still holds its answer.
	c.advance(kidRefreshInterval)
	rejectedAtOnce(t, svc, token)
	eventually(t, "the fetch did not start", func() bool { return srv.count() == 1 })
	srv.release()
	fetched(t, r)
	if err := validate(t, svc, token); err != nil {
		t.Errorf("got %v once the server is up", err)
	}
}

func TestRemoteKeysRetryUntilLoaded(t *testing.T) {
	ec := ecKey(t, elliptic.P256())
	srv := newJWKSServer(t)
	srv.respond(http.StatusServiceUnavailable, nil)
	c := newRemoteClock()
	r, logs := unstarted(t, srv.URL, c)
	retries := make(chan time.Time)
	var mu sync.Mutex
	var armed []time.Duration
	r.after = func(d time.Duration) <-chan time.Time {
		mu.Lock()
		defer mu.Unlock()
		armed = append(armed, d)
		return retries
	}
	timers := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(armed)
	}
	ticks := make(chan time.Time)
	start(t, r, ticks)
	fetched(t, r)
	svc := NewService(static(t, firstKey), WithRemoteKeys(r))
	token := forge(t, jwt.SigningMethodES256, ec, "ec")

	// A token with an unknown kid adds no fetch between two retries.
	eventually(t, "the retry was not armed", func() bool { return timers() == 1 })
	c.advance(kidRefreshInterval - time.Second)
	rejectedAtOnce(t, svc, token)
	if got := srv.count(); got != 1 {
		t.Fatalf("got %d fetches, want 1", got)
	}

	tick(t, srv, r, retries)
	eventually(t, "the retry was not armed again", func() bool { return timers() == 2 })
	srv.serve(t, publicJWK(t, ec, "ec"))
	tick(t, srv, r, retries)
	if err := validate(t, svc, token); err != nil {
		t.Errorf("got %v after the retry that loaded the set, with no request before it", err)
	}
	if got := logs.FilterMessage("fetching the remote JWKS failed, keeping the current keys").Len(); got != 2 {
		t.Errorf("got %d warnings, want one for each failed fetch", got)
	}
	if got := logs.FilterMessage("loaded the remote JWKS").Len(); got != 1 {
		t.Errorf("got %d loaded sets in the logs, want 1", got)
	}

	// Once the set has loaded, a failed refresh is not retried.
	srv.respond(http.StatusServiceUnavailable, nil)
	tick(t, srv, r, ticks)
	tick(t, srv, r, ticks)
	select {
	case retries <- time.Time{}:
		t.Error("the refresher took a retry after the set had loaded")
	default:
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []time.Duration{kidRefreshInterval, kidRefreshInterval}; !slices.Equal(armed, want) {
		t.Errorf("got the retries %v, want %v", armed, want)
	}
	if got := srv.count(); got != 5 {
		t.Errorf("got %d fetches, want 5", got)
	}
}

func TestRemoteKeysCloseDuringRetry(t *testing.T) {
	srv := newJWKSServer(t)
	srv.respond(http.StatusServiceUnavailable, nil)
	r, _ := unstarted(t, srv.URL, newRemoteClock())
	retries := make(chan time.Time)
	r.after = func(time.Duration) <-chan time.Time { return retries }
	r.start(nil, func() {})
	fetched(t, r)
	tick(t, srv, r, retries)

	r.Close()
	select {
	case retries <- time.Time{}:
		t.Error("the refresher took a retry after Close")
	default:
	}
	if got := srv.count(); got != 2 {
		t.Errorf("got %d fetches, want 2", got)
	}
}

func TestRemoteKeysHungServer(t *testing.T) {
	ec := ecKey(t, elliptic.P256())
	srv := newJWKSServer(t)
	srv.respond(http.StatusGatewayTimeout, nil)
	srv.hold()
	c := newRemoteClock()
	r, _ := unstarted(t, srv.URL, c)
	r.wait = time.Minute
	start(t, r, nil)
	svc := NewService(static(t, firstKey), WithRemoteKeys(r))
	token := forge(t, jwt.SigningMethodES256, ec, "ec")
	requests := func(want int) {
		t.Helper()
		eventually(t, fmt.Sprintf("the server did not get %d requests", want), func() bool { return srv.count() >= want })
		if got := srv.count(); got != want {
			t.Fatalf("got %d fetches, want %d", got, want)
		}
	}

	// The interval is counted from the end of the fetch, however long it took.
	requests(1)
	c.advance(kidRefreshInterval)
	srv.release()
	fetched(t, r)
	rejectedAtOnce(t, svc, token)
	c.advance(kidRefreshInterval - time.Second)
	rejectedAtOnce(t, svc, token)
	requests(1)

	// The fetch after a failed one is started, and nobody waits for it.
	c.advance(time.Second)
	for range 3 {
		rejectedAtOnce(t, svc, token)
	}
	requests(2)
	c.advance(kidRefreshInterval)
	srv.release()
	fetched(t, r)
	rejectedAtOnce(t, svc, token)
	requests(2)

	c.advance(kidRefreshInterval)
	srv.serve(t, publicJWK(t, ec, "ec"))
	rejectedAtOnce(t, svc, token)
	requests(3)
	srv.release()
	fetched(t, r)
	if err := validate(t, svc, token); err != nil {
		t.Errorf("got %v once the server answers", err)
	}
}

func TestRemoteKeysWait(t *testing.T) {
	ec := ecKey(t, elliptic.P256())
	srv := newJWKSServer(t, publicJWK(t, ec, "ec"))
	srv.hold()
	r, _ := unstarted(t, srv.URL, newRemoteClock())
	r.wait = time.Minute
	start(t, r, nil)
	svc := NewService(static(t, firstKey), WithRemoteKeys(r))
	token := forge(t, jwt.SigningMethodES256, ec, "ec")
	eventually(t, "the first fetch did not start", func() bool { return srv.count() == 1 })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := svc.Validate(ctx, token); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v with a context that ended during the fetch, want %v", err, jwt.ErrTokenSignatureInvalid)
	}

	result := make(chan error, 1)
	go func() {
		_, err := svc.Validate(context.Background(), token)
		result <- err
	}()
	select {
	case err := <-result:
		t.Fatalf("got %v before the fetch ended, want the validation to wait for it", err)
	case <-time.After(100 * time.Millisecond):
	}
	srv.release()
	if err := <-result; err != nil {
		t.Errorf("got %v for a token that waited for the first fetch", err)
	}
}

func TestRemoteKeysWaitExpires(t *testing.T) {
	const wait = 50 * time.Millisecond
	ec := ecKey(t, elliptic.P256())
	srv := newJWKSServer(t, publicJWK(t, ec, "ec"))
	srv.hold()
	r, _ := unstarted(t, srv.URL, newRemoteClock())
	r.wait = wait
	start(t, r, nil)
	svc := NewService(static(t, firstKey), WithRemoteKeys(r))

	began := time.Now()
	if err := validate(t, svc, forge(t, jwt.SigningMethodES256, ec, "ec")); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v for a fetch that outlasts the wait, want %v", err, jwt.ErrTokenSignatureInvalid)
	}
	if waited := time.Since(began); waited < wait {
		t.Errorf("the validation waited %s, want %s", waited, wait)
	}
	r.mu.Lock()
	running := r.fetching != nil
	r.mu.Unlock()
	if !running {
		t.Error("the fetch ended with the wait")
	}
	if kidRefreshWait != 3*time.Second {
		t.Errorf("got a wait of %s outside the tests, want 3s", kidRefreshWait)
	}
}

func TestRemoteKeysClose(t *testing.T) {
	goroutines := runtime.NumGoroutine()
	ec := ecKey(t, elliptic.P256())
	srv := newJWKSServer(t, publicJWK(t, ec, "ec"))
	c := newRemoteClock()
	r, logs := unstarted(t, srv.URL, c)
	ticks := make(chan time.Time)
	released := false
	r.start(ticks, func() { released = true })
	fetched(t, r)
	svc := NewService(static(t, firstKey), WithRemoteKeys(r))
	tick(t, srv, r, ticks)
	tick(t, srv, r, ticks)

	r.Close()
	r.Close()
	if !released {
		t.Error("Close did not release the ticker")
	}
	select {
	case ticks <- time.Time{}:
		t.Error("the refresher took a tick after Close")
	default:
	}
	c.advance(kidRefreshInterval)
	rejectedAtOnce(t, svc, forge(t, jwt.SigningMethodES256, ec, "unknown"))
	if err := validate(t, svc, forge(t, jwt.SigningMethodES256, ec, "ec")); err != nil {
		t.Errorf("got %v for a key fetched before Close", err)
	}
	if got := srv.count(); got != 3 {
		t.Errorf("got %d fetches, want 3", got)
	}
	if got := logs.FilterLevelExact(zap.WarnLevel).Len(); got != 0 {
		t.Errorf("got %d warnings, want none", got)
	}

	srv.Close()
	eventually(t, "goroutines were left running after Close", func() bool { return runtime.NumGoroutine() <= goroutines })
}

func TestRemoteKeysCloseDuringFetch(t *testing.T) {
	srv := newJWKSServer(t)
	srv.hold()
	core, logs := observer.New(zap.DebugLevel)
	r, err := NewRemoteKeys(srv.URL, MinJWKSRefresh, zap.New(core))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the first fetch did not start", func() bool { return srv.count() == 1 })

	r.Close()
	if got := logs.Len(); got != 0 {
		t.Errorf("got the log entries %v for a fetch that Close stopped, want none", logs.All())
	}
	svc := NewService(static(t, firstKey), WithRemoteKeys(r))
	rejectedAtOnce(t, svc, forge(t, jwt.SigningMethodES256, ecKey(t, elliptic.P256()), "ec"))
}

func TestNewRemoteKeys(t *testing.T) {
	const good = "http://issuer.test/jwks.json"
	tests := []struct {
		url     string
		refresh time.Duration
		want    string
	}{
		{url: "", refresh: time.Hour, want: "the JWKS URL is not an http or https URL with a host"},
		{url: "podinfo:9898", refresh: time.Hour, want: "the JWKS URL is not an http or https URL with a host"},
		{url: "/jwks.json", refresh: time.Hour, want: "the JWKS URL is not an http or https URL with a host"},
		{url: "file:///etc/jwks.json", refresh: time.Hour, want: "the JWKS URL is not an http or https URL with a host"},
		{url: "http://", refresh: time.Hour, want: "the JWKS URL is not an http or https URL with a host"},
		{url: "http://:9898/jwks.json", refresh: time.Hour, want: "the JWKS URL is not an http or https URL with a host"},
		{url: "https://user:hunter2@:443/jwks.json", refresh: time.Hour, want: "the JWKS URL is not an http or https URL with a host"},
		{url: "https:///jwks.json?api_key=sekrit", refresh: time.Hour, want: "the JWKS URL is not an http or https URL with a host"},
		{url: "ftp://user:hunter2@podinfo/?api_key=sekrit", refresh: time.Hour, want: "the JWKS URL is not an http or https URL with a host"},
		{url: "http://user:hunter2@podinfo:port/?api_key=sekrit", refresh: time.Hour, want: "the JWKS URL cannot be parsed"},
		{url: good, refresh: MinJWKSRefresh - time.Nanosecond, want: "the JWKS refresh interval 9.999999999s is shorter than 10s"},
		{url: good, refresh: 0, want: "the JWKS refresh interval 0s is shorter than 10s"},
		{url: good, refresh: -time.Hour, want: "the JWKS refresh interval -1h0m0s is shorter than 10s"},
	}
	for _, tt := range tests {
		r, err := NewRemoteKeys(tt.url, tt.refresh, zap.NewNop())
		if err == nil {
			r.Close()
			t.Errorf("got no error for the URL %q and the refresh %s", tt.url, tt.refresh)
			continue
		}
		if err.Error() != tt.want {
			t.Errorf("got the error %q for the URL %q and the refresh %s, want %q", err, tt.url, tt.refresh, tt.want)
		}
	}
}

func TestRemoteKeysURLSecrets(t *testing.T) {
	down, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := down.Close(); err != nil {
		t.Fatal(err)
	}
	failing := newJWKSServer(t)
	failing.respond(http.StatusInternalServerError, nil)
	working := newJWKSServer(t, publicJWK(t, ecKey(t, elliptic.P256()), "ec"), map[string]any{"kty": "oct"})
	redirect := httptest.NewServer(http.RedirectHandler(working.URL+"/?api_key=sekrit", http.StatusFound))
	t.Cleanup(redirect.Close)

	for name, host := range map[string]string{
		"refused":  down.Addr().String(),
		"failing":  strings.TrimPrefix(failing.URL, "http://"),
		"working":  strings.TrimPrefix(working.URL, "http://"),
		"redirect": strings.TrimPrefix(redirect.URL, "http://"),
	} {
		t.Run(name, func(t *testing.T) {
			_, logs := remoteKeys(t, "http://user:hunter2@"+host+"/jwks.json?api_key=sekrit#sekrit", newRemoteClock())
			if logs.Len() == 0 {
				t.Fatal("got no log entry")
			}
			for _, entry := range logs.All() {
				fields := entry.ContextMap()
				if want := "http://" + host + "/jwks.json"; fields["url"] != want {
					t.Errorf("got the url %q in the log, want %q", fields["url"], want)
				}
				if line := fmt.Sprint(entry.Message, fields); strings.Contains(line, "hunter2") || strings.Contains(line, "sekrit") || strings.Contains(line, "user") {
					t.Errorf("the log has the credentials of the URL: %s", line)
				}
			}
		})
	}
	if failing.query != "api_key=sekrit" {
		t.Errorf("got the query %q in the request, want the one of the URL", failing.query)
	}
}

func TestRemoteKeysMalformedRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Location", "http://%zz/moved?"+req.URL.RawQuery)
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	_, logs := remoteKeys(t, srv.URL+"/jwks.json?api_key=sekrit", newRemoteClock())

	entries := logs.All()
	if len(entries) != 1 || entries[0].Message != "fetching the remote JWKS failed, keeping the current keys" {
		t.Fatalf("got the log entries %v, want one warning", entries)
	}
	fields := entries[0].ContextMap()
	if line := fmt.Sprint(fields); strings.Contains(line, "sekrit") || strings.Contains(line, "moved") {
		t.Errorf("the warning has the Location header: %s", line)
	}
	if want := "the request failed"; fields["error"] != want {
		t.Errorf("got the error %q, want %q", fields["error"], want)
	}
}

func TestRequestFailure(t *testing.T) {
	const secret = "http://issuer.test/jwks.json?api_key=sekrit"
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	tests := []struct {
		err  error
		want string
	}{
		{err: &url.Error{Op: "Get", URL: secret, Err: refused}, want: "dial tcp: connection refused"},
		{err: &url.Error{Op: "Get", URL: secret, Err: context.DeadlineExceeded}, want: "the request timed out"},
		{err: &url.Error{Op: "Get", URL: secret, Err: fmt.Errorf("failed to parse Location header %q", secret)}, want: "the request failed"},
		{err: &url.Error{Op: "Get", URL: secret, Err: &tls.CertificateVerificationError{Err: errors.New("x509: certificate signed by unknown authority")}}, want: "the server certificate is not valid: x509: certificate signed by unknown authority"},
		{err: errors.New(secret), want: "the request failed"},
	}
	for _, tt := range tests {
		if got := requestFailure(tt.err).Error(); got != tt.want {
			t.Errorf("got %q for %T, want %q", got, tt.err, tt.want)
		}
	}
}

func TestRemoteKeysKid(t *testing.T) {
	unnamed, empty, named := ecKey(t, elliptic.P256()), ecKey(t, elliptic.P256()), ecKey(t, elliptic.P256())
	withoutKid := members(t, publicJWK(t, unnamed, ""), nil)
	delete(withoutKid, "kid")
	withEmptyKid := members(t, publicJWK(t, empty, ""), map[string]any{"kid": ""})
	srv := newJWKSServer(t, withoutKid, withEmptyKid, publicJWK(t, named, "named"))
	c := newRemoteClock()
	r, _ := remoteKeys(t, srv.URL, c)
	svc := NewService(static(t, firstKey), WithRemoteKeys(r))

	tests := []struct {
		name   string
		key    *ecdsa.PrivateKey
		header map[string]any
		ok     bool
	}{
		{name: "key without a kid, token without a kid", key: unnamed, ok: true},
		{name: "key without a kid, token with an empty kid", key: unnamed, header: map[string]any{"kid": ""}},
		{name: "key without a kid, token with a kid", key: unnamed, header: map[string]any{"kid": "named"}},
		{name: "key with an empty kid, token without a kid", key: empty, ok: true},
		{name: "key with an empty kid, token with an empty kid", key: empty, header: map[string]any{"kid": ""}, ok: true},
		{name: "key with an empty kid, token with a kid", key: empty, header: map[string]any{"kid": "named"}},
		{name: "key with a kid, token without a kid", key: named, ok: true},
		{name: "key with a kid, token with an empty kid", key: named, header: map[string]any{"kid": ""}},
		{name: "key with a kid, token with its kid", key: named, header: map[string]any{"kid": "named"}, ok: true},
		{name: "number kid", key: named, header: map[string]any{"kid": 7}},
		{name: "null kid", key: named, header: map[string]any{"kid": nil}},
		{name: "array kid", key: named, header: map[string]any{"kid": []string{"named"}}},
		{name: "kid over the limit", key: named, header: map[string]any{"kid": strings.Repeat("k", maxKidLength+1)}},
	}
	// The kids that no key can have start no fetch, whenever they come.
	c.advance(kidRefreshInterval)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validate(t, svc, forgeHeader(t, tt.key, tt.header))
			if tt.ok && err != nil {
				t.Errorf("got %v, want a valid token", err)
			}
			if !tt.ok && !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
				t.Errorf("got %v, want %v", err, jwt.ErrTokenSignatureInvalid)
			}
		})
	}
	if got := srv.count(); got != 1 {
		t.Fatalf("got %d fetches, want 1", got)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	unknown := forgeHeader(t, named, map[string]any{"kid": "unknown"})
	if _, err := svc.Validate(ctx, unknown); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v with a context that has ended, want %v", err, jwt.ErrTokenSignatureInvalid)
	}
	r.mu.Lock()
	asked := r.fetching != nil
	r.mu.Unlock()
	if asked || srv.count() != 1 {
		t.Fatal("a request whose context has ended started a fetch")
	}
	if err := validate(t, svc, unknown); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v for an unknown kid, want %v", err, jwt.ErrTokenSignatureInvalid)
	}
	if got := srv.count(); got != 2 {
		t.Errorf("got %d fetches, want 2", got)
	}
}

func TestRemoteKeysWaiters(t *testing.T) {
	first, second := ecKey(t, elliptic.P256()), ecKey(t, elliptic.P256())
	srv := newJWKSServer(t, publicJWK(t, first, "first"))
	c := newRemoteClock()
	r, _ := remoteKeys(t, srv.URL, c)
	svc := NewService(static(t, firstKey), WithRemoteKeys(r))
	cached := forge(t, jwt.SigningMethodES256, first, "first")
	added := forge(t, jwt.SigningMethodES256, second, "second")

	srv.serve(t, publicJWK(t, first, "first"), publicJWK(t, second, "second"))
	srv.hold()
	c.advance(kidRefreshInterval)
	results := make(chan error, maxKidWaiters)
	for range maxKidWaiters {
		go func() {
			_, err := svc.Validate(context.Background(), added)
			results <- err
		}()
	}
	eventually(t, "the validations did not wait for the fetch", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.waiters == maxKidWaiters
	})

	rejectedAtOnce(t, svc, added)
	if err := validate(t, svc, cached); err != nil {
		t.Errorf("got %v for a cached key while the waiters are at their limit", err)
	}
	select {
	case err := <-results:
		t.Fatalf("got %v before the fetch ended, want the validation to wait for it", err)
	default:
	}

	srv.release()
	for range maxKidWaiters {
		if err := <-results; err != nil {
			t.Errorf("got %v for a token that waited for its key", err)
		}
	}
	if got := srv.count(); got != 2 {
		t.Errorf("got %d fetches, want 2", got)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.waiters != 0 {
		t.Errorf("got %d waiters after the fetch, want none", r.waiters)
	}
}

func TestAudience(t *testing.T) {
	ec := ecKey(t, elliptic.P256())
	srv := newJWKSServer(t, publicJWK(t, ec, "ec"))
	r, _ := remoteKeys(t, srv.URL, newRemoteClock())
	own := static(t, firstKey)
	svc := NewService(own, WithRemoteKeys(r), WithAudience("backend"))

	remote := func(claims jwt.MapClaims) string {
		t.Helper()
		token := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
		token.Header["kid"] = "ec"
		signed, err := token.SignedString(ec)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	issue := func(audience ...string) string {
		t.Helper()
		signed, _, err := svc.Issue(Request{Audience: audience})
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	exp := time.Now().Add(time.Minute).Unix()

	tests := []struct {
		name  string
		token string
		want  error
	}{
		{name: "own token with the audience", token: issue("backend")},
		{name: "own token with the audience among others", token: issue("frontend", "backend")},
		{name: "own token without an audience", token: issue(), want: ErrAudience},
		{name: "own token with another audience", token: issue("frontend"), want: ErrAudience},
		{name: "own token with the audience in another case", token: issue("Backend"), want: ErrAudience},
		{name: "remote token with the audience", token: remote(jwt.MapClaims{"iss": "podinfo", "exp": exp, "aud": "backend"})},
		{name: "remote token without an audience", token: remote(jwt.MapClaims{"iss": "podinfo", "exp": exp}), want: ErrAudience},
		{name: "remote token with another audience", token: remote(jwt.MapClaims{"iss": "podinfo", "exp": exp, "aud": []string{"frontend"}}), want: ErrAudience},
		{name: "expired token without the audience", token: remote(jwt.MapClaims{"iss": "podinfo", "exp": exp - 3600}), want: jwt.ErrTokenExpired},
		{name: "another issuer without the audience", token: remote(jwt.MapClaims{"iss": "other", "exp": exp}), want: jwt.ErrTokenInvalidIssuer},
		{name: "token of an unknown key", token: forge(t, jwt.SigningMethodES256, ecKey(t, elliptic.P256()), "ec"), want: jwt.ErrTokenSignatureInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claims, err := svc.Validate(t.Context(), tt.token)
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if tt.want != nil && claims != nil {
				t.Errorf("got the claims %+v with an error", claims)
			}
			if errors.Is(tt.want, ErrAudience) && err.Error() != `the token lacks the audience "backend"` {
				t.Errorf("got the message %q", err)
			}
			if tt.want != nil && !errors.Is(tt.want, ErrAudience) && errors.Is(err, ErrAudience) {
				t.Errorf("got %v for an invalid token", err)
			}
		})
	}

	if err := validate(t, NewService(own, WithAudience("")), issue()); err != nil {
		t.Errorf("got %v with an empty required audience", err)
	}
}
