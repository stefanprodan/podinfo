// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"net/http"
)

// JWKS godoc
// @Summary JSON Web Key Set
// @Description returns the public keys that validate the JWT tokens, the current one and the ones replaced less than a minute ago, or no keys when the tokens are signed with an HMAC key
// @Tags HTTP API
// @Produce json
// @Router /.well-known/jwks.json [get]
// @Router /.well-known/jwks.json [head]
// @Success 200 {object} token.JWKS "the key set, no body for HEAD"
func (s *Server) jwksHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "max-age=60")
	s.JSONResponse(w, r, s.tokens.JWKS())
}
