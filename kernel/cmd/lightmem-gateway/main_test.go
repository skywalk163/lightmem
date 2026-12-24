package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("LIGHTMEM_GATEWAY_TEST_HELPER") == "1" {
		os.Exit(run(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func waitHTTP(t *testing.T, method, url string, headers map[string]string, body string, timeout time.Duration) *http.Response {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(method, url, bytes.NewBufferString(body))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			return resp
		}
		lastErr = err
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("service %s never became reachable: %v", url, lastErr)
	return nil
}

func TestGatewayProcessUntakeoverAndControl(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_, _ = w.Write([]byte(`{"status":"ok","version":"v-test","write_mode":"read_only","background_tasks":"disabled","data_identity":"pg:test"}`))
		case "/livez", "/readyz":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer up.Close()
	upAddr := up.Listener.Addr().String()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	tokenFile := filepath.Join(dir, "token")
	const token = "0123456789abcdef-control-token"
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	frontPort, ctrlPort := freePort(t), freePort(t)
	cmd := exec.Command(os.Args[0],
		"serve",
		"--listen", fmt.Sprintf("127.0.0.1:%d", frontPort),
		"--control-listen", fmt.Sprintf("127.0.0.1:%d", ctrlPort),
		"--state-dir", stateDir,
		"--token-file", tokenFile,
		"--blue", upAddr,
		"--green", "127.0.0.1:1",
	)
	cmd.Env = append(os.Environ(), "LIGHTMEM_GATEWAY_TEST_HELPER=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	// Frontend is reachable and returns explicit untakeover 503.
	frontResp := waitHTTP(t, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/healthz", frontPort), nil, "", 5*time.Second)
	frontBody, _ := io.ReadAll(frontResp.Body)
	frontResp.Body.Close()
	if frontResp.StatusCode != 503 {
		t.Fatalf("frontend status = %d body=%s", frontResp.StatusCode, frontBody)
	}

	// Control requires auth.
	ctrlBase := fmt.Sprintf("http://127.0.0.1:%d/control/v1", ctrlPort)
	resp := waitHTTP(t, http.MethodGet, ctrlBase+"/status", nil, "", 5*time.Second)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("unauthenticated status = %d", resp.StatusCode)
	}
	authHeaders := map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/json"}
	resp = waitHTTP(t, http.MethodGet, ctrlBase+"/status", authHeaders, "", 5*time.Second)
	var status map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&status)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("authenticated status = %d", resp.StatusCode)
	}
	stateObj := status["state"].(map[string]any)
	if stateObj["taken_over"] != false || stateObj["generation"].(float64) != 0 {
		t.Fatalf("unexpected state: %v", stateObj)
	}

	// Precheck via real listener.
	headers := map[string]string{
		"Authorization":           "Bearer " + token,
		"Content-Type":            "application/json",
		"X-Lightmem-Operation-Id": "op-proc-1",
		"X-Lightmem-Generation":   "0",
	}
	resp = waitHTTP(t, http.MethodPost, ctrlBase+"/precheck", headers, `{"slot":"blue"}`, 5*time.Second)
	var pre map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&pre)
	resp.Body.Close()
	if resp.StatusCode != 200 || pre["ok"] != true {
		t.Fatalf("precheck failed: status=%d body=%v", resp.StatusCode, pre)
	}

	// First takeover requires the explicit maintenance-window confirmation (B3).
	headers["X-Lightmem-Operation-Id"] = "op-proc-2"
	headers["X-Lightmem-Generation"] = "1"
	resp = waitHTTP(t, http.MethodPost, ctrlBase+"/takeover", headers, `{}`, 5*time.Second)
	var takeover map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&takeover)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || takeover["code"] != "E_MAINTENANCE_WINDOW_REQUIRED" {
		t.Fatalf("takeover status=%d body=%v, want 400 E_MAINTENANCE_WINDOW_REQUIRED", resp.StatusCode, takeover)
	}

	// Graceful shutdown exits 0.
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("graceful exit failed: %v stderr=%s", err, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("gateway did not shut down gracefully")
	}
}
