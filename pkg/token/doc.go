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
// key it replaced is accepted for Lifetime more, so that no token is rejected
// before it expires.
//
// A Service signs the tokens with HS256 and validates them: the signature
// must be HS256, the issuer podinfo and the expiry set and in the future.
package token
