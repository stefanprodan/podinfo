// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"

	"github.com/stefanprodan/podinfo/v7/pkg/app"
)

func main() {
	os.Exit(app.Run(os.Args[1:]))
}
