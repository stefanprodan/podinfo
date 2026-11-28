// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package token

import (
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"math/big"
)

// JWK is a public signing key in the RFC 7517 format: N and E are set for an
// RSA key, Crv, X and Y for an EC one.
type JWK struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	N   string `json:"n,omitempty"`
	E   string `json:"e,omitempty"`
	Crv string `json:"crv,omitempty"`
	X   string `json:"x,omitempty"`
	Y   string `json:"y,omitempty"`
}

// JWKS is a JSON Web Key Set. Keys is never nil, so that an empty set is
// encoded as an empty array.
type JWKS struct {
	Keys []JWK `json:"keys"`
}

// JWKS returns the public keys of the Service's own signing keys: the
// current one and the replaced ones still accepted. It is empty when they are
// HMAC keys, and never holds the keys of WithRemoteKeys.
func (s *Service) JWKS() JWKS {
	return s.key.jwks()
}

func rsaJWK(pub *rsa.PublicKey) *JWK {
	n := base64.RawURLEncoding.EncodeToString(pub.N.Bytes())
	e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes())
	return &JWK{
		Kty: "RSA",
		Use: "sig",
		Alg: "RS256",
		Kid: thumbprint(`{"e":"` + e + `","kty":"RSA","n":"` + n + `"}`),
		N:   n,
		E:   e,
	}
}

func ecJWK(pub *ecdsa.PublicKey) (*JWK, error) {
	// The uncompressed point is 0x04 followed by X and Y, each padded to the
	// size of the curve as RFC 7518 requires.
	point, err := pub.Bytes()
	if err != nil {
		return nil, err
	}
	size := (len(point) - 1) / 2
	x := base64.RawURLEncoding.EncodeToString(point[1 : 1+size])
	y := base64.RawURLEncoding.EncodeToString(point[1+size:])
	return &JWK{
		Kty: "EC",
		Use: "sig",
		Alg: "ES256",
		Kid: thumbprint(`{"crv":"P-256","kty":"EC","x":"` + x + `","y":"` + y + `"}`),
		Crv: "P-256",
		X:   x,
		Y:   y,
	}, nil
}

// thumbprint is the RFC 7638 JWK thumbprint of a key, given its required
// members as JSON in lexicographic order without white space.
func thumbprint(members string) string {
	sum := sha256.Sum256([]byte(members))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
