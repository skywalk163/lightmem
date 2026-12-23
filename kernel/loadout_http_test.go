package kernel

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func newLoadoutHTTPTest(t *testing.T) (http.Handler, StorageBackend, *LoadoutStore) {
	t.Helper()
	srv, b := newSearchTestEnv(t)
	beforeHooks := len(routeHooks)
	beforeLoadout := loadoutRuntime.Load()
	t.Cleanup(func() {
		routeHooks = routeHooks[:beforeHooks]
		loadoutRuntime.Store(beforeLoadout)
	})
	ls, err := NewLoadoutStore(b)
	if err != nil {
		t.Fatalf("NewLoadoutStore: %v", err)
	}
	EnableLoadoutRoutes(srv, ls)
	return srv.Handler(), b, ls
}

func TestLoadoutHTTPWorkflowIsolationAndRoleTrust(t *testing.T) {
	h, _, _ := newLoadoutHTTPTest(t)
	admin := &Identity{TenantID: "t1", UserID: "adm", Roles: []string{"admin"}}
	coder := &Identity{TenantID: "t1", UserID: "u1", AgentID: "agent-1", Roles: []string{"coder"}}
	t2admin := &Identity{TenantID: "t2", UserID: "adm2", Roles: []string{"admin"}}

	cfg := loadoutTestConfig("base", "1.0.0", "t1", "coder", "", false)
	cfg.Categories[0].MaxChars = 300

	// 写权限硬边界：未认证/coder 403；伪造租户/未知字段/校验错误显式拒绝。
	if w := skillHTTPRequest(t, h, http.MethodPost, "/loadouts", cfg, nil); w.Code != http.StatusForbidden {
		t.Fatalf("unauth publish status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/loadouts", cfg, coder); w.Code != http.StatusForbidden {
		t.Fatalf("coder publish status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	forgedTenant := *cfg
	forgedTenant.Scope.TenantID = "t2"
	if w := skillHTTPRequest(t, h, http.MethodPost, "/loadouts", &forgedTenant, admin); w.Code != http.StatusForbidden {
		t.Fatalf("forged tenant publish status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	bad := *cfg
	bad.Categories = append([]LoadoutCategory(nil), cfg.Categories...)
	bad.Categories[0].Priority = -5
	if w := skillHTTPRequest(t, h, http.MethodPost, "/loadouts", &bad, admin); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid priority status=%d body=%s, want 422", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/loadouts", []byte(`{"loadout_id":"x","unknown":1}`), admin); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status=%d body=%s, want 400", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/loadouts", cfg, admin); w.Code != http.StatusCreated {
		t.Fatalf("admin publish status=%d body=%s", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/loadouts", cfg, admin); w.Code != http.StatusConflict {
		t.Fatalf("duplicate version status=%d body=%s, want 409", w.Code, w.Body.String())
	}
	older := loadoutTestConfig("base", "0.9.0", "t1", "coder", "", false)
	if w := skillHTTPRequest(t, h, http.MethodPost, "/loadouts", older, admin); w.Code != http.StatusConflict {
		t.Fatalf("older version status=%d body=%s, want 409", w.Code, w.Body.String())
	}
	newer := loadoutTestConfig("base", "1.1.0", "t1", "coder", "", false)
	newer.Description = "v1.1 current"
	if w := skillHTTPRequest(t, h, http.MethodPost, "/loadouts", newer, admin); w.Code != http.StatusCreated {
		t.Fatalf("newer publish status=%d body=%s", w.Code, w.Body.String())
	}

	// 读取与版本：租户隔离；历史版本不可变可查。
	if w := skillHTTPRequest(t, h, http.MethodGet, "/loadouts/base?tenant_id=t1&version=1.0.0", nil, coder); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "test loadout") {
		t.Fatalf("get v1 status=%d body=%s", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodGet, "/loadouts/base?tenant_id=t1", nil, coder); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "v1.1 current") {
		t.Fatalf("get current status=%d body=%s", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodGet, "/loadouts/base?tenant_id=t2", nil, coder); w.Code != http.StatusForbidden {
		t.Fatalf("cross tenant get status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodGet, "/loadouts/base?tenant_id=t1&version=9.9.9", nil, coder); w.Code != http.StatusNotFound {
		t.Fatalf("missing version status=%d body=%s, want 404", w.Code, w.Body.String())
	}
	w := skillHTTPRequest(t, h, http.MethodGet, "/loadouts/base/versions?tenant_id=t1", nil, coder)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"version":"1.0.0"`) || !strings.Contains(w.Body.String(), `"version":"1.1.0"`) {
		t.Fatalf("versions status=%d body=%s", w.Code, w.Body.String())
	}
	w = skillHTTPRequest(t, h, http.MethodGet, "/loadouts?tenant_id=t1", nil, coder)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"loadout_id":"base"`) {
		t.Fatalf("list status=%d body=%s", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodGet, "/loadouts?tenant_id=t2", nil, coder); w.Code != http.StatusForbidden {
		t.Fatalf("cross tenant list status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	w = skillHTTPRequest(t, h, http.MethodGet, "/loadouts?tenant_id=t2", nil, t2admin)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"loadouts":[]`) {
		t.Fatalf("t2 empty list status=%d body=%s", w.Code, w.Body.String())
	}

	// resolve：认证角色来自 token；查询参数 role/agent/user 伪造 403；未认证不凭空获得角色。
	w = skillHTTPRequest(t, h, http.MethodGet, "/loadouts/resolve?tenant_id=t1", nil, coder)
	if w.Code != http.StatusOK {
		t.Fatalf("resolve by token role status=%d body=%s", w.Code, w.Body.String())
	}
	var resolved LoadoutConfig
	if err := json.Unmarshal(w.Body.Bytes(), &resolved); err != nil || resolved.LoadoutID != "base" || resolved.Version != "1.1.0" {
		t.Fatalf("resolved=%+v err=%v", resolved, err)
	}
	if w := skillHTTPRequest(t, h, http.MethodGet, "/loadouts/resolve?tenant_id=t1&role=reviewer", nil, coder); w.Code != http.StatusForbidden {
		t.Fatalf("forged role resolve status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodGet, "/loadouts/resolve?tenant_id=t1&agent_id=forged-agent", nil, coder); w.Code != http.StatusForbidden {
		t.Fatalf("forged agent resolve status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	w = skillHTTPRequest(t, h, http.MethodGet, "/loadouts/resolve?tenant_id=t1&agent_id=agent-1", nil, coder)
	if w.Code != http.StatusOK {
		t.Fatalf("trusted agent resolve status=%d body=%s", w.Code, w.Body.String())
	}
	// 未认证：role 查询被忽略，无法选中 role 专属配置 → 404（不是静默全量）。
	if w := skillHTTPRequest(t, h, http.MethodGet, "/loadouts/resolve?tenant_id=t1&role=coder", nil, nil); w.Code != http.StatusNotFound {
		t.Fatalf("unauth role claim status=%d body=%s, want 404", w.Code, w.Body.String())
	}
	// 显式 loadout_id 可读取当前版本（仍受同租户限制）。
	if w := skillHTTPRequest(t, h, http.MethodGet, "/loadouts/resolve?tenant_id=t1&loadout_id=base", nil, nil); w.Code != http.StatusOK {
		t.Fatalf("explicit loadout resolve status=%d body=%s", w.Code, w.Body.String())
	}

	// 显式默认回退；多个默认歧义 409。
	defaultCfg := loadoutTestConfig("tenant-default", "1.0.0", "t1", "", "", true)
	if w := skillHTTPRequest(t, h, http.MethodPost, "/loadouts", defaultCfg, admin); w.Code != http.StatusCreated {
		t.Fatalf("publish default status=%d body=%s", w.Code, w.Body.String())
	}
	w = skillHTTPRequest(t, h, http.MethodGet, "/loadouts/resolve?tenant_id=t1", nil, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"loadout_id":"tenant-default"`) {
		t.Fatalf("default fallback status=%d body=%s", w.Code, w.Body.String())
	}
	default2 := loadoutTestConfig("tenant-default-2", "1.0.0", "t1", "", "", true)
	if w := skillHTTPRequest(t, h, http.MethodPost, "/loadouts", default2, admin); w.Code != http.StatusCreated {
		t.Fatalf("publish default2 status=%d body=%s", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodGet, "/loadouts/resolve?tenant_id=t1", nil, nil); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "loadout_ambiguous") {
		t.Fatalf("ambiguous default status=%d body=%s, want 409 loadout_ambiguous", w.Code, w.Body.String())
	}
}

func TestLoadoutAndRecallBudgetHTTPDefaultOff(t *testing.T) {
	b, err := newSQLiteBackend(context.Background(), nil)
	if err != nil {
		t.Fatalf("newSQLiteBackend: %v", err)
	}
	srv := NewAPIServer(&Profile{Profile: TierSolo, StorageBackend: BackendSQLite}, b)
	before := len(routeHooks)
	h := srv.Handler()
	if len(routeHooks) != before {
		t.Fatalf("default server registered routeHooks: %d -> %d", before, len(routeHooks))
	}
	// 新端点默认不存在。
	if w := skillHTTPRequest(t, h, http.MethodPost, "/loadouts", map[string]any{}, nil); w.Code != http.StatusNotFound {
		t.Fatalf("default-off /loadouts status=%d body=%s, want 404", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/tools/memory/recall/budget", map[string]any{"query": "x", "tenant_id": "t1", "max_items": 1}, nil); w.Code != http.StatusNotFound {
		t.Fatalf("default-off budget recall status=%d body=%s, want 404", w.Code, w.Body.String())
	}
	// 旧 /tools/memory/recall 仍可用（路由未被新能力劫持）。
	oldBody := map[string]any{"text": "hello", "tenant_id": "t1", "user_id": "u1", "top_k": 3}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/tools/memory/recall", oldBody, nil); w.Code != http.StatusOK {
		t.Fatalf("default-off legacy recall status=%d body=%s", w.Code, w.Body.String())
	}
}