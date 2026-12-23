package kernel

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func newGovernanceHTTPTest(t *testing.T) (http.Handler, StorageBackend, *SkillStore, *AssetGovernanceService, *CatalogService) {
	t.Helper()
	srv, b := newSearchTestEnv(t)
	beforeHooks := len(routeHooks)
	beforeGov := governanceRuntime.Load()
	t.Cleanup(func() {
		routeHooks = routeHooks[:beforeHooks]
		governanceRuntime.Store(beforeGov)
	})
	EnableAssetGovernanceRoutes(srv)
	rt := governanceRuntime.Load()
	if rt == nil || rt.err != nil {
		t.Fatalf("governance runtime not ready: %+v", rt)
	}
	return srv.Handler(), b, rt.store, rt.gov, rt.catalog
}

func TestAssetGovernanceHTTPWorkflowAndSecurity(t *testing.T) {
	h, b, _, _, _ := newGovernanceHTTPTest(t)
	govTestMemory(t, b, "t1", "u1", "mem-http-gov", "HTTP 治理证据来源")

	author := &Identity{TenantID: "t1", UserID: "u1", Roles: []string{"coder"}}
	reviewer := &Identity{TenantID: "t1", UserID: "rev", Roles: []string{"reviewer"}}
	reader := &Identity{TenantID: "t1", UserID: "u2"}
	admin := &Identity{TenantID: "t1", UserID: "adm", Roles: []string{"admin"}}
	auditor := &Identity{TenantID: "t1", UserID: "aud", Roles: []string{"auditor"}}
	t2admin := &Identity{TenantID: "t2", UserID: "adm2", Roles: []string{"admin"}}

	a := govTestAsset("skill-http-gov", "1.0.0", "t1", "u1", "mem-http-gov")
	a.Summary = "HTTP 治理摘要不应进审计"

	// 伪造 tenant / owner 一律 403；未知 JSON 字段 400。
	forgedTenant := govTestAsset("skill-http-forge-t", "1.0.0", "t2", "u1", "mem-http-gov")
	if w := skillHTTPRequest(t, h, http.MethodPost, "/assets", forgedTenant, author); w.Code != http.StatusForbidden {
		t.Fatalf("forged tenant status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	forgedOwner := govTestAsset("skill-http-forge-o", "1.0.0", "t1", "u2", "mem-http-gov")
	if w := skillHTTPRequest(t, h, http.MethodPost, "/assets", forgedOwner, author); w.Code != http.StatusForbidden {
		t.Fatalf("forged owner status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	badJSON := []byte(`{"asset_id":"x","unknown_field":1}`)
	if w := skillHTTPRequest(t, h, http.MethodPost, "/assets", badJSON, author); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status=%d body=%s, want 400", w.Code, w.Body.String())
	}

	// 创建治理草稿 → 201。
	w := skillHTTPRequest(t, h, http.MethodPost, "/assets", a, author)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", w.Code, w.Body.String())
	}
	var rec AssetGovernanceRecord
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatalf("decode created record: %v", err)
	}
	if rec.Lifecycle != SkillStatusDraft || len(rec.Evidence) != 1 || rec.Evidence[0].State != EvidenceValid {
		t.Fatalf("created record=%+v", rec)
	}

	base := "/assets/" + a.AssetID + "/versions/" + a.Version + "/transition"
	// 未知字段 400。
	if w := skillHTTPRequest(t, h, http.MethodPost, base, []byte(`{"to_status":"reviewed","reason":"ok","extra":1}`), reviewer); w.Code != http.StatusBadRequest {
		t.Fatalf("transition unknown field status=%d body=%s, want 400", w.Code, w.Body.String())
	}
	// 缺原因 422。
	if w := skillHTTPRequest(t, h, http.MethodPost, base, map[string]any{"to_status": "reviewed", "reason": "  "}, reviewer); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing reason status=%d body=%s, want 422", w.Code, w.Body.String())
	}
	// 跳过审核 409。
	if w := skillHTTPRequest(t, h, http.MethodPost, base, map[string]any{"to_status": "active", "reason": "skip"}, reviewer); w.Code != http.StatusConflict {
		t.Fatalf("draft->active status=%d body=%s, want 409", w.Code, w.Body.String())
	}
	// 作者（无审核角色）审核 403。
	if w := skillHTTPRequest(t, h, http.MethodPost, base, map[string]any{"to_status": "reviewed", "reason": "self"}, author); w.Code != http.StatusForbidden {
		t.Fatalf("author review status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	// 自审（作者带 reviewer 角色）403 self_review_forbidden。
	authorReviewer := &Identity{TenantID: "t1", UserID: "u1", Roles: []string{"reviewer"}}
	if w := skillHTTPRequest(t, h, http.MethodPost, base, map[string]any{"to_status": "reviewed", "reason": "self review"}, authorReviewer); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "self_review_forbidden") {
		t.Fatalf("self review status=%d body=%s, want 403 self_review_forbidden", w.Code, w.Body.String())
	}
	// 审核 → active。
	if w := skillHTTPRequest(t, h, http.MethodPost, base, map[string]any{"to_status": "reviewed", "reason": "peer review"}, reviewer); w.Code != http.StatusOK {
		t.Fatalf("review status=%d body=%s", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, base, map[string]any{"to_status": "active", "reason": "activate"}, reviewer); w.Code != http.StatusOK {
		t.Fatalf("activate status=%d body=%s", w.Code, w.Body.String())
	}

	// 普通目录可见，且返回治理与证据摘要；包含历史需权限。
	w = skillHTTPRequest(t, h, http.MethodGet, "/assets?tenant_id=t1", nil, reader)
	if w.Code != http.StatusOK {
		t.Fatalf("catalog reader status=%d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"asset_id":"skill-http-gov"`) || !strings.Contains(w.Body.String(), "真实发布记录证据") {
		t.Fatalf("catalog reader body=%s", w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodGet, "/assets?tenant_id=t1&include_history=true", nil, reader); w.Code != http.StatusForbidden {
		t.Fatalf("reader history status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodGet, "/assets?tenant_id=t1&include_history=true", nil, auditor); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"asset_id":"skill-http-gov"`) {
		t.Fatalf("auditor history status=%d body=%s", w.Code, w.Body.String())
	}
	// 非法的 status 过滤返回 422。
	if w := skillHTTPRequest(t, h, http.MethodGet, "/assets?tenant_id=t1&status=bogus", nil, reader); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid status filter status=%d body=%s, want 422", w.Code, w.Body.String())
	}

	// 证据链查询：active 读者可读；伪造跨租户 tenant 403。
	w = skillHTTPRequest(t, h, http.MethodGet, "/assets/skill-http-gov/evidence?tenant_id=t1", nil, reader)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "mem-http-gov") || !strings.Contains(w.Body.String(), "真实发布记录证据") {
		t.Fatalf("evidence get status=%d body=%s", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodGet, "/assets/skill-http-gov/evidence?tenant_id=t2", nil, reader); w.Code != http.StatusForbidden {
		t.Fatalf("cross tenant evidence status=%d body=%s, want 403", w.Code, w.Body.String())
	}

	// 证据刷新接口（POST 模拟来源缺失场景不删真实来源，仅验证权限与返回）。
	w = skillHTTPRequest(t, h, http.MethodPost, "/assets/skill-http-gov/evidence/refresh", map[string]any{"tenant_id": "t1", "version": "1.0.0", "reason": "http refresh"}, author)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"state":"valid"`) {
		t.Fatalf("evidence refresh status=%d body=%s", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/assets/skill-http-gov/evidence/refresh", map[string]any{"tenant_id": "t1", "version": "1.0.0", "reason": "http refresh"}, reader); w.Code != http.StatusForbidden {
		t.Fatalf("reader evidence refresh status=%d body=%s, want 403", w.Code, w.Body.String())
	}

	// 可信度：普通读者 403；admin 200。
	trustPath := "/assets/skill-http-gov/versions/1.0.0/trust"
	if w := skillHTTPRequest(t, h, http.MethodPost, trustPath, map[string]any{"tenant_id": "t1", "level": "trusted", "score": 0.9, "reason": "reader trust"}, reader); w.Code != http.StatusForbidden {
		t.Fatalf("reader trust status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, trustPath, map[string]any{"tenant_id": "t1", "level": "trusted", "score": 0.9, "verification_count": 2, "reason": "admin trust"}, admin); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"level":"trusted"`) {
		t.Fatalf("admin trust status=%d body=%s", w.Code, w.Body.String())
	}

	// 审计：普通读者 403，审计角色 200；跨租户 admin 查 t1 403，查自己租户不会看到 t1 记录。
	if w := skillHTTPRequest(t, h, http.MethodGet, "/assets/skill-http-gov/audit?tenant_id=t1", nil, reader); w.Code != http.StatusForbidden {
		t.Fatalf("reader audit status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	w = skillHTTPRequest(t, h, http.MethodGet, "/assets/skill-http-gov/audit?tenant_id=t1", nil, auditor)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"action":"transition"`) || !strings.Contains(w.Body.String(), `"action":"trust_update"`) {
		t.Fatalf("auditor audit status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "HTTP 治理摘要不应进审计") || strings.Contains(w.Body.String(), "列出本次变更清单") {
		t.Fatalf("audit HTTP leaked body: %s", w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodGet, "/assets/skill-http-gov/audit?tenant_id=t1", nil, t2admin); w.Code != http.StatusForbidden {
		t.Fatalf("cross tenant audit status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	t2Audit := skillHTTPRequest(t, h, http.MethodGet, "/assets/skill-http-gov/audit?tenant_id=t2", nil, t2admin)
	if t2Audit.Code != http.StatusOK || strings.Contains(t2Audit.Body.String(), "skill-http-gov") {
		t.Fatalf("t2 audit leaked t1 entries: status=%d body=%s", t2Audit.Code, t2Audit.Body.String())
	}

	// 召回端点：只返回 active 证据有效条目；跨租户伪造 403。
	recallBody := map[string]any{"tenant_id": "t1", "query": "发布", "project_id": "proj-a", "top_k": 1}
	w = skillHTTPRequest(t, h, http.MethodPost, "/assets/recall", recallBody, reader)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"asset_id":"skill-http-gov"`) || !strings.Contains(w.Body.String(), "mem-http-gov") {
		t.Fatalf("governed recall status=%d body=%s", w.Code, w.Body.String())
	}
	recallForge := map[string]any{"tenant_id": "t2", "query": "发布"}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/assets/recall", recallForge, reader); w.Code != http.StatusForbidden {
		t.Fatalf("forged recall tenant status=%d body=%s, want 403", w.Code, w.Body.String())
	}

	// metrics 端点：新增计数与 legacy 隔离标记。
	w = skillHTTPRequest(t, h, http.MethodGet, "/assets/metrics?tenant_id=t1", nil, reader)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "assets_registered_total") || !strings.Contains(w.Body.String(), `"legacy_untouched":true`) {
		t.Fatalf("metrics status=%d body=%s", w.Code, w.Body.String())
	}

	// 弃用后不可静默回 active。
	dep := skillHTTPRequest(t, h, http.MethodPost, base, map[string]any{"to_status": "deprecated", "reason": "deprecate"}, reviewer)
	if dep.Code != http.StatusOK {
		t.Fatalf("deprecate status=%d body=%s", dep.Code, dep.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, base, map[string]any{"to_status": "active", "reason": "silent reactivate"}, reviewer); w.Code != http.StatusConflict {
		t.Fatalf("deprecated->active status=%d body=%s, want 409", w.Code, w.Body.String())
	}

	// 清理：owner 可清理并保留审计；清理后目录/条目 404。
	w = skillHTTPRequest(t, h, http.MethodPost, "/assets/skill-http-gov/cleanup", map[string]any{"tenant_id": "t1", "reason": "gdpr cleanup by a@b.com"}, author)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"audit_retained":true`) {
		t.Fatalf("cleanup status=%d body=%s", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodGet, "/assets/skill-http-gov", nil, author); w.Code != http.StatusNotFound {
		t.Fatalf("get after cleanup status=%d body=%s, want 404", w.Code, w.Body.String())
	}
	auditAfter := skillHTTPRequest(t, h, http.MethodGet, "/assets/skill-http-gov/audit?tenant_id=t1", nil, auditor)
	if auditAfter.Code != http.StatusOK || !strings.Contains(auditAfter.Body.String(), `"action":"cleanup"`) {
		t.Fatalf("audit after cleanup status=%d body=%s", auditAfter.Code, auditAfter.Body.String())
	}
}

func TestAssetGovernanceHTTPDefaultOffAndHookIsolation(t *testing.T) {
	// 不调用 EnableAssetGovernanceRoutes：/assets 未注册，旧端点行为不受影响。
	srv, _ := newSearchTestEnv(t)
	h := srv.Handler()
	if w := skillHTTPRequest(t, h, http.MethodGet, "/assets?tenant_id=t1", nil, nil); w.Code != http.StatusNotFound {
		t.Fatalf("default-off /assets status=%d body=%s, want 404", w.Code, w.Body.String())
	}
	beforeHooks := len(routeHooks)
	beforeGov := governanceRuntime.Load()
	defer func() {
		routeHooks = routeHooks[:beforeHooks]
		governanceRuntime.Store(beforeGov)
	}()
	EnableAssetGovernanceRoutes(srv)
	if len(routeHooks) != beforeHooks+1 {
		t.Fatalf("EnableAssetGovernanceRoutes should append exactly one hook: %d -> %d", beforeHooks, len(routeHooks))
	}
	// 注册后旧 /search 路径仍按既有逻辑响应（非 404 路由缺失即可；使用空请求不改变语义）。
	h2 := srv.Handler()
	w := skillHTTPRequest(t, h2, http.MethodGet, "/assets?tenant_id=t1", nil, nil)
	// 未认证未给 viewer 时目录可访问（tenant 成员视域公开读）；至少不是 404 路由缺失。
	if w.Code == http.StatusNotFound {
		t.Fatalf("enabled /assets still 404: %s", w.Body.String())
	}
}
