// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"go.uber.org/zap"

	"github.com/stefanprodan/podinfo/v7/pkg/token"
	"github.com/stefanprodan/podinfo/v7/pkg/version"
)

func newFlagSet() *pflag.FlagSet {
	fs := pflag.NewFlagSet("default", pflag.ContinueOnError)
	fs.String("host", "", "Host to bind service to")
	fs.String("prefix", "/", "URL path prefix for HTTP routes")
	fs.Int("port", 9898, "HTTP port to bind service to")
	fs.Int("secure-port", 0, "HTTPS port")
	fs.Int("port-metrics", 0, "metrics port")
	fs.Int("grpc-port", 0, "gRPC port")
	fs.String("grpc-service-name", "podinfo", "gRPC service name")
	fs.Bool("grpc-tls", false, "serve gRPC with TLS from --cert-path, or with SPIFFE mTLS")
	fs.StringSlice("grpc-backend-url", []string{}, "gRPC backend service URL, grpc://host:port or grpcs://host:port for TLS")
	fs.Duration("grpc-client-timeout", 2*time.Minute, "gRPC backend call timeout, 0 means no timeout")
	fs.String("level", "info", "log level debug, info, warn, error, fatal or panic")
	fs.StringSlice("backend-url", []string{}, "backend service URL")
	fs.Duration("http-client-timeout", 2*time.Minute, "HTTP backend call timeout, 0 means no timeout")
	fs.Duration("http-client-dial-timeout", 2*time.Second, "HTTP backend DNS lookup and connect timeout, 0 leaves it to the OS")
	fs.Duration("http-server-timeout", 30*time.Second, "server read and write timeout")
	fs.Duration("server-shutdown-timeout", 5*time.Second, "server graceful shutdown timeout")
	fs.String("data-path", "/data", "data local path")
	fs.String("config-path", "", "config dir path")
	fs.String("cert-path", "/data/cert", "certificate path for the HTTPS port and the gRPC port with --grpc-tls")
	fs.String("spiffe-endpoint-socket", "", "SPIFFE Workload API address, enables mTLS on the HTTPS port")
	fs.StringSlice("spiffe-authorized-ids", []string{}, "SPIFFE IDs allowed to connect, any in the trust domain when empty")
	fs.Bool("spiffe-backend-mtls", false, "call https and grpcs backends with SPIFFE mTLS, requires --spiffe-endpoint-socket")
	fs.StringSlice("spiffe-backend-ids", []string{}, "SPIFFE IDs accepted from backends, any in the trust domain when empty")
	fs.String("artifact-path", "./kustomize", "directory served as a tar.gz at /artifact; empty disables the route")
	fs.String("config", "config.yaml", "config file name")
	fs.String("node-name", "", "Kubernetes node name, left out of the API when empty")
	fs.String("ui-path", "", "deprecated, directory with an index.html page that replaces the embedded UI")
	fs.String("ui-logo", "", "UI logo URL, defaults to the embedded image")
	fs.String("ui-color", "#1f4e8c", "UI color")
	fs.String("ui-message", "greetings from podinfo", "UI message")
	fs.Bool("h2c", false, "serve HTTP/2 without TLS (h2c) on the HTTP port")
	fs.Bool("random-delay", false, "random delay for API calls")
	fs.String("random-delay-unit", "s", "random delay unit, s (seconds) or ms (milliseconds)")
	fs.Int("random-delay-min", 0, "random delay min")
	fs.Int("random-delay-max", 5, "random delay max, excluded")
	fs.Bool("random-error", false, "1/3 chances of a random response error")
	fs.Bool("unhealthy", false, "never become healthy")
	fs.Bool("unready", false, "start not ready until POST /readyz/enable")
	fs.Int("stress-cpu", 0, "number of CPU cores to load at 100%")
	fs.Int("stress-memory", 0, "MB of data to load into memory")
	fs.String("cache-server", "", "Redis or Valkey URL, rediss:// or valkeys:// for TLS")
	fs.Bool("cache-cluster", false, "cache cluster mode, implied by more than one --cache-server address")
	fs.String("cache-sentinel-primary", "", "Sentinel primary name, makes the --cache-server addresses the Sentinels")
	fs.String("cache-ca-file", "", "PEM CA bundle for the cache server certificate")
	fs.String("cache-cert-path", "", "cache client tls.crt and tls.key directory, requires rediss:// or valkeys://")
	fs.String("jwt-key-file", "", "JWT signing key file, HMAC or PEM (RSA, EC P-256), replaces PODINFO_JWT_SECRET")
	fs.String("jwt-issuer", token.DefaultIssuer, "iss claim of the issued JWT tokens, required of the validated ones")
	fs.Duration("jwt-max-ttl", token.DefaultMaxTTL, "longest lifetime a JWT token can be requested with, at least 1s")
	fs.String("jwt-jwks-url", "", "JWKS URL of another issuer whose keys also validate JWT tokens")
	fs.Duration("jwt-jwks-refresh", token.DefaultJWKSRefresh, "interval between two fetches of --jwt-jwks-url, at least 10s")
	fs.String("jwt-audience", "", "audience (aud) every validated JWT token must have")
	fs.String("otel-service-name", "", "deprecated, use OTEL_SERVICE_NAME")
	fs.BoolP("version", "v", false, "get version number")
	return fs
}

