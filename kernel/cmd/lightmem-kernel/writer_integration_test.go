package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("LIGHTMEM_KERNEL_TEST_HELPER") == "1" {
		raw := os.Getenv("LIGHTMEM_KERNEL_TEST_ARGS")
		os.Args = append([]string{os.Args[0]}, strings.Split(raw, "\n")...)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type kernelProc struct {
	t       *testing.T
	cmd     *exec.Cmd
	logs    *lockedBuffer
	base    string
	done    chan error
	stopped bool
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

func writeSoloProfile(t *testing.T, dir, dbPath string) string {
	t.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "profiles", "lims-solo.profile.yaml"))
	if err != nil {
		t.Fatalf("read solo profile: %v", err)
	}
	text := strings.ReplaceAll(string(raw), "./data/lims.sqlite", dbPath)
	text = strings.ReplaceAll(text, "./data/archive/", filepath.Join(dir, "archive")+string(os.PathSeparator))
	p := filepath.Join(dir, "solo.profile.yaml")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func filteredEnv(extra map[string]string) []string {
	drop := map[string]bool{
		"LIMS_AGENT_TOKENS": true, "LIMS_CONSOLIDATE_INTERVAL": true,
		"LIMS_ACCESS_FLUSH_INTERVAL": true, "LIMS_ACCESS_TRACK": true,
		"LIMS_LIFECYCLE_INTERVAL": true, "LIMS_MAINTENANCE_INTERVAL": true,
		"LIMS_ADMIN_LIFECYCLE": true, "LIMS_ADMIN_REINDEX": true,
		"LIMS_TASK_CANVAS": true, "LIMS_LOADOUT_BUDGET": true,
		"LIGHTMEM_PLUGIN_JEPA": true, "LIMS_PG_HOST": true, "LIMS_PG_PORT": true,
		"LIMS_PG_USER": true, "LIMS_PG_DB": true, "LIMS_PG_PASSWORD": true,
	}
	out := []string{}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if drop[k] || strings.HasPrefix(k, "LIGHTMEM_KERNEL_TEST_") {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

func startKernel(t *testing.T, dir, profile, role, leasePath string, extraEnv map[string]string) *kernelProc {
	t.Helper()
	port := freePort(t)
	args := []string{
		"-profile", profile,
		"-listen", fmt.Sprintf("127.0.0.1:%d", port),
		"-embedder", "hash",
		"-shutdown-timeout", "3s",
		"-writer-role", role,
	}
	if leasePath != "" {
		args = append(args, "-writer-lease-file", leasePath)
	}
	env := filteredEnv(extraEnv)
	env = append(env, "LIGHTMEM_KERNEL_TEST_HELPER=1", "LIGHTMEM_KERNEL_TEST_ARGS="+strings.Join(args, "\n"))
	cmd := exec.Command(os.Args[0])
	cmd.Dir = dir
	cmd.Env = env
	logs := &lockedBuffer{}
	cmd.Stdout = logs
	cmd.Stderr = logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start kernel helper: %v", err)
	}
	p := &kernelProc{t: t, cmd: cmd, logs: logs, base: fmt.Sprintf("http://127.0.0.1:%d", port), done: make(chan error, 1)}
	go func() { p.done <- cmd.Wait() }()
	t.Cleanup(func() { p.stop() })
	return p
}

func (p *kernelProc) stop() {
	if p.stopped {
		return
	}
	p.stopped = true
	select {
	case err := <-p.done:
		_ = err
		return
	default:
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

func httpJSON(t *testing.T, method, url string, body string) (int, map[string]any, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return resp.StatusCode, m, resp.Header.Clone()
}

func (p *kernelProc) waitHealth(t *testing.T, cond func(map[string]any) bool, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last map[string]any
	for time.Now().Before(deadline) {
		code, m, _ := httpJSON(t, http.MethodGet, p.base+"/healthz", "")
		if code == 200 && m != nil {
			last = m
			if cond == nil || cond(m) {
				return m
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("health condition not met; last=%v logs=%s", last, p.logs.String())
	return nil
}

func TestKernelCandidateReadOnlyHasNoBackgroundTasks(t *testing.T) {
	dir := t.TempDir()
	profile := writeSoloProfile(t, dir, filepath.Join(dir, "lims.sqlite"))
	leasePath := filepath.Join(dir, "writer.lock")
	p := startKernel(t, dir, profile, "candidate", leasePath, map[string]string{"LIMS_CONSOLIDATE_INTERVAL": "100ms"})

	hz := p.waitHealth(t, nil, 8*time.Second)
	if hz["write_mode"] != "read_only" || hz["background_tasks"] != "disabled" || hz["writer_role"] != "candidate_read_only" {
		t.Fatalf("candidate health wrong: %v", hz)
	}
	if hz["writer_lease_held"] != false {
		t.Fatalf("candidate must not hold lease: %v", hz)
	}
	if id, _ := hz["data_identity"].(string); !strings.HasPrefix(id, "sqlite:") {
		t.Fatalf("data_identity missing: %v", hz)
	}

	// Read path works while read-only.
	code, body, _ := httpJSON(t, http.MethodGet, p.base+"/search?tenant_id=tenant-a&q=hello", "")
	if code != 200 {
		t.Fatalf("GET /search code=%d body=%v", code, body)
	}
	// Read-only POST allowlist passes the gate (business may return 400/200, but
	// must never be E_READ_ONLY).
	code, body, _ = httpJSON(t, http.MethodPost, p.base+"/tools/memory/recall", `{}`)
	if code == http.StatusServiceUnavailable && body["code"] == "E_READ_ONLY" {
		t.Fatalf("read-only POST recall was blocked: %v", body)
	}
	// Mutating write is refused with E_READ_ONLY.
	code, body, hdr := httpJSON(t, http.MethodPost, p.base+"/memories", `{"content":"blocked","tenant_id":"tenant-a","user_id":"u1"}`)
	if code != http.StatusServiceUnavailable || body["code"] != "E_READ_ONLY" {
		t.Fatalf("candidate write code=%d body=%v", code, body)
	}
	if hdr.Get("X-Lightmem-Write-Mode") != "read_only" {
		t.Fatalf("missing read-only header: %v", hdr)
	}

	// Even with LIMS_CONSOLIDATE_INTERVAL=100ms, no consolidate run happens:
	// last_consolidate stays empty (no background writes).
	time.Sleep(450 * time.Millisecond)
	hz = p.waitHealth(t, nil, 2*time.Second)
	if lc, _ := hz["last_consolidate"].(string); lc != "" {
		t.Fatalf("candidate ran background consolidate: last_consolidate=%q", lc)
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-p.done:
		p.stopped = true
		if err != nil {
			t.Fatalf("candidate graceful exit: %v logs=%s", err, p.logs.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("candidate did not exit after SIGTERM")
	}
}

func TestKernelSingleWriterLeaseConflictAndHandoff(t *testing.T) {
	dir := t.TempDir()
	profile := writeSoloProfile(t, dir, filepath.Join(dir, "lims.sqlite"))
	leasePath := filepath.Join(dir, "writer.lock")
	bgEnv := map[string]string{"LIMS_CONSOLIDATE_INTERVAL": "100ms"}

	// 1) active holds lease, runs background tasks (last_consolidate appears).
	active := startKernel(t, dir, profile, "active", leasePath, bgEnv)
	hz := active.waitHealth(t, func(m map[string]any) bool {
		lc, _ := m["last_consolidate"].(string)
		return m["write_mode"] == "read_write" && lc != ""
	}, 8*time.Second)
	if hz["background_tasks"] != "enabled" || hz["writer_role"] != "active" || hz["writer_lease_held"] != true {
		t.Fatalf("active health wrong: %v", hz)
	}
	// Active accepts writes (201 Created or 200 idempotent).
	code, body, _ := httpJSON(t, http.MethodPost, active.base+"/memories", `{"memory_kind":"fact","fact":"old-memory","tenant_id":"tenant-a","user_id":"u1","permission":{"owner":"u1"},"permission_level":"internal"}`)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("active write failed: code=%d body=%v", code, body)
	}

	// 2) second active on same lease must fail to start (single-writer guard).
	conflictPort := freePort(t)
	args := []string{
		"-profile", profile,
		"-listen", fmt.Sprintf("127.0.0.1:%d", conflictPort),
		"-embedder", "hash",
		"-shutdown-timeout", "3s",
		"-writer-role", "active",
		"-writer-lease-file", leasePath,
	}
	env := filteredEnv(nil)
	env = append(env, "LIGHTMEM_KERNEL_TEST_HELPER=1", "LIGHTMEM_KERNEL_TEST_ARGS="+strings.Join(args, "\n"))
	conflict := exec.Command(os.Args[0])
	conflict.Dir = dir
	conflict.Env = env
	out, err := conflict.CombinedOutput()
	if err == nil {
		t.Fatalf("second active unexpectedly started: %s", out)
	}
	if !strings.Contains(string(out), "another writer holds lease") {
		t.Fatalf("second active failed without split-brain message: %s", out)
	}

	// 3) standby starts read-only while active holds lease.
	standby := startKernel(t, dir, profile, "standby", leasePath, bgEnv)
	hz = standby.waitHealth(t, nil, 8*time.Second)
	if hz["write_mode"] != "read_only" || hz["writer_role"] != "standby_read_only" || hz["writer_lease_held"] != false {
		t.Fatalf("standby initial health wrong: %v", hz)
	}
	if lc, _ := hz["last_consolidate"].(string); lc != "" {
		t.Fatalf("standby ran background tasks before promotion: %q", lc)
	}
	// Standby read-only rejects writes.
	code, body, _ = httpJSON(t, http.MethodPost, standby.base+"/memories", `{"content":"premature","tenant_id":"tenant-a","user_id":"u1"}`)
	if code != http.StatusServiceUnavailable || body["code"] != "E_READ_ONLY" {
		t.Fatalf("standby pre-promotion write code=%d body=%v", code, body)
	}

	// 4) SIGUSR2 to active: quiesce (stop background + release lease) but HTTP
	// stays up to drain; standby acquires lease and promotes.
	if err := active.cmd.Process.Signal(syscall.SIGUSR2); err != nil {
		t.Fatal(err)
	}
	hzActive := active.waitHealth(t, func(m map[string]any) bool {
		return m["write_mode"] == "read_only" && m["background_tasks"] == "disabled" && m["writer_lease_held"] == false
	}, 8*time.Second)
	if hzActive["status"] != "ok" {
		t.Fatalf("active health after quiesce: %v", hzActive)
	}
	// New writes to quiesced active are rejected.
	code, body, _ = httpJSON(t, http.MethodPost, active.base+"/memories", `{"content":"after-quiesce","tenant_id":"tenant-a","user_id":"u1"}`)
	if code != http.StatusServiceUnavailable || body["code"] != "E_READ_ONLY" {
		t.Fatalf("quiesced active write code=%d body=%v", code, body)
	}
	// Standby promotes.
	hzStandby := standby.waitHealth(t, func(m map[string]any) bool {
		return m["write_mode"] == "read_write" && m["writer_role"] == "standby_promoted"
	}, 8*time.Second)
	if hzStandby["background_tasks"] != "enabled" || hzStandby["writer_lease_held"] != true {
		t.Fatalf("standby promoted health wrong: %v", hzStandby)
	}
	// Promoted standby accepts new writes and reads old memory.
	code, body, _ = httpJSON(t, http.MethodPost, standby.base+"/memories", `{"memory_kind":"fact","fact":"new-memory","tenant_id":"tenant-a","user_id":"u1","permission":{"owner":"u1"},"permission_level":"internal"}`)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("promoted standby write failed: code=%d body=%v", code, body)
	}
	code, body, _ = httpJSON(t, http.MethodGet, standby.base+"/search?tenant_id=tenant-a&q=old-memory", "")
	if code != 200 {
		t.Fatalf("promoted standby cannot read old memory: code=%d body=%v", code, body)
	}
	// Wait for promoted standby background loop to run (single writer now).
	standby.waitHealth(t, func(m map[string]any) bool {
		lc, _ := m["last_consolidate"].(string)
		return lc != ""
	}, 5*time.Second)

	// 5) Old active can be stopped cleanly after drain.
	if err := active.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-active.done:
		active.stopped = true
		if err != nil {
			t.Fatalf("old active exit: %v logs=%s", err, active.logs.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old active did not exit")
	}
	if err := standby.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-standby.done:
		standby.stopped = true
		if err != nil {
			t.Fatalf("standby exit: %v logs=%s", err, standby.logs.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("standby did not exit")
	}
}
