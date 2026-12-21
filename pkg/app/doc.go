// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

// Package app runs the podinfo server, for programs that build podinfo into
// their own binary instead of running cmd/podinfo.
//
// Run parses the podinfo flags, reads the PODINFO_* environment variables and
// the optional config file, and serves the HTTP, HTTPS, metrics and gRPC
// ports until SIGINT or SIGTERM, as the podinfo command does. WithDefault
// changes the default of a flag, so a service can ship its own UI message,
// ports or backends while flags, environment variables and the config file
// still override them.
//
// The binary reports the version and revision set in pkg/version, which a
// build can replace with -ldflags -X.
package app
