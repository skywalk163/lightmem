package kernel

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func newSkillStoreTest(t *testing.T) (*SkillStore, StorageBackend) {
	t.Helper()
	b, err := newSQLiteBackend(context.Background(), nil)
	if err != nil {
		t.Fatalf("newSQLiteBackend: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	s, err := NewSkillStore(b)
	if err != nil {
		t.Fatalf("NewSkillStore: %v", err)
	}
	return s, b
}

func TestAssetVersionStoreImmutableAndHistory(t *testing.T) {
	ctx := context.Background()
	s, _ := newSkillStoreTest(t)

	v1 := testSkillAsset("skill-release-check", "t1", "u1")
	v1.Version = "1.0.0"
	v1.Summary = "初版摘要"
	v1.LifecycleStatus = SkillStatusDraft
	created, err := s.CreateVersion(ctx, v1)
	if err != nil {
		t.Fatalf("CreateVersion v1: %v", err)
	}
	if created.LifecycleStatus != SkillStatusDraft {
		t.Fatalf("created status=%s, want draft", created.LifecycleStatus)
	}
	// 重复创建同一资产必须明确失败。
	if _, err := s.CreateVersion(ctx, v1); !errors.Is(err, ErrSkillAssetExists) {
		t.Fatalf("duplicate CreateVersion err=%v, want ErrSkillAssetExists", err)
	}

	v2 := testSkillAsset("skill-release-check", "t1", "u1")
	v2.Version = "1.1.0"
	v2.Summary = "新版摘要"
	v2.LifecycleStatus = SkillStatusActive
	if _, err := s.PublishVersion(ctx, v2); err != nil {
		t.Fatalf("PublishVersion v2: %v", err)
	}

	old, err := s.GetVersion(ctx, "t1", "skill-release-check", "1.0.0")
	if err != nil {
		t.Fatalf("GetVersion old: %v", err)
	}
	if old.Summary != "初版摘要" || old.LifecycleStatus != SkillStatusDraft {
		t.Fatalf("old version mutated: summary=%q status=%s", old.Summary, old.LifecycleStatus)
	}
	cur, err := s.GetCurrent(ctx, "t1", "skill-release-check")
	if err != nil {
		t.Fatalf("GetCurrent: %v", err)
	}
	if cur.Version != "1.1.0" || cur.Summary != "新版摘要" || cur.LifecycleStatus != SkillStatusActive {
		t.Fatalf("current=%+v, want v1.1.0 active", cur)
	}
	versions, err := s.ListVersions(ctx, "t1", "skill-release-check")
	if err != nil {
		t.Fatalf("ListVersions: %v", err)
	}
	if len(versions) != 2 || versions[0].Version != "1.0.0" || versions[1].Version != "1.1.0" {
		t.Fatalf("versions=%v, want [1.0.0, 1.1.0]", versions)
	}

	// 重复/冲突版本与倒序版本均明确报错，且不改写旧版。
	if _, err := s.PublishVersion(ctx, v2); !errors.Is(err, ErrSkillVersionExists) {
		t.Fatalf("duplicate PublishVersion err=%v, want ErrSkillVersionExists", err)
	}
	older := testSkillAsset("skill-release-check", "t1", "u1")
	older.Version = "1.0.5"
	if _, err := s.PublishVersion(ctx, older); !errors.Is(err, ErrSkillVersionNotNewer) {
		t.Fatalf("older PublishVersion err=%v, want ErrSkillVersionNotNewer", err)
	}
	// 新版本不得改写 owner/tenant。
	scopeChange := testSkillAsset("skill-release-check", "t1", "u2")
	scopeChange.Version = "2.0.0"
	if _, err := s.PublishVersion(ctx, scopeChange); !errors.Is(err, ErrSkillValidation) {
		t.Fatalf("scope change err=%v, want validation error", err)
	}
	if _, err := s.GetVersion(ctx, "t1", "skill-release-check", "1.0.0"); err != nil {
		t.Fatalf("old version disappeared after conflicts: %v", err)
	}
}

func TestSkillRecallVisibilityStatusExpiryAndEvidence(t *testing.T) {
	ctx := context.Background()
	s, b := newSkillStoreTest(t)

	// 真实来源链：Skill 证据指向存储中的真实记忆，并由后端可追溯读取。
	src := &Memory{
		MemoryID: "mem-release-record", IdempotencyKey: "mem-release-record",
		TenantID: "t1", UserID: "u1", Visibility: VisTenant,
		MemoryKind: KindFact, Fact: "上次发布留下核对清单", Confidence: 0.9,
		Permission: Permission{Owner: "u1"},
	}
	if err := b.Upsert(ctx, src); err != nil {
		t.Fatalf("upsert evidence memory: %v", err)
	}
	if got, err := b.Get(ctx, src.MemoryID, "u1", "t1"); err != nil || got.Fact != src.Fact {
		t.Fatalf("evidence source not traceable: got=%v err=%v", got, err)
	}

	add := func(id, version string, status SkillLifecycleStatus, mutate func(a *SkillAsset)) {
		t.Helper()
		a := testSkillAsset(id, "t1", "u1")
		a.Version = version
		a.LifecycleStatus = status
		a.EvidenceRefs = []SkillEvidenceRef{{Kind: "memory", Ref: src.MemoryID, Summary: "真实发布记录"}}
		if mutate != nil {
			mutate(a)
		}
		if _, err := s.CreateVersion(ctx, a); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	add("skill-good", "1.0.0", SkillStatusActive, nil)
	goodV2 := testSkillAsset("skill-good", "t1", "u1")
	goodV2.Version = "1.1.0"
	goodV2.LifecycleStatus = SkillStatusActive
	goodV2.Summary = "1.1.0 新做法"
	goodV2.EvidenceRefs = []SkillEvidenceRef{{Kind: "memory", Ref: src.MemoryID, Summary: "真实发布记录"}}
	if _, err := s.PublishVersion(ctx, goodV2); err != nil {
		t.Fatalf("publish good v1.1.0: %v", err)
	}
	add("skill-draft", "1.0.0", SkillStatusDraft, nil)
	add("skill-deprecated", "1.0.0", SkillStatusActive, nil)
	if err := s.SetStatus(ctx, "t1", "skill-deprecated", "1.0.0", SkillStatusDeprecated, "u1", "旧流程"); err != nil {
		t.Fatalf("deprecate: %v", err)
	}
	add("skill-archived", "1.0.0", SkillStatusActive, nil)
	if err := s.SetStatus(ctx, "t1", "skill-archived", "1.0.0", SkillStatusArchived, "u1", "归档"); err != nil {
		t.Fatalf("archive: %v", err)
	}
	add("skill-expired", "1.0.0", SkillStatusActive, func(a *SkillAsset) {
		now := time.Now().UTC()
		created := now.Add(-2 * time.Hour)
		expired := now.Add(-time.Hour)
		a.CreatedAt = created
		a.ExpiresAt = &expired
	})
	add("skill-other-project", "1.0.0", SkillStatusActive, func(a *SkillAsset) {
		a.Triggers.Projects = []string{"proj-b"}
	})
	add("skill-private-other", "1.0.0", SkillStatusActive, func(a *SkillAsset) {
		a.Scope.Owner = "u2"
		a.Scope.Permission.Owner = "u2"
		a.Scope.Visibility = VisPrivate
	})
	add("skill-other-tenant", "1.0.0", SkillStatusActive, func(a *SkillAsset) {
		a.Scope.TenantID = "t2"
		a.Scope.Visibility = VisTenant
	})

	p := SkillPrincipal{TenantID: "t1", UserID: "u1", Authenticated: true}
	resp, err := s.Recall(ctx, p, SkillRecallRequest{TenantID: "t1", Query: "准备发布", ProjectID: "proj-a"})
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(resp.Candidates) != 1 {
		t.Fatalf("candidates=%d (%+v), want exactly active good 1.1.0", len(resp.Candidates), resp.Candidates)
	}
	c := resp.Candidates[0]
	if c.AssetID != "skill-good" || c.Version != "1.1.0" || c.Status != SkillStatusActive {
		t.Fatalf("candidate=%+v, want skill-good@1.1.0 active", c)
	}
	if len(c.MatchedOn) == 0 || len(c.EvidenceRefs) != 1 || c.EvidenceRefs[0].Ref != src.MemoryID {
		t.Fatalf("candidate missing trigger/evidence: %+v", c)
	}
	if resp.ExcludedByStatus < 3 {
		t.Fatalf("ExcludedByStatus=%d, want >=3 (draft/deprecated/archived)", resp.ExcludedByStatus)
	}
	if resp.ExcludedByExpiry != 1 {
		t.Fatalf("ExcludedByExpiry=%d, want 1", resp.ExcludedByExpiry)
	}
	if resp.ExcludedByScope != 1 {
		t.Fatalf("ExcludedByScope=%d, want 1 (private other)", resp.ExcludedByScope)
	}
	if resp.ExcludedByTrigger < 1 {
		t.Fatalf("ExcludedByTrigger=%d, want >=1 (other project)", resp.ExcludedByTrigger)
	}

	// 新版本 draft 不会替换当前生效版本；旧 active 仍应返回。
	v3 := testSkillAsset("skill-good", "t1", "u1")
	v3.Version = "1.2.0"
	v3.LifecycleStatus = SkillStatusDraft
	if _, err := s.PublishVersion(ctx, v3); err != nil {
		t.Fatalf("publish draft v1.2.0: %v", err)
	}
	resp2, err := s.Recall(ctx, p, SkillRecallRequest{TenantID: "t1", Query: "准备发布", ProjectID: "proj-a"})
	if err != nil {
		t.Fatalf("Recall after draft publish: %v", err)
	}
	if len(resp2.Candidates) != 1 || resp2.Candidates[0].Version != "1.1.0" {
		t.Fatalf("draft version must not replace active: %+v", resp2.Candidates)
	}

	// 禁用后不召回（不靠 confidence 绕过）。
	if err := s.SetStatus(ctx, "t1", "skill-good", "1.1.0", SkillStatusDeprecated, "u1", "停用"); err != nil {
		t.Fatalf("deprecate good: %v", err)
	}
	resp3, err := s.Recall(ctx, p, SkillRecallRequest{TenantID: "t1", Query: "准备发布", ProjectID: "proj-a"})
	if err != nil {
		t.Fatalf("Recall after deprecate: %v", err)
	}
	if len(resp3.Candidates) != 0 {
		t.Fatalf("deprecated skill recalled: %+v", resp3.Candidates)
	}

	// 其他租户主体无法召回 t1 的 skill。
	other := SkillPrincipal{TenantID: "t2", UserID: "u9", Authenticated: true}
	resp4, err := s.Recall(ctx, other, SkillRecallRequest{TenantID: "t2", Query: "准备发布", ProjectID: "proj-a"})
	if err != nil {
		t.Fatalf("Recall other tenant: %v", err)
	}
	for _, cand := range resp4.Candidates {
		if cand.AssetID == "skill-good" || cand.AssetID == "skill-private-other" {
			t.Fatalf("cross-tenant leak: %+v", cand)
		}
	}
}

func TestSkillOldKindsUntouched(t *testing.T) {
	ctx := context.Background()
	s, b := newSkillStoreTest(t)
	for _, m := range []*Memory{
		{MemoryID: "m-fact", IdempotencyKey: "m-fact", TenantID: "t1", UserID: "u1", Visibility: VisTenant, MemoryKind: KindFact, Fact: "发布前看事实", Confidence: 0.9, Layer: LayerL1, Permission: Permission{Owner: "u1"}},
		{MemoryID: "m-proc", IdempotencyKey: "m-proc", TenantID: "t1", UserID: "u1", Visibility: VisTenant, MemoryKind: KindProcedure, Fact: "发布前看流程", Confidence: 0.8, Layer: LayerL2, Permission: Permission{Owner: "u1"}},
		{MemoryID: "m-goal", IdempotencyKey: "m-goal", TenantID: "t1", UserID: "u1", Visibility: VisTenant, MemoryKind: KindGoal, Fact: "发布目标", Confidence: 0.7, Layer: LayerL1, Permission: Permission{Owner: "u1"}},
	} {
		if err := b.Upsert(ctx, m); err != nil {
			t.Fatalf("upsert %s: %v", m.MemoryID, err)
		}
	}
	beforeQ, err := b.Query(ctx, QueryParams{TenantID: "t1", Viewer: "u1", Text: "发布", TopK: 10})
	if err != nil {
		t.Fatalf("query before: %v", err)
	}
	beforeProc, _ := b.CountByKind(ctx, KindProcedure, "t1")

	a := testSkillAsset("skill-old-kinds", "t1", "u1")
	a.LifecycleStatus = SkillStatusActive
	if _, err := s.CreateVersion(ctx, a); err != nil {
		t.Fatalf("create skill: %v", err)
	}
	afterQ, err := b.Query(ctx, QueryParams{TenantID: "t1", Viewer: "u1", Text: "发布", TopK: 10})
	if err != nil {
		t.Fatalf("query after: %v", err)
	}
	afterProc, _ := b.CountByKind(ctx, KindProcedure, "t1")
	if len(beforeQ) != len(afterQ) {
		t.Fatalf("memory query changed after skill create: %d -> %d", len(beforeQ), len(afterQ))
	}
	for i := range beforeQ {
		if beforeQ[i].MemoryID != afterQ[i].MemoryID {
			t.Fatalf("memory query order changed at %d: %s -> %s", i, beforeQ[i].MemoryID, afterQ[i].MemoryID)
		}
	}
	if beforeProc != afterProc {
		t.Fatalf("CountByKind procedure changed: %d -> %d", beforeProc, afterProc)
	}
	for _, qr := range afterQ {
		if qr.MemoryID == a.AssetID {
			t.Fatalf("skill leaked into memory query: %+v", qr)
		}
	}
}

func TestAssetVersionRestartPersistenceAndIsolation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "lightmem-skill.db")
	cfg := &StorageConfig{SQLite: &SQLiteConfig{Path: path}}
	b1, err := newSQLiteBackend(ctx, cfg)
	if err != nil {
		t.Fatalf("open backend: %v", err)
	}
	s1, err := NewSkillStore(b1)
	if err != nil {
		t.Fatalf("NewSkillStore 1: %v", err)
	}
	v1 := testSkillAsset("skill-restart", "t1", "u1")
	v1.Version = "1.0.0"
	if _, err := s1.CreateVersion(ctx, v1); err != nil {
		t.Fatalf("create v1: %v", err)
	}
	v2 := testSkillAsset("skill-restart", "t1", "u1")
	v2.Version = "1.1.0"
	v2.LifecycleStatus = SkillStatusActive
	if _, err := s1.PublishVersion(ctx, v2); err != nil {
		t.Fatalf("publish v2: %v", err)
	}
	if err := s1.SetStatus(ctx, "t1", "skill-restart", "1.1.0", SkillStatusDeprecated, "u1", "重启前弃用"); err != nil {
		t.Fatalf("deprecate: %v", err)
	}
	if err := b1.Close(); err != nil {
		t.Fatalf("close backend 1: %v", err)
	}

	b2, err := newSQLiteBackend(ctx, cfg)
	if err != nil {
		t.Fatalf("reopen backend: %v", err)
	}
	t.Cleanup(func() { _ = b2.Close() })
	s2, err := NewSkillStore(b2)
	if err != nil {
		t.Fatalf("NewSkillStore 2: %v", err)
	}
	versions, err := s2.ListVersions(ctx, "t1", "skill-restart")
	if err != nil {
		t.Fatalf("list after restart: %v", err)
	}
	if len(versions) != 2 {
		t.Fatalf("versions after restart=%d, want 2", len(versions))
	}
	old, err := s2.GetVersion(ctx, "t1", "skill-restart", "1.0.0")
	if err != nil || old.Summary != v1.Summary {
		t.Fatalf("old version not persisted: %+v err=%v", old, err)
	}
	cur, err := s2.GetCurrent(ctx, "t1", "skill-restart")
	if err != nil || cur.Version != "1.1.0" || cur.LifecycleStatus != SkillStatusDeprecated {
		t.Fatalf("state/status not persisted: %+v err=%v", cur, err)
	}
	// 重启后范围隔离仍在：u2 不能读 private，other tenant 不能读 tenant。
	if _, err := s2.GetCurrent(ctx, "t2", "skill-restart"); !errors.Is(err, ErrSkillNotFound) {
		t.Fatalf("cross-tenant direct store read err=%v, want ErrSkillNotFound", err)
	}
	priv := testSkillAsset("skill-restart-private", "t1", "u1")
	priv.Scope.Visibility = VisPrivate
	if _, err := s2.CreateVersion(ctx, priv); err != nil {
		t.Fatalf("create private: %v", err)
	}
	got, _ := s2.GetCurrent(ctx, "t1", "skill-restart-private")
	if SkillCanRead(got, SkillPrincipal{TenantID: "t1", UserID: "u2"}) {
		t.Fatal("private skill readable by other user after restart")
	}
}
