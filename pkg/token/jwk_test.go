// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package token

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"
)

func decodeB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func kids(set JWKS) []string {
	ids := make([]string, 0, len(set.Keys))
	for i := range set.Keys {
		ids = append(ids, set.Keys[i].Kid)
	}
	return ids
}

// TestThumbprint uses the key and the thumbprint of RFC 7638, section 3.1.
func TestThumbprint(t *testing.T) {
	const (
		n = "0vx7agoebGcQSuuPiLJXZptN9nndrQmbXEps2aiAFbWhM78LhWx4cbbfAAtVT86zwu1RK7aPFFxuhDR1L6tSoc_BJECPebWKRXjBZCiFV4n3oknjhMstn64tZ_2W-5JsGY4Hc5n9yBXArwl93lqt7_RN5w6Cf0h4QyQ5v-65YGjQR0_FDW2QvzqY368QQMicAtaSqzs8KJZgnYb9c7d0zgdAZHzu6qMQvRL5hajrn1n91CbOpbISD08qNLyrdkt-bFTWhAI4vMQFh6WeZu0fM4lFd2NcRwr3XPksINHaQ-G_xBniIqbw0Ls1jF44-csFCur-kEgU8awapJzKnqDKgw"
		e = "AQAB"
	)
	jwk := rsaJWK(&rsa.PublicKey{N: new(big.Int).SetBytes(decodeB64(t, n)), E: 65537})

	if want := "NzbLsXh8uDCcd-6MNwXF4W_7noWXFZAfHkxZsRGC9Xs"; jwk.Kid != want {
		t.Errorf("got kid %s, want %s", jwk.Kid, want)
	}
	if want := (JWK{Kty: "RSA", Use: "sig", Alg: "RS256", Kid: jwk.Kid, N: n, E: e}); *jwk != want {
		t.Errorf("got %+v, want %+v", *jwk, want)
	}
}

func TestECJWK(t *testing.T) {
	// One coordinate in 128 starts with a zero byte, which a big.Int drops.
	var key *ecdsa.PrivateKey
	var point []byte
	for range 100000 {
		key = ecKey(t, elliptic.P256())
		var err error
		if point, err = key.PublicKey.Bytes(); err != nil {
			t.Fatal(err)
		}
		if point[1] == 0 || point[33] == 0 {
			break
		}
	}
	if point[1] != 0 && point[33] != 0 {
		t.Fatal("no key with a coordinate that starts with a zero byte")
	}

	jwk, err := ecJWK(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	x, y := decodeB64(t, jwk.X), decodeB64(t, jwk.Y)
	if !bytes.Equal(x, point[1:33]) || !bytes.Equal(y, point[33:]) {
		t.Errorf("got x %x and y %x, want the 32 byte coordinates of %x", x, y, point)
	}

	sum := sha256.Sum256([]byte(`{"crv":"P-256","kty":"EC","x":"` + jwk.X + `","y":"` + jwk.Y + `"}`))
	want := JWK{Kty: "EC", Use: "sig", Alg: "ES256", Kid: base64.RawURLEncoding.EncodeToString(sum[:]), Crv: "P-256", X: jwk.X, Y: jwk.Y}
	if *jwk != want {
		t.Errorf("got %+v, want %+v", *jwk, want)
	}
}

// TestJWKSVerifiesToken rebuilds the public key from the JWKS and checks the
// signature of a token with it, without the jwt package.
func TestJWKSVerifiesToken(t *testing.T) {
	for alg, content := range map[string][]byte{"RS256": pkcs1(testRSAKey()), "ES256": sec1(t, ecKey(t, elliptic.P256()))} {
		t.Run(alg, func(t *testing.T) {
			k, _ := pemKey(t, content, &clock{})
			svc := NewService(k)
			token := sign(t, k)

			raw, err := json.Marshal(svc.JWKS())
			if err != nil {
				t.Fatal(err)
			}
			var set struct {
				Keys []map[string]string `json:"keys"`
			}
			if err := json.Unmarshal(raw, &set); err != nil {
				t.Fatal(err)
			}
			if len(set.Keys) != 1 {
				t.Fatalf("got %d keys in %s, want 1", len(set.Keys), raw)
			}
			jwk := set.Keys[0]
			if jwk["kid"] != header(t, token)["kid"] || jwk["alg"] != alg || jwk["use"] != "sig" {
				t.Fatalf("got JWK %v for a token with the header %v", jwk, header(t, token))
			}

			signed, signature, _ := strings.Cut(token, ".")
			payload, signature, _ := strings.Cut(signature, ".")
			digest := sha256.Sum256([]byte(signed + "." + payload))
			sig := decodeB64(t, signature)

			switch jwk["kty"] {
			case "RSA":
				if len(jwk) != 6 {
					t.Errorf("got RSA JWK %v, want 6 members", jwk)
				}
				pub := &rsa.PublicKey{
					N: new(big.Int).SetBytes(decodeB64(t, jwk["n"])),
					E: int(new(big.Int).SetBytes(decodeB64(t, jwk["e"])).Int64()),
				}
				if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], sig); err != nil {
					t.Errorf("the key of the JWKS does not verify the token: %v", err)
				}
			case "EC":
				if len(jwk) != 7 || jwk["crv"] != "P-256" {
					t.Errorf("got EC JWK %v, want 7 members and the curve P-256", jwk)
				}
				point := append(append([]byte{4}, decodeB64(t, jwk["x"])...), decodeB64(t, jwk["y"])...)
				pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point)
				if err != nil {
					t.Fatal(err)
				}
				if len(sig) != 64 || !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
					t.Error("the key of the JWKS does not verify the token")
				}
			default:
				t.Errorf("got key type %q", jwk["kty"])
			}
		})
	}
}

func TestJWKSHMAC(t *testing.T) {
	for name, k := range map[string]*Key{"demo": DemoKey(), "static": static(t, firstKey)} {
		raw, err := json.Marshal(NewService(k).JWKS())
		if err != nil {
			t.Fatal(err)
		}
		if got := string(raw); got != `{"keys":[]}` {
			t.Errorf("%s key: got %s, want no keys", name, got)
		}
	}
}

func TestJWKSRotation(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)}
	first, second := sec1(t, ecKey(t, elliptic.P256())), pkcs1(testRSAKey())
	k, _ := pemKey(t, first, c)
	svc := NewService(k)
	firstKid := k.current.kid()
	expect := func(when string, want ...string) {
		t.Helper()
		if got := kids(svc.JWKS()); strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s: got the keys %v, want %v", when, got, want)
		}
	}
	expect("before the rotation", firstKid)

	k.rotate(second)
	secondKid := k.current.kid()
	expect("after the rotation", secondKid, firstKid)

	c.t = c.t.Add(replacedKeyWindow / 2)
	k.rotate([]byte(firstKey))
	expect("after the rotation to an HMAC key", secondKid, firstKid)

	k.rotate(first)
	expect("after the rotation back to the first key", firstKid, secondKid)

	c.t = c.t.Add(replacedKeyWindow / 2)
	expect("after the window of the first rotation", firstKid, secondKid)

	c.t = c.t.Add(replacedKeyWindow / 2)
	expect("after the window of the last rotation", firstKid)
}
