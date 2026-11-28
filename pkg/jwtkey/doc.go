// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

// Package jwtkey holds the HMAC key that signs and validates the podinfo
// JWTs, shared by the HTTP and gRPC token endpoints.
//
// NewStatic wraps a fixed secret. NewFromFile reads the key from a file, such
// as one in a Secret volume, and watches it with pkg/fscache. A missing or
// empty file is an error at startup; after that an empty file keeps the
// current key and logs an error. When the content changes, new tokens are
// signed with the new key at once, and each key it replaced is accepted for
// TokenLifetime more, so that no token is rejected before it expires.
package jwtkey
