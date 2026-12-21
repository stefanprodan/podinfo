// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package token

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"maps"
	"math/big"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/stefanprodan/podinfo/v7/pkg/fscache"
)

var (
	testRSAKey = sync.OnceValue(func() *rsa.PrivateKey {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		return key
	})
	otherRSAKey = sync.OnceValue(func() *rsa.PrivateKey {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		return key
	})
)

func ecKey(t *testing.T, curve elliptic.Curve) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func pkcs8(t *testing.T, key any) []byte {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func pkcs1(key *rsa.PrivateKey) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

func sec1(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
}

func spki(t *testing.T, pub any) []byte {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func certificate(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "podinfo"},
		NotBefore:    time.Now(),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// pemKey returns a Key for the content of a key file, with a clock and a
// recorded logger.
func pemKey(t *testing.T, content []byte, c *clock) (*Key, *observer.ObservedLogs) {
	t.Helper()
	s, err := parseSigner(content)
	if err != nil {
		t.Fatal(err)
	}
	core, logs := observer.New(zap.InfoLevel)
	return &Key{current: s, now: c.now, logger: zap.New(core)}, logs
}

func header(t *testing.T, token string) map[string]any {
	t.Helper()
	segment, _, _ := strings.Cut(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		t.Fatal(err)
	}
	var h map[string]any
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	return h
}

// forge signs valid claims with method and key, and sets the kid header when
// kid is not empty.
func forge(t *testing.T, method jwt.SigningMethod, key any, kid string) string {
	t.Helper()
	token := jwt.NewWithClaims(method, jwt.RegisteredClaims{Issuer: "podinfo", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute))})
	if kid != "" {
		token.Header["kid"] = kid
	}
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestParseSigner(t *testing.T) {
	p256, p384 := ecKey(t, elliptic.P256()), ecKey(t, elliptic.P384())
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	smallRSA, err := rsa.GenerateKey(rand.Reader, 1024) //nolint:gosec // a key that must be rejected
	if err != nil {
		t.Fatal(err)
	}
	legacyEncrypted := pem.EncodeToMemory(&pem.Block{
		Type:    "RSA PRIVATE KEY",
		Headers: map[string]string{"Proc-Type": "4,ENCRYPTED", "DEK-Info": "AES-256-CBC,00"},
		Bytes:   x509.MarshalPKCS1PrivateKey(testRSAKey()),
	})

	const (
		errBefore = "the key file has data before the PEM block"
		errAfter  = "the key file has data after the PEM private key"
	)
	ecParameters := pem.EncodeToMemory(&pem.Block{Type: "EC PARAMETERS", Bytes: []byte{0x06, 0x08, 0x2a, 0x86, 0x48, 0xce, 0x3d, 0x03, 0x01, 0x07}})

	tests := []struct {
		name    string
		content []byte
		alg     string
		err     string
	}{
		{name: "RSA PKCS#1", content: pkcs1(testRSAKey()), alg: "RS256"},
		{name: "RSA PKCS#8", content: pkcs8(t, testRSAKey()), alg: "RS256"},
		{name: "EC P-256 SEC1", content: sec1(t, p256), alg: "ES256"},
		{name: "EC P-256 PKCS#8", content: pkcs8(t, p256), alg: "ES256"},
		{
			name:    "EC P-256 after its parameters",
			content: append(slices.Clone(ecParameters), sec1(t, p256)...),
			alg:     "ES256",
		},
		{name: "PEM after white space", content: append([]byte("\n  "), sec1(t, p256)...), alg: "ES256"},
		{name: "HMAC", content: []byte(firstKey), alg: "HS256"},
		{name: "RSA 1024", content: pkcs1(smallRSA), err: "the RSA key is 1024 bits, the minimum is 2048"},
		{name: "RSA 1024 PKCS#8", content: pkcs8(t, smallRSA), err: "the RSA key is 1024 bits, the minimum is 2048"},
		{name: "EC P-384 SEC1", content: sec1(t, p384), err: "curve P-384"},
		{name: "EC P-384 PKCS#8", content: pkcs8(t, p384), err: "curve P-384"},
		{name: "Ed25519", content: pkcs8(t, edKey), err: "only RSA and EC P-256 keys are supported"},
		{name: "encrypted PKCS#8", content: pem.EncodeToMemory(&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: []byte("x")}), err: "encrypted"},
		{name: "encrypted PKCS#1", content: legacyEncrypted, err: "encrypted"},
		{name: "no PEM block", content: []byte("-----BEGIN PRIVATE KEY-----\nnot a key"), err: "cannot be decoded"},
		{name: "only parameters", content: pem.EncodeToMemory(&pem.Block{Type: "EC PARAMETERS", Bytes: []byte("x")}), err: "cannot be decoded"},
		{name: "garbage in the block", content: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("not a key")}), err: "parsing the PEM private key failed"},
		{name: "certificate", content: certificate(t, p256), err: `"CERTIFICATE" is not a private key`},
		{name: "public key", content: pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spki(t, &p256.PublicKey)}), err: `"PUBLIC KEY" is not a private key`},
		{name: "short HMAC", content: []byte(shortKey), err: "the minimum is 32"},
		{name: "PEM before white space", content: append(sec1(t, p256), "\n\n"...), alg: "ES256"},
		{name: "PKCS#12 bag attributes", content: append([]byte("Bag Attributes\n    friendlyName: podinfo\nKey Attributes: <No Attributes>\n"), pkcs8(t, p256)...), err: errBefore},
		{name: "comment before the key", content: append([]byte("# podinfo\n"), sec1(t, p256)...), err: errBefore},
		{name: "byte order mark", content: append([]byte("\xef\xbb\xbf"), sec1(t, p256)...), err: errBefore},
		{name: "broken header before the key", content: append([]byte("-----BEGIN\n"), sec1(t, p256)...), err: errBefore},
		{name: "data between the parameters and the key", content: slices.Concat(ecParameters, []byte("data\n"), sec1(t, p256)), err: errBefore},
		{name: "key before a certificate", content: append(sec1(t, p256), certificate(t, p256)...), err: errAfter},
		{name: "two keys", content: append(sec1(t, p256), pkcs1(testRSAKey())...), err: errAfter},
		{name: "data after the key", content: append(sec1(t, p256), "data"...), err: errAfter},
		{name: "empty", err: errEmpty.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := parseSigner(tt.content)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("got error %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := s.method.Alg(); got != tt.alg {
				t.Errorf("got algorithm %s, want %s", got, tt.alg)
			}
			if asymmetric := tt.alg != "HS256"; (s.kid() != "") != asymmetric {
				t.Errorf("got kid %q for %s", s.kid(), tt.alg)
			}
		})
	}
}

