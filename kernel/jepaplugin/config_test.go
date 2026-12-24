package jepaplugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultConfig(t *testing.T) {
	c := DefaultConfig()
	if c.Enabled {
		t.Fatalf("default must be disabled")
	}
	if c.Endpoint != DefaultEndpoint {
		t.Fatalf("default endpoint=%q want %q", c.Endpoint, DefaultEndpoint)
	}
	if c.Timeout != DefaultTimeout {
		t.Fatalf("timeout=%s want default %s", c.Timeout, DefaultTimeout)
	}
	if c.Timeout.Seconds() != 12 {
		t.Fatalf("default timeout=%s want 12s", c.Timeout)
	}
}

func writeTempProfile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "lims.profile.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	return p
}

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadConfigFromProfile(t *testing.T) {
	p := writeTempProfile(t, `
profile: solo
plugins:
  jepa:
    enabled: true
    endpoint: http://127.0.0.1:9999/
    timeout_ms: 3500
`)
	cfg, err := LoadConfig(p, envMap(nil))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.Enabled {
		t.Fatalf("expected enabled=true from profile")
	}
	if cfg.Endpoint != "http://127.0.0.1:9999/" {
		t.Fatalf("endpoint=%q", cfg.Endpoint)
	}
	if cfg.Timeout != 3500*time.Millisecond {
		t.Fatalf("timeout=%s", cfg.Timeout)
	}
	if got := NormalizeEndpoint(cfg.Endpoint); got != "http://127.0.0.1:9999" {
		t.Fatalf("normalized endpoint=%q", got)
	}
}

func TestLoadConfigDisabledDoesNotReadEndpointEnv(t *testing.T) {
	p := writeTempProfile(t, "profile: solo\n")
	cfg, err := LoadConfig(p, envMap(map[string]string{
		EnvEndpoint: "://not-a-valid-endpoint",
		EnvTimeout:  "not-a-number",
	}))
	if err != nil {
		t.Fatalf("disabled config must not validate/read endpoint env: %v", err)
	}
	if cfg.Enabled {
		t.Fatalf("expected disabled")
	}
	if cfg.Endpoint != DefaultEndpoint {
		t.Fatalf("disabled config should keep default endpoint, got %q", cfg.Endpoint)
	}
}

func TestLoadConfigEnvOverrides(t *testing.T) {
	p := writeTempProfile(t, "profile: solo\nplugins:\n  jepa:\n    enabled: false\n")
	cfg, err := LoadConfig(p, envMap(map[string]string{
		EnvEnabled:  "1",
		EnvEndpoint: " http://127.0.0.1:18080/ ",
		EnvTimeout:  "2500",
	}))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.Enabled {
		t.Fatalf("env should enable plugin")
	}
	if cfg.Endpoint != "http://127.0.0.1:18080/" {
		t.Fatalf("endpoint=%q", cfg.Endpoint)
	}
	if cfg.Timeout != 2500*time.Millisecond {
		t.Fatalf("timeout=%s", cfg.Timeout)
	}
}

func TestLoadConfigEnvCanDisableProfileEnabled(t *testing.T) {
	p := writeTempProfile(t, "profile: solo\nplugins:\n  jepa:\n    enabled: true\n    endpoint: http://127.0.0.1:9999\n")
	cfg, err := LoadConfig(p, envMap(map[string]string{EnvEnabled: "0"}))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Enabled {
		t.Fatalf("env 0 should disable plugin even if profile enabled")
	}
}

func TestLoadConfigInvalid(t *testing.T) {
	cases := []struct {
		name string
		body string
		env  map[string]string
		want string
	}{
		{
			name: "bad bool env",
			env:  map[string]string{EnvEnabled: "maybe"},
			want: EnvEnabled,
		},
		{
			name: "bad scheme",
			body: "plugins:\n  jepa:\n    enabled: true\n    endpoint: ftp://127.0.0.1:8080\n",
			want: "http/https",
		},
		{
			name: "missing host",
			body: "plugins:\n  jepa:\n    enabled: true\n    endpoint: http:///health\n",
			want: "主机名",
		},
		{
			name: "nonzero zero timeout",
			body: "plugins:\n  jepa:\n    enabled: true\n    timeout_ms: 0\n",
			want: "timeout_ms",
		},
		{
			name: "negative timeout",
			body: "plugins:\n  jepa:\n    enabled: true\n    timeout_ms: -5\n",
			want: "timeout_ms",
		},
		{
			name: "too large timeout",
			body: "plugins:\n  jepa:\n    enabled: true\n    timeout_ms: 300001\n",
			want: "过大",
		},
		{
			name: "bad env timeout",
			env:  map[string]string{EnvEnabled: "1", EnvTimeout: "abc"},
			want: EnvTimeout,
		},
		{
			name: "zero env timeout",
			env:  map[string]string{EnvEnabled: "1", EnvTimeout: "0"},
			want: EnvTimeout,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body
			if body == "" {
				body = "profile: solo\n"
			}
			p := writeTempProfile(t, body)
			_, err := LoadConfig(p, envMap(tc.env))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error=%q want contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestValidateEndpointEmpty(t *testing.T) {
	cfg := Config{Enabled: true, Endpoint: "  ", Timeout: time.Second}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "不能为空") {
		t.Fatalf("expected empty endpoint error, got %v", err)
	}
}

func TestLoadConfigMissingProfile(t *testing.T) {
	_, err := LoadConfig(filepath.Join(t.TempDir(), "nope.yaml"), envMap(nil))
	if err == nil {
		t.Fatalf("expected missing profile error")
	}
}