// applyDefaults replaces the default of each flag in defaults. The flags are
// left unchanged, so viper still ranks the environment and the config file
// above them.
func applyDefaults(fs *pflag.FlagSet, defaults []flagDefault) error {
	for _, d := range defaults {
		f := fs.Lookup(d.name)
		if f == nil {
			return fmt.Errorf("WithDefault: unknown flag %q", d.name)
		}
		var err error
		if sv, ok := f.Value.(pflag.SliceValue); ok {
			var values []string
			if values, err = readCSV(d.value); err == nil {
				// Replace, unlike Set, lets the command line replace the list
				// instead of appending to it.
				err = sv.Replace(values)
			}
		} else {
			err = f.Value.Set(d.value)
		}
		if err != nil {
			return fmt.Errorf("WithDefault: invalid value %q for --%s: %w", d.value, d.name, err)
		}
		f.DefValue = f.Value.String()
	}
	return nil
}

func readCSV(value string) ([]string, error) {
	values, err := csv.NewReader(strings.NewReader(value)).Read()
	if errors.Is(err, io.EOF) {
		return []string{}, nil
	}
	return values, err
}

func loadConfig(fs *pflag.FlagSet) (*viper.Viper, error) {
	v := viper.New()
	if err := v.BindPFlags(fs); err != nil {
		return nil, err
	}
	v.RegisterAlias("backendUrl", "backend-url")
	hostname, _ := os.Hostname()
	v.SetDefault("cache-username", "")
	v.SetDefault("cache-password", "")
	v.SetDefault("cache-sentinel-password", "")
	v.Set("hostname", hostname)
	v.Set("version", version.VERSION)
	v.Set("revision", version.REVISION)
	v.SetEnvPrefix("PODINFO")
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	v.AutomaticEnv()

	if _, fileErr := os.Stat(filepath.Join(v.GetString("config-path"), v.GetString("config"))); fileErr == nil {
		v.SetConfigName(strings.Split(v.GetString("config"), ".")[0])
		v.AddConfigPath(v.GetString("config-path"))
		if readErr := v.ReadInConfig(); readErr != nil {
			fmt.Printf("Error reading config file, %v\n", readErr)
		}
	}

	if v.GetString("ui-logo") == "" {
		v.Set("ui-logo", path.Join("/", v.GetString("prefix"), "ui/cuddle_clap.gif"))
	}

	return v, nil
}

func validateRandomDelay(v *viper.Viper, logger *zap.Logger) {
	if v.GetInt("random-delay-min") < 0 || v.GetInt("random-delay-max") < 0 {
		logger.Panic("`--random-delay-min` and `--random-delay-max` should not be negative")
	}
	if v.GetInt("random-delay-max") < v.GetInt("random-delay-min") {
		logger.Panic("`--random-delay-max` should be greater than `--random-delay-min`")
	}
	if unit := v.GetString("random-delay-unit"); unit != "s" && unit != "ms" {
		logger.Panic("`random-delay-unit` accepted values are: s|ms")
	}
}

// resetInvalidPorts restores the flag value of the ports that are not
// integers, as Kubernetes service links set variables such as
// PODINFO_GRPC_PORT=tcp://10.0.0.1:9999 for a Service named podinfo-grpc.
func resetInvalidPorts(v *viper.Viper, fs *pflag.FlagSet, names ...string) {
	for _, name := range names {
		if _, err := strconv.Atoi(v.GetString(name)); err != nil {
			port, _ := fs.GetInt(name)
			v.Set(name, strconv.Itoa(port))
		}
	}
}