func TestAsymmetric(t *testing.T) {
	p256 := ecKey(t, elliptic.P256())
	tests := []struct {
		alg      string
		content  []byte
		encoding []byte
		other    []byte
	}{
		{alg: "RS256", content: pkcs1(testRSAKey()), encoding: pkcs8(t, testRSAKey()), other: pkcs1(otherRSAKey())},
		{alg: "ES256", content: sec1(t, p256), encoding: pkcs8(t, p256), other: sec1(t, ecKey(t, elliptic.P256()))},
	}
	for _, tt := range tests {
		t.Run(tt.alg, func(t *testing.T) {
			k, _ := pemKey(t, tt.content, &clock{})
			token := sign(t, k)

			kid := k.current.kid()
			if want := map[string]any{"alg": tt.alg, "typ": "JWT", "kid": kid}; !maps.Equal(header(t, token), want) {
				t.Errorf("got header %v, want %v", header(t, token), want)
			}
			if err := parse(k, token); err != nil {
				t.Errorf("got %v for a token signed with the key", err)
			}

			same, _ := pemKey(t, tt.encoding, &clock{})
			if got := same.current.kid(); got != kid {
				t.Errorf("got kid %s for another encoding of the key, want %s", got, kid)
			}
			if err := parse(same, token); err != nil {
				t.Errorf("got %v from another holder of the same key", err)
			}

			other, _ := pemKey(t, tt.other, &clock{})
			if other.current.kid() == kid {
				t.Error("two keys have the same kid")
			}
			if err := parse(other, token); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
				t.Errorf("got %v from the holder of another key, want %v", err, jwt.ErrTokenSignatureInvalid)
			}
			if err := parse(other, forge(t, k.current.method, k.current.private, other.current.kid())); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
				t.Errorf("got %v for another key under the kid of the holder, want %v", err, jwt.ErrTokenSignatureInvalid)
			}
			if err := parse(static(t, firstKey), token); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
				t.Errorf("got %v from the holder of an HMAC key, want %v", err, jwt.ErrTokenSignatureInvalid)
			}
		})
	}
}

