// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/pflag"
	"go.uber.org/zap"
	go_grpc "google.golang.org/grpc"
	"google.golang.org/grpc/health"

	"github.com/stefanprodan/podinfo/v7/pkg/api/grpc"
	"github.com/stefanprodan/podinfo/v7/pkg/api/http"
	"github.com/stefanprodan/podinfo/v7/pkg/keypair"
	"github.com/stefanprodan/podinfo/v7/pkg/signals"
	"github.com/stefanprodan/podinfo/v7/pkg/store"
	"github.com/stefanprodan/podinfo/v7/pkg/telemetry"
	"github.com/stefanprodan/podinfo/v7/pkg/token"
	"github.com/stefanprodan/podinfo/v7/pkg/version"
)

// Option configures Run.
type Option func(*options)

type options struct {
	defaults []flagDefault
}

type flagDefault struct {
	name, value string
}

// WithDefault sets the default of the flag name, without the leading dashes,
// to value, written as on the command line; a list flag takes comma-separated
// values. The flag, its PODINFO_ environment variable and the config file
// still override it, and --help shows it. Run fails if no flag has that name
// or the value is not valid for it.
func WithDefault(name, value string) Option {
	return func(o *options) {
		o.defaults = append(o.defaults, flagDefault{name: name, value: value})
	}
}

// Run runs podinfo with the command-line arguments args, without the program
// name, until SIGINT or SIGTERM, and returns the exit code: 0 after a
// graceful shutdown, --help or --version, 2 for invalid flags and 1 for an
// invalid option. Run handles the signals, so a process calls it once. An
// invalid configuration found after the logger starts, such as an unreadable
// TLS key pair or JWT key, is logged and exits the process with code 1.
func Run(args []string, opts ...Option) int {
	fs, code := parseFlags(args, opts)
	if fs == nil {
		return code
	}
	return serve(fs)
}

// parseFlags returns the parsed flags, or nil and the exit code when Run
// stops before serving: for --help, --version, and invalid flags or options.
func parseFlags(args []string, opts []Option) (*pflag.FlagSet, int) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}

	fs := newFlagSet()
	if err := applyDefaults(fs, o.defaults); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %s\n", err.Error())
		return nil, 1
	}

	err := fs.Parse(args)
	switch {
	case errors.Is(err, pflag.ErrHelp):
		return nil, 0
	case err != nil:
		fmt.Fprintf(os.Stderr, "Error: %s\n\n", err.Error())
		fs.PrintDefaults()
		return nil, 2
	}
	if v, _ := fs.GetBool("version"); v {
		fmt.Println(version.VERSION)
		return nil, 0
	}
	return fs, 0
}

