// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package http

import (
	"os"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric/noop"
)

// TestMain sets the global meter provider before any test opens a cache.
// The first otel.SetMeterProvider hands the callbacks registered on the
// global meter to the new provider, and deadlocks with a redisotel goroutine
// that unregisters them when a cache of an earlier test closes.
func TestMain(m *testing.M) {
	otel.SetMeterProvider(noop.NewMeterProvider())
	os.Exit(m.Run())
}