func TestAlgorithmConfusion(t *testing.T) {
	p256 := ecKey(t, elliptic.P256())
	rsaPub := &testRSAKey().PublicKey
	pemOf := func(typ string, der []byte) []byte { return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}) }

	tests := []struct {
		name    string
		content []byte
		secrets map[string][]byte
	}{
		{
			name:    "RSA",
			content: pkcs1(testRSAKey()),
			secrets: map[string][]byte{
				"PKIX DER":   spki(t, rsaPub),
				"PKIX PEM":   pemOf("PUBLIC KEY", spki(t, rsaPub)),
				"PKCS#1 DER": x509.MarshalPKCS1PublicKey(rsaPub),
				"PKCS#1 PEM": pemOf("RSA PUBLIC KEY", x509.MarshalPKCS1PublicKey(rsaPub)),
			},
		},
		{
			name:    "EC",
			content: sec1(t, p256),
			secrets: map[string][]byte{
				"PKIX DER": spki(t, &p256.PublicKey),
				"PKIX PEM": pemOf("PUBLIC KEY", spki(t, &p256.PublicKey)),
			},
		},
	}
	for _, tt := range tests {
		k, _ := pemKey(t, tt.content, &clock{})
		for name, secret := range tt.secrets {
			for _, kid := range []string{"", k.current.kid()} {
				t.Run(tt.name+" "+name+" kid "+kid, func(t *testing.T) {
					if err := parse(k, forge(t, jwt.SigningMethodHS256, secret, kid)); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
						t.Errorf("got %v for an HS256 token signed with the public key, want %v", err, jwt.ErrTokenSignatureInvalid)
					}
				})
			}
		}
		t.Run(tt.name+" none", func(t *testing.T) {
			if err := parse(k, forge(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, k.current.kid())); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
				t.Errorf("got %v for an unsigned token, want %v", err, jwt.ErrTokenSignatureInvalid)
			}
		})
	}
}

func TestKidSelectsKey(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)}
	first, second := ecKey(t, elliptic.P256()), ecKey(t, elliptic.P256())
	k, _ := pemKey(t, sec1(t, first), c)
	firstKid := k.current.kid()
	k.rotate(sec1(t, second))
	secondKid := k.current.kid()

	tests := []struct {
		name string
		key  *ecdsa.PrivateKey
		kid  string
		ok   bool
	}{
		{name: "replaced key under its kid", key: first, kid: firstKid, ok: true},
		{name: "replaced key without a kid", key: first, ok: true},
		{name: "current key without a kid", key: second, ok: true},
		{name: "replaced key under the current kid", key: first, kid: secondKid},
		{name: "current key under the replaced kid", key: second, kid: firstKid},
		{name: "current key under an unknown kid", key: second, kid: "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := parse(k, forge(t, jwt.SigningMethodES256, tt.key, tt.kid))
			if tt.ok && err != nil {
				t.Errorf("got %v, want the token accepted", err)
			}
			if !tt.ok && !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
				t.Errorf("got %v, want %v", err, jwt.ErrTokenSignatureInvalid)
			}
		})
	}

	if err := parse(static(t, firstKey), forge(t, jwt.SigningMethodHS256, []byte(firstKey), "unknown")); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v for an HMAC token with a kid, want %v", err, jwt.ErrTokenSignatureInvalid)
	}
}

func TestRotationAcrossKinds(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)}
	k, logs := newKey(t, firstKey, c)
	k.path = "/data/jwt/jwt-key"
	hmacToken := sign(t, k)

	ec := sec1(t, ecKey(t, elliptic.P256()))
	k.rotate(ec)
	ecToken := sign(t, k)
	ecKid := k.current.kid()
	if got := header(t, ecToken); got["alg"] != "ES256" || got["kid"] != ecKid {
		t.Fatalf("got header %v after the rotation to an EC key", got)
	}

	c.t = c.t.Add(replacedKeyWindow / 2)
	k.rotate(pkcs1(testRSAKey()))
	rsaToken := sign(t, k)
	rsaKid := k.current.kid()
	if got := header(t, rsaToken); got["alg"] != "RS256" || got["kid"] != rsaKid {
		t.Fatalf("got header %v after the rotation to an RSA key", got)
	}
	for name, token := range map[string]string{"HMAC": hmacToken, "EC": ecToken, "RSA": rsaToken} {
		if err := parse(k, token); err != nil {
			t.Errorf("got %v for the %s token within the window of its key", err, name)
		}
	}

	c.t = c.t.Add(replacedKeyWindow / 2)
	if err := parse(k, hmacToken); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		t.Errorf("got %v for the HMAC token after the window, want %v", err, jwt.ErrTokenSignatureInvalid)
	}
	if err := parse(k, ecToken); err != nil {
		t.Errorf("got %v for the EC token within the window of its key", err)
	}

	k.rotate([]byte(secondKey))
	if got := header(t, sign(t, k)); !maps.Equal(got, map[string]any{"alg": "HS256", "typ": "JWT"}) {
		t.Errorf("got header %v after the rotation to an HMAC key", got)
	}
	if err := parse(k, rsaToken); err != nil {
		t.Errorf("got %v for the RSA token within the window of its key", err)
	}

	c.t = c.t.Add(replacedKeyWindow)
	for name, token := range map[string]string{"EC": ecToken, "RSA": rsaToken} {
		if err := parse(k, token); !errors.Is(err, jwt.ErrTokenSignatureInvalid) {
			t.Errorf("got %v for the %s token after the window, want %v", err, name, jwt.ErrTokenSignatureInvalid)
		}
	}

	want := []map[string]any{
		{"path": k.path, "mode": "asymmetric", "algorithm": "ES256", "kid": ecKid},
		{"path": k.path, "mode": "asymmetric", "algorithm": "RS256", "kid": rsaKid},
		{"path": k.path, "mode": "hmac", "algorithm": "HS256"},
	}
	entries := logs.FilterMessage("reloaded the JWT signing key").All()
	if len(entries) != len(want) {
		t.Fatalf("got %d reload logs, want %d", len(entries), len(want))
	}
	for i, entry := range entries {
		if got := entry.ContextMap(); !maps.Equal(got, want[i]) {
			t.Errorf("got reload log %v, want %v", got, want[i])
		}
	}
}

