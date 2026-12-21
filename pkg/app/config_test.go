// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	"github.com/stefanprodan/podinfo/v7/pkg/api/grpc"
	podinfohttp "github.com/stefanprodan/podinfo/v7/pkg/api/http"
)

func TestResetInvalidPorts(t *testing.T) {
	t.Setenv("PODINFO_PORT", "tcp://10.0.0.1:9898")
	t.Setenv("PODINFO_SECURE_PORT", "9899")
	t.Setenv("PODINFO_GRPC_PORT", "tcp://10.0.0.1:9999")
	t.Setenv("PODINFO_PORT_METRICS", "tcp://10.0.0.1:9797")

	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	fs.Int("port", 9898, "")
	fs.Int("secure-port", 0, "")
	fs.Int("grpc-port", 0, "")
	fs.Int("port-metrics", 0, "")
	if err := fs.Parse([]string{"--port-metrics=9797"}); err != nil {
		t.Fatal(err)
	}
	v := viper.New()
	if err := v.BindPFlags(fs); err != nil {
		t.Fatal(err)
	}
	v.SetEnvPrefix("PODINFO")
	v.SetEnvKeyReplacer(strings.NewReplacer("-", "_"))
	v.AutomaticEnv()

	resetInvalidPorts(v, fs, "port", "secure-port", "grpc-port", "port-metrics")

	var grpcCfg grpc.Config
	if err := v.Unmarshal(&grpcCfg); err != nil {
		t.Fatal(err)
	}
	var srvCfg podinfohttp.Config
	if err := v.Unmarshal(&srvCfg); err != nil {
		t.Fatal(err)
	}
	if srvCfg.Port != "9898" {
		t.Errorf("port: got %q, want 9898", srvCfg.Port)
	}
	if srvCfg.SecurePort != "9899" {
		t.Errorf("secure-port: got %q, want 9899", srvCfg.SecurePort)
	}
	if grpcCfg.Port != 0 {
		t.Errorf("grpc-port: got %d, want 0", grpcCfg.Port)
	}
	if srvCfg.PortMetrics != 9797 {
		t.Errorf("port-metrics: got %d, want 9797", srvCfg.PortMetrics)
	}
}

// configWithDefaults parses args after applying defaults, and returns the
// configuration Run would read.
func configWithDefaults(t *testing.T, defaults []flagDefault, args ...string) (*pflag.FlagSet, *viper.Viper) {
	t.Helper()
	fs := newFlagSet()
	if err := applyDefaults(fs, defaults); err != nil {
		t.Fatal(err)
	}
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	v, err := loadConfig(fs)
	if err != nil {
		t.Fatal(err)
	}
	return fs, v
}

func TestWithDefault(t *testing.T) {
	var o options
	for _, opt := range []Option{
		WithDefault("ui-message", "greetings from nubis"),
		WithDefault("port", "8080"),
		WithDefault("http-client-timeout", "10s"),
		WithDefault("backend-url", "http://a:9898,http://b:9898"),
	} {
		opt(&o)
	}
	dir := t.TempDir()

	t.Run("defaults", func(t *testing.T) {
		fs, v := configWithDefaults(t, o.defaults, "--config-path="+dir)
		if got := v.GetString("ui-message"); got != "greetings from nubis" {
			t.Errorf("ui-message: got %q", got)
		}
		var cfg podinfohttp.Config
		if err := v.Unmarshal(&cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Port != "8080" || cfg.HTTPClientTimeout.String() != "10s" {
			t.Errorf("port %q, http-client-timeout %s", cfg.Port, cfg.HTTPClientTimeout)
		}
		if want := []string{"http://a:9898", "http://b:9898"}; !slices.Equal(cfg.BackendURL, want) {
			t.Errorf("backend-url: got %v, want %v", cfg.BackendURL, want)
		}
		if got := fs.Lookup("port").DefValue; got != "8080" {
			t.Errorf("--help default of --port: got %q", got)
		}
	})

	t.Run("flags replace the defaults", func(t *testing.T) {
		_, v := configWithDefaults(t, o.defaults, "--config-path="+dir, "--port=9000", "--backend-url=http://c:9898")
		var cfg podinfohttp.Config
		if err := v.Unmarshal(&cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.Port != "9000" {
			t.Errorf("port: got %q, want 9000", cfg.Port)
		}
		if want := []string{"http://c:9898"}; !slices.Equal(cfg.BackendURL, want) {
			t.Errorf("backend-url: got %v, want %v", cfg.BackendURL, want)
		}
	})

	t.Run("environment overrides the defaults", func(t *testing.T) {
		t.Setenv("PODINFO_UI_MESSAGE", "from env")
		_, v := configWithDefaults(t, o.defaults, "--config-path="+dir)
		if got := v.GetString("ui-message"); got != "from env" {
			t.Errorf("ui-message: got %q, want from env", got)
		}
	})

	t.Run("config file overrides the defaults", func(t *testing.T) {
		fileDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(fileDir, "config.yaml"), []byte("ui-message: from file\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, v := configWithDefaults(t, o.defaults, "--config-path="+fileDir)
		if got := v.GetString("ui-message"); got != "from file" {
			t.Errorf("ui-message: got %q, want from file", got)
		}
	})
}

func TestWithDefaultInvalid(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  string
	}{
		{name: "no-such-flag", value: "x", want: `WithDefault: unknown flag "no-such-flag"`},
		{name: "--port", value: "8080", want: `WithDefault: unknown flag "--port"`},
		{name: "port", value: "http", want: `WithDefault: invalid value "http" for --port`},
		{name: "jwt-max-ttl", value: "soon", want: `WithDefault: invalid value "soon" for --jwt-max-ttl`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := applyDefaults(newFlagSet(), []flagDefault{{name: tt.name, value: tt.value}})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got error %v, want %q", err, tt.want)
			}
		})
	}
}

func TestRunInvalidDefault(t *testing.T) {
	if code := Run(nil, WithDefault("no-such-flag", "x")); code != 1 {
		t.Errorf("got exit code %d, want 1", code)
	}
}
