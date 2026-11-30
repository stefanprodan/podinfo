// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"go.uber.org/zap"
)

var rootCmd = &cobra.Command{
	Use:   "podcli",
	Short: "podinfo command line",
	Long: `
podinfo command line utilities`,
}

var (
	logger *zap.Logger
)

// requireSubcommand is the RunE of a command that only groups subcommands.
// Cobra otherwise prints the help and succeeds, so a mistyped probe would pass.
func requireSubcommand(cmd *cobra.Command, _ []string) error {
	return fmt.Errorf("%s requires a command", cmd.CommandPath())
}

func main() {
	var err error
	logger, err = zap.NewDevelopment()
	if err != nil {
		log.Fatalf("can't initialize zap logger: %v", err)
	}

	rootCmd.SetArgs(os.Args[1:])
	err = rootCmd.Execute()
	_ = logger.Sync()
	if err != nil {
		e := err.Error()
		fmt.Println(strings.ToUpper(e[:1]) + e[1:])
		os.Exit(1)
	}
}