func TestRotationSameKeyOtherEncoding(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)}
	p256 := ecKey(t, elliptic.P256())
	k, logs := pemKey(t, sec1(t, p256), c)

	k.rotate(pkcs8(t, p256))

	if n := logs.Len(); n != 0 {
		t.Errorf("got %d logs for the same key in another encoding, want 0", n)
	}
	if n := len(k.jwks().Keys); n != 1 {
		t.Errorf("got %d keys in the JWKS, want 1", n)
	}
}

func TestRotationInvalidPEM(t *testing.T) {
	p256 := ecKey(t, elliptic.P256())
	k, logs := pemKey(t, sec1(t, p256), &clock{})
	token := sign(t, k)

	for _, content := range [][]byte{sec1(t, ecKey(t, elliptic.P384())), certificate(t, p256), []byte("-----BEGIN PRIVATE KEY-----")} {
		k.rotate(content)
	}

	if err := parse(k, token); err != nil {
		t.Errorf("got %v after the reloads, want the key kept", err)
	}
	if got := header(t, sign(t, k)); got["alg"] != "ES256" {
		t.Errorf("got header %v, want new tokens signed with the kept key", got)
	}
	if n := logs.FilterLevelExact(zap.ErrorLevel).Len(); n != 3 || logs.Len() != 3 {
		t.Errorf("got %d error logs of %d, want 3 of 3", n, logs.Len())
	}
}

func TestLogFields(t *testing.T) {
	k, _ := pemKey(t, pkcs1(testRSAKey()), &clock{})
	core, logs := observer.New(zap.InfoLevel)
	zap.New(core).Info("key", k.LogFields()...)
	zap.New(core).Info("key", static(t, firstKey).LogFields()...)
	zap.New(core).Info("key", DemoKey().LogFields()...)

	want := []map[string]any{
		{"mode": "asymmetric", "algorithm": "RS256", "kid": k.current.kid()},
		{"mode": "hmac", "algorithm": "HS256"},
		{"mode": "hmac", "algorithm": "HS256", "demo": true},
	}
	for i, entry := range logs.All() {
		if got := entry.ContextMap(); !maps.Equal(got, want[i]) {
			t.Errorf("got %v, want %v", got, want[i])
		}
	}
}

func TestFromFilePEM(t *testing.T) {
	file := filepath.Join(t.TempDir(), "tls.key")
	writeFile(t, file, string(sec1(t, ecKey(t, elliptic.P256()))))
	core, logs := observer.New(zap.InfoLevel)
	k, err := NewFromFile(file, zap.New(core), fscache.WithDebounce(20*time.Millisecond), fscache.WithResync(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k.Close() })

	first := sign(t, k)
	if got := header(t, first)["alg"]; got != "ES256" {
		t.Fatalf("got algorithm %v, want ES256", got)
	}

	writeFile(t, file, string(pkcs8(t, testRSAKey())))
	eventually(t, "the RSA key was not loaded", func() bool { return header(t, sign(t, k))["alg"] == "RS256" })
	if err := parse(k, first); err != nil {
		t.Errorf("got %v for a token issued before the rotation", err)
	}
	if n := len(k.jwks().Keys); n != 2 {
		t.Errorf("got %d keys in the JWKS, want 2", n)
	}

	writeFile(t, file, string(sec1(t, ecKey(t, elliptic.P384()))))
	eventually(t, "the P-384 key was not reported", func() bool { return logs.FilterLevelExact(zap.ErrorLevel).Len() > 0 })
	if got := header(t, sign(t, k))["alg"]; got != "RS256" {
		t.Errorf("got algorithm %v after a reload with a P-384 key, want the key kept", got)
	}

	writeFile(t, file, firstKey)
	eventually(t, "the HMAC key was not loaded", func() bool { return parse(static(t, firstKey), sign(t, k)) == nil })
}