func serve(fs *pflag.FlagSet) int {
	v, err := loadConfig(fs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error binding flags: %s\n", err.Error())
		return 1
	}

	level, err := parseLevel(v.GetString("level"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error initializing logger: %s\n", err.Error())
		return 1
	}
	stderrLogger := initZap(level, nil)
	defer stderrLogger.Sync()

	// configure OpenTelemetry from the OTEL_* environment variables
	otelServiceName := v.GetString("otel-service-name")
	if otelServiceName != "" {
		stderrLogger.Warn("--otel-service-name is deprecated, use OTEL_SERVICE_NAME")
	}
	if v.GetString("ui-path") != "" {
		stderrLogger.Warn("--ui-path is deprecated, the UI is embedded in the binary")
	}
	tel, err := telemetry.Setup(context.Background(), otelServiceName, stderrLogger)
	if err != nil {
		stderrLogger.Error("OpenTelemetry setup failed, telemetry disabled", zap.Error(err))
	}
	shutdownTimeout := v.GetDuration("server-shutdown-timeout")
	defer shutdownTelemetry(tel, shutdownTimeout, stderrLogger)

	logger := withTelemetry(level, tel, shutdownTimeout, os.Exit)
	stdLog := zap.RedirectStdLog(logger)
	defer stdLog()

	beginStressTest(v.GetInt("stress-cpu"), v.GetInt("stress-memory"), logger)

	resetInvalidPorts(v, fs, "port", "secure-port", "grpc-port", "port-metrics")

	validateRandomDelay(v, logger)

	var grpcCfg grpc.Config
	if err := v.Unmarshal(&grpcCfg); err != nil {
		logger.Panic("config unmarshal failed", zap.Error(err))
	}

	var srvCfg http.Config
	if err := v.Unmarshal(&srvCfg); err != nil {
		logger.Panic("config unmarshal failed", zap.Error(err))
	}

	logger.Info("Starting podinfo",
		zap.String("version", v.GetString("version")),
		zap.String("revision", v.GetString("revision")),
		zap.String("port", srvCfg.Port),
	)

	if err := store.Sweep(srvCfg.DataPath); err != nil {
		logger.Warn("removing the temporary store files failed", zap.Error(err), zap.String("path", srvCfg.DataPath))
	}

	srv, err := http.NewServer(&srvCfg, logger)
	if err != nil {
		logger.Fatal("invalid HTTP server config", zap.Error(err))
	}

	var keyPair *keypair.KeyPair
	if srv.SPIFFESource() == nil && (srvCfg.SecurePort != "0" || (grpcCfg.Port > 0 && grpcCfg.TLS)) {
		keyPair, err = keypair.New(srvCfg.CertPath, logger)
		if err != nil {
			logger.Fatal("loading the TLS key pair failed", zap.Error(err), zap.String("path", srvCfg.CertPath))
		}
		srv.SetKeyPair(keyPair)
	}

	tokenOpts := tokenOptions(v, logger)
	jwtKey := loadJWTKey(v, logger)
	logger.Info("loaded the JWT signing key", jwtKey.LogFields()...)
	remoteKeys := loadRemoteJWKS(v, logger)
	tokens := token.NewService(jwtKey, append(tokenOpts, token.WithRemoteKeys(remoteKeys))...)
	logRemoteOnly(tokens, logger)
	srv.SetTokenService(tokens)

	var grpcSrv *grpc.Server
	var grpcServer *go_grpc.Server
	var grpcHealth *health.Server
	if grpcCfg.Port == 0 && len(grpcCfg.BackendURL) > 0 {
		logger.Fatal("--grpc-backend-url requires --grpc-port")
	}
	if grpcCfg.Port == 0 && grpcCfg.TLS {
		logger.Fatal("--grpc-tls requires --grpc-port")
	}
	if grpcCfg.Port > 0 {
		grpcSrv = grpc.NewServer(&grpcCfg, logger)
		grpcSrv.SetSPIFFESource(srv.SPIFFESource())
		grpcSrv.SetKeyPair(keyPair)
		grpcSrv.SetTokenService(tokens)
		grpcSrv.SetCache(srv.Cache())
		grpcSrv.SetTracker(srv.Tracker())
		grpcSrv.SetFaultInjection(srv.FaultInjectionEnabled)
		grpcServer, grpcHealth = grpcSrv.ListenAndServe()
		srv.SetReadyListener(grpcSrv.SetReady)
	}

	httpServer, httpsServer, healthy, ready := srv.ListenAndServe()

	stopCh := signals.SetupSignalHandler()
	drainDelay := 3 * time.Second
	if v.GetString("level") == "debug" {
		drainDelay = 0
	}
	sd := signals.NewShutdown(srvCfg.ServerShutdownTimeout, drainDelay, logger)
	sd.SetBeforeShutdown(srv.Stop)
	sd.Graceful(stopCh, httpServer, httpsServer, grpcServer, grpcHealth, healthy, ready)
	if grpcSrv != nil {
		if err := grpcSrv.Close(); err != nil {
			logger.Warn("closing the gRPC backend connections failed", zap.Error(err))
		}
	}
	if err := srv.Close(); err != nil {
		logger.Warn("releasing HTTP server resources failed", zap.Error(err))
	}
	if keyPair != nil {
		if err := keyPair.Close(); err != nil {
			logger.Warn("closing the TLS key pair watcher failed", zap.Error(err))
		}
	}
	if err := jwtKey.Close(); err != nil {
		logger.Warn("closing the JWT signing key watcher failed", zap.Error(err))
	}
	remoteKeys.Close()
	return 0
}
