// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"net/http"
	"time"
)

// UptimeResponse is the body of GET /uptime.
type UptimeResponse struct {
	// StartedAt is when the HTTP server was created, in UTC.
	StartedAt time.Time `json:"started_at"`
	// Uptime is the time since StartedAt as a Go duration rounded to the second.
	Uptime string `json:"uptime" example:"1h2m3s"`
	// Seconds is the time since StartedAt in whole seconds.
	Seconds int64 `json:"seconds" example:"3723"`
}

// Uptime godoc
// @Summary Uptime
// @Description returns the time since the podinfo server started
// @Tags HTTP API
// @Produce json
// @Router /uptime [get]
// @Success 200 {object} http.UptimeResponse
func (s *Server) uptimeHandler(w http.ResponseWriter, r *http.Request) {
	uptime := time.Since(s.startedAt)
	s.JSONResponse(w, r, UptimeResponse{
		StartedAt: s.startedAt.UTC(),
		Uptime:    uptime.Round(time.Second).String(),
		Seconds:   int64(uptime / time.Second),
	})
}
