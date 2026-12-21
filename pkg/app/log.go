// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"fmt"
	"os"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelzap"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/stefanprodan/podinfo/v7/pkg/telemetry"
)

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
