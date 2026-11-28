// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package token

import (
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const issuer = "podinfo"

// Claims is the payload of a podinfo token.
type Claims struct {
	Name string `json:"name"`
	jwt.RegisteredClaims
}

// Service issues tokens signed with a Key and validates them against it.
type Service struct {
	key    *Key
	parser *jwt.Parser
}

// NewService returns a Service that signs and validates with key.
func NewService(key *Key) *Service {
	return &Service{
		key: key,
		parser: jwt.NewParser(
			jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
			jwt.WithIssuer(issuer),
			jwt.WithExpirationRequired(),
			jwt.WithIssuedAt(),
		),
	}
}

// Issue returns a signed token for name that expires after Lifetime, and its
// claims.
func (s *Service) Issue(name string) (string, *Claims, error) {
	claims := &Claims{
		Name:      name,
		Issuer:    issuer,
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(Lifetime)),
	}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.key.signing())
	if err != nil {
		return "", nil, err
	}
	return signed, claims, nil
}

// Validate returns the claims of token when it is signed with HS256 by the
// Service's key, was issued by podinfo, not in the future, and has not expired.
func (s *Service) Validate(token string) (*Claims, error) {
	claims := &Claims{}
	if _, err := s.parser.ParseWithClaims(token, claims, s.key.verification); err != nil {
		return nil, err
	}
	return claims, nil
}

// Bearer returns the token of an Authorization header value with the Bearer
// scheme, and false when the scheme or the token is missing.
func Bearer(authorization string) (string, bool) {
	scheme, token, ok := strings.Cut(authorization, " ")
	if !ok || !strings.EqualFold(scheme, "bearer") || token == "" || strings.Contains(token, " ") {
		return "", false
	}
	return token, true
}
