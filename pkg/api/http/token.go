// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/stefanprodan/podinfo/v7/pkg/token"
)

// Token godoc
// @Summary Generate JWT token
// @Description issues a JWT token valid for one minute by default. A plain text body is the subject, anonymous when empty. A JSON body, sent with the Content-Type application/json, sets the subject, the audience, the lifetime and extra claims.
// @Tags HTTP API
// @Accept plain,json
// @Produce json
// @Param request body http.TokenRequest false "the subject as plain text, or a JSON object"
// @Router /token [post]
// @Success 200 {object} http.TokenResponse
// @Failure 400 {object} http.ErrorMessage "invalid request body, ttl out of range, empty audience or reserved claim name"
// @Failure 413 {object} http.ErrorMessage "request body too large"
// @Failure 500 {object} http.ErrorMessage "token signing failed"
func (s *Server) tokenGenerateHandler(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readLimitedBody(w, r)
	if !ok {
		return
	}
	defer r.Body.Close()

	req := token.Request{Subject: string(body)}
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType == "application/json" {
		var err error
		if req, err = decodeTokenRequest(body); err != nil {
			msg := err.Error()
			if !errors.Is(err, token.ErrInvalidRequest) {
				msg = "invalid request body: " + msg
			}
			s.ErrorResponse(w, r, msg, http.StatusBadRequest)
			return
		}
	}

	signed, claims, err := s.tokens.Issue(req)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, token.ErrInvalidRequest) {
			code = http.StatusBadRequest
		}
		s.ErrorResponse(w, r, err.Error(), code)
		return
	}

	s.JSONResponse(w, r, TokenResponse{
		Token:     signed,
		ExpiresAt: claims.ExpiresAt.Time,
	})
}

// decodeTokenRequest reads the JSON form of the token request, where an
// empty body stands for an empty object. A ttl it refuses wraps
// token.ErrInvalidRequest, like the ones Issue refuses.
func decodeTokenRequest(body []byte) (token.Request, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return token.Request{}, nil
	}
	var in TokenRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return token.Request{}, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return token.Request{}, errors.New("unexpected data after the JSON object")
	}

	req := token.Request{Subject: in.Sub, Audience: in.Aud, Claims: in.Claims}
	if in.TTL != "" {
		ttl, err := time.ParseDuration(in.TTL)
		if err != nil {
			return token.Request{}, fmt.Errorf("%w: the ttl %q is not a valid duration", token.ErrInvalidRequest, in.TTL)
		}
		if ttl == 0 {
			return token.Request{}, fmt.Errorf("%w: the ttl %s is shorter than %s", token.ErrInvalidRequest, ttl, token.MinTTL)
		}
		req.TTL = ttl
	}
	return req, nil
}

// TokenValidate godoc
// @Summary Validate JWT token
// @Description validates the JWT token and returns its claims. The aud and claim parameters name an audience and claims the token must have.
// @Tags HTTP API
// @Produce json
// @Param Authorization header string true "Bearer token"
// @Param aud query []string false "audience the token must have, ignored when empty" collectionFormat(multi)
// @Param claim query []string false "claim the token must have, as name:value" collectionFormat(multi)
// @Router /token/validate [get]
// @Success 200 {object} http.TokenValidationResponse
// @Failure 400 {object} http.ErrorMessage "claim parameter not in the name:value form"
// @Failure 401 {object} http.ErrorMessage "invalid or missing token"
// @Header 401 {string} WWW-Authenticate "Bearer"
// @Failure 403 {object} http.ErrorMessage "valid token without a required audience or claim"
// Generate: JWT=$(curl -s -d 'test' localhost:9898/token | jq -r .token)
// Validate: curl -H "Authorization: Bearer ${JWT}" localhost:9898/token/validate
func (s *Server) tokenValidateHandler(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	type pair struct{ name, value string }
	required := make([]pair, 0, len(query["claim"]))
	for _, param := range query["claim"] {
		name, value, ok := strings.Cut(param, ":")
		if !ok || name == "" {
			s.ErrorResponse(w, r, fmt.Sprintf("the claim parameter %q is not in the name:value form", param), http.StatusBadRequest)
			return
		}
		required = append(required, pair{name, value})
	}

	bearer, ok := token.Bearer(r.Header.Get("Authorization"))
	if !ok {
		s.unauthorized(w, r, "authorization bearer header required")
		return
	}

	claims, err := s.tokens.Validate(r.Context(), bearer)
	if errors.Is(err, token.ErrAudience) {
		s.ErrorResponse(w, r, err.Error(), http.StatusForbidden)
		return
	}
	if err != nil {
		s.unauthorized(w, r, err.Error())
		return
	}

	for _, audience := range query["aud"] {
		if audience != "" && !claims.HasAudience(audience) {
			s.ErrorResponse(w, r, fmt.Sprintf("the token lacks the audience %q", audience), http.StatusForbidden)
			return
		}
	}
	for _, claim := range required {
		if !claims.HasClaim(claim.name, claim.value) {
			s.ErrorResponse(w, r, fmt.Sprintf("the token lacks the claim %s with the value %q", claim.name, claim.value), http.StatusForbidden)
			return
		}
	}

	resp := TokenValidationResponse{
		Sub:       claims.Subject,
		Iss:       claims.Issuer,
		Aud:       claims.Audience,
		ExpiresAt: claims.ExpiresAt.Time,
		Claims:    claims.Extra,
	}
	if claims.IssuedAt != nil {
		resp.IssuedAt = claims.IssuedAt.Time
	}
	if resp.Claims == nil {
		resp.Claims = map[string]any{}
	}
	s.JSONResponse(w, r, resp)
}

func (s *Server) unauthorized(w http.ResponseWriter, r *http.Request, msg string) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	s.ErrorResponse(w, r, msg, http.StatusUnauthorized)
}

// TokenRequest is the JSON body of POST /token, all its fields are optional.
type TokenRequest struct {
	// Sub is the subject, anonymous when empty.
	Sub string `json:"sub" example:"alice"`
	// Aud is the audience, a string or an array of strings.
	Aud jwt.ClaimStrings `json:"aud" swaggertype:"array,string" example:"backend"`
	// TTL is the lifetime as a Go duration of one second or more, one
	// minute when empty.
	TTL string `json:"ttl" example:"30s"`
	// Claims are added to the token, the registered claim names are refused.
	Claims map[string]any `json:"claims"`
}

// TokenResponse is the body of POST /token.
type TokenResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// TokenValidationResponse is the body of GET /token/validate.
type TokenValidationResponse struct {
	Sub       string    `json:"sub"`
	Iss       string    `json:"iss"`
	Aud       []string  `json:"aud,omitempty"`
	IssuedAt  time.Time `json:"issued_at,omitzero"`
	ExpiresAt time.Time `json:"expires_at"`
	// Claims holds the claims that are not registered ones.
	Claims map[string]any `json:"claims"`
}