func TestClaimsWithEveryKind(t *testing.T) {
	const (
		issuer = "https://issuer.test"
		maxTTL = 2 * time.Hour
		margin = 3 * time.Second
	)
	rsaKey, _ := pemKey(t, pkcs1(testRSAKey()), &clock{})
	ec, _ := pemKey(t, sec1(t, ecKey(t, elliptic.P256())), &clock{})
	req := Request{
		Subject:  "alice",
		Audience: []string{"frontend", "backend"},
		TTL:      maxTTL - time.Second,
		Claims:   map[string]any{"role": "admin", "level": 3, "groups": []string{"dev", "ops"}},
	}

	for alg, k := range map[string]*Key{"HS256": static(t, firstKey), "RS256": rsaKey, "ES256": ec} {
		t.Run(alg, func(t *testing.T) {
			svc := NewService(k, WithIssuer(issuer), WithMaxTTL(maxTTL))
			signed, _, err := svc.Issue(req)
			if err != nil {
				t.Fatal(err)
			}
			if got := header(t, signed)["alg"]; got != alg {
				t.Errorf("got algorithm %v, want %s", got, alg)
			}

			claims, err := svc.Validate(t.Context(), signed)
			if err != nil {
				t.Fatal(err)
			}
			if claims.Subject != req.Subject || claims.Issuer != issuer || !slices.Equal(claims.Audience, req.Audience) {
				t.Errorf("got subject %q, issuer %q and audience %v", claims.Subject, claims.Issuer, claims.Audience)
			}
			if ttl := claims.ExpiresAt.Sub(claims.IssuedAt.Time); ttl != req.TTL {
				t.Errorf("got a validity of %s, want %s", ttl, req.TTL)
			}
			if !claims.HasAudience("frontend") || !claims.HasAudience("backend") || claims.HasAudience("other") {
				t.Errorf("got audience %v, want frontend and backend only", claims.Audience)
			}
			for name, value := range map[string]string{"sub": "alice", "role": "admin", "level": "3", "groups": "ops"} {
				if !claims.HasClaim(name, value) {
					t.Errorf("the claim %s lacks the value %s in %v", name, value, claims.Extra)
				}
			}
			if claims.HasClaim("role", "user") {
				t.Error("the claim role has the value user")
			}

			if _, _, err := svc.Issue(Request{TTL: maxTTL + time.Second}); !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("got %v for a ttl above the maximum, want %v", err, ErrInvalidRequest)
			}
			if _, err := NewService(k).Validate(t.Context(), signed); !errors.Is(err, jwt.ErrTokenInvalidIssuer) {
				t.Errorf("got %v from a service with another issuer, want %v", err, jwt.ErrTokenInvalidIssuer)
			}

			expired := func(ago time.Duration) string {
				t.Helper()
				token := jwt.NewWithClaims(k.current.method, Claims{Issuer: issuer, ExpiresAt: jwt.NewNumericDate(time.Now().Add(-ago))})
				if kid := k.current.kid(); kid != "" {
					token.Header["kid"] = kid
				}
				signed, err := token.SignedString(k.current.private)
				if err != nil {
					t.Fatal(err)
				}
				return signed
			}
			if _, err := svc.Validate(t.Context(), expired(leeway-margin)); err != nil {
				t.Errorf("got %v for a token expired within the leeway", err)
			}
			if _, err := svc.Validate(t.Context(), expired(leeway+margin)); !errors.Is(err, jwt.ErrTokenExpired) {
				t.Errorf("got %v for a token expired beyond the leeway, want %v", err, jwt.ErrTokenExpired)
			}
		})
	}
}

func TestFromFileInvalidPEM(t *testing.T) {
	file := filepath.Join(t.TempDir(), "tls.key")
	writeFile(t, file, string(sec1(t, ecKey(t, elliptic.P384()))))
	if _, err := NewFromFile(file, zap.NewNop()); err == nil || !strings.Contains(err.Error(), "P-384") {
		t.Errorf("got %v for a P-384 key file, want an error", err)
	}
}
