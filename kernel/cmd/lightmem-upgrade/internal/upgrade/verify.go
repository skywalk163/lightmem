package upgrade

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// RealVerifier 是 Verifier 的真实实现：
//   - kernel：/livez、/readyz、/healthz（含注入的构建版本）、无凭据/错凭据应被拒/有凭据可用、
//     只读既有数据聚合（/metrics/kinds）、临时哨兵写入→检索读回→GDPR 硬删除（不留测试垃圾）；
//   - MCP（仅当它出现在本次重启服务列表里）：自身 /healthz（含上游状态）与 /readyz（探上游内核）；
//   - 回滚到未注入版本的旧二进制时，版本证据退回安装文件 sha256 校验（仍要求健康/鉴权/哨兵）。
//
// 所有细节都不输出 token、口令或真实记忆正文。
type RealVerifier struct {
	Client       *http.Client
	ReadyTimeout time.Duration
	PollInterval time.Duration
	Now          func() time.Time
}

// NewRealVerifier 返回默认真实验证器。
func NewRealVerifier() *RealVerifier { return &RealVerifier{} }

func (v *RealVerifier) client() *http.Client {
	if v.Client != nil {
		return v.Client
	}
	return &http.Client{Timeout: 5 * time.Second}
}

func (v *RealVerifier) readyTimeout() time.Duration {
	if v.ReadyTimeout > 0 {
		return v.ReadyTimeout
	}
	return 30 * time.Second
}

func (v *RealVerifier) pollInterval() time.Duration {
	if v.PollInterval > 0 {
		return v.PollInterval
	}
	return 250 * time.Millisecond
}

func (v *RealVerifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// clipDetail 把错误/细节压成单行短文本，避免把多行响应或大段输出写进 manifest。
func clipDetail(s string) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	rs := []rune(s)
	if len(rs) > 240 {
		return string(rs[:240]) + "..."
	}
	return s
}

func (v *RealVerifier) do(ctx context.Context, method, rawURL, token string, payload any) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return 0, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := v.client().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if rerr != nil {
		return resp.StatusCode, nil, rerr
	}
	return resp.StatusCode, data, nil
}

func (v *RealVerifier) poll(ctx context.Context, timeout time.Duration, fn func() (bool, string)) (bool, string) {
	if timeout <= 0 {
		return fn()
	}
	deadline := time.Now().Add(timeout)
	for {
		ok, detail := fn()
		if ok {
			return true, detail
		}
		if !time.Now().Before(deadline) {
			return false, detail
		}
		select {
		case <-ctx.Done():
			return false, "context done: " + ctx.Err().Error()
		case <-time.After(v.pollInterval()):
		}
	}
}

func serviceBaseURL(listen string) (string, error) {
	addr, err := listenAddr(listen)
	if err != nil {
		return "", err
	}
	return "http://" + addr, nil
}

type tokenCred struct {
	Token    string
	AgentID  string
	UserID   string
	TenantID string
}

// loadTokenCreds 读取 agent-tokens.json：key 是 token，value 是 {agent_id,user_id,tenant_id} 对象
// （或历史字符串值）。只返回内存凭据，绝不写日志。
func loadTokenCreds(t *Target) ([]tokenCred, error) {
	if t == nil || strings.TrimSpace(t.TokensFile) == "" {
		return nil, errors.New("no agent tokens file configured")
	}
	data, err := os.ReadFile(t.TokensFile)
	if err != nil {
		return nil, fmt.Errorf("read agent tokens file: %w", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse agent tokens file: %w", err)
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	creds := make([]tokenCred, 0, len(keys))
	for _, k := range keys {
		tok := strings.TrimSpace(k)
		if tok == "" {
			continue
		}
		cred := tokenCred{Token: tok}
		var obj struct {
			AgentID  string `json:"agent_id"`
			UserID   string `json:"user_id"`
			TenantID string `json:"tenant_id"`
		}
		if err := json.Unmarshal(raw[k], &obj); err == nil {
			cred.AgentID = strings.TrimSpace(obj.AgentID)
			cred.UserID = strings.TrimSpace(obj.UserID)
			cred.TenantID = strings.TrimSpace(obj.TenantID)
		}
		creds = append(creds, cred)
	}
	if len(creds) == 0 {
		return nil, errors.New("agent tokens file has no token entries")
	}
	sort.SliceStable(creds, func(i, j int) bool {
		a, b := creds[i], creds[j]
		ac := a.Token != "" && a.TenantID != "" && a.UserID != ""
		bc := b.Token != "" && b.TenantID != "" && b.UserID != ""
		if ac != bc {
			return ac
		}
		if a.TenantID != b.TenantID {
			return a.TenantID < b.TenantID
		}
		if a.UserID != b.UserID {
			return a.UserID < b.UserID
		}
		return a.Token < b.Token
	})
	return creds, nil
}

func randomHex4() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "deadbeef"
	}
	return hex.EncodeToString(b)
}

