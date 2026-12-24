package upgrade

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// RealService 测试：真实 rc.d stop/start 语义、pid/端口等待、错误不吞、DI 可控。
// ---------------------------------------------------------------------------

type serviceRunnerFunc func(ctx context.Context, service, action string) (string, error)

func (f serviceRunnerFunc) Run(ctx context.Context, service, action string) (string, error) {
	return f(ctx, service, action)
}

type svcState struct {
	mu         sync.Mutex
	alive      map[int]bool
	ports      map[string]bool
	pidBySvc   map[string]int
	pidFile    map[string]string
	listen     map[string]string
	calls      []string
	runErr     error
	noMutation bool // stop/start 只记录调用、不改变状态（模拟失败/超时）
}

func (s *svcState) run(_ context.Context, service, action string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, action+":"+service)
	if s.runErr != nil {
		return "", s.runErr
	}
	if s.noMutation {
		return "", nil
	}
	pid := s.pidBySvc[service]
	switch action {
	case "stop":
		s.alive[pid] = false
		s.ports[s.listen[service]] = false
		_ = os.Remove(s.pidFile[service])
	case "start":
		s.alive[pid] = true
		s.ports[s.listen[service]] = true
		_ = os.WriteFile(s.pidFile[service], []byte(strconv.Itoa(pid)+"\n"), 0o600)
	}
	return "ok", nil
}

func (s *svcState) callList() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func newSvcTarget(t *testing.T) (*Target, *svcState) {
	t.Helper()
	root := t.TempDir()
	runDir := filepath.Join(root, "var/run/lightmem")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pidK := filepath.Join(runDir, "lightmem.pid")
	pidM := filepath.Join(runDir, "lightmem-mcp.pid")
	for p, content := range map[string]string{pidK: "4242\n", pidM: "4243\n"} {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tg := &Target{
		Root:        root,
		ServiceName: "lightmem",
		PidFile:     pidK,
		Listen:      "127.0.0.1:18443",
	}
	tg.MCP = &MCPTarget{
		Installed:    true,
		Running:      true,
		RcScriptPath: filepath.Join(root, "usr/local/etc/rc.d/lightmem_mcp"),
		PIDFile:      pidM,
		Listen:       "127.0.0.1:18444",
	}
	st := &svcState{
		alive:    map[int]bool{4242: true, 4243: true},
		ports:    map[string]bool{"127.0.0.1:18443": true, "127.0.0.1:18444": true},
		pidBySvc: map[string]int{"lightmem": 4242, "lightmem_mcp": 4243},
		pidFile:  map[string]string{"lightmem": pidK, "lightmem_mcp": pidM},
		listen:   map[string]string{"lightmem": "127.0.0.1:18443", "lightmem_mcp": "127.0.0.1:18444"},
	}
	return tg, st
}

func (st *svcState) service() *RealService {
	return &RealService{
		Runner:       serviceRunnerFunc(st.run),
		StopTimeout:  300 * time.Millisecond,
		StartTimeout: 300 * time.Millisecond,
		PollInterval: 5 * time.Millisecond,
		ProcAlive: func(pid int) bool {
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.alive[pid]
		},
		PortOpen: func(addr string) bool {
			st.mu.Lock()
			defer st.mu.Unlock()
			return st.ports[addr]
		},
	}
}

func TestRealServiceStopStartKernelAndMCP(t *testing.T) {
	tg, st := newSvcTarget(t)
	svc := st.service()
	ctx := context.Background()

	if running, _, err := svc.Running(ctx, tg, "lightmem"); err != nil || !running {
		t.Fatalf("kernel Running: running=%v err=%v", running, err)
	}
	if _, pid, err := svc.Running(ctx, tg, "lightmem"); err != nil || pid != 4242 {
		t.Fatalf("kernel Running pid=%d err=%v", pid, err)
	}
	if running, pid, err := svc.Running(ctx, tg, "lightmem_mcp"); err != nil || !running || pid != 4243 {
		t.Fatalf("mcp Running: running=%v pid=%d err=%v", running, pid, err)
	}

	// 先停 MCP（逆序），确认 MCP pid/端口退出，kernel 不受影响。
	if err := svc.Stop(ctx, tg, "lightmem_mcp"); err != nil {
		t.Fatalf("stop mcp: %v", err)
	}
	if running, _, _ := svc.Running(ctx, tg, "lightmem_mcp"); running {
		t.Fatal("mcp still marked running after stop")
	}
	if st.ports["127.0.0.1:18444"] || st.alive[4243] {
		t.Fatalf("mcp port/pid state after stop: ports=%v alive=%v", st.ports, st.alive)
	}
	if running, _, _ := svc.Running(ctx, tg, "lightmem"); !running {
		t.Fatal("kernel must stay running while only mcp stopped")
	}

	// 停止 kernel → 启动 kernel → 启动 MCP（正序）。
	if err := svc.Stop(ctx, tg, "lightmem"); err != nil {
		t.Fatalf("stop kernel: %v", err)
	}
	if err := svc.Start(ctx, tg, "lightmem"); err != nil {
		t.Fatalf("start kernel: %v", err)
	}
	if err := svc.Start(ctx, tg, "lightmem_mcp"); err != nil {
		t.Fatalf("start mcp: %v", err)
	}
	want := []string{"stop:lightmem_mcp", "stop:lightmem", "start:lightmem", "start:lightmem_mcp"}
	if got := st.callList(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("runner calls = %v, want %v", got, want)
	}
	for _, s := range []string{"lightmem", "lightmem_mcp"} {
		if running, _, err := svc.Running(ctx, tg, s); err != nil || !running {
			t.Fatalf("%s should be running after start: running=%v err=%v", s, running, err)
		}
	}

	// 未知服务必须拒绝。
	if _, _, err := svc.Running(ctx, tg, "ghost"); err == nil || !strings.Contains(err.Error(), "unknown service") {
		t.Fatalf("unknown service must error, got %v", err)
	}
	if err := svc.Stop(ctx, tg, "ghost"); err == nil || !strings.Contains(err.Error(), "unknown service") {
		t.Fatalf("unknown service stop must error, got %v", err)
	}
}

func TestRealServiceStopWaitsForPidAndPortExit(t *testing.T) {
	tg, st := newSvcTarget(t)
	st.noMutation = true
	svc := st.service()
	svc.StopTimeout = 40 * time.Millisecond
	err := svc.Stop(context.Background(), tg, "lightmem")
	if err == nil || !strings.Contains(err.Error(), "still running after stop") {
		t.Fatalf("stop must fail when pid/port never exit, got %v", err)
	}
	// stop 命令失败必须原样返回，不吞错。
	st.runErr = errBoom
	err = svc.Stop(context.Background(), tg, "lightmem")
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("stop command failure must be returned, got %v", err)
	}
}

