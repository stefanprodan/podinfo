// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"net/http"
	"os"

	"github.com/stefanprodan/podinfo/v7/pkg/telemetry"
)

// Panic godoc
// @Summary Panic
// @Description crashes the process with exit code 255
// @Tags HTTP API
// @Router /panic [get]
func (s *Server) panicHandler(_ http.ResponseWriter, r *http.Request) {
	s.logger.Info("Panic command received", telemetry.Context(r.Context()))
	os.Exit(255)
}
