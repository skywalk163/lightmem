package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newSkillHTTPTest(t *testing.T) (http.Handler, *SkillStore, StorageBackend) {
	t.Helper()
	srv, b := newSearchTestEnv(t)
	beforeHooks := len(routeHooks)
	beforeRT := skillRuntime.Load()
	t.Cleanup(func() {
		routeHooks = routeHooks[:beforeHooks]
		skillRuntime.Store(beforeRT)
	})
	EnableSkillRoutes(srv)
	store, err := NewSkillStore(b)
	if err != nil {
		t.Fatalf("NewSkillStore: %v", err)
	}
	return srv.Handler(), store, b
}

func skillHTTPRequest(t *testing.T, h http.Handler, method, path string, body any, id *Identity) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != nil {
		var raw []byte
		if b, ok := body.([]byte); ok {
			raw = b
		} else {
			var err error
			raw, err = json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
		}
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	if id != nil {
		req = req.WithContext(withIdentity(req.Context(), *id))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestSkillHTTPCRUDIsolationAndRecall(t *testing.T) {
	ctx := context.Background()
	h, store, b := newSkillHTTPTest(t)
	u1 := &Identity{TenantID: "t1", UserID: "u1", AgentID: "a1", Roles: []string{"coder"}}
	u2 := &Identity{TenantID: "t1", UserID: "u2", AgentID: "a2"}

	// 为证据链准备真实记忆。
	if err := b.Upsert(ctx, &Memory{
		MemoryID: "mem-http-evidence", IdempotencyKey: "mem-http-evidence",
		TenantID: "t1", UserID: "u1", Visibility: VisTenant, MemoryKind: KindFact,
		Fact: "HTTP 测试证据来源", Confidence: 0.9, Permission: Permission{Owner: "u1"},
	}); err != nil {
		t.Fatalf("upsert evidence memory: %v", err)
	}

	a := testSkillAsset("skill-http", "t1", "u1")
	a.Scope.Visibility = VisPrivate
	a.EvidenceRefs = []SkillEvidenceRef{{Kind: "memory", Ref: "mem-http-evidence", Summary: "真实来源"}}
	a.LifecycleStatus = SkillStatusDraft

	// 正常创建（token 身份与 body 一致）。
	w := skillHTTPRequest(t, h, http.MethodPost, "/skills", a, u1)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", w.Code, w.Body.String())
	}
	var created SkillAsset
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.AssetID != "skill-http" || created.Scope.Owner != "u1" {
		t.Fatalf("created=%+v", created)
	}

	// 伪造 tenant / owner 一律 403（不凭 body 冒充）。
	forge := testSkillAsset("skill-forge", "t2", "u1")
	w = skillHTTPRequest(t, h, http.MethodPost, "/skills", forge, u1)
	if w.Code != http.StatusForbidden {
		t.Fatalf("forged tenant status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	forgeOwner := testSkillAsset("skill-forge2", "t1", "u2")
	w = skillHTTPRequest(t, h, http.MethodPost, "/skills", forgeOwner, u1)
	if w.Code != http.StatusForbidden {
		t.Fatalf("forged owner status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	// 未知字段（例如尝试从 body 注入 roles）被拒绝。
	badBody := []byte(`{"asset_id":"skill-bad","version":"1.0.0","name":"x","summary":"y","roles":["admin"]}`)
	w = skillHTTPRequest(t, h, http.MethodPost, "/skills", badBody, u1)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status=%d body=%s, want 400", w.Code, w.Body.String())
	}

	// 私有资产：owner 可读，其他同租户用户不可读。
	w = skillHTTPRequest(t, h, http.MethodGet, "/skills/skill-http?tenant_id=t1&viewer=u1", nil, u1)
	if w.Code != http.StatusOK {
		t.Fatalf("owner get status=%d body=%s", w.Code, w.Body.String())
	}
	w = skillHTTPRequest(t, h, http.MethodGet, "/skills/skill-http?tenant_id=t1&viewer=u2", nil, u2)
	if w.Code != http.StatusForbidden {
		t.Fatalf("other user private get status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	// 跨租户 token 请求 t1 数据 403；直接带 t2 自己的 tenant 也不存在 404。
	w = skillHTTPRequest(t, h, http.MethodGet, "/skills/skill-http?tenant_id=t1&viewer=u1", nil, &Identity{TenantID: "t2", UserID: "u1"})
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-tenant get status=%d body=%s, want 403", w.Code, w.Body.String())
	}

	// 发布新版本：旧版不可变，重复版本冲突，越权发布 403。
	v2 := testSkillAsset("skill-http", "t1", "u1")
	v2.Version = "1.1.0"
	v2.Summary = "新版做法"
	v2.Scope.Visibility = VisPrivate
	v2.LifecycleStatus = SkillStatusActive
	v2.EvidenceRefs = a.EvidenceRefs
	w = skillHTTPRequest(t, h, http.MethodPost, "/skills/skill-http/versions", v2, u1)
	if w.Code != http.StatusCreated {
		t.Fatalf("publish status=%d body=%s", w.Code, w.Body.String())
	}
	w = skillHTTPRequest(t, h, http.MethodGet, "/skills/skill-http/versions/1.0.0?tenant_id=t1&viewer=u1", nil, u1)
	if w.Code != http.StatusOK {
		t.Fatalf("get v1 status=%d body=%s", w.Code, w.Body.String())
	}
	var old SkillAsset
	_ = json.Unmarshal(w.Body.Bytes(), &old)
	if old.Summary != a.Summary {
		t.Fatalf("old version changed: %q", old.Summary)
	}
	w = skillHTTPRequest(t, h, http.MethodPost, "/skills/skill-http/versions", v2, u1)
	if w.Code != http.StatusConflict {
		t.Fatalf("duplicate publish status=%d body=%s, want 409", w.Code, w.Body.String())
	}
	v3 := testSkillAsset("skill-http", "t1", "u1")
	v3.Version = "2.0.0"
	v3.Scope.Visibility = VisPrivate
	v3.LifecycleStatus = SkillStatusActive
	w = skillHTTPRequest(t, h, http.MethodPost, "/skills/skill-http/versions", v3, u2)
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-writer publish status=%d body=%s, want 403", w.Code, w.Body.String())
	}

	// 版本列举返回当前/历史两版。
	w = skillHTTPRequest(t, h, http.MethodGet, "/skills/skill-http/versions?tenant_id=t1&viewer=u1", nil, u1)
	if w.Code != http.StatusOK {
		t.Fatalf("list versions status=%d body=%s", w.Code, w.Body.String())
	}
	var vresp struct {
		Count    int          `json:"count"`
		Versions []SkillAsset `json:"versions"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &vresp)
	if vresp.Count != 2 || vresp.Versions[0].Version != "1.0.0" || vresp.Versions[1].Version != "1.1.0" {
		t.Fatalf("versions response=%+v", vresp)
	}

	// 列表按权限过滤：u1 看到 1 条，u2 看不到 private。
	w = skillHTTPRequest(t, h, http.MethodGet, "/skills?tenant_id=t1&viewer=u1", nil, u1)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"count":1`) {
		t.Fatalf("list owner status=%d body=%s", w.Code, w.Body.String())
	}
	w = skillHTTPRequest(t, h, http.MethodGet, "/skills?tenant_id=t1&viewer=u2", nil, u2)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"count":0`) {
		t.Fatalf("list other status=%d body=%s", w.Code, w.Body.String())
	}

	// 写一个 draft：不静默进入 recall。
	draft := testSkillAsset("skill-http-draft", "t1", "u1")
	draft.Scope.Visibility = VisTenant
	draft.LifecycleStatus = SkillStatusDraft
	w = skillHTTPRequest(t, h, http.MethodPost, "/skills", draft, u1)
	if w.Code != http.StatusCreated {
		t.Fatalf("create draft status=%d body=%s", w.Code, w.Body.String())
	}

	recallBody := map[string]any{"tenant_id": "t1", "query": "准备发布", "project_id": "proj-a", "viewer": "u1"}
	w = skillHTTPRequest(t, h, http.MethodPost, "/skills/recall", recallBody, u1)
	if w.Code != http.StatusOK {
		t.Fatalf("recall status=%d body=%s", w.Code, w.Body.String())
	}
	var rr SkillRecallResponse
	if err := json.Unmarshal(w.Body.Bytes(), &rr); err != nil {
		t.Fatalf("decode recall: %v", err)
	}
	if len(rr.Candidates) != 1 || rr.Candidates[0].AssetID != "skill-http" || rr.Candidates[0].Version != "1.1.0" {
		t.Fatalf("recall candidates=%+v", rr.Candidates)
	}
	if len(rr.Candidates[0].EvidenceRefs) != 1 || rr.Candidates[0].EvidenceRefs[0].Ref != "mem-http-evidence" {
		t.Fatalf("recall lost evidence refs: %+v", rr.Candidates[0].EvidenceRefs)
	}
	// 另一用户看不到 private，且 draft 不出现。
	recallBodyU2 := map[string]any{"tenant_id": "t1", "query": "准备发布", "project_id": "proj-a", "viewer": "u2"}
	w = skillHTTPRequest(t, h, http.MethodPost, "/skills/recall", recallBodyU2, u2)
	if w.Code != http.StatusOK {
		t.Fatalf("recall u2 status=%d body=%s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &rr)
	if len(rr.Candidates) != 0 {
		t.Fatalf("private skill recalled for u2: %+v", rr.Candidates)
	}
	// 跨租户 recall 403。
	w = skillHTTPRequest(t, h, http.MethodPost, "/skills/recall", map[string]any{"tenant_id": "t2", "query": "发布", "project_id": "proj-a", "viewer": "u1"}, u1)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-tenant recall status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	// 未认证透传路径：viewer=u1 可读 private。
	w = skillHTTPRequest(t, h, http.MethodPost, "/skills/recall", recallBody, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("unauth recall status=%d body=%s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &rr)
	if len(rr.Candidates) != 1 || rr.Candidates[0].Version != "1.1.0" {
		t.Fatalf("unauth recall candidates=%+v", rr.Candidates)
	}
	// 未认证但缺 tenant 400/422。
	w = skillHTTPRequest(t, h, http.MethodPost, "/skills/recall", map[string]any{"query": "发布"}, nil)
	if w.Code != http.StatusUnprocessableEntity && w.Code != http.StatusBadRequest {
		t.Fatalf("missing tenant status=%d body=%s", w.Code, w.Body.String())
	}
	// store 状态变更确已持久化（供后续治理卡使用）。
	if _, err := store.GetVersion(ctx, "t1", "skill-http", "1.1.0"); err != nil {
		t.Fatalf("store not sharing DB: %v", err)
	}
}

func TestSkillHTTPRoutesDisabledByDefault(t *testing.T) {
	// 不调用 EnableSkillRoutes：旧 Handler 不应注册 /skills。
	srv, _ := newSearchTestEnv(t)
	h := srv.Handler()
	req := httptest.NewRequest(http.MethodGet, "/skills?tenant_id=t1", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("disabled /skills status=%d, want 404", w.Code)
	}
}
