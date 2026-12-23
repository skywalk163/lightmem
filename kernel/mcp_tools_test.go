package kernel

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
)

func newMCPBudgetTest(t *testing.T) (*MCPServer, *httptest.Server) {
	t.Helper()
	b, err := newSQLiteBackend(context.Background(), nil)
	if err != nil {
		t.Fatalf("newSQLiteBackend: %v", err)
	}
	srv := NewAPIServer(&Profile{Profile: TierSolo, StorageBackend: BackendSQLite}, b)
	srv.SetRankFusion(DefaultRankFusion())
	srv.SetLayerPolicy(DefaultLayerPolicy())
	beforeHooks := len(routeHooks)
	beforeGov := governanceRuntime.Load()
	beforeLoadout := loadoutRuntime.Load()
	beforeBudget := recallBudgetRuntime.Load()
	t.Cleanup(func() {
		routeHooks = routeHooks[:beforeHooks]
		governanceRuntime.Store(beforeGov)
		loadoutRuntime.Store(beforeLoadout)
		recallBudgetRuntime.Store(beforeBudget)
	})
	store, err := NewSkillStore(b)
	if err != nil {
		t.Fatalf("NewSkillStore: %v", err)
	}
	gov := NewAssetGovernanceService(store, b, nil)
	if err := gov.EnsureGovernanceTables(context.Background()); err != nil {
		t.Fatalf("EnsureGovernanceTables: %v", err)
	}
	ls, err := NewLoadoutStore(b)
	if err != nil {
		t.Fatalf("NewLoadoutStore: %v", err)
	}

	govTestMemory(t, b, "t1", "u1", "mem-mcp-ev", "MCP 发布证据")
	govMustActive(t, gov, govAuthor("t1", "u1"), govRole("t1", "rev", "reviewer"),
		govTestAsset("skill-mcp-active", "1.0.0", "t1", "u1", "mem-mcp-ev"))
	budgetHTTPMemory(t, b, "mem-mcp-fact", "t1", "u1", "proj-a", VisTenant, KindFact, "MCP 发布前核对事实")

	cfg := &LoadoutConfig{
		LoadoutID: "mcp-loadout", Version: "1.0.0", Scope: LoadoutScope{TenantID: "t1"},
		Categories: []LoadoutCategory{
			{Name: "skills", AssetKind: "skill", Priority: 100, MaxItems: 1},
			{Name: "facts", AssetKind: "memory", MemoryKinds: []MemoryKind{KindFact}, Priority: 50, MaxItems: 3},
		},
	}
	if _, err := ls.PublishLoadout(context.Background(), govRole("t1", "adm", "admin"), cfg); err != nil {
		t.Fatalf("publish loadout: %v", err)
	}
	svc, err := NewBudgetRecallService(srv, ls, nil)
	if err != nil {
		t.Fatalf("NewBudgetRecallService: %v", err)
	}
	EnableSkillRoutes(srv)
	EnableAssetGovernanceRoutes(srv)
	EnableLoadoutRoutes(srv, ls)
	EnableRecallBudgetRoutes(srv, svc)

	mux := AuthMiddleware(RecoverMiddleware(srv.Handler()))
	rest := httptest.NewServer(mux)
	t.Cleanup(rest.Close)
	return NewMCPServer(rest.URL), rest
}

func TestMCPRecallBudgetThinAdapter(t *testing.T) {
	// 先在未启用任何新路由的默认服务上验证：传预算参数显式报错，不静默退回旧端点。
	offServer, _ := newTestMCP(t)
	off := offServer.call(t, toolCallReq("lightmem_recall", map[string]any{
		"text": "发布", "tenant_id": "t1", "user_id": "u1", "max_items": 1,
	}))
	offResult := off["result"].(map[string]any)
	if offResult["isError"] != true {
		t.Fatalf("budget args on disabled server should error, got %+v", offResult)
	}
	offText := offResult["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(offText, "404") {
		t.Fatalf("disabled budget endpoint error should surface 404, got: %s", offText)
	}

	s, _ := newMCPBudgetTest(t)

	// schema 暴露可选预算参数，工具总数保持 19（不新增工具）。
	resp := s.call(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	tools := resp["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 19 {
		t.Fatalf("want 19 tools, got %d", len(tools))
	}
	foundRecall := false
	for _, raw := range tools {
		tool := raw.(map[string]any)
		if tool["name"] != "lightmem_recall" {
			continue
		}
		foundRecall = true
		props := tool["inputSchema"].(map[string]any)["properties"].(map[string]any)
		for _, k := range []string{"max_items", "max_chars", "max_bytes", "max_tokens", "timeout_ms", "loadout_id", "loadout_version", "task", "team_id"} {
			if _, ok := props[k]; !ok {
				t.Fatalf("lightmem_recall schema missing optional %s", k)
			}
		}
	}
	if !foundRecall {
		t.Fatalf("lightmem_recall tool missing")
	}

	// 不传新参数：保持旧端点/旧格式（零变化）。
	legacy := s.call(t, toolCallReq("lightmem_recall", map[string]any{
		"text": "发布 核对", "tenant_id": "t1", "user_id": "u1", "project_id": "proj-a", "top_k": 3,
	}))
	legacyResult := legacy["result"].(map[string]any)
	if legacyResult["isError"] == true {
		t.Fatalf("legacy MCP recall error: %+v", legacyResult)
	}
	legacyText := legacyResult["content"].([]any)[0].(map[string]any)["text"].(string)
	if strings.Contains(legacyText, "预算召回") || strings.Contains(legacyText, "loadout") {
		t.Fatalf("legacy MCP recall switched format unexpectedly: %s", legacyText)
	}

	// 传预算/Loadout 参数：薄适配到新 endpoint 并格式化预算/截断/降级信息。
	budget := s.call(t, toolCallReq("lightmem_recall", map[string]any{
		"text": "发布 核对 运行", "tenant_id": "t1", "user_id": "u1", "project_id": "proj-a",
		"loadout_id": "mcp-loadout", "max_items": 3, "max_chars": 80, "max_bytes": 240, "timeout_ms": 2000,
	}))
	budgetResult := budget["result"].(map[string]any)
	if budgetResult["isError"] == true {
		t.Fatalf("budget MCP recall error: %+v", budgetResult)
	}
	budgetText := budgetResult["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(budgetText, "预算召回：") || !strings.Contains(budgetText, "预算用量：") ||
		!strings.Contains(budgetText, "skill:skill-mcp-active@1.0.0") || !strings.Contains(budgetText, "evidence_refs=memory:mem-mcp-ev") {
		t.Fatalf("budget MCP recall text missing expected fields: %s", budgetText)
	}
}