func safeOpPart(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "op-" + randomHex4()
	}
	if len(out) > 32 {
		out = out[:32]
	}
	return out
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

// Verify 执行完整验证闭环并返回逐项检查；失败以 OK=false + Checks 呈现（不返回 nil）。
func (v *RealVerifier) Verify(ctx context.Context, req VerifyRequest) (*Verification, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	out := &Verification{Mode: req.Mode, DataIdentity: req.ExpectDataIdentity}
	add := func(name string, ok bool, detail string) {
		out.Checks = append(out.Checks, VerifyCheck{Name: name, OK: ok, Detail: clipDetail(detail)})
	}
	t := req.Target
	if t == nil {
		add("target", false, "no deployment target")
		out.OK = false
		return out, nil
	}
	if out.DataIdentity == "" {
		out.DataIdentity = t.Digest.DataIdentity
	}
	base, berr := serviceBaseURL(t.Listen)
	if berr != nil {
		add("kernel_target", false, berr.Error())
		out.OK = false
		return out, nil
	}
	timeout := v.readyTimeout()

	// 1) /livez
	ok, detail := v.poll(ctx, timeout, func() (bool, string) {
		st, _, err := v.do(ctx, http.MethodGet, base+"/livez", "", nil)
		if err != nil {
			return false, "GET /livez: " + err.Error()
		}
		if st < 200 || st > 299 {
			return false, fmt.Sprintf("GET /livez: status %d", st)
		}
		return true, fmt.Sprintf("status %d", st)
	})
	add("kernel_livez", ok, detail)

	// 2) /readyz（探后端就绪）
	ok, detail = v.poll(ctx, timeout, func() (bool, string) {
		st, _, err := v.do(ctx, http.MethodGet, base+"/readyz", "", nil)
		if err != nil {
			return false, "GET /readyz: " + err.Error()
		}
		if st < 200 || st > 299 {
			return false, fmt.Sprintf("GET /readyz: status %d", st)
		}
		return true, fmt.Sprintf("status %d", st)
	})
	add("kernel_readyz", ok, detail)

	// 3) /healthz（status=ok + 注入版本）
	var hz map[string]any
	ok, detail = v.poll(ctx, timeout, func() (bool, string) {
		st, body, err := v.do(ctx, http.MethodGet, base+"/healthz", "", nil)
		if err != nil {
			return false, "GET /healthz: " + err.Error()
		}
		if st < 200 || st > 299 {
			return false, fmt.Sprintf("GET /healthz: status %d", st)
		}
		var obj map[string]any
		if err := json.Unmarshal(body, &obj); err != nil {
			return false, "GET /healthz: response is not a JSON object"
		}
		status := stringField(obj, "status")
		if status != "ok" {
			return false, fmt.Sprintf("GET /healthz: status=%q", status)
		}
		hz = obj
		return true, "status ok"
	})
	add("kernel_healthz", ok, detail)

	observedVersion := ""
	hzBackend := ""
	if hz != nil {
		observedVersion = stringField(hz, "version")
		hzBackend = stringField(hz, "backend")
	}
	out.Version = observedVersion

	// 4) 版本证据：新版本必须有注入版本；回滚到旧版（unknown/空）用安装文件 sha256 兜底。
	expect := strings.TrimSpace(req.ExpectVersion)
	switch {
	case expect != "" && expect != "unknown":
		add("kernel_version", observedVersion == expect,
			fmt.Sprintf("healthz.version=%q want=%q", observedVersion, expect))
	case req.Mode == "rollback":
		add("kernel_version", true, "old binary has no injected version; version evidence uses installed_binary_sha256")
	default:
		add("kernel_version", false, "healthz has no injected version; refusing to accept unversioned new binary")
	}

	if req.ExpectBinarySHA256 != "" {
		sha, _, err := SHA256File(t.BinaryPath)
		if err != nil {
			add("installed_binary_sha256", false, "hash installed binary: "+err.Error())
		} else {
			add("installed_binary_sha256", sha == req.ExpectBinarySHA256,
				fmt.Sprintf("installed=%s want=%s", sha, req.ExpectBinarySHA256))
		}
	}

	// 5) 数据身份不漂移（PG host:port/db 或 SQLite 路径，均不含口令）
	identity := req.ExpectDataIdentity
	if identity == "" {
		identity = t.Digest.DataIdentity
	}
	idOK := identity != ""
	if identity != "" && t.Digest.DataIdentity != "" && identity != t.Digest.DataIdentity {
		idOK = false
	}
	if t.Backend != "" && hzBackend != "" && hzBackend != t.Backend {
		idOK = false
	}
	add("data_identity", idOK, fmt.Sprintf("expected=%q healthz.backend=%q target.backend=%q", identity, hzBackend, t.Backend))

	// 6) 鉴权与只读数据/哨兵都需要 agent token。
	creds, cerr := loadTokenCreds(t)
	var primary tokenCred
	if cerr != nil {
		add("kernel_auth_configured", false, "cannot load agent tokens: "+cerr.Error())
		add("kernel_auth_required", false, "no agent token configured; cannot verify protected endpoint rejection")
		add("kernel_auth_invalid_token", false, "no agent token configured; cannot verify invalid token rejection")
		add("kernel_auth_authorized", false, "no agent token configured; cannot verify authorized access")
		add("existing_data_readable", false, "no agent token configured; cannot verify existing data is readable")
		add("sentinel_write", false, "sentinel probe requires an agent token with tenant_id/user_id")
		add("sentinel_readback", false, "sentinel not written")
		add("sentinel_cleanup", true, "nothing to clean up")
	} else {
		primary = creds[0]
		tenant := primary.TenantID
		if tenant == "" {
			tenant = "probe"
		}
		probeURL := base + "/search?tenant_id=" + url.QueryEscape(tenant) + "&q=" + url.QueryEscape("lmupg-auth-probe") + "&top_k=1"
		add("kernel_auth_configured", true, fmt.Sprintf("loaded %d token entries", len(creds)))

		st, _, err := v.do(ctx, http.MethodGet, probeURL, "", nil)
		add("kernel_auth_required", err == nil && st == http.StatusUnauthorized,
			fmt.Sprintf("unauthenticated /search status=%d (want 401)", st))

		st, _, err = v.do(ctx, http.MethodGet, probeURL, "lmupg-invalid-token-000000", nil)
		add("kernel_auth_invalid_token", err == nil && st == http.StatusUnauthorized,
			fmt.Sprintf("invalid token /search status=%d (want 401)", st))

		st, _, err = v.do(ctx, http.MethodGet, probeURL, primary.Token, nil)
		authorized := err == nil && st == http.StatusOK
		add("kernel_auth_authorized", authorized, fmt.Sprintf("authorized /search status=%d (want 200)", st))

		if authorized {
			st, body, err := v.do(ctx, http.MethodGet, base+"/metrics/kinds?tenant_id="+url.QueryEscape(tenant), primary.Token, nil)
			readOK := err == nil && st == http.StatusOK
			kindCount := 0
			if readOK {
				var kinds map[string]any
				if jerr := json.Unmarshal(body, &kinds); jerr != nil {
					readOK = false
				} else {
					kindCount = len(kinds)
				}
			}
			add("existing_data_readable", readOK, fmt.Sprintf("read-only /metrics/kinds status=%d tenant=%s kinds=%d", st, tenant, kindCount))
		} else {
			add("existing_data_readable", false, "skipped: authorized read-only probe failed")
		}

		if primary.TenantID == "" || primary.UserID == "" {
			add("sentinel_write", false, "sentinel probe requires a token entry with tenant_id and user_id")
			add("sentinel_readback", false, "sentinel not written")
			add("sentinel_cleanup", true, "nothing to clean up")
		} else {
			v.sentinelChecks(ctx, base, primary, req.OperationID, add)
		}
	}

	// 7) MCP：只在它被纳入本次重启时验证；/readyz 必须探通上游内核，不能以自身 200 代替。
	if t.MCP != nil {
		if mcpName := mcpServiceName(t); mcpName != "" && containsString(req.Services, mcpName) {
			mcpBase, merr := serviceBaseURL(t.MCP.Listen)
			if merr != nil {
				add("mcp_healthz", false, merr.Error())
				add("mcp_readyz", false, merr.Error())
			} else {
				okM, detailM := v.poll(ctx, timeout, func() (bool, string) {
					st, body, err := v.do(ctx, http.MethodGet, mcpBase+"/healthz", "", nil)
					if err != nil {
						return false, "GET mcp /healthz: " + err.Error()
					}
					if st < 200 || st > 299 {
						return false, fmt.Sprintf("GET mcp /healthz: status %d", st)
					}
					var obj map[string]any
					if err := json.Unmarshal(body, &obj); err != nil {
						return false, "mcp /healthz: response is not a JSON object"
					}
					if svc := stringField(obj, "service"); svc != "" && svc != "lightmem-mcp" {
						return false, fmt.Sprintf("mcp /healthz: unexpected service=%q", svc)
					}
					if status := stringField(obj, "status"); status != "ok" {
						return false, fmt.Sprintf("mcp /healthz: status=%q", status)
					}
					if us, present := obj["upstream_status"]; present {
						if s, _ := us.(string); s != "ok" {
							return false, fmt.Sprintf("mcp /healthz: upstream_status=%v", us)
						}
					}
					return true, "mcp status ok"
				})
				add("mcp_healthz", okM, detailM)

				okR, detailR := v.poll(ctx, timeout, func() (bool, string) {
					st, body, err := v.do(ctx, http.MethodGet, mcpBase+"/readyz", "", nil)
					if err != nil {
						return false, "GET mcp /readyz: " + err.Error()
					}
					if st < 200 || st > 299 {
						return false, fmt.Sprintf("GET mcp /readyz: status %d", st)
					}
					var obj map[string]any
					if err := json.Unmarshal(body, &obj); err != nil {
						return false, "mcp /readyz: response is not a JSON object"
					}
					if status := stringField(obj, "status"); status != "" && status != "ok" {
						return false, fmt.Sprintf("mcp /readyz: status=%q", status)
					}
					return true, "mcp upstream ready"
				})
				add("mcp_readyz", okR, detailR)
			}
		}
	}

	out.OK = true
	for _, c := range out.Checks {
		if !c.OK {
			out.OK = false
			if out.Detail == "" {
				out.Detail = c.Name + ": " + c.Detail
			}
		}
	}
	return out, nil
}

