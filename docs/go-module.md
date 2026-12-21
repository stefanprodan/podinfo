# Podinfo as a Go Module

A service can build podinfo into its own binary, with its own name, version and defaults,
by importing the `github.com/stefanprodan/podinfo/v7` Go module:

```bash
go get github.com/stefanprodan/podinfo/v7@latest
```

```go
package main

import (
	"os"

	"github.com/stefanprodan/podinfo/v7/pkg/app"
)

func main() {
	os.Exit(app.Run(os.Args[1:],
		app.WithDefault("ui-message", "greetings from the weather station"),
		app.WithDefault("grpc-port", "9999"),
	))
}
```

`app.Run` is the podinfo command: it takes the same flags, `PODINFO_*` variables, config file and
`OTEL_*` variables, serves until SIGINT or SIGTERM and returns the exit code. It handles the signals,
so a program calls it once.

`app.WithDefault` replaces the default of a flag, named without the dashes. The value is written as
on the command line, with comma-separated values for list flags such as `backend-url`. The flag, its
`PODINFO_` variable and the config file still override it, and `--help` shows it. An unknown flag
or an invalid value makes `app.Run` return 1.

The service sets the version and revision reported by `/version`, `--version` and the API with
`-ldflags`:

```bash
go build -ldflags "-X github.com/stefanprodan/podinfo/v7/pkg/version.VERSION=1.2.3 \
  -X github.com/stefanprodan/podinfo/v7/pkg/version.REVISION=$(git rev-parse HEAD)" -o app .
```

## Versions

Every release since 7.1.0 has a `v7.x.y` Go module tag next to its `7.x.y` release tag. Require a
tagged version in `go.mod`: the binary records it, `go version -m app` shows it, and govulncheck and
image scanners such as Trivy compare it with the advisories. A binary built from a podinfo commit
records a pseudo-version such as `v7.1.1-0.20270101000000-abcdef123456`, and one built from a
release older than 7.1.0 records the module `github.com/stefanprodan/podinfo` at `v0.0.0-…`,
which scanners match against advisories that 7.x has fixed.
