// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package token

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"
)

// MinKeyLength is the shortest HMAC key accepted, in bytes: the size of the
// HS256 hash, as RFC 7518 requires.
const MinKeyLength = 32

// minRSAKeyBits is the smallest RSA modulus accepted, as RFC 7518 requires
// for RS256.
const minRSAKeyBits = 2048

const pemPrefix = "-----BEGIN"

var errEmpty = errors.New("the key file is empty or not a regular file")

// signer is one signing key: the method it is bound to, both halves of the
// key and, for an asymmetric key, the public half as a JWK.
type signer struct {
	method  jwt.SigningMethod
	private any
	public  any
	jwk     *JWK
	// demo marks the key built into podinfo, whichever way it was given.
	demo bool
}

func (s *signer) kid() string {
	if s.jwk == nil {
		return ""
	}
	return s.jwk.Kid
}

func (s *signer) equal(other *signer) bool {
	if secret, ok := s.private.([]byte); ok {
		otherSecret, _ := other.private.([]byte)
		return bytes.Equal(secret, otherSecret)
	}
	return s.kid() == other.kid()
}

func (s *signer) logFields() []zap.Field {
	switch {
	case s.demo:
		return []zap.Field{zap.String("mode", "hmac"), zap.String("algorithm", s.method.Alg()), zap.Bool("demo", true)}
	case s.jwk == nil:
		return []zap.Field{zap.String("mode", "hmac"), zap.String("algorithm", s.method.Alg())}
	}
	return []zap.Field{zap.String("mode", "asymmetric"), zap.String("algorithm", s.method.Alg()), zap.String("kid", s.jwk.Kid)}
}

func newHMACSigner(secret []byte) (*signer, error) {
	if len(secret) < MinKeyLength {
		return nil, fmt.Errorf("the HMAC key is %d bytes, the minimum is %d", len(secret), MinKeyLength)
	}
	return &signer{method: jwt.SigningMethodHS256, private: secret, public: secret, demo: bytes.Equal(secret, []byte(demoSecret))}, nil
}

// parseSigner reads the content of a key file: a PEM private key when it
// starts with a PEM header, after any white space, and an HMAC key when it
// has no PEM header at all. A PEM block after other data is refused, so that
// a private key is never used as an HMAC secret.
func parseSigner(content []byte) (*signer, error) {
	if len(content) == 0 {
		return nil, errEmpty
	}
	if !bytes.Contains(content, []byte(pemPrefix)) {
		return newHMACSigner(content)
	}
	return parsePEMSigner(content)
}

// leadingBlock decodes the PEM block that data starts with, after any white
// space, and returns what follows it. pem.Decode alone skips to the first
// block it can decode.
func leadingBlock(data []byte) (*pem.Block, []byte, error) {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && !bytes.HasPrefix(data, []byte(pemPrefix)) {
		return nil, nil, errors.New("the key file has data before the PEM block")
	}
	block, rest := pem.Decode(data)
	if block == nil {
		return nil, nil, errors.New("the PEM private key cannot be decoded")
	}
	if bytes.Count(data[:len(data)-len(rest)], []byte(pemPrefix)) != 1 {
		return nil, nil, errors.New("the key file has data before the PEM block")
	}
	return block, rest, nil
}

func parsePEMSigner(content []byte) (*signer, error) {
	block, rest, err := leadingBlock(content)
	// openssl ecparam -genkey writes the curve before the key.
	if err == nil && block.Type == "EC PARAMETERS" {
		block, rest, err = leadingBlock(rest)
	}
	if err != nil {
		return nil, err
	}
	if block.Type == "ENCRYPTED PRIVATE KEY" || block.Headers["DEK-Info"] != "" {
		return nil, errors.New("the PEM private key is encrypted")
	}

	var key any
	switch block.Type {
	case "PRIVATE KEY":
		key, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	case "RSA PRIVATE KEY":
		key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		key, err = x509.ParseECPrivateKey(block.Bytes)
	default:
		return nil, fmt.Errorf("the PEM block %q is not a private key", block.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("parsing the PEM private key failed: %w", err)
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return nil, errors.New("the key file has data after the PEM private key")
	}

	switch key := key.(type) {
	case *rsa.PrivateKey:
		if bits := key.N.BitLen(); bits < minRSAKeyBits {
			return nil, fmt.Errorf("the RSA key is %d bits, the minimum is %d", bits, minRSAKeyBits)
		}
		return &signer{method: jwt.SigningMethodRS256, private: key, public: &key.PublicKey, jwk: rsaJWK(&key.PublicKey)}, nil
	case *ecdsa.PrivateKey:
		if key.Curve != elliptic.P256() {
			return nil, fmt.Errorf("the EC key is on curve %s, only P-256 is supported", key.Curve.Params().Name)
		}
		jwk, err := ecJWK(&key.PublicKey)
		if err != nil {
			return nil, err
		}
		return &signer{method: jwt.SigningMethodES256, private: key, public: &key.PublicKey, jwk: jwk}, nil
	default:
		return nil, fmt.Errorf("the private key is %T, only RSA and EC P-256 keys are supported", key)
	}
}
