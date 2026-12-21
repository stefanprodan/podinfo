// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"os"
	"time"

	"github.com/spf13/viper"
	"go.uber.org/zap"

	"github.com/stefanprodan/podinfo/v7/pkg/token"
)

func loadJWTKey(v *viper.Viper, logger *zap.Logger) *token.Key {
	if file := v.GetString("jwt-key-file"); file != "" {
		key, err := token.NewFromFile(file, logger)
		if err != nil {
			logger.Fatal("loading the JWT signing key failed", zap.Error(err), zap.String("source", "--jwt-key-file"), zap.String("path", file))
		}
		return key
	}
	secret := v.GetString("jwt-secret")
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
func tokenOptions(v *viper.Viper, logger *zap.Logger) []token.Option {
	issuer := v.GetString("jwt-issuer")
	if issuer == "" {
		logger.Fatal("--jwt-issuer must not be empty")
	}
	maxTTL, err := time.ParseDuration(v.GetString("jwt-max-ttl"))
	if err != nil {
		logger.Fatal("--jwt-max-ttl is not a valid duration", zap.String("value", v.GetString("jwt-max-ttl")))
	}
	if maxTTL < token.MinTTL {
		logger.Fatal("--jwt-max-ttl must be at least "+token.MinTTL.String(), zap.Duration("value", maxTTL))
	}
	return []token.Option{token.WithIssuer(issuer), token.WithMaxTTL(maxTTL), token.WithAudience(v.GetString("jwt-audience"))}
}

// loadRemoteJWKS starts fetching the key set of --jwt-jwks-url and returns
// nil when the flag is not set, in which case --jwt-jwks-refresh is ignored.
func loadRemoteJWKS(v *viper.Viper, logger *zap.Logger) *token.RemoteKeys {
	rawURL := v.GetString("jwt-jwks-url")
	if rawURL == "" {
		return nil
	}
	refresh, err := time.ParseDuration(v.GetString("jwt-jwks-refresh"))
	if err != nil {
		logger.Fatal("--jwt-jwks-refresh is not a valid duration", zap.String("value", v.GetString("jwt-jwks-refresh")))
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
