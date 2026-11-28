// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package token

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	// DefaultIssuer is the iss claim when WithIssuer is not used.
	DefaultIssuer = "podinfo"

	// MinTTL is the shortest validity a token can be requested with.
	MinTTL = time.Second

	// DefaultMaxTTL is the longest validity a token can be requested with
	// when WithMaxTTL is not used.
	DefaultMaxTTL = time.Hour

	defaultTTL = time.Minute

	// leeway is the clock skew tolerated when checking exp, nbf and iat.
	leeway = 5 * time.Second

	anonymous = "anonymous"
)

// ErrInvalidRequest is wrapped by the errors of Issue that the caller of
// the API caused: a TTL out of range, an empty audience or an extra claim
// with no name or a reserved one.
var ErrInvalidRequest = errors.New("invalid token request")

// ErrAudience is wrapped by the error of Validate for a token that is valid
// but lacks the audience of WithAudience.
var ErrAudience = errors.New("the token lacks the audience")

var errDateRange = fmt.Errorf("%w: a date is outside the years 0 to 9999", jwt.ErrTokenInvalidClaims)

var registered = []string{"iss", "sub", "aud", "exp", "nbf", "iat", "jti"}

// reserved reports whether name is a registered claim name in any letter
// case: encoding/json matches keys to struct fields without regard to case,
// so a validator could read Aud as aud.
func reserved(name string) bool {
	return slices.ContainsFunc(registered, func(r string) bool { return strings.EqualFold(r, name) })
}

// Claims is the payload of a podinfo token.
type Claims struct {
	jwt.RegisteredClaims

	// Extra holds the claims that are not registered ones, by name. In a
	// validated token the numbers are json.Number values.
	Extra map[string]any
}

// MarshalJSON writes the extra claims next to the registered ones, and
// leaves out an extra claim named like a registered one in any letter case.
func (c Claims) MarshalJSON() ([]byte, error) {
	raw, err := json.Marshal(c.RegisteredClaims)
	if err != nil {
		return nil, err
	}
	var standard map[string]json.RawMessage
	if err := json.Unmarshal(raw, &standard); err != nil {
		return nil, err
	}
	all := make(map[string]any, len(c.Extra)+len(standard))
	for name, value := range c.Extra {
		if !reserved(name) {
			all[name] = value
		}
	}
	for name, value := range standard {
		all[name] = value
	}
	return json.Marshal(all)
}

// UnmarshalJSON reads the registered claims from the keys that have their
// exact lower-case names and keeps every other key in Extra.
func (c *Claims) UnmarshalJSON(data []byte) error {
	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return err
	}
	standard := make(map[string]json.RawMessage, len(registered))
	for _, name := range registered {
		if value, ok := all[name]; ok {
			standard[name] = value
			delete(all, name)
		}
	}
	raw, err := json.Marshal(standard)
	if err != nil {
		return err
	}
	var claims Claims
	if err := json.Unmarshal(raw, &claims.RegisteredClaims); err != nil {
		return err
	}
	if len(all) > 0 {
		claims.Extra = make(map[string]any, len(all))
	}
	for name, value := range all {
		dec := json.NewDecoder(bytes.NewReader(value))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			return err
		}
		claims.Extra[name] = v
	}
	*c = claims
	return nil
}

// HasAudience reports whether audience is one of the aud values.
func (c Claims) HasAudience(audience string) bool {
	return slices.Contains(c.Audience, audience)
}

// HasClaim reports whether the claim name, one of iss, sub, aud, jti or an
// extra claim, has the given value. A claim that is not a string is compared
// by its JSON form, and an array matches when one of its elements does.
func (c Claims) HasClaim(name, value string) bool {
	switch name {
	case "iss":
		return c.Issuer != "" && c.Issuer == value
	case "sub":
		return c.Subject != "" && c.Subject == value
	case "jti":
		return c.ID != "" && c.ID == value
	case "aud":
		return c.HasAudience(value)
	}
	got, ok := c.Extra[name]
	if !ok {
		return false
	}
	if elems, ok := got.([]any); ok {
		return slices.ContainsFunc(elems, func(elem any) bool { return text(elem) == value })
	}
	return text(got) == value
}

// ExtraStrings returns the extra claims with the values that are not
// strings rendered as JSON.
func (c Claims) ExtraStrings() map[string]string {
	out := make(map[string]string, len(c.Extra))
	for name, value := range c.Extra {
		out[name] = text(value)
	}
	return out
}