func TestRealServiceStartWaitsReadyAndFailsOnTimeout(t *testing.T) {
	tg, st := newSvcTarget(t)
	if _, err := st.run(context.Background(), "lightmem_mcp", "stop"); err != nil {
		t.Fatal(err)
	}
	st.noMutation = true
	svc := st.service()
	svc.StartTimeout = 40 * time.Millisecond
	err := svc.Start(context.Background(), tg, "lightmem_mcp")
	if err == nil || !strings.Contains(err.Error(), "did not become ready") {
		t.Fatalf("start must fail when pid/port never ready, got %v", err)
	}
	st.noMutation = false
	st.runErr = errBoom
	err = svc.Start(context.Background(), tg, "lightmem_mcp")
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("start command failure must be returned, got %v", err)
	}
}

func TestRealServiceRunningEdgeCases(t *testing.T) {
	tg, st := newSvcTarget(t)
	svc := st.service()
	// pidfile 不存在 = 未运行（不是错误）。
	if err := os.Remove(tg.PidFile); err != nil {
		t.Fatal(err)
	}
	if running, pid, err := svc.Running(context.Background(), tg, "lightmem"); err != nil || running || pid != 0 {
		t.Fatalf("missing pidfile: running=%v pid=%d err=%v", running, pid, err)
	}
	// 非法 pidfile 报错。
	if err := os.WriteFile(tg.PidFile, []byte("not-a-pid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Running(context.Background(), tg, "lightmem"); err == nil {
		t.Fatal("invalid pidfile must error")
	}
	// 无 pidfile 配置的服务无法判定，必须报错。
	tg.MCP.PIDFile = ""
	if _, _, err := svc.Running(context.Background(), tg, "lightmem_mcp"); err == nil || !strings.Contains(err.Error(), "no configured pidfile") {
		t.Fatalf("missing pidfile config must error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// RealVerifier 测试：假 kernel/MCP HTTP 服务，覆盖成功与各类失败项。
// ---------------------------------------------------------------------------

type fakeKernelServer struct {
	mu            sync.Mutex
	version       string
	backend       string
	livezStatus   int
	readyzStatus  int
	authRequired  bool
	token         string
	tenant        string
	user          string
	memories      map[string]map[string]any
	forgetCalls   []string
	saveCalls     int
	hideSentinel  bool
	cleanupStatus int
	metricsStatus int
}

func newFakeKernel() *fakeKernelServer {
	return &fakeKernelServer{
		version:      "newcommit",
		backend:      "pgvector",
		authRequired: true,
		token:        "tok-secret-aaa",
		tenant:       "t1",
		user:         "u1",
		memories: map[string]map[string]any{
			"old-1": {"memory_id": "old-1", "fact": "existing old memory content", "tenant_id": "t1"},
		},
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeKernelServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		st := f.livezStatus
		f.mu.Unlock()
		if st == 0 {
			st = 200
		}
		writeJSON(w, st, map[string]any{"status": "alive"})
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		st := f.readyzStatus
		f.mu.Unlock()
		if st == 0 {
			st = 200
		}
		writeJSON(w, st, map[string]any{"status": "ready"})
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		obj := map[string]any{"status": "ok", "backend": f.backend}
		if f.version != "" {
			obj["version"] = f.version
		}
		writeJSON(w, 200, obj)
	})
	mux.HandleFunc("/search", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, 405, map[string]any{"error": "method"})
			return
		}
		q := r.URL.Query().Get("q")
		tenant := r.URL.Query().Get("tenant_id")
		if tenant == "" || q == "" {
			writeJSON(w, 400, map[string]any{"error": "tenant_id and q required"})
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		ids := make([]string, 0, len(f.memories))
		for id := range f.memories {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		out := []map[string]any{}
		for _, id := range ids {
			m := f.memories[id]
			fact, _ := m["fact"].(string)
			if !strings.Contains(fact, q) {
				continue
			}
			if f.hideSentinel && strings.Contains(fact, "lmupg-sentinel-") {
				continue
			}
			if mt, _ := m["tenant_id"].(string); mt != "" && mt != tenant {
				continue
			}
			out = append(out, map[string]any{"memory_id": id, "fact": fact})
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("/metrics/kinds", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		st := f.metricsStatus
		f.mu.Unlock()
		if st == 0 {
			st = 200
		}
		writeJSON(w, st, map[string]any{"event": 3, "fact": 2})
	})
	mux.HandleFunc("/tools/memory/save", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"error": "method"})
			return
		}
		var m map[string]any
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			writeJSON(w, 400, map[string]any{"error": "bad json"})
			return
		}
		id, _ := m["memory_id"].(string)
		f.mu.Lock()
		f.saveCalls++
		f.memories[id] = m
		f.mu.Unlock()
		writeJSON(w, 201, map[string]any{"status": "created", "memory": m})
	})
	mux.HandleFunc("/api/v1/gdpr/forget", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			MemoryID string `json:"memory_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.MemoryID == "" {
			writeJSON(w, 400, map[string]any{"error": "bad json"})
			return
		}
		f.mu.Lock()
		f.forgetCalls = append(f.forgetCalls, req.MemoryID)
		st := f.cleanupStatus
		if st == 0 {
			delete(f.memories, req.MemoryID)
		}
		f.mu.Unlock()
		if st == 0 {
			st = 200
		}
		writeJSON(w, st, map[string]any{"status": "forgotten", "memory_id": req.MemoryID})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/livez", "/readyz", "/healthz":
		default:
			f.mu.Lock()
			require := f.authRequired
			want := "Bearer " + f.token
			f.mu.Unlock()
			if require && r.Header.Get("Authorization") != want {
				writeJSON(w, 401, map[string]any{"error": "unauthorized"})
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

type fakeMCPServer struct {
	mu             sync.Mutex
	upstreamStatus string
	readyStatus    int
}

func (f *fakeMCPServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		us := f.upstreamStatus
		f.mu.Unlock()
		obj := map[string]any{"status": "ok", "service": "lightmem-mcp"}
		if us != "" {
			obj["upstream_status"] = us
		}
		writeJSON(w, 200, obj)
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		st := f.readyStatus
		f.mu.Unlock()
		if st == 0 {
			st = 200
		}
		if st == 200 {
			writeJSON(w, 200, map[string]any{"status": "ok", "service": "lightmem-mcp"})
			return
		}
		writeJSON(w, st, map[string]any{"status": "degraded", "service": "lightmem-mcp", "check": "upstream: unavailable"})
	})
	return mux
}

func writeTokensFile(t *testing.T, entries string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "agent-tokens.json")
	if err := os.WriteFile(p, []byte(entries), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func newVerifyTarget(t *testing.T, kernelURL, mcpURL, tokensFile string) *Target {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "lightmem-kernel")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sha, _, err := SHA256File(bin)
	if err != nil {
		t.Fatal(err)
	}
	tg := &Target{
		Root:        t.TempDir(),
		ServiceName: "lightmem",
		BinaryPath:  bin,
		Listen:      strings.TrimPrefix(kernelURL, "http://"),
		Backend:     "pgvector",
		TokensFile:  tokensFile,
		Digest: StateDigest{
			BinarySHA256: sha,
			Backend:      "pgvector",
			DataIdentity: "pg:10.0.10.10:5432/lims_dsh",
		},
	}
	if mcpURL != "" {
		tg.MCP = &MCPTarget{
			Installed:    true,
			Running:      true,
			RcScriptPath: filepath.Join(tg.Root, "usr/local/etc/rc.d/lightmem_mcp"),
			PIDFile:      filepath.Join(tg.Root, "var/run/lightmem/lightmem-mcp.pid"),
			Listen:       strings.TrimPrefix(mcpURL, "http://"),
		}
	}
	return tg
}

const testTokenJSON = `{"tok-secret-aaa":{"agent_id":"agent-a","user_id":"u1","tenant_id":"t1"}}`

func fastVerifier() *RealVerifier {
	return &RealVerifier{ReadyTimeout: 200 * time.Millisecond, PollInterval: 5 * time.Millisecond}
}

func fastFailVerifier() *RealVerifier {
	return &RealVerifier{ReadyTimeout: 25 * time.Millisecond, PollInterval: 5 * time.Millisecond}
}

func newVerifyReq(tg *Target, services ...string) VerifyRequest {
	if len(services) == 0 {
		services = []string{"lightmem"}
	}
	return VerifyRequest{
		Target:             tg,
		ExpectVersion:      "newcommit",
		ExpectBinarySHA256: tg.Digest.BinarySHA256,
		ExpectDataIdentity: tg.Digest.DataIdentity,
		OperationID:        "op-20261224t010203z-abc123",
		Mode:               "new",
		Services:           services,
	}
}

func findCheck(v *Verification, name string) (VerifyCheck, bool) {
	if v == nil {
		return VerifyCheck{}, false
	}
	for _, c := range v.Checks {
		if c.Name == name {
			return c, true
		}
	}
	return VerifyCheck{}, false
}

func requireCheck(t *testing.T, v *Verification, name string, wantOK bool) VerifyCheck {
	t.Helper()
	c, ok := findCheck(v, name)
	if !ok {
		t.Fatalf("missing check %q; checks=%+v", name, v.Checks)
	}
	if c.OK != wantOK {
		t.Fatalf("check %q OK=%v want %v (detail=%s); all=%+v", name, c.OK, wantOK, c.Detail, v.Checks)
	}
	return c
}

func failedCheckNames(v *Verification) []string {
	names := []string{}
	for _, c := range v.Checks {
		if !c.OK {
			names = append(names, c.Name)
		}
	}
	return names
}

func TestRealVerifierSuccessCleansSentinelAndRedacts(t *testing.T) {
	fk := newFakeKernel()
	ksrv := httptest.NewServer(fk.handler())
	defer ksrv.Close()
	tg := newVerifyTarget(t, ksrv.URL, "", writeTokensFile(t, testTokenJSON))
	req := newVerifyReq(tg)
	v, err := fastVerifier().Verify(context.Background(), req)
	if err != nil {
		t.Fatalf("Verify error: %v", err)
	}
	if !v.OK {
		t.Fatalf("expected OK, failed=%v checks=%+v", failedCheckNames(v), v.Checks)
	}
	if v.Version != "newcommit" || v.Mode != "new" || v.DataIdentity != tg.Digest.DataIdentity {
		t.Fatalf("unexpected verification header: %+v", v)
	}
	for _, name := range []string{
		"kernel_livez", "kernel_readyz", "kernel_healthz", "kernel_version",
		"installed_binary_sha256", "data_identity", "kernel_auth_configured",
		"kernel_auth_required", "kernel_auth_invalid_token", "kernel_auth_authorized",
		"existing_data_readable", "sentinel_write", "sentinel_readback", "sentinel_cleanup",
	} {
		requireCheck(t, v, name, true)
	}
	// 哨兵必须已清理，不把测试垃圾留在“库”里。
	fk.mu.Lock()
	memCount := len(fk.memories)
	_, oldStillThere := fk.memories["old-1"]
	forgetCalls := append([]string(nil), fk.forgetCalls...)
	saveCalls := fk.saveCalls
	fk.mu.Unlock()
	if memCount != 1 || !oldStillThere {
		t.Fatalf("sentinel not cleaned up: memories=%v", fk.memories)
	}
	if len(forgetCalls) != 1 || !strings.HasPrefix(forgetCalls[0], "lmupg-op-20261224t010203z-abc123-") {
		t.Fatalf("unexpected forget calls: %v", forgetCalls)
	}
	if saveCalls != 1 {
		t.Fatalf("save calls = %d, want 1", saveCalls)
	}
	// 报告不得泄漏 token 或真实记忆正文。
	blob, _ := json.Marshal(v)
	for _, forbidden := range []string{"tok-secret-aaa", "existing old memory content"} {
		if strings.Contains(string(blob), forbidden) {
			t.Fatalf("verification report leaked %q: %s", forbidden, string(blob))
		}
	}
	// 日志/检查细节里也不得出现 token。
	for _, c := range v.Checks {
		if strings.Contains(c.Detail, "tok-secret-aaa") {
			t.Fatalf("check detail leaked token: %s", c.Detail)
		}
	}
}

func TestRealVerifierVersionAndBinaryFailures(t *testing.T) {
	fk := newFakeKernel()
	fk.version = "oldversion"
	ksrv := httptest.NewServer(fk.handler())
	defer ksrv.Close()
	tg := newVerifyTarget(t, ksrv.URL, "", writeTokensFile(t, testTokenJSON))
	v, _ := fastFailVerifier().Verify(context.Background(), newVerifyReq(tg))
	if v.OK || len(failedCheckNames(v)) == 0 {
		t.Fatalf("expected failure, checks=%+v", v.Checks)
	}
	requireCheck(t, v, "kernel_version", false)
	if _, ok := findCheck(v, "sentinel_cleanup"); !ok {
		t.Fatal("sentinel cleanup check must still be present on version failure")
	}
	requireCheck(t, v, "sentinel_cleanup", true)

	// 新版本模式但 healthz 没有注入版本 → 必须拒绝。
	fk.version = ""
	v, _ = fastFailVerifier().Verify(context.Background(), newVerifyReq(tg))
	requireCheck(t, v, "kernel_version", false)

	// 二进制 sha 不一致 → 失败。
	fk.version = "newcommit"
	req := newVerifyReq(tg)
	req.ExpectBinarySHA256 = strings.Repeat("0", 64)
	v, _ = fastFailVerifier().Verify(context.Background(), req)
	requireCheck(t, v, "installed_binary_sha256", false)
	requireCheck(t, v, "kernel_version", true)
}

func TestRealVerifierRollbackUnknownVersionUsesBinarySHA(t *testing.T) {
	fk := newFakeKernel()
	fk.version = ""
	ksrv := httptest.NewServer(fk.handler())
	defer ksrv.Close()
	tg := newVerifyTarget(t, ksrv.URL, "", writeTokensFile(t, testTokenJSON))
	req := newVerifyReq(tg)
	req.Mode = "rollback"
	req.ExpectVersion = "unknown"
	v, _ := fastFailVerifier().Verify(context.Background(), req)
	if !v.OK {
		t.Fatalf("rollback verify with old unversioned binary should pass via sha: %+v", v.Checks)
	}
	requireCheck(t, v, "kernel_version", true)
	requireCheck(t, v, "installed_binary_sha256", true)

	req.ExpectBinarySHA256 = strings.Repeat("f", 64)
	v, _ = fastFailVerifier().Verify(context.Background(), req)
	requireCheck(t, v, "installed_binary_sha256", false)
	if v.OK {
		t.Fatal("rollback verify must fail when old binary sha mismatches")
	}
}

func TestRealVerifierReadyzAndLivezFailures(t *testing.T) {
	fk := newFakeKernel()
	fk.readyzStatus = 503
	ksrv := httptest.NewServer(fk.handler())
	defer ksrv.Close()
	tg := newVerifyTarget(t, ksrv.URL, "", writeTokensFile(t, testTokenJSON))
	v, _ := fastFailVerifier().Verify(context.Background(), newVerifyReq(tg))
	requireCheck(t, v, "kernel_readyz", false)
	if v.OK {
		t.Fatal("readiness failure must make verification fail")
	}
	if _, ok := findCheck(v, "sentinel_cleanup"); !ok {
		t.Fatal("sentinel cleanup must still run after readiness failure")
	}
}

func TestRealVerifierAuthFailures(t *testing.T) {
	// 鉴权未开启：无凭据也返回 200 → kernel_auth_required 失败。
	fk := newFakeKernel()
	fk.authRequired = false
	ksrv := httptest.NewServer(fk.handler())
	defer ksrv.Close()
	tg := newVerifyTarget(t, ksrv.URL, "", writeTokensFile(t, testTokenJSON))
	v, _ := fastFailVerifier().Verify(context.Background(), newVerifyReq(tg))
	requireCheck(t, v, "kernel_auth_required", false)
	if v.OK {
		t.Fatal("auth gate must fail when protected endpoint does not reject unauthenticated requests")
	}

	// 缺少 token 文件 → 鉴权/哨兵项失败（fail-closed）。
	tg2 := newVerifyTarget(t, ksrv.URL, "", filepath.Join(t.TempDir(), "missing-tokens.json"))
	v, _ = fastFailVerifier().Verify(context.Background(), newVerifyReq(tg2))
	requireCheck(t, v, "kernel_auth_configured", false)
	requireCheck(t, v, "kernel_auth_required", false)
	if v.OK {
		t.Fatal("missing tokens must fail closed")
	}

	// 只读既有数据失败 → existing_data_readable 失败。
	fk.authRequired = true
	fk.metricsStatus = 500
	ksrv2 := httptest.NewServer(fk.handler())
	defer ksrv2.Close()
	tg3 := newVerifyTarget(t, ksrv2.URL, "", writeTokensFile(t, testTokenJSON))
	v, _ = fastFailVerifier().Verify(context.Background(), newVerifyReq(tg3))
	requireCheck(t, v, "existing_data_readable", false)
	if v.OK {
		t.Fatal("existing data read failure must fail verification")
	}
}

func TestRealVerifierSentinelFailures(t *testing.T) {
	// 读回不可见（检索失败）→ sentinel_readback 失败，但仍尝试清理。
	fk := newFakeKernel()
	fk.hideSentinel = true
	ksrv := httptest.NewServer(fk.handler())
	defer ksrv.Close()
	tg := newVerifyTarget(t, ksrv.URL, "", writeTokensFile(t, testTokenJSON))
	v, _ := fastFailVerifier().Verify(context.Background(), newVerifyReq(tg))
	requireCheck(t, v, "sentinel_write", true)
	requireCheck(t, v, "sentinel_readback", false)
	requireCheck(t, v, "sentinel_cleanup", true)
	if v.OK {
		t.Fatal("sentinel readback failure must fail verification")
	}
	fk.mu.Lock()
	forgets := len(fk.forgetCalls)
	fk.mu.Unlock()
	if forgets != 1 {
		t.Fatalf("sentinel cleanup must be attempted after readback failure; forgets=%d", forgets)
	}

	// 清理失败 → sentinel_cleanup 失败并给出人工清理提示。
	fk2 := newFakeKernel()
	fk2.cleanupStatus = 500
	ksrv2 := httptest.NewServer(fk2.handler())
	defer ksrv2.Close()
	tg2 := newVerifyTarget(t, ksrv2.URL, "", writeTokensFile(t, testTokenJSON))
	v2, _ := fastFailVerifier().Verify(context.Background(), newVerifyReq(tg2))
	c := requireCheck(t, v2, "sentinel_cleanup", false)
	if !strings.Contains(c.Detail, "manual cleanup") || !strings.Contains(c.Detail, "lmupg-") {
		t.Fatalf("cleanup failure must tell manual cleanup target, detail=%s", c.Detail)
	}
	if v2.OK {
		t.Fatal("cleanup failure must fail verification")
	}
}

func TestRealVerifierDataIdentityMismatch(t *testing.T) {
	fk := newFakeKernel()
	ksrv := httptest.NewServer(fk.handler())
	defer ksrv.Close()
	tg := newVerifyTarget(t, ksrv.URL, "", writeTokensFile(t, testTokenJSON))
	req := newVerifyReq(tg)
	req.ExpectDataIdentity = "pg:10.0.10.10:5432/other_db"
	v, _ := fastFailVerifier().Verify(context.Background(), req)
	requireCheck(t, v, "data_identity", false)
	if v.OK {
		t.Fatal("data identity drift must fail verification")
	}

	fk.backend = "sqlite"
	v, _ = fastFailVerifier().Verify(context.Background(), newVerifyReq(tg))
	requireCheck(t, v, "data_identity", false)
}

func TestRealVerifierMCPChecksOnlyWhenIncluded(t *testing.T) {
	fk := newFakeKernel()
	ksrv := httptest.NewServer(fk.handler())
	defer ksrv.Close()
	mk := &fakeMCPServer{upstreamStatus: "ok", readyStatus: 200}
	msrv := httptest.NewServer(mk.handler())
	defer msrv.Close()
	tg := newVerifyTarget(t, ksrv.URL, msrv.URL, writeTokensFile(t, testTokenJSON))

	// 未纳入服务列表：不检查 MCP。
	v, _ := fastFailVerifier().Verify(context.Background(), newVerifyReq(tg, "lightmem"))
	if !v.OK {
		t.Fatalf("kernel-only verify should pass: %+v", v.Checks)
	}
	if _, ok := findCheck(v, "mcp_healthz"); ok {
		t.Fatal("mcp checks must not run when mcp is not in services")
	}

	// 纳入且健康/就绪：通过。
	v, _ = fastFailVerifier().Verify(context.Background(), newVerifyReq(tg, "lightmem", "lightmem_mcp"))
	if !v.OK {
		t.Fatalf("kernel+mcp verify should pass: %+v", v.Checks)
	}
	requireCheck(t, v, "mcp_healthz", true)
	requireCheck(t, v, "mcp_readyz", true)

	// MCP 自身 200 但上游 unreachable / readyz 503：必须失败，不能以自身 200 代替上游可用。
	mk.upstreamStatus = "unreachable"
	mk.readyStatus = 503
	v, _ = fastFailVerifier().Verify(context.Background(), newVerifyReq(tg, "lightmem", "lightmem_mcp"))
	requireCheck(t, v, "mcp_healthz", false)
	requireCheck(t, v, "mcp_readyz", false)
	if v.OK {
		t.Fatal("mcp upstream failure must fail verification")
	}
}

// ---------------------------------------------------------------------------
// Engine 编排顺序：多服务先逆序停（MCP 先于 kernel），再正序启（kernel 先于 MCP）。
// ---------------------------------------------------------------------------

func TestEngineRestartsMCPBeforeKernelAndStartsKernelFirst(t *testing.T) {
	rig := newTestRig(t)
	rig.fake.extraServices = []string{"lightmem", "lightmem_mcp"}
	rig.fake.targetFn = func(root string) *Target {
		tg := defaultTarget(root)
		tg.MCP = &MCPTarget{
			Installed:    true,
			Running:      true,
			RcScriptPath: filepath.Join(root, "usr/local/etc/rc.d/lightmem_mcp"),
			PIDFile:      filepath.Join(root, "var/run/lightmem/lightmem-mcp.pid"),
			Listen:       "127.0.0.1:18444",
		}
		return tg
	}
	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.ExitCode != ExitOK || rep.Status != string(StatusSucceeded) {
		t.Fatalf("apply failed: status=%s exit=%d err=%s", rep.Status, rep.ExitCode, rep.Error)
	}
	var svcCalls []string
	for _, c := range rig.fake.Calls() {
		if strings.HasPrefix(c, "stop:") || strings.HasPrefix(c, "start:") {
			svcCalls = append(svcCalls, c)
		}
	}
	want := []string{"stop:lightmem_mcp", "stop:lightmem", "start:lightmem", "start:lightmem_mcp"}
	if strings.Join(svcCalls, ",") != strings.Join(want, ",") {
		t.Fatalf("restart order = %v, want %v", svcCalls, want)
	}
	if rig.fake.count("verify:new") != 1 {
		t.Fatalf("expected one verify:new call, got %v", rig.fake.Calls())
	}
}

// 失败自动回滚也必须保持同一服务顺序（先停后恢复再启动），且不恢复数据。
func TestEngineRollbackRestartOrderAndDataUntouched(t *testing.T) {
	rig := newTestRig(t)
	rig.fake.extraServices = []string{"lightmem", "lightmem_mcp"}
	rig.fake.targetFn = func(root string) *Target {
		tg := defaultTarget(root)
		tg.MCP = &MCPTarget{
			Installed:    true,
			Running:      true,
			RcScriptPath: filepath.Join(root, "usr/local/etc/rc.d/lightmem_mcp"),
			PIDFile:      filepath.Join(root, "var/run/lightmem/lightmem-mcp.pid"),
			Listen:       "127.0.0.1:18444",
		}
		return tg
	}
	rig.fake.verifyQueue = []*Verification{{
		OK:     false,
		Mode:   "new",
		Checks: []VerifyCheck{{Name: "kernel_readyz", OK: false, Detail: "503"}},
	}}
	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.ExitCode != ExitRolledBack || rep.Status != string(StatusRolledBack) {
		t.Fatalf("expected rolled_back, got status=%s exit=%d err=%s", rep.Status, rep.ExitCode, rep.Error)
	}
	if rep.Rollback == nil || !rep.Rollback.Restored || !rep.Rollback.Verified || rep.Rollback.DataRestored {
		t.Fatalf("rollback info unexpected: %+v", rep.Rollback)
	}
	// 回滚顺序：verify:new -> stop:mcp -> stop:kernel -> restore -> start:kernel -> start:mcp -> verify:rollback
	var seq []string
	for _, c := range rig.fake.Calls() {
		if c == "restore" || c == "verify:new" || c == "verify:rollback" || strings.HasPrefix(c, "stop:") || strings.HasPrefix(c, "start:") {
			seq = append(seq, c)
		}
	}
	want := []string{
		"stop:lightmem_mcp", "stop:lightmem", "start:lightmem", "start:lightmem_mcp", "verify:new",
		"stop:lightmem_mcp", "stop:lightmem", "restore", "start:lightmem", "start:lightmem_mcp", "verify:rollback",
	}
	if strings.Join(seq, ",") != strings.Join(want, ",") {
		t.Fatalf("rollback sequence = %v, want %v", seq, want)
	}
}
