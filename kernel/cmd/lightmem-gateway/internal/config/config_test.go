package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateUpstream(t *testing.T) {
	good := []string{"127.0.0.1:18501", "localhost:18502", "[::1]:18503"}
	for _, raw := range good {
		if _, err := ValidateUpstream(raw); err != nil {
			t.Fatalf("ValidateUpstream(%q): %v", raw, err)
		}
	}
	bad := []string{
		"", "http://127.0.0.1:18501", "127.0.0.1:18501/path", "user@127.0.0.1:18501",
		"10.0.0.5:8080", "example.com:80", "127.0.0.1", "127.0.0.1:0", "127.0.0.1:abc",
		"127.0.0.1:18501?x=1",
	}
	for _, raw := range bad {
		if _, err := ValidateUpstream(raw); err == nil {
			t.Fatalf("ValidateUpstream(%q) unexpectedly succeeded", raw)
		}
	}
}

func TestValidateControlListenLoopbackOnly(t *testing.T) {
	if err := ValidateControlListen("127.0.0.1:18510"); err != nil {
		t.Fatalf("loopback rejected: %v", err)
	}
	if err := ValidateControlListen("[::1]:18510"); err != nil {
		t.Fatalf("ipv6 loopback rejected: %v", err)
	}
	for _, bad := range []string{":18510", "0.0.0.0:18510", "192.168.1.5:18510", "http://127.0.0.1:1"} {
		if err := ValidateControlListen(bad); err == nil {
			t.Fatalf("ValidateControlListen(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestValidateConfigDistinctAndToken(t *testing.T) {
	base := Config{
		StateDir:      t.TempDir(),
		Listen:        "127.0.0.1:18443",
		ControlListen: "127.0.0.1:18444",
		ControlToken:  "0123456789abcdef-token",
		Blue:          Upstream{Addr: "127.0.0.1:18501"},
		Green:         Upstream{Addr: "127.0.0.1:18502"},
	}
	if _, err := base.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	same := base
	same.Green = same.Blue
	if _, err := same.Validate(); err == nil {
		t.Fatal("identical blue/green upstreams must be rejected")
	}
	short := base
	short.ControlToken = "short"
	if _, err := short.Validate(); err == nil {
		t.Fatal("short token must be rejected")
	}
}

func TestLoadTokenFilePermissions(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "token")
	if err := os.WriteFile(p, []byte("0123456789abcdef-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tok, err := LoadTokenFile(p)
	if err != nil {
		t.Fatalf("LoadTokenFile: %v", err)
	}
	if tok != "0123456789abcdef-token" {
		t.Fatalf("token mismatch")
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTokenFile(p); err == nil || !strings.Contains(err.Error(), "too open") {
		t.Fatalf("world-readable token must be rejected, got %v", err)
	}
}
