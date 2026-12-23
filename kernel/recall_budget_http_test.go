package kernel

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func budgetHTTPMemory(t *testing.T, b StorageBackend, id, tenant, user, project string, vis Visibility, kind MemoryKind, fact string) {
	t.Helper()
	m := &Memory{
		MemoryID: id, IdempotencyKey: id, TenantID: tenant, UserID: user,
		ProjectID: project, Visibility: vis, MemoryKind: kind, Fact: fact,
		Confidence: 0.95, Layer: LayerL1, Permission: Permission{Owner: user},
	}
	if err := b.Upsert(context.Background(), m); err != nil {
		t.Fatalf("upsert memory %s: %v", id, err)
	}
}

func newBudgetHTTPTest(t *testing.T) (http.Handler, StorageBackend, *BudgetRecallService, *LoadoutStore, *SkillStore, *AssetGovernanceService) {
	t.Helper()
	srv, b := newSearchTestEnv(t)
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
	svc, err := NewBudgetRecallService(srv, ls, nil)
	if err != nil {
		t.Fatalf("NewBudgetRecallService: %v", err)
	}
	EnableSkillRoutes(srv)
	EnableAssetGovernanceRoutes(srv)
	EnableLoadoutRoutes(srv, ls)
	EnableRecallBudgetRoutes(srv, svc)
	return srv.Handler(), b, svc, ls, store, gov
}

