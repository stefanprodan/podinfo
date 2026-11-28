// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

// Package token issues and validates the podinfo JWTs for the HTTP and gRPC
// token endpoints.
//
// A Key holds the signing key. NewStatic wraps a fixed HMAC secret and
// DemoKey returns the built-in one. NewFromFile reads the key from a file,
// such as one in a Secret volume: a PEM private key, RSA of 2048 bits or more
// or EC P-256, in PKCS#8, PKCS#1 or SEC1, with nothing but white space around
// it, or content without a PEM block, which is an HMAC key of at least
// MinKeyLength bytes. An HMAC key signs with HS256, an RSA key with RS256 and
// an EC key with ES256. Tokens signed with an asymmetric key carry its kid,
// the RFC 7638 thumbprint of the public key.
//
// NewFromFile watches the file with pkg/fscache. A missing, empty or invalid
// file is an error at startup; after that it keeps the current key and logs
// an error. When the content changes, to a key of either kind, new tokens are
// signed with the new key at once, and each key it replaced is accepted for
// one more minute: a token valid for longer stops validating a minute after
// its key is replaced.
//
// A Service signs the tokens. A Request sets the subject, the audience, the
// validity and extra claims, which cannot take the name of a registered
// claim. The issuer and the longest validity come from WithIssuer and
// WithMaxTTL.
//
// Validate requires a signature made with the algorithm of the key that
// verifies it, by the key the kid names when there is one, the issuer of the
// Service and an expiry, and tolerates five seconds of clock skew. It looks
// at the audience only with WithAudience: HasAudience and HasClaim tell
// whether the returned Claims meet the requirements of a caller. JWKS holds
// the public keys of the Service's own signing keys, the current one and the
// replaced ones still accepted, when they are asymmetric.
//
// RemoteKeys holds the public keys of the JWKS of another issuer, fetched
// over HTTP at startup, every ten seconds until the set has loaded once,
// then at an interval and when a token names a kid it does not have. With
// WithRemoteKeys, Validate checks a token that the Key does not verify
// against them, under the same rules. They are not part of the JWKS of the
// Service. With remote keys the key built into podinfo verifies nothing,
// since anyone can sign with it, whether it comes from DemoKey or from a
// secret or a key file with the same bytes: a Service that signs with it
// still issues tokens and rejects them.
package token
