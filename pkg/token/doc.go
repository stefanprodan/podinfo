// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

// Package token issues and validates the podinfo JWTs for the HTTP and gRPC
// token endpoints.
//
// A Key holds the HMAC key, which must be at least MinKeyLength bytes.
// NewStatic wraps a fixed secret and DemoKey returns the built-in one.
// NewFromFile reads the key from a file, such as one in a Secret volume, and
// watches it with pkg/fscache. A missing, empty or too short file is an error
// at startup; after that it keeps the current key and logs an error. When the
// content changes, new tokens are signed with the new key at once, and each
// key it replaced is accepted for one more minute: a token valid for longer
// stops validating a minute after its key is replaced.
//
// A Service signs the tokens with HS256. A Request sets the subject, the
// audience, the validity and extra claims, which cannot take the name of a
// registered claim. The issuer and the longest validity come from WithIssuer
// and WithMaxTTL.
//
// Validate requires an HS256 signature, the issuer of the Service and an
// expiry, and tolerates five seconds of clock skew. It does not look at the
// audience: HasAudience and HasClaim tell whether the returned Claims meet
// the requirements of a caller.
package token
