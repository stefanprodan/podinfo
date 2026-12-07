// Copyright 2018 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"go.opentelemetry.io/contrib/bridges/otelzap"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/stefanprodan/podinfo/pkg/api/grpc"
	"github.com/stefanprodan/podinfo/pkg/api/http"
	"github.com/stefanprodan/podinfo/pkg/keypair"
	"github.com/stefanprodan/podinfo/pkg/signals"
	"github.com/stefanprodan/podinfo/pkg/store"
	"github.com/stefanprodan/podinfo/pkg/telemetry"
	"github.com/stefanprodan/podinfo/pkg/token"
	"github.com/stefanprodan/podinfo/pkg/version"
	go_grpc "google.golang.org/grpc"
	"google.golang.org/grpc/health"
)

func main() {
	fs := pflag.NewFlagSet("default", pflag.ContinueOnError)
	fs.String("host", "", "Host to bind service to")
	fs.String("prefix", "/", "URL path prefix for HTTP routes")
	fs.Int("port", 9898, "HTTP port to bind service to")
	fs.Int("secure-port", 0, "HTTPS port")
	fs.Int("port-metrics", 0, "metrics port")
	fs.Int("grpc-port", 0, "gRPC port")
	fs.String("grpc-service-name", "podinfo", "gRPC service name")
	fs.Bool("grpc-tls", false, "serve the gRPC port with TLS using the --cert-path certificate, or with SPIFFE mTLS when --spiffe-endpoint-socket is set")
	fs.StringSlice("grpc-backend-url", []string{}, "gRPC backend service URL, grpc://host:port or grpcs://host:port for TLS")
	fs.Duration("grpc-client-timeout", 2*time.Minute, "gRPC backend call timeout duration, 0 means no timeout")
	fs.String("level", "info", "log level debug, info, warn, error, fatal or panic")
	fs.StringSlice("backend-url", []string{}, "backend service URL")
	fs.Duration("http-client-timeout", 2*time.Minute, "HTTP backend call timeout duration, 0 means no timeout")
	fs.Duration("http-client-dial-timeout", 2*time.Second, "timeout of the DNS lookup and connect of the HTTP backend calls, 0 leaves it to the OS")
	fs.Duration("http-server-timeout", 30*time.Second, "server read and write timeout duration")
	fs.Duration("server-shutdown-timeout", 5*time.Second, "server graceful shutdown timeout duration")
	fs.String("data-path", "/data", "data local path")
	fs.String("config-path", "", "config dir path")
	fs.String("cert-path", "/data/cert", "certificate path for the HTTPS port and the gRPC port with --grpc-tls")
	fs.String("spiffe-endpoint-socket", "", "SPIFFE Workload API address, e.g. unix:///spiffe-workload-api/spire-agent.sock; when set, the HTTPS port uses SPIFFE mTLS instead of --cert-path")
	fs.StringSlice("spiffe-authorized-ids", []string{}, "SPIFFE IDs allowed to connect to the HTTPS port; when empty, any ID in the server's trust domain is allowed")
	fs.Bool("spiffe-backend-mtls", false, "call https and grpcs backends with SPIFFE mTLS; requires --spiffe-endpoint-socket")
	fs.StringSlice("spiffe-backend-ids", []string{}, "SPIFFE IDs accepted from https and grpcs backends; requires --spiffe-backend-mtls; when empty, any ID in the server's trust domain is accepted")
	fs.String("artifact-path", "./kustomize", "directory served as a tar.gz at /artifact; empty disables the route")
	fs.String("config", "config.yaml", "config file name")
	fs.String("node-name", "", "name of the Kubernetes node the pod runs on, left out of the API responses when empty")
	fs.String("ui-path", "", "deprecated, directory with an index.html page that replaces the embedded UI")
	fs.String("ui-logo", "", "UI logo URL, defaults to the embedded image")
	fs.String("ui-color", "#1f4e8c", "UI color")
	fs.String("ui-message", "greetings from podinfo", "UI message")
	fs.Bool("h2c", false, "serve HTTP/2 without TLS (h2c) on the HTTP port")
	fs.Bool("random-delay", false, "random delay for API calls, from --random-delay-min up to but not including --random-delay-max (0 to 4 seconds by default)")
	fs.String("random-delay-unit", "s", "random delay unit, s (seconds) or ms (milliseconds)")
	fs.Int("random-delay-min", 0, "min for random delay: 0 by default")
	fs.Int("random-delay-max", 5, "max for random delay: 5 by default")
	fs.Bool("random-error", false, "1/3 chances of a random response error")
	fs.Bool("unhealthy", false, "when set, healthy state is never reached")
	fs.Bool("unready", false, "when set, the pod starts not ready and stays so until POST /readyz/enable is called")
	fs.Int("stress-cpu", 0, "number of CPU cores with 100 load")
	fs.Int("stress-memory", 0, "MB of data to load into memory")
	fs.String("cache-server", "", "Redis or Valkey URL in the format 'redis://[user:password@]host:port[/db]', rediss:// for TLS, valkey:// and valkeys:// as aliases, more cluster nodes or Sentinels as '?addr=host:port' parameters")
	fs.Bool("cache-cluster", false, "connect to the cache in cluster mode, implied when --cache-server has more than one address")
	fs.String("cache-sentinel-primary", "", "name of the primary monitored by Sentinel (what Redis calls the master name); the --cache-server addresses are then the Sentinels")
	fs.String("cache-ca-file", "", "PEM CA bundle that verifies the cache server certificate instead of the system roots")
	fs.String("cache-cert-path", "", "directory with the tls.crt and tls.key client key pair presented to the cache server, a rotated pair is used for new connections; requires a rediss:// or valkeys:// --cache-server")
	fs.String("jwt-key-file", "", "file with the JWT signing key, an HMAC key of at least 32 bytes or a PEM private key (RSA or EC P-256), reloaded when it changes; replaces PODINFO_JWT_SECRET")
	fs.String("jwt-issuer", token.DefaultIssuer, "iss claim of the issued JWT tokens, required of the validated ones")
	fs.Duration("jwt-max-ttl", token.DefaultMaxTTL, "longest lifetime a JWT token can be requested with, at least 1s")
	fs.String("jwt-jwks-url", "", "http or https URL of the JSON Web Key Set of another issuer, whose RSA and EC P-256 keys validate JWT tokens in addition to the signing key")
	fs.Duration("jwt-jwks-refresh", token.DefaultJWKSRefresh, "interval between two fetches of --jwt-jwks-url, at least 10s")
	fs.String("jwt-audience", "", "audience (aud) every validated JWT token must have")
	fs.String("otel-service-name", "", "deprecated, use OTEL_SERVICE_NAME")

	versionFlag := fs.BoolP("version", "v", false, "get version number")

	err := fs.Parse(os.Args[1:])
	switch {
	case errors.Is(err, pflag.ErrHelp):
		os.Exit(0)
	case err != nil:
		fmt.Fprintf(os.Stderr, "Error: %s\n\n", err.Error())
		fs.PrintDefaults()
		os.Exit(2)
	case *versionFlag:
		fmt.Println(version.VERSION)
		os.Exit(0)
	}

	if err := loadConfig(fs); err != nil {
		fmt.Fprintf(os.Stderr, "Error binding flags: %s\n", err.Error())
		os.Exit(1)
	}

	level, err := parseLevel(viper.GetString("level"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error initializing logger: %s\n", err.Error())
		os.Exit(1)
	}
	stderrLogger := initZap(level, nil)
	defer stderrLogger.Sync()

	// configure OpenTelemetry from the OTEL_* environment variables
	otelServiceName := viper.GetString("otel-service-name")
	if otelServiceName != "" {
		stderrLogger.Warn("--otel-service-name is deprecated, use OTEL_SERVICE_NAME")
	}
	if viper.GetString("ui-path") != "" {
		stderrLogger.Warn("--ui-path is deprecated, the UI is embedded in the binary")
	}
	tel, err := telemetry.Setup(context.Background(), otelServiceName, stderrLogger)
	if err != nil {
		stderrLogger.Error("OpenTelemetry setup failed, telemetry disabled", zap.Error(err))
	}
	shutdownTimeout := viper.GetDuration("server-shutdown-timeout")
	defer shutdownTelemetry(tel, shutdownTimeout, stderrLogger)

	logger := withTelemetry(level, tel, shutdownTimeout, os.Exit)
	stdLog := zap.RedirectStdLog(logger)
	defer stdLog()

	beginStressTest(viper.GetInt("stress-cpu"), viper.GetInt("stress-memory"), logger)

	resetInvalidPorts(fs, "port", "secure-port", "grpc-port", "port-metrics")

	validateRandomDelay(logger)

	var grpcCfg grpc.Config
	if err := viper.Unmarshal(&grpcCfg); err != nil {
		logger.Panic("config unmarshal failed", zap.Error(err))
	}

	var srvCfg http.Config
	if err := viper.Unmarshal(&srvCfg); err != nil {
		logger.Panic("config unmarshal failed", zap.Error(err))
	}

	logger.Info("Starting podinfo",
		zap.String("version", viper.GetString("version")),
		zap.String("revision", viper.GetString("revision")),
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

	tokenOpts := tokenOptions(logger)
	jwtKey := loadJWTKey(logger)
	logger.Info("loaded the JWT signing key", jwtKey.LogFields()...)
	remoteKeys := loadRemoteJWKS(logger)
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
	if viper.GetString("level") == "debug" {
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
}

func loadConfig(fs *pflag.FlagSet) error {
	if err := viper.BindPFlags(fs); err != nil {
		return err
	}
	viper.RegisterAlias("backendUrl", "backend-url")
	hostname, _ := os.Hostname()
	viper.SetDefault("cache-username", "")
	viper.SetDefault("cache-password", "")
	viper.SetDefault("cache-sentinel-password", "")
	viper.Set("hostname", hostname)
	viper.Set("version", version.VERSION)
	viper.Set("revision", version.REVISION)
	viper.SetEnvPrefix("PODINFO")
	viper.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	viper.AutomaticEnv()

	if _, fileErr := os.Stat(filepath.Join(viper.GetString("config-path"), viper.GetString("config"))); fileErr == nil {
		viper.SetConfigName(strings.Split(viper.GetString("config"), ".")[0])
		viper.AddConfigPath(viper.GetString("config-path"))
		if readErr := viper.ReadInConfig(); readErr != nil {
			fmt.Printf("Error reading config file, %v\n", readErr)
		}
	}

	if viper.GetString("ui-logo") == "" {
		viper.Set("ui-logo", path.Join("/", viper.GetString("prefix"), "ui/cuddle_clap.gif"))
	}

	return nil
}

func loadJWTKey(logger *zap.Logger) *token.Key {
	if file := viper.GetString("jwt-key-file"); file != "" {
		key, err := token.NewFromFile(file, logger)
		if err != nil {
			logger.Fatal("loading the JWT signing key failed", zap.Error(err), zap.String("source", "--jwt-key-file"), zap.String("path", file))
		}
		return key
	}
	secret := viper.GetString("jwt-secret")
	if secret == "" {
		return token.DemoKey()
	}
	key, err := token.NewStatic(secret)
	if err != nil {
		source := "PODINFO_JWT_SECRET"
		if os.Getenv(source) == "" {
			source = "jwt-secret in the config file"
		}
		logger.Fatal("loading the JWT signing key failed", zap.Error(err), zap.String("source", source))
	}
	return key
}

// tokenOptions returns the token service options set by the JWT flags. The
// options take any value, so the flags are validated here.
func tokenOptions(logger *zap.Logger) []token.Option {
	issuer := viper.GetString("jwt-issuer")
	if issuer == "" {
		logger.Fatal("--jwt-issuer must not be empty")
	}
	maxTTL, err := time.ParseDuration(viper.GetString("jwt-max-ttl"))
	if err != nil {
		logger.Fatal("--jwt-max-ttl is not a valid duration", zap.String("value", viper.GetString("jwt-max-ttl")))
	}
	if maxTTL < token.MinTTL {
		logger.Fatal("--jwt-max-ttl must be at least "+token.MinTTL.String(), zap.Duration("value", maxTTL))
	}
	return []token.Option{token.WithIssuer(issuer), token.WithMaxTTL(maxTTL), token.WithAudience(viper.GetString("jwt-audience"))}
}

// loadRemoteJWKS starts fetching the key set of --jwt-jwks-url and returns
// nil when the flag is not set, in which case --jwt-jwks-refresh is ignored.
func loadRemoteJWKS(logger *zap.Logger) *token.RemoteKeys {
	rawURL := viper.GetString("jwt-jwks-url")
	if rawURL == "" {
		return nil
	}
	refresh, err := time.ParseDuration(viper.GetString("jwt-jwks-refresh"))
	if err != nil {
		logger.Fatal("--jwt-jwks-refresh is not a valid duration", zap.String("value", viper.GetString("jwt-jwks-refresh")))
	}
	if refresh < token.MinJWKSRefresh {
		logger.Fatal("--jwt-jwks-refresh must be at least "+token.MinJWKSRefresh.String(), zap.Duration("value", refresh))
	}
	keys, err := token.NewRemoteKeys(rawURL, refresh, logger)
	if err != nil {
		logger.Fatal("--jwt-jwks-url is not valid", zap.Error(err))
	}
	return keys
}

func logRemoteOnly(tokens *token.Service, logger *zap.Logger) {
	if tokens.RemoteOnly() {
		logger.Info("tokens signed with the built-in JWT key are not accepted because a remote JWKS is set")
	}
}

func validateRandomDelay(logger *zap.Logger) {
	if viper.GetInt("random-delay-min") < 0 || viper.GetInt("random-delay-max") < 0 {
		logger.Panic("`--random-delay-min` and `--random-delay-max` should not be negative")
	}
	if viper.GetInt("random-delay-max") < viper.GetInt("random-delay-min") {
		logger.Panic("`--random-delay-max` should be greater than `--random-delay-min`")
	}
	if unit := viper.GetString("random-delay-unit"); unit != "s" && unit != "ms" {
		logger.Panic("`random-delay-unit` accepted values are: s|ms")
	}
}

// resetInvalidPorts restores the flag value of the ports that are not
// integers, as Kubernetes service links set variables such as
// PODINFO_GRPC_PORT=tcp://10.0.0.1:9999 for a Service named podinfo-grpc.
func resetInvalidPorts(fs *pflag.FlagSet, names ...string) {
	for _, name := range names {
		if _, err := strconv.Atoi(viper.GetString(name)); err != nil {
			port, _ := fs.GetInt(name)
			viper.Set(name, strconv.Itoa(port))
		}
	}
}

func parseLevel(logLevel string) (zap.AtomicLevel, error) {
	var level zap.AtomicLevel
	switch logLevel {
	case "debug":
		level = zap.NewAtomicLevelAt(zapcore.DebugLevel)
	case "info":
		level = zap.NewAtomicLevelAt(zapcore.InfoLevel)
	case "warn":
		level = zap.NewAtomicLevelAt(zapcore.WarnLevel)
	case "error":
		level = zap.NewAtomicLevelAt(zapcore.ErrorLevel)
	case "fatal":
		level = zap.NewAtomicLevelAt(zapcore.FatalLevel)
	case "panic":
		level = zap.NewAtomicLevelAt(zapcore.PanicLevel)
	default:
		return level, fmt.Errorf("unknown log level %q", logLevel)
	}
	return level, nil
}

func initZap(level zap.AtomicLevel, loggerProvider *sdklog.LoggerProvider) *zap.Logger {
	zapEncoderConfig := zapcore.EncoderConfig{
		TimeKey:        "ts",
		LevelKey:       "level",
		NameKey:        "logger",
		CallerKey:      "caller",
		MessageKey:     "msg",
		StacktraceKey:  "stacktrace",
		LineEnding:     zapcore.DefaultLineEnding,
		EncodeLevel:    zapcore.LowercaseLevelEncoder,
		EncodeTime:     zapcore.ISO8601TimeEncoder,
		EncodeDuration: zapcore.SecondsDurationEncoder,
		EncodeCaller:   zapcore.ShortCallerEncoder,
	}

	cores := []zapcore.Core{
		telemetry.NewTraceIDCore(zapcore.NewCore(zapcore.NewJSONEncoder(zapEncoderConfig), zapcore.Lock(os.Stderr), level)),
	}
	if loggerProvider != nil {
		cores = append(cores, otelzap.NewCore("github.com/stefanprodan/podinfo",
			otelzap.WithLoggerProvider(loggerProvider),
		))
	}
	return zap.New(
		zapcore.NewSamplerWithOptions(zapcore.NewTee(cores...), time.Second, 100, 100),
		zap.ErrorOutput(zapcore.Lock(os.Stderr)),
		zap.AddCaller(),
		zap.AddStacktrace(zapcore.ErrorLevel),
		zap.IncreaseLevel(level),
	)
}

func withTelemetry(level zap.AtomicLevel, tel *telemetry.Telemetry, shutdownTimeout time.Duration, exit func(int)) *zap.Logger {
	return initZap(level, tel.LoggerProvider()).WithOptions(zap.WithFatalHook(tel.ExitHook(shutdownTimeout, exit)))
}

func shutdownTelemetry(tel *telemetry.Telemetry, timeout time.Duration, logger *zap.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := tel.Shutdown(ctx); err != nil {
		logger.Warn("OpenTelemetry shutdown failed", zap.Error(err))
	}
}

var stressMemoryPayload []byte

func beginStressTest(cpus int, mem int, logger *zap.Logger) {
	if cpus > 0 {
		logger.Info("starting CPU stress", zap.Int("cores", cpus))
		for range cpus {
			go func() {
				for {
					runtime.Gosched()
				}
			}()
		}
	}

	if mem > 0 {
		name := "/tmp/podinfo.data"
		f, err := os.Create(name)

		if err != nil {
			logger.Error("memory stress failed", zap.Error(err))
		}

		if err := f.Truncate(1000000 * int64(mem)); err != nil {
			logger.Error("memory stress failed", zap.Error(err))
		}

		stressMemoryPayload, err = os.ReadFile(name)
		_ = f.Close()
		_ = os.Remove(name)
		if err != nil {
			logger.Error("memory stress failed", zap.Error(err))
		}
		logger.Info("starting MEMORY stress", zap.Int("memory", len(stressMemoryPayload)))
	}
}
