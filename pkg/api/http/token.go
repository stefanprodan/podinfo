// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"net/http"
	"time"

	"github.com/stefanprodan/podinfo/pkg/token"
)

// Token godoc
// @Summary Generate JWT token
// @Description issues a JWT token valid for one minute for the name in the request body, anonymous when empty
// @Tags HTTP API
// @Accept plain
// @Produce json
// @Param name body string false "name set in the token"
// @Router /token [post]
// @Success 200 {object} http.TokenResponse
// @Failure 400 {object} http.ErrorMessage "invalid request body"
// @Failure 413 {object} http.ErrorMessage "request body too large"
// @Failure 500 {object} http.ErrorMessage "token signing failed"
func (s *Server) tokenGenerateHandler(w http.ResponseWriter, r *http.Request) {
	body, ok := s.readLimitedBody(w, r)
	if !ok {
		return
	}
	defer r.Body.Close()

	user := "anonymous"
	if len(body) > 0 {
		user = string(body)
	}

	signed, claims, err := s.tokens.Issue(user)
	if err != nil {
		s.ErrorResponse(w, r, err.Error(), http.StatusInternalServerError)
		return
	}

	s.JSONResponse(w, r, TokenResponse{
		Token:     signed,
		ExpiresAt: claims.ExpiresAt.Time,
	})
}

// TokenValidate godoc
// @Summary Validate JWT token
// @Description validates the JWT token and returns its name and expiry
// @Tags HTTP API
// @Produce json
// @Param Authorization header string true "Bearer token"
// @Router /token/validate [get]
// @Success 200 {object} http.TokenValidationResponse
// @Failure 401 {object} http.ErrorMessage "invalid or missing token"
// Generate: JWT=$(curl -s -d 'test' localhost:9898/token | jq -r .token)
// Validate: curl -H "Authorization: Bearer ${JWT}" localhost:9898/token/validate
func (s *Server) tokenValidateHandler(w http.ResponseWriter, r *http.Request) {
	bearer, ok := token.Bearer(r.Header.Get("Authorization"))
	if !ok {
		s.ErrorResponse(w, r, "authorization bearer header required", http.StatusUnauthorized)
		return
	}

	claims, err := s.tokens.Validate(bearer)
	if err != nil {
		s.ErrorResponse(w, r, err.Error(), http.StatusUnauthorized)
		return
	}

	s.JSONResponse(w, r, TokenValidationResponse{
		TokenName: claims.Name,
		ExpiresAt: claims.ExpiresAt.Time,
	})
}

// TokenResponse is the body of POST /token.
type TokenResponse struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// TokenValidationResponse is the body of GET /token/validate.
type TokenValidationResponse struct {
	TokenName string    `json:"token_name"`
	ExpiresAt time.Time `json:"expires_at"`
}