func TestRecallBudgetHTTPWorkflowSecurityAndNoRegression(t *testing.T) {
	h, b, svc, _, _, gov := newBudgetHTTPTest(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// 记忆：同项目 fact/procedure、跨项目、私有、跨租户各一条。
	budgetHTTPMemory(t, b, "mem-fact-1", "t1", "u1", "proj-a", VisTenant, KindFact, "发布前必须核对变更清单并运行目标测试")
	budgetHTTPMemory(t, b, "mem-proc-1", "t1", "u1", "proj-a", VisTenant, KindProcedure, "发布做法：核对变更，运行测试，记录证据，再执行 land")
	budgetHTTPMemory(t, b, "mem-proj-b", "t1", "u1", "proj-b", VisTenant, KindFact, "其他项目发布事实不应进入 proj-a")
	budgetHTTPMemory(t, b, "mem-private-u3", "t1", "u3", "proj-a", VisPrivate, KindFact, "u3 私有发布事实不应进入 u1")
	budgetHTTPMemory(t, b, "mem-t2", "t2", "u2", "proj-a", VisTenant, KindFact, "租户2发布事实")
	// 证据来源（有效）与另一个稍后删除的证据来源。
	budgetHTTPMemory(t, b, "mem-ev-valid", "t1", "u1", "proj-a", VisTenant, KindFact, "发布核对记录证据")
	budgetHTTPMemory(t, b, "mem-ev-deleted", "t1", "u1", "proj-a", VisTenant, KindFact, "即将删除的发布证据")

	author := govAuthor("t1", "u1")
	reviewer := govRole("t1", "rev", "reviewer")
	admin := &Identity{TenantID: "t1", UserID: "adm", Roles: []string{"admin"}}
	coder := &Identity{TenantID: "t1", UserID: "u1", AgentID: "agent-1", Roles: []string{"coder"}}

	// active + 有效证据 + 项目/触发匹配的 Skill 应进入。
	active := govTestAsset("skill-active", "1.0.0", "t1", "u1", "mem-ev-valid")
	govMustActive(t, gov, author, reviewer, active)
	// draft：即使触发命中也绝不进入。
	draft := govTestAsset("skill-draft", "1.0.0", "t1", "u1", "mem-ev-valid")
	draft.Summary = "低分草稿发布做法绝不应进入"
	if _, err := gov.CreateGovernedDraft(ctx, author, draft); err != nil {
		t.Fatalf("create draft: %v", err)
	}
	// deprecated：active 后废止，绝不进入。
	dep := govTestAsset("skill-deprecated", "1.0.0", "t1", "u1", "mem-ev-valid")
	dep.Summary = "已弃用发布做法绝不应进入"
	govMustActive(t, gov, author, reviewer, dep)
	if _, err := gov.Transition(ctx, reviewer, "t1", dep.AssetID, "1.0.0", SkillStatusDeprecated, "deprecated in test"); err != nil {
		t.Fatalf("deprecate skill: %v", err)
	}
	// 跨项目 active：proj-a 请求不可见。
	cross := govTestAsset("skill-cross-project", "1.0.0", "t1", "u1", "mem-ev-valid")
	cross.Scope.ProjectID = "proj-b"
	cross.Triggers.Projects = []string{"proj-b"}
	cross.Summary = "跨项目发布做法绝不应进入"
	govMustActive(t, gov, author, reviewer, cross)
	// 私有 active（owner u3）：u1 不可见。
	private := govTestAsset("skill-private", "1.0.0", "t1", "u3", "mem-ev-valid")
	private.Scope.Visibility = VisPrivate
	private.Scope.Permission = Permission{Owner: "u3"}
	private.Summary = "私有发布做法绝不应进入"
	govMustActive(t, gov, govAuthor("t1", "u3"), reviewer, private)
	// 过期 active：不可见。
	expired := govTestAsset("skill-expired", "1.0.0", "t1", "u1", "mem-ev-valid")
	expired.CreatedAt = now.Add(-2 * time.Hour)
	exp := now.Add(-1 * time.Hour)
	expired.ExpiresAt = &exp
	expired.Summary = "过期发布做法绝不应进入"
	govMustActive(t, gov, author, reviewer, expired)
	// active 但证据来源后来删除：目录召回必须按证据状态排除。
	delEv := govTestAsset("skill-deleted-evidence", "1.0.0", "t1", "u1", "mem-ev-deleted")
	delEv.Summary = "证据已删除的发布做法绝不应进入"
	govMustActive(t, gov, author, reviewer, delEv)
	if _, err := b.(DBProvider).DB().ExecContext(ctx, `DELETE FROM memories WHERE memory_id = ?`, "mem-ev-deleted"); err != nil {
		t.Fatalf("delete evidence memory: %v", err)
	}
	if _, err := gov.RefreshEvidence(ctx, author, "t1", delEv.AssetID, "1.0.0", "source removed"); err != nil {
		t.Fatalf("refresh deleted evidence: %v", err)
	}

	// 发布 Loadout（admin token；含 class priority/quota + MaxBudget 硬上限）。
	cfg := &LoadoutConfig{
		LoadoutID: "release-loadout",
		Version:   "1.0.0",
		Scope:     LoadoutScope{TenantID: "t1", Role: "coder", Task: "release", ProjectID: "proj-a"},
		Categories: []LoadoutCategory{
			{Name: "skills", AssetKind: "skill", Priority: 100, MaxItems: 1, MaxChars: 100},
			{Name: "procedures", AssetKind: "memory", MemoryKinds: []MemoryKind{KindProcedure}, Priority: 80, MaxItems: 1},
			{Name: "facts", AssetKind: "memory", MemoryKinds: []MemoryKind{KindFact}, Priority: 50, MaxItems: 2},
		},
		MaxBudget: &RecallBudget{MaxItems: 4, MaxChars: 120, MaxBytes: 360, TimeoutMS: 2000},
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/loadouts", cfg, admin); w.Code != http.StatusCreated {
		t.Fatalf("publish loadout status=%d body=%s", w.Code, w.Body.String())
	}

	// 1) 基础预算召回：权限/状态/证据过滤器必须在排序与预算前；结果严格不超限且有明确 provenance。
	reqBody := map[string]any{
		"query": "发布 核对 运行 测试", "project_id": "proj-a", "task": "release",
		"max_items": 5, "max_chars": 24, "max_bytes": 72, "timeout_ms": 2000,
	}
	w := skillHTTPRequest(t, h, http.MethodPost, "/tools/memory/recall/budget", reqBody, coder)
	if w.Code != http.StatusOK {
		t.Fatalf("budget recall status=%d body=%s", w.Code, w.Body.String())
	}
	var resp BudgetRecallResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode budget recall: %v body=%s", err, w.Body.String())
	}
	if resp.Usage.Chars > 24 || resp.Usage.Bytes > 72 || resp.Usage.Items > 4 {
		t.Fatalf("usage exceeded hard limits: %+v", resp.Usage)
	}
	if resp.Usage.MaxItems != 4 || !resp.Degraded || len(resp.Degradations) == 0 {
		t.Fatalf("loadout max budget clamp not explicit: usage=%+v degraded=%v degradations=%+v", resp.Usage, resp.Degraded, resp.Degradations)
	}
	if len(resp.Items) == 0 || resp.Items[0].Kind != "skill" || resp.Items[0].ID != "skill-active" || resp.Items[0].Priority != 100 {
		t.Fatalf("expected high-priority active skill first, got items=%+v", resp.Items)
	}
	if resp.Items[0].Version != "1.0.0" || len(resp.Items[0].EvidenceRefs) == 0 || resp.Items[0].EvidenceRefs[0].Ref != "mem-ev-valid" || resp.Items[0].Status != "active" {
		t.Fatalf("skill provenance fields missing: %+v", resp.Items[0])
	}
	if resp.LoadoutID != "release-loadout" || resp.LoadoutVersion != "1.0.0" || resp.Role != "coder" {
		t.Fatalf("loadout metadata missing in response: %+v", resp.ContextAssembly)
	}
	if resp.MemoryCandidateCount < 1 || resp.SkillCandidateCount < 1 || resp.SkillExcludedByEvidence < 1 {
		t.Fatalf("candidate/exclusion counts=%+v", resp)
	}
	seen := map[string]bool{}
	for _, it := range resp.Items {
		seen[it.ID] = true
		if it.IncludedRunes > 24 || it.IncludedBytes > 72 || it.Text == "" {
			t.Fatalf("item exceeds or empty: %+v", it)
		}
		if it.Kind == "skill" && it.Status != "active" {
			t.Fatalf("non-active skill included: %+v", it)
		}
	}
	for _, forbidden := range []string{
		"skill-draft", "skill-deprecated", "skill-cross-project", "skill-private", "skill-expired", "skill-deleted-evidence",
		"mem-proj-b", "mem-private-u3", "mem-t2",
	} {
		if seen[forbidden] {
			t.Fatalf("forbidden/unauthorized candidate %s entered budgeted output: %+v", forbidden, resp.Items)
		}
	}
	// 第二类配额/截断检查：skills 类别 MaxItems=1 且高优先排前。
	skillCount := 0
	for _, it := range resp.Items {
		if it.Kind == "skill" {
			skillCount++
		}
	}
	if skillCount != 1 {
		t.Fatalf("skill category quota broken: %+v", resp.Items)
	}

	// 2) 权限/身份伪造：body tenant/agent/role/viewer 一律 403；无匹配 Loadout 404，不静默放开全量。
	t2coder := &Identity{TenantID: "t2", UserID: "u2", Roles: []string{"coder"}}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/tools/memory/recall/budget", map[string]any{
		"tenant_id": "t1", "query": "发布", "project_id": "proj-a", "task": "release", "max_items": 2,
	}, t2coder); w.Code != http.StatusForbidden {
		t.Fatalf("forged tenant status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/tools/memory/recall/budget", map[string]any{
		"query": "发布", "project_id": "proj-a", "task": "release", "role": "reviewer", "max_items": 2,
	}, coder); w.Code != http.StatusForbidden {
		t.Fatalf("forged role status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/tools/memory/recall/budget", map[string]any{
		"query": "发布", "project_id": "proj-a", "task": "release", "agent_id": "forged-agent", "max_items": 2,
	}, coder); w.Code != http.StatusForbidden {
		t.Fatalf("forged agent status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/tools/memory/recall/budget", map[string]any{
		"query": "发布", "project_id": "proj-a", "task": "release", "user_id": "other", "max_items": 2,
	}, coder); w.Code != http.StatusForbidden {
		t.Fatalf("forged user status=%d body=%s, want 403", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/tools/memory/recall/budget", map[string]any{
		"query": "发布", "project_id": "proj-a", "task": "other-task", "max_items": 2,
	}, coder); w.Code != http.StatusNotFound {
		t.Fatalf("no loadout match status=%d body=%s, want 404", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/tools/memory/recall/budget", map[string]any{
		"query": "发布", "project_id": "proj-a", "task": "release", "max_chars": -1,
	}, coder); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "recall_budget_invalid") {
		t.Fatalf("negative budget status=%d body=%s, want 422 recall_budget_invalid", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/tools/memory/recall/budget", []byte(`{"query":"发布","unknown":1}`), coder); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status=%d body=%s, want 400", w.Code, w.Body.String())
	}
	if w := skillHTTPRequest(t, h, http.MethodPost, "/tools/memory/recall/budget", map[string]any{
		"query": "发布", "project_id": "proj-a", "task": "release", "max_tokens": 10,
	}, coder); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "tokenizer_unavailable") {
		t.Fatalf("token budget without adapter status=%d body=%s, want 422 tokenizer_unavailable", w.Code, w.Body.String())
	}

	// 3) 注入真实适配器后 token 预算生效，版本/计数口径可审计；不超 token 上限。
	svc.SetTokenCounter(budgetTestCounter())
	w = skillHTTPRequest(t, h, http.MethodPost, "/tools/memory/recall/budget", map[string]any{
		"query": "发布 核对 运行 测试", "project_id": "proj-a", "task": "release",
		"max_items": 4, "max_chars": 200, "max_bytes": 600, "max_tokens": 15, "timeout_ms": 2000,
	}, coder)
	if w.Code != http.StatusOK {
		t.Fatalf("token budget recall status=%d body=%s", w.Code, w.Body.String())
	}
	var tokResp BudgetRecallResponse
	if err := json.Unmarshal(w.Body.Bytes(), &tokResp); err != nil {
		t.Fatalf("decode token budget recall: %v", err)
	}
	if !tokResp.Usage.TokensCounted || tokResp.Usage.Tokenizer != "fixture-bpe" || tokResp.Usage.TokenizerVersion != "v1.0.0-test" ||
		tokResp.Usage.Tokens > 15 || tokResp.Usage.Tokens == 0 || len(tokResp.Items) == 0 {
		t.Fatalf("token budget response invalid: usage=%+v items=%+v", tokResp.Usage, tokResp.Items)
	}
	for _, it := range tokResp.Items {
		if it.IncludedTokens > 15 {
			t.Fatalf("item exceeded token budget: %+v", it)
		}
	}

	// 3b) 请求内超时：保留已完成且已授权的条目，显式标 timed_out/degraded，不当完整成功。
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	var callMu sync.Mutex
	calls := 0
	blockingCounter := &TokenCounterFunc{
		CounterName: "blocking-fixture", CounterVersion: "v1",
		CountFunc: func(text string) (int, error) {
			callMu.Lock()
			calls++
			n := calls
			callMu.Unlock()
			if n == 2 {
				<-block
			}
			return fixtureCountTokens(text), nil
		},
	}
	svc.SetTokenCounter(blockingCounter)
	w = skillHTTPRequest(t, h, http.MethodPost, "/tools/memory/recall/budget", map[string]any{
		"query": "发布 核对 运行 测试", "project_id": "proj-a", "task": "release",
		"max_items": 4, "max_chars": 200, "max_bytes": 600, "max_tokens": 100, "timeout_ms": 30,
	}, coder)
	if w.Code != http.StatusOK {
		t.Fatalf("timeout budget recall status=%d body=%s", w.Code, w.Body.String())
	}
	var timeoutResp BudgetRecallResponse
	if err := json.Unmarshal(w.Body.Bytes(), &timeoutResp); err != nil {
		t.Fatalf("decode timeout budget recall: %v", err)
	}
	if !timeoutResp.TimedOut || !timeoutResp.Degraded || len(timeoutResp.Items) == 0 ||
		timeoutResp.Items[0].ID != "skill-active" || timeoutResp.ExcludedCounts["timeout"] == 0 {
		t.Fatalf("timeout should retain completed skill and mark degraded: %+v", timeoutResp)
	}
	foundTimeoutDeg := false
	for _, d := range timeoutResp.Degradations {
		if d.Code == "timeout" {
			foundTimeoutDeg = true
		}
	}
	if !foundTimeoutDeg {
		t.Fatalf("timeout degradation missing: %+v", timeoutResp.Degradations)
	}

	// 4) 默认零变化：旧 /tools/memory/recall 与 /search 仍工作，且不复用新响应字段。
	oldReq := map[string]any{"text": "发布 核对", "tenant_id": "t1", "user_id": "u1", "project_id": "proj-a", "top_k": 5}
	w = skillHTTPRequest(t, h, http.MethodPost, "/tools/memory/recall", oldReq, coder)
	if w.Code != http.StatusOK {
		t.Fatalf("legacy recall status=%d body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"usage"`) || strings.Contains(w.Body.String(), `"degraded"`) || strings.Contains(w.Body.String(), `"loadout_id"`) {
		t.Fatalf("legacy recall response changed with new fields: %s", w.Body.String())
	}
	w = skillHTTPRequest(t, h, http.MethodGet, "/search?q=发布&tenant_id=t1&viewer=u1&top_k=5", nil, coder)
	if w.Code != http.StatusOK {
		t.Fatalf("legacy search status=%d body=%s", w.Code, w.Body.String())
	}
}