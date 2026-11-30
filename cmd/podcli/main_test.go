// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"io"
	"strings"
	"testing"
)

func TestUnknownSubcommand(t *testing.T) {
	t.Cleanup(func() {
		rootCmd.SetArgs(nil)
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
	})
	rootCmd.SetOut(io.Discard)
	rootCmd.SetErr(io.Discard)

	for _, tt := range []struct {
		args string
		want string
	}{
		{"bogus", `unknown command "bogus" for "podcli"`},
		{"check", "podcli check requires a command"},
		{"check https localhost:9898/readyz", `unknown command "https" for "podcli check"`},
		{"echo", "podcli echo requires a command"},
		{"echo https localhost:9898/echo", `unknown command "https" for "podcli echo"`},
	} {
		t.Run(tt.args, func(t *testing.T) {
			rootCmd.SetArgs(strings.Fields(tt.args))
			err := rootCmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got error %v, want one containing %q", err, tt.want)
			}
		})
	}

	for _, args := range []string{"check --help", "echo --help"} {
		t.Run(args, func(t *testing.T) {
			rootCmd.SetArgs(strings.Fields(args))
			if err := rootCmd.Execute(); err != nil {
				t.Errorf("got error %v, want none", err)
			}
		})
	}
}