// sentinelChecks 向同库写入唯一临时哨兵，经 /search 读回后立即用 GDPR 硬删除清理；
// 任何一步失败都不把测试垃圾留在库里（能清理时一定尝试清理）。
func (v *RealVerifier) sentinelChecks(ctx context.Context, base string, cred tokenCred, opID string, add func(string, bool, string)) {
	opPart := safeOpPart(opID)
	suffix := randomHex4()
	marker := fmt.Sprintf("lmupg-sentinel-%s-%s", opPart, suffix)
	sentinelID := fmt.Sprintf("lmupg-%s-%s", opPart, suffix)
	payload := map[string]any{
		"memory_id":       sentinelID,
		"idempotency_key": marker,
		"tenant_id":       cred.TenantID,
		"user_id":         cred.UserID,
		"agent_id":        cred.AgentID,
		"memory_kind":     "fact",
		"fact":            "lightmem-upgrade temporary sentinel " + marker,
		"confidence":      0.9,
		"visibility":      "tenant",
		"permission":      map[string]any{"owner": cred.UserID},
		"source":          "lightmem-upgrade",
	}
	st, _, err := v.do(ctx, http.MethodPost, base+"/tools/memory/save", cred.Token, payload)
	wrote := err == nil && (st == http.StatusCreated || st == http.StatusOK)
	writeDetail := fmt.Sprintf("memory_id=%s status=%d", sentinelID, st)
	if err != nil {
		writeDetail += " err=" + err.Error()
	}
	add("sentinel_write", wrote, writeDetail)
	if !wrote {
		add("sentinel_readback", false, "sentinel write failed; nothing to read back")
		add("sentinel_cleanup", true, "sentinel not written; nothing to clean up")
		return
	}

	searchURL := base + "/search?tenant_id=" + url.QueryEscape(cred.TenantID) + "&q=" + url.QueryEscape(marker) + "&top_k=5"
	okRead, detailRead := v.poll(ctx, v.readyTimeout(), func() (bool, string) {
		st, body, err := v.do(ctx, http.MethodGet, searchURL, cred.Token, nil)
		if err != nil {
			return false, "GET /search: " + err.Error()
		}
		if st != http.StatusOK {
			return false, fmt.Sprintf("GET /search: status %d", st)
		}
		var arr []map[string]any
		if err := json.Unmarshal(body, &arr); err != nil {
			return false, "GET /search: response is not a JSON array"
		}
		for _, m := range arr {
			if id := stringField(m, "memory_id"); id == sentinelID {
				return true, "sentinel read back via /search"
			}
		}
		return false, "sentinel not visible in /search results yet"
	})
	add("sentinel_readback", okRead, detailRead+" memory_id="+sentinelID)

	// 无论读回是否成功都清理哨兵。
	stC, _, errC := v.do(ctx, http.MethodPost, base+"/api/v1/gdpr/forget", cred.Token,
		map[string]any{"memory_id": sentinelID, "actor": "lightmem-upgrade"})
	cleanupOK := errC == nil && stC >= 200 && stC < 300
	cleanDetail := fmt.Sprintf("memory_id=%s status=%d", sentinelID, stC)
	if errC != nil {
		cleanDetail += " err=" + errC.Error()
	}
	if cleanupOK {
		gone, detGone := v.poll(ctx, minDuration(v.readyTimeout(), 3*time.Second), func() (bool, string) {
			st, body, err := v.do(ctx, http.MethodGet, searchURL, cred.Token, nil)
			if err != nil {
				return false, "GET /search: " + err.Error()
			}
			if st != http.StatusOK {
				return false, fmt.Sprintf("GET /search: status %d", st)
			}
			var arr []map[string]any
			if err := json.Unmarshal(body, &arr); err != nil {
				return false, "GET /search: response is not a JSON array"
			}
			for _, m := range arr {
				if id := stringField(m, "memory_id"); id == sentinelID {
					return false, "sentinel still visible after GDPR forget"
				}
			}
			return true, "sentinel removed from search"
		})
		if !gone {
			cleanupOK = false
			cleanDetail += "; " + detGone
		} else {
			cleanDetail += "; " + detGone
		}
	}
	if !cleanupOK {
		cleanDetail += "; manual cleanup required: memory_id=" + sentinelID
	}
	add("sentinel_cleanup", cleanupOK, cleanDetail)
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