func text(value any) string {
	if s, ok := value.(string); ok {
		return s
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(raw)
}

// Request describes the token to issue.
type Request struct {
	// Subject is the sub claim, anonymous when empty.
	Subject string
	// Audience is the aud claim, left out when empty. An empty entry is
	// refused.
	Audience []string
	// TTL is the validity of the token, between MinTTL and the maximum of
	// the Service. Zero means one minute, or the maximum when that is
	// shorter.
	TTL time.Duration
	// Claims are added to the registered ones, whose names they cannot
	// use in any letter case.
	Claims map[string]any
}

// Service issues tokens signed with a Key and validates them against it and,
// with WithRemoteKeys, against the keys of a remote JWKS.
type Service struct {
	key      *Key
	remote   *RemoteKeys
	issuer   string
	audience string
	maxTTL   time.Duration
	parser   *jwt.Parser
}

// Option configures a Service. The options do not check their values, the
// caller does.
type Option func(*Service)

// WithIssuer sets the iss claim of the issued tokens, which is also the one
// required of the validated tokens. It must not be empty: the issuer would
// not be checked.
func WithIssuer(issuer string) Option {
	return func(s *Service) { s.issuer = issuer }
}

// WithMaxTTL sets the longest validity a token can be requested with, which
// must be MinTTL or more.
func WithMaxTTL(maxTTL time.Duration) Option {
	return func(s *Service) { s.maxTTL = maxTTL }
}

// WithRemoteKeys makes Validate also accept the tokens signed by a key of
// remote, which can be nil. Validate then rejects the tokens signed with the
// key built into podinfo, which anyone can sign with: a Service that has no
// other key accepts the tokens of remote only, see RemoteOnly. The Service
// does not close remote.
func WithRemoteKeys(remote *RemoteKeys) Option {
	return func(s *Service) { s.remote = remote }
}

// WithAudience sets the audience every validated token must have, none when
// empty.
func WithAudience(audience string) Option {
	return func(s *Service) { s.audience = audience }
}

// NewService returns a Service that signs and validates with key, with
// DefaultIssuer and DefaultMaxTTL unless opts change them.
func NewService(key *Key, opts ...Option) *Service {
	s := &Service{key: key, issuer: DefaultIssuer, maxTTL: DefaultMaxTTL}
	for _, opt := range opts {
		opt(s)
	}
	s.parser = jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg(), jwt.SigningMethodRS256.Alg(), jwt.SigningMethodES256.Alg()}),
		jwt.WithIssuer(s.issuer),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(leeway),
	)
	return s
}

// RemoteOnly reports whether Validate rejects the tokens the Service issues:
// it signs with the key built into podinfo, from DemoKey or from a secret or
// a key file with the same bytes, and WithRemoteKeys gave it the keys of
// another issuer. A key that the built-in one replaced less than a minute
// ago is still accepted.
func (s *Service) RemoteOnly() bool {
	return s.remote != nil && s.key.demo()
}

// Issue returns a signed token for req and its claims: iss, sub, iat, exp,
// aud when requested, and the extra claims. The error wraps ErrInvalidRequest
// when req is at fault.
func (s *Service) Issue(req Request) (string, *Claims, error) {
	ttl, err := s.ttl(req.TTL)
	if err != nil {
		return "", nil, err
	}
	if slices.Contains(req.Audience, "") {
		return "", nil, fmt.Errorf("%w: an audience is empty", ErrInvalidRequest)
	}
	for name := range req.Claims {
		if name == "" {
			return "", nil, fmt.Errorf("%w: a claim has no name", ErrInvalidRequest)
		}
		if reserved(name) {
			return "", nil, fmt.Errorf("%w: the claim %s is reserved", ErrInvalidRequest, name)
		}
	}

	now := time.Now()
	claims := &Claims{
		Issuer:    s.issuer,
		Subject:   cmp.Or(req.Subject, anonymous),
		Audience:  req.Audience,
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(ttl)),
		Extra:     req.Claims,
	}
	signed, err := s.key.sign(claims)
	if err != nil {
		return "", nil, err
	}
	return signed, claims, nil
}

func (s *Service) ttl(requested time.Duration) (time.Duration, error) {
	switch {
	case requested == 0:
		return min(defaultTTL, s.maxTTL), nil
	case requested < MinTTL:
		return 0, fmt.Errorf("%w: the ttl %s is shorter than %s", ErrInvalidRequest, requested, MinTTL)
	case requested > s.maxTTL:
		return 0, fmt.Errorf("%w: the ttl %s is longer than %s", ErrInvalidRequest, requested, s.maxTTL)
	}
	return requested, nil
}

// Validate returns the claims of token when it is signed by the Service's key
// with the algorithm of that key, has the issuer of the Service, was not
// issued in the future and has not expired, give or take five seconds. A
// token with a date that cannot be written as RFC 3339 is refused.
//
// A token that no key of the Service verifies is checked in the same way
// against the remote keys. With remote keys the key built into podinfo
// verifies nothing. When the token names a kid the remote keys lack, Validate
// can wait up to three seconds, or until ctx ends, for them to be fetched
// again.
//
// The error wraps ErrAudience when the token is valid but lacks the audience
// of WithAudience.
func (s *Service) Validate(ctx context.Context, token string) (*Claims, error) {
	claims := &Claims{}
	_, err := s.parser.ParseWithClaims(token, claims, s.key.verification(s.remote != nil))
	if s.remote != nil && errors.Is(err, jwt.ErrTokenSignatureInvalid) {
		claims = &Claims{}
		_, err = s.parser.ParseWithClaims(token, claims, s.remote.verification(ctx))
	}
	if err != nil {
		return nil, err
	}
	for _, date := range []*jwt.NumericDate{claims.ExpiresAt, claims.IssuedAt, claims.NotBefore} {
		if date == nil {
			continue
		}
		if _, err := date.Time.MarshalJSON(); err != nil {
			return nil, errDateRange
		}
	}
	if s.audience != "" && !claims.HasAudience(s.audience) {
		return nil, fmt.Errorf("%w %q", ErrAudience, s.audience)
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
