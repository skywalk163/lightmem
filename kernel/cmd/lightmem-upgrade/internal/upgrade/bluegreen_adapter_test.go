package upgrade

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeBlueGreenTestConfig(t *testing.T, controlURL, tokenFile string) string {
	t.Helper()
	cfg := map[string]any{
		"control_url":      controlURL,
		"token_file":       tokenFile,
		"expected_version": "auto",
		"slots": map[string]any{
			"blue": map[string]any{
				"upstream": "127.0.0.1:18501",
				"command":  []string{"/bin/true", "-writer-role", "{writer_role}", "-listen", "127.0.0.1:18501"},
				"pid_file": filepath.Join(t.TempDir(), "blue.pid"),
			},
			"green": map[string]any{
				"upstream": "127.0.0.1:18502",
				"command":  []string{"/bin/true", "-writer-role", "{writer_role}", "-listen", "127.0.0.1:18502"},
				"pid_file": filepath.Join(t.TempDir(), "green.pid"),
			},
		},
	}
	b, _ := json.Marshal(cfg)
	path := filepath.Join(t.TempDir(), "bluegreen.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeTestToken(t *testing.T, token string, perm os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(token+"\n"), perm); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBlueGreenConfigValidationFailsClosed(t *testing.T) {
	token := writeTestToken(t, "control-token-0123456789", 0o600)
	cfgPath := writeBlueGreenTestConfig(t, "http://127.0.0.1:18510", token)
	if _, _, err := loadBlueGreenConfig(cfgPath); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	// Non-loopback control URL is rejected to avoid leaking the control token.
	badURL := writeBlueGreenTestConfig(t, "http://10.0.0.5:18510", token)
	if _, _, err := loadBlueGreenConfig(badURL); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("non-loopback url must be rejected: %v", err)
	}
	// Group/world readable token file is rejected.
	badPerm := writeTestToken(t, "control-token-0123456789", 0o644)
	if _, _, err := loadBlueGreenConfig(writeBlueGreenTestConfig(t, "http://127.0.0.1:18510", badPerm)); err == nil {
		t.Fatal("0644 token file must be rejected")
	}
	// Unknown JSON field is rejected (strict config).
	raw := `{"control_url":"http://127.0.0.1:18510","token_file":"` + token + `","unknown_field":true,"slots":{}}`
	p := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadBlueGreenConfig(p); err == nil {
		t.Fatal("unknown config field must be rejected")
	}
}

func TestGatewayHotSwitcherPreflightRequiresTakenOverAndLoopback(t *testing.T) {
	token := "control-token-0123456789"
	tokenFile := writeTestToken(t, token, 0o600)
	taken := true
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/control/v1/status" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": map[string]any{
				"taken_over":  taken,
				"active_slot": "blue",
				"generation":  3,
				"phase":       "switched",
				"slots": map[string]any{
					"blue":  map[string]any{"health": map[string]any{"ok": true}},
					"green": map[string]any{"health": map[string]any{"ok": true}},
				},
			},
		})
	}))
	defer srv.Close()
	cfgPath := writeBlueGreenTestConfig(t, srv.URL, tokenFile)
	req := HotSwitchRequest{
		OperationID: "op-20261224t010203z-abcdef",
		ConfigPath:  cfgPath,
		Target:      &Target{BinaryPath: "/usr/local/lightmem/lightmem-kernel"},
		Build:       &BuildResult{SourceCommit: "abcdef123456"},
	}
	hs := NewGatewayHotSwitcher()
	if err := hs.Preflight(context.Background(), req); err != nil {
		t.Fatalf("preflight with taken-over gateway failed: %v", err)
	}
	if gotAuth != "Bearer "+token {
		t.Fatalf("control auth header not sent: %q", gotAuth)
	}
	taken = false
	if err := hs.Preflight(context.Background(), req); err == nil || !strings.Contains(err.Error(), "maintenance") {
		t.Fatalf("untakeover gateway must require maintenance-window takeover: %v", err)
	}
}
