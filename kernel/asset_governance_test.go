package kernel

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func newGovernanceTest(t *testing.T) (*SkillStore, StorageBackend, *AssetGovernanceService, *CatalogService) {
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
	gov := NewAssetGovernanceService(s, b, nil)
	if err := gov.EnsureGovernanceTables(context.Background()); err != nil {
		t.Fatalf("EnsureGovernanceTables: %v", err)
	}
	return s, b, gov, NewCatalogService(s, gov)
}

func govTestMemory(t *testing.T, b StorageBackend, tenant, user, id, fact string) {
	t.Helper()
	m := &Memory{
		MemoryID: id, IdempotencyKey: id, TenantID: tenant, UserID: user,
		Visibility: VisTenant, MemoryKind: KindFact, Fact: fact, Confidence: 0.9,
		Permission: Permission{Owner: user},
	}
	if err := b.Upsert(context.Background(), m); err != nil {
		t.Fatalf("upsert memory %s: %v", id, err)
	}
}

func govTestAsset(id, version, tenant, owner, memID string) *SkillAsset {
	a := testSkillAsset(id, tenant, owner)
	a.Version = version
	a.LifecycleStatus = SkillStatusDraft
	a.CreatedBy = owner
	a.EvidenceRefs = []SkillEvidenceRef{{
		Kind: "memory", Ref: memID, Summary: "真实发布记录证据",
	}}
	return a
}

func govAuthor(tenant, user string) SkillPrincipal {
	return SkillPrincipal{TenantID: tenant, UserID: user, Authenticated: true}
}

func govRole(tenant, user, role string) SkillPrincipal {
	return SkillPrincipal{TenantID: tenant, UserID: user, Roles: []string{role}, Authenticated: true}
}

func govMustActive(t *testing.T, gov *AssetGovernanceService, author, reviewer SkillPrincipal, a *SkillAsset) *AssetGovernanceRecord {
	t.Helper()
	ctx := context.Background()
	if _, err := gov.CreateGovernedDraft(ctx, author, a); err != nil {
		t.Fatalf("CreateGovernedDraft: %v", err)
	}
	if _, err := gov.Transition(ctx, reviewer, author.TenantID, a.AssetID, a.Version, SkillStatusReviewed, "review ok"); err != nil {
		t.Fatalf("transition reviewed: %v", err)
	}
	rec, err := gov.Transition(ctx, reviewer, author.TenantID, a.AssetID, a.Version, SkillStatusActive, "activate ok")
	if err != nil {
		t.Fatalf("transition active: %v", err)
	}
	return rec
}

func TestAssetGovernanceStateMachineAndPermissions(t *testing.T) {
	ctx := context.Background()
	store, b, gov, _ := newGovernanceTest(t)
	govTestMemory(t, b, "t1", "u1", "mem-gov-1", "发布前需要逐项核对")

	author := govAuthor("t1", "u1")
	reviewer := govRole("t1", "rev", "reviewer")
	admin := govRole("t1", "adm", "admin")
	reader := govAuthor("t1", "u2")

	a := govTestAsset("skill-gov-state", "1.0.0", "t1", "u1", "mem-gov-1")
	rec, err := gov.CreateGovernedDraft(ctx, author, a)
	if err != nil {
		t.Fatalf("create draft: %v", err)
	}
	if rec.Lifecycle != SkillStatusDraft || rec.Trust.Level != TrustProvisional {
		t.Fatalf("draft record lifecycle=%s trust=%s", rec.Lifecycle, rec.Trust.Level)
	}
	if len(rec.Evidence) != 1 || rec.Evidence[0].State != EvidenceValid {
		t.Fatalf("draft evidence=%+v, want valid", rec.Evidence)
	}
	// 状态机：draft 不能直接 active；reason 必填。
	if _, err := gov.Transition(ctx, reviewer, "t1", a.AssetID, "1.0.0", SkillStatusActive, "skip review"); !errors.Is(err, ErrGovernanceInvalidTransition) {
		t.Fatalf("draft->active err=%v, want ErrGovernanceInvalidTransition", err)
	}
	if _, err := gov.Transition(ctx, reviewer, "t1", a.AssetID, "1.0.0", SkillStatusReviewed, "  "); !errors.Is(err, ErrGovernanceReasonRequired) {
		t.Fatalf("empty reason err=%v, want ErrGovernanceReasonRequired", err)
	}
	// 写权限不等于审核权限：作者（无 reviewer 角色）不能自审/自批。
	if _, err := gov.Transition(ctx, author, "t1", a.AssetID, "1.0.0", SkillStatusReviewed, "self ok"); !errors.Is(err, ErrGovernanceForbidden) {
		t.Fatalf("author without reviewer role err=%v, want forbidden", err)
	}
	// 即使有 reviewer 角色也不能自审。
	authorReviewer := govRole("t1", "u1", "reviewer")
	if _, err := gov.Transition(ctx, authorReviewer, "t1", a.AssetID, "1.0.0", SkillStatusReviewed, "self review"); !errors.Is(err, ErrGovernanceSelfReview) {
		t.Fatalf("self review err=%v, want ErrGovernanceSelfReview", err)
	}
	// 只有读/写权限的普通用户不能审核。
	if _, err := gov.Transition(ctx, reader, "t1", a.AssetID, "1.0.0", SkillStatusReviewed, "no role"); !errors.Is(err, ErrGovernanceForbidden) {
		t.Fatalf("reader review err=%v, want forbidden", err)
	}
	if _, err := gov.Transition(ctx, reviewer, "t1", a.AssetID, "1.0.0", SkillStatusReviewed, "peer review ok"); err != nil {
		t.Fatalf("review: %v", err)
	}
	if got, _ := store.GetVersion(ctx, "t1", a.AssetID, "1.0.0"); got.LifecycleStatus != SkillStatusReviewed {
		t.Fatalf("store status=%s, want reviewed", got.LifecycleStatus)
	}
	if _, err := gov.Transition(ctx, reviewer, "t1", a.AssetID, "1.0.0", SkillStatusActive, "activate ok"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if got, _ := store.GetCurrent(ctx, "t1", a.AssetID); got.LifecycleStatus != SkillStatusActive || got.Version != "1.0.0" {
		t.Fatalf("current after activate=%+v", got)
	}
	// active 不能直接回 active / 回 reviewed / 回 draft；必须经过 deprecated/archived。
	if _, err := gov.Transition(ctx, reviewer, "t1", a.AssetID, "1.0.0", SkillStatusDraft, "quiet rollback"); !errors.Is(err, ErrGovernanceInvalidTransition) {
		t.Fatalf("active->draft err=%v, want ErrGovernanceInvalidTransition", err)
	}
	if _, err := gov.Transition(ctx, reviewer, "t1", a.AssetID, "1.0.0", SkillStatusDeprecated, "usage retired"); err != nil {
		t.Fatalf("deprecate: %v", err)
	}
	// deprecated 不能静默回 active。
	if _, err := gov.Transition(ctx, reviewer, "t1", a.AssetID, "1.0.0", SkillStatusActive, "silent reactivate"); !errors.Is(err, ErrGovernanceInvalidTransition) {
		t.Fatalf("deprecated->active err=%v, want ErrGovernanceInvalidTransition", err)
	}
	if _, err := gov.Transition(ctx, reviewer, "t1", a.AssetID, "1.0.0", SkillStatusArchived, "archive ok"); err != nil {
		t.Fatalf("archive: %v", err)
	}
	// archived 不能直接回 active，也不能 silent restore。
	if _, err := gov.Transition(ctx, reviewer, "t1", a.AssetID, "1.0.0", SkillStatusActive, "restore active"); !errors.Is(err, ErrGovernanceInvalidTransition) {
		t.Fatalf("archived->active err=%v, want ErrGovernanceInvalidTransition", err)
	}
	// archived → draft → reviewed → active 是显式重审路径。
	if _, err := gov.Transition(ctx, reviewer, "t1", a.AssetID, "1.0.0", SkillStatusDraft, "reopen for re-review"); err != nil {
		t.Fatalf("archive->draft: %v", err)
	}
	if _, err := gov.Transition(ctx, reviewer, "t1", a.AssetID, "1.0.0", SkillStatusReviewed, "re-reviewed"); err != nil {
		t.Fatalf("draft->reviewed: %v", err)
	}
	if _, err := gov.Transition(ctx, reviewer, "t1", a.AssetID, "1.0.0", SkillStatusActive, "reactivated after review"); err != nil {
		t.Fatalf("reviewed->active: %v", err)
	}
	// 跨租户治理禁止。
	if _, err := gov.Transition(ctx, govRole("t2", "adm2", "admin"), "t1", a.AssetID, "1.0.0", SkillStatusDeprecated, "cross tenant"); !errors.Is(err, ErrGovernanceForbidden) {
		t.Fatalf("cross tenant transition err=%v, want forbidden", err)
	}
	// 可信度更新：普通写者不能改；admin 可改且不改 lifecycle/permission。
	if _, err := gov.UpdateTrust(ctx, author, "t1", a.AssetID, "1.0.0", AssetTrust{Level: TrustTrusted, Score: 0.9}, "self trust"); !errors.Is(err, ErrGovernanceForbidden) {
		t.Fatalf("author UpdateTrust err=%v, want forbidden", err)
	}
	tr, err := gov.UpdateTrust(ctx, admin, "t1", a.AssetID, "1.0.0", AssetTrust{Level: TrustTrusted, Score: 0.92, VerificationCount: 3}, "verified in rehearsal")
	if err != nil {
		t.Fatalf("admin UpdateTrust: %v", err)
	}
	if tr.Trust.Level != TrustTrusted || tr.Trust.LastVerifiedAt == nil || tr.Lifecycle != SkillStatusActive {
		t.Fatalf("trust record=%+v", tr)
	}
	if got, _ := store.GetCurrent(ctx, "t1", a.AssetID); got.LifecycleStatus != SkillStatusActive || got.Scope.Owner != "u1" {
		t.Fatalf("trust update changed lifecycle/permission: %+v", got)
	}
}

func TestEvidenceChainGovernanceStatesAndAntiForgery(t *testing.T) {
	ctx := context.Background()
	store, b, gov, cat := newGovernanceTest(t)
	govTestMemory(t, b, "t1", "u1", "mem-valid", "有效来源")
	govTestMemory(t, b, "t2", "u2", "mem-other-tenant", "其他租户来源")
	author := govAuthor("t1", "u1")
	reviewer := govRole("t1", "rev", "reviewer")

	// 1) 跨租户证据不可见：引用 t2 的 memory 会被解析为 missing，不能审核/激活。
	cross := govTestAsset("skill-cross-evidence", "1.0.0", "t1", "u1", "mem-other-tenant")
	if _, err := gov.CreateGovernedDraft(ctx, author, cross); err != nil {
		t.Fatalf("create cross-evidence draft: %v", err)
	}
	if _, err := gov.Transition(ctx, reviewer, "t1", cross.AssetID, "1.0.0", SkillStatusReviewed, "review"); !errors.Is(err, ErrGovernanceEvidenceInvalid) {
		t.Fatalf("cross-tenant evidence review err=%v, want ErrGovernanceEvidenceInvalid", err)
	}
	if got, _ := store.GetVersion(ctx, "t1", cross.AssetID, "1.0.0"); got.LifecycleStatus != SkillStatusDraft {
		t.Fatalf("asset advanced despite invalid evidence: %s", got.LifecycleStatus)
	}

	// 2) 未配置验证器的 kind=doc 必须诚实 unverified，不能伪造 valid。
	fake := testSkillAsset("skill-unverified-kind", "t1", "u1")
	fake.Version = "1.0.0"
	fake.EvidenceRefs = []SkillEvidenceRef{{Kind: "doc", Ref: "doc:made-up", Summary: "口头声称"}}
	if _, err := gov.CreateGovernedDraft(ctx, author, fake); err != nil {
		t.Fatalf("create unverified draft: %v", err)
	}
	if _, err := gov.Transition(ctx, reviewer, "t1", fake.AssetID, "1.0.0", SkillStatusReviewed, "try review"); !errors.Is(err, ErrGovernanceEvidenceInvalid) {
		t.Fatalf("unverified evidence err=%v, want ErrGovernanceEvidenceInvalid", err)
	}

	// 3) 混合证据：一条真实有效 + 一条不存在；证据链逐条状态、摘要与引用。
	mixed := govTestAsset("skill-mixed-evidence", "1.0.0", "t1", "u1", "mem-valid")
	mixed.EvidenceRefs = append(mixed.EvidenceRefs, SkillEvidenceRef{Kind: "memory", Ref: "mem-does-not-exist", Summary: "不存在的来源"})
	rec, err := gov.CreateGovernedDraft(ctx, author, mixed)
	if err != nil {
		t.Fatalf("create mixed draft: %v", err)
	}
	states := map[string]AssetEvidenceState{}
	for _, ev := range rec.Evidence {
		states[ev.Ref] = ev.State
	}
	if states["mem-valid"] != EvidenceValid || states["mem-does-not-exist"] != EvidenceMissing {
		t.Fatalf("mixed evidence states=%v", states)
	}
	view, err := cat.GetEvidenceChain(ctx, govAuthor("t1", "u2"), "t1", mixed.AssetID, "1.0.0")
	// draft 属于历史/非 active，普通读者不可读证据链。
	if !errors.Is(err, ErrGovernanceForbidden) {
		t.Fatalf("reader draft evidence chain err=%v, want forbidden", err)
	}
	view, err = cat.GetEvidenceChain(ctx, govRole("t1", "aud", "auditor"), "t1", mixed.AssetID, "1.0.0")
	if err != nil {
		t.Fatalf("auditor evidence chain: %v", err)
	}
	if len(view.Evidence) != 2 || view.Summary != "真实发布记录证据" || view.Resolver == "" {
		t.Fatalf("evidence view=%+v", view)
	}
	if _, err := gov.Transition(ctx, reviewer, "t1", mixed.AssetID, "1.0.0", SkillStatusReviewed, "one valid is enough"); err != nil {
		t.Fatalf("mixed review: %v", err)
	}
	if _, err := gov.Transition(ctx, reviewer, "t1", mixed.AssetID, "1.0.0", SkillStatusActive, "activate mixed"); err != nil {
		t.Fatalf("mixed activate: %v", err)
	}

	// 4) 来源被删除后刷新 → deleted；验证 stale 状态后恢复 valid 才可激活。
	late := govTestAsset("skill-deleted-source", "1.0.0", "t1", "u1", "mem-will-delete")
	govTestMemory(t, b, "t1", "u1", "mem-will-delete", "即将删除来源")
	if _, err := gov.CreateGovernedDraft(ctx, author, late); err != nil {
		t.Fatalf("create late draft: %v", err)
	}
	provider, ok := b.(DBProvider)
	if !ok || provider.DB() == nil {
		t.Fatalf("sqlite backend should expose DB")
	}
	if _, err := provider.DB().ExecContext(ctx, `DELETE FROM memories WHERE memory_id = ?`, "mem-will-delete"); err != nil {
		t.Fatalf("delete memory: %v", err)
	}
	refreshed, err := gov.RefreshEvidence(ctx, author, "t1", late.AssetID, "1.0.0", "source removed")
	if err != nil {
		t.Fatalf("refresh after delete: %v", err)
	}
	if refreshed.Evidence[0].State != EvidenceDeleted {
		t.Fatalf("deleted source state=%s, want deleted", refreshed.Evidence[0].State)
	}
	if _, err := gov.Transition(ctx, reviewer, "t1", late.AssetID, "1.0.0", SkillStatusReviewed, "cannot review deleted"); !errors.Is(err, ErrGovernanceEvidenceInvalid) {
		t.Fatalf("deleted source review err=%v, want ErrGovernanceEvidenceInvalid", err)
	}

	// stale 状态：真实来源存在但快照过期时不得通过审核。
	staleMem := "mem-stale-toggle"
	govTestMemory(t, b, "t1", "u1", staleMem, "可刷新来源")
	toggle := &toggleEvidenceResolver{backend: &BackendEvidenceResolver{backend: b}, staleRef: staleMem, stale: true}
	gov2 := NewAssetGovernanceService(store, b, toggle)
	if err := gov2.EnsureGovernanceTables(ctx); err != nil {
		t.Fatalf("ensure gov2: %v", err)
	}
	staleAsset := govTestAsset("skill-stale-source", "1.0.0", "t1", "u1", staleMem)
	rec2, err := gov2.CreateGovernedDraft(ctx, author, staleAsset)
	if err != nil {
		t.Fatalf("create stale draft: %v", err)
	}
	if rec2.Evidence[0].State != EvidenceStale {
		t.Fatalf("initial stale state=%s", rec2.Evidence[0].State)
	}
	if _, err := gov2.Transition(ctx, reviewer, "t1", staleAsset.AssetID, "1.0.0", SkillStatusReviewed, "stale blocked"); !errors.Is(err, ErrGovernanceEvidenceInvalid) {
		t.Fatalf("stale review err=%v, want ErrGovernanceEvidenceInvalid", err)
	}
	toggle.stale = false
	if _, err := gov2.RefreshEvidence(ctx, author, "t1", staleAsset.AssetID, "1.0.0", "source fresh"); err != nil {
		t.Fatalf("refresh stale: %v", err)
	}
	if _, err := gov2.Transition(ctx, reviewer, "t1", staleAsset.AssetID, "1.0.0", SkillStatusReviewed, "fresh review"); err != nil {
		t.Fatalf("review after fresh: %v", err)
	}
	if _, err := gov2.Transition(ctx, reviewer, "t1", staleAsset.AssetID, "1.0.0", SkillStatusActive, "fresh activate"); err != nil {
		t.Fatalf("activate after fresh: %v", err)
	}
}

type toggleEvidenceResolver struct {
	backend  *BackendEvidenceResolver
	staleRef string
	stale    bool
}

func (r *toggleEvidenceResolver) Describe() string { return "toggle-test-resolver" }

func (r *toggleEvidenceResolver) Resolve(ctx context.Context, tenant, viewer string, ev AssetEvidenceRecord, previous AssetEvidenceState) (AssetEvidenceState, string) {
	if ev.Ref == r.staleRef && r.stale {
		return EvidenceStale, "snapshot older than allowed age"
	}
	return r.backend.Resolve(ctx, tenant, viewer, ev, previous)
}

func TestAssetGovernanceRevisionSupersedeAndAudit(t *testing.T) {
	ctx := context.Background()
	store, b, gov, cat := newGovernanceTest(t)
	govTestMemory(t, b, "t1", "u1", "mem-rev-1", "第一版证据")
	govTestMemory(t, b, "t1", "u1", "mem-rev-2", "第二版证据")
	author := govAuthor("t1", "u1")
	reviewer := govRole("t1", "rev", "reviewer")
	other := govAuthor("t1", "u2")

	v1 := govTestAsset("skill-rev", "1.0.0", "t1", "u1", "mem-rev-1")
	v1.Summary = "第一版做法摘要"
	govMustActive(t, gov, author, reviewer, v1)

	// 新版本草稿不能自动替换当前 active。
	v2 := govTestAsset("skill-rev", "1.1.0", "t1", "u1", "mem-rev-2")
	v2.Summary = "第二版做法摘要"
	rec2, err := gov.PublishGovernedDraft(ctx, author, "skill-rev", v2)
	if err != nil {
		t.Fatalf("PublishGovernedDraft v2: %v", err)
	}
	if rec2.Lifecycle != SkillStatusDraft {
		t.Fatalf("v2 lifecycle=%s, want draft", rec2.Lifecycle)
	}
	cur, err := store.GetCurrent(ctx, "t1", "skill-rev")
	if err != nil || cur.Version != "1.0.0" || cur.LifecycleStatus != SkillStatusActive {
		t.Fatalf("current while v2 draft = %+v err=%v, want v1 active", cur, err)
	}
	// 普通成员不能发布新版本；也不能修改 owner。
	if _, err := gov.PublishGovernedDraft(ctx, other, "skill-rev", govTestAsset("skill-rev", "1.2.0", "t1", "u1", "mem-rev-1")); !errors.Is(err, ErrGovernanceForbidden) {
		t.Fatalf("other publish err=%v, want forbidden", err)
	}
	ownerChange := govTestAsset("skill-rev", "1.2.0", "t1", "u2", "mem-rev-1")
	if _, err := gov.PublishGovernedDraft(ctx, author, "skill-rev", ownerChange); !errors.Is(err, ErrGovernanceForbidden) {
		t.Fatalf("owner change publish err=%v, want forbidden", err)
	}
	// 审核并激活 v2 → v1 自动 deprecated，审计记录 superseded。
	if _, err := gov.Transition(ctx, reviewer, "t1", "skill-rev", "1.1.0", SkillStatusReviewed, "v2 reviewed"); err != nil {
		t.Fatalf("review v2: %v", err)
	}
	if _, err := gov.Transition(ctx, reviewer, "t1", "skill-rev", "1.1.0", SkillStatusActive, "v2 active"); err != nil {
		t.Fatalf("activate v2: %v", err)
	}
	old, err := store.GetVersion(ctx, "t1", "skill-rev", "1.0.0")
	if err != nil || old.LifecycleStatus != SkillStatusDeprecated || old.Summary != "第一版做法摘要" {
		t.Fatalf("old v1 after supersede = %+v err=%v", old, err)
	}
	if cur, _ := store.GetCurrent(ctx, "t1", "skill-rev"); cur.Version != "1.1.0" || cur.LifecycleStatus != SkillStatusActive {
		t.Fatalf("current after v2 active = %+v", cur)
	}
	// 普通目录只显示当前 active v2；历史目录（reviewer）显示 v1 deprecated + v2 active。
	entries, err := cat.ListCatalog(ctx, other, AssetCatalogFilter{})
	if err != nil || len(entries) != 1 || entries[0].Asset.Version != "1.1.0" || !entries[0].Current {
		t.Fatalf("ordinary catalog=%+v err=%v", entries, err)
	}
	if _, err := cat.ListCatalog(ctx, other, AssetCatalogFilter{IncludeHistorical: true}); !errors.Is(err, ErrGovernanceForbidden) {
		t.Fatalf("reader historical catalog err=%v, want forbidden", err)
	}
	hist, err := cat.ListCatalog(ctx, reviewer, AssetCatalogFilter{IncludeHistorical: true})
	if err != nil || len(hist) != 2 {
		t.Fatalf("historical catalog len=%d err=%v, want 2", len(hist), err)
	}
	byVer := map[string]AssetCatalogEntry{}
	for _, e := range hist {
		byVer[e.Asset.Version] = e
	}
	if byVer["1.0.0"].Current || byVer["1.0.0"].Governance.Lifecycle != SkillStatusDeprecated {
		t.Fatalf("v1 historical entry=%+v", byVer["1.0.0"])
	}
	if !byVer["1.1.0"].Current || byVer["1.1.0"].Governance.Lifecycle != SkillStatusActive {
		t.Fatalf("v2 historical entry=%+v", byVer["1.1.0"])
	}
	// 审计含 superseded + 状态流转；且脱敏：reason 中的邮箱/手机号/密钥被替换，正文不进审计。
	secretReason := "review by alice@example.com phone 13800138000 token=abc123secret 密码=topsecret"
	if _, err := gov.Transition(ctx, reviewer, "t1", "skill-rev", "1.1.0", SkillStatusDeprecated, secretReason); err != nil {
		t.Fatalf("deprecate v2: %v", err)
	}
	audit, err := gov.ListAudit(ctx, govRole("t1", "aud", "auditor"), "t1", "skill-rev", 100)
	if err != nil {
		t.Fatalf("ListAudit auditor: %v", err)
	}
	if len(audit) < 6 {
		t.Fatalf("audit entries=%d, want >=6", len(audit))
	}
	sawSupersede, sawDeprecate := false, false
	for _, e := range audit {
		if e.Action == "superseded" && e.Version == "1.0.0" {
			sawSupersede = true
		}
		if e.Action == "transition" && e.ToStatus == string(SkillStatusDeprecated) && e.Version == "1.1.0" {
			sawDeprecate = true
			for _, raw := range []string{"alice@example.com", "13800138000", "abc123secret", "topsecret", "第一版做法摘要", "第二版做法摘要", "列出本次变更清单"} {
				if strings.Contains(e.Reason+e.Detail, raw) {
					t.Fatalf("audit leaked %q: reason=%q detail=%q", raw, e.Reason, e.Detail)
				}
			}
			if !strings.Contains(e.Reason, "[redacted") {
				t.Fatalf("audit reason not redacted: %q", e.Reason)
			}
		}
		if strings.Contains(e.Detail, "运行目标测试并记录退出码") {
			t.Fatalf("audit detail leaked step body: %q", e.Detail)
		}
	}
	if !sawSupersede || !sawDeprecate {
		t.Fatalf("audit missing entries: supersede=%v deprecate=%v entries=%+v", sawSupersede, sawDeprecate, audit)
	}
	// 读取/写权限不等于审计查询权限：普通成员（即使资产 owner? owner 可查自身资产）用读者他用户不行。
	if _, err := gov.ListAudit(ctx, govAuthor("t1", "u2"), "t1", "skill-rev", 10); !errors.Is(err, ErrGovernanceForbidden) {
		t.Fatalf("reader audit err=%v, want forbidden", err)
	}
	// 跨租户审计查询即使 admin 也禁止。
	if _, err := gov.ListAudit(ctx, govRole("t2", "adm2", "admin"), "t1", "skill-rev", 10); !errors.Is(err, ErrGovernanceForbidden) {
		t.Fatalf("cross tenant audit err=%v, want forbidden", err)
	}
	// 审计租户过滤：t2 admin 查 t2 看不到 t1 记录。
	t2audit, err := gov.ListAudit(ctx, govRole("t2", "adm2", "admin"), "t2", "", 100)
	if err != nil || len(t2audit) != 0 {
		t.Fatalf("t2 audit=%v err=%v, want empty", t2audit, err)
	}
}

func TestAssetGovernancePersistenceRestartAndGDPRCleanup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "governance.db")
	cfg := &StorageConfig{SQLite: &SQLiteConfig{Path: path}}

	b, err := newSQLiteBackend(ctx, cfg)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	govTestMemory(t, b, "t1", "u1", "mem-persist", "持久化来源记忆")
	store, err := NewSkillStore(b)
	if err != nil {
		t.Fatalf("NewSkillStore: %v", err)
	}
	gov := NewAssetGovernanceService(store, b, nil)
	if err := gov.EnsureGovernanceTables(ctx); err != nil {
		t.Fatalf("ensure tables: %v", err)
	}
	author := govAuthor("t1", "u1")
	admin := govRole("t1", "adm", "admin")
	reviewer := govRole("t1", "rev", "reviewer")
	a := govTestAsset("skill-persist", "1.0.0", "t1", "u1", "mem-persist")
	a.Summary = "敏感正文摘要不要进审计"
	govMustActive(t, gov, author, reviewer, a)
	if _, err := gov.UpdateTrust(ctx, admin, "t1", "skill-persist", "1.0.0", AssetTrust{Level: TrustTrusted, Score: 0.95, VerificationCount: 2}, "persist trust"); err != nil {
		t.Fatalf("update trust: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("close first backend: %v", err)
	}

	// 重启：重新打开同一 SQLite 文件，验证状态机/证据/可信度/审计持久化。
	b2, err := newSQLiteBackend(ctx, cfg)
	if err != nil {
		t.Fatalf("reopen sqlite: %v", err)
	}
	t.Cleanup(func() { _ = b2.Close() })
	store2, err := NewSkillStore(b2)
	if err != nil {
		t.Fatalf("NewSkillStore reopen: %v", err)
	}
	gov2 := NewAssetGovernanceService(store2, b2, nil)
	if err := gov2.EnsureGovernanceTables(ctx); err != nil {
		t.Fatalf("ensure tables reopen: %v", err)
	}
	cat2 := NewCatalogService(store2, gov2)
	got, err := store2.GetCurrent(ctx, "t1", "skill-persist")
	if err != nil || got.LifecycleStatus != SkillStatusActive {
		t.Fatalf("current after restart=%+v err=%v", got, err)
	}
	rec, err := gov2.GetGovernance(ctx, author, "t1", "skill-persist", "1.0.0")
	if err != nil {
		t.Fatalf("GetGovernance after restart: %v", err)
	}
	if rec.Trust.Level != TrustTrusted || rec.Lifecycle != SkillStatusActive || len(rec.Evidence) != 1 || rec.Evidence[0].State != EvidenceValid {
		t.Fatalf("record after restart=%+v", rec)
	}
	entries, err := cat2.ListCatalog(ctx, author, AssetCatalogFilter{})
	if err != nil || len(entries) != 1 || entries[0].EvidenceSummary == "" {
		t.Fatalf("catalog after restart=%+v err=%v", entries, err)
	}
	auditBefore, err := gov2.ListAudit(ctx, govRole("t1", "aud", "auditor"), "t1", "", 100)
	if err != nil {
		t.Fatalf("audit after restart: %v", err)
	}
	if len(auditBefore) < 4 {
		t.Fatalf("audit entries after restart=%d, want >=4", len(auditBefore))
	}
	seen := map[string]bool{}
	for _, e := range auditBefore {
		seen[e.Action] = true
		if e.TenantID != "t1" || e.AssetID != "skill-persist" || e.Actor == "" || e.CreatedAt.IsZero() {
			t.Fatalf("audit entry missing required fields: %+v", e)
		}
	}
	for _, act := range []string{"register", "transition", "trust_update"} {
		if !seen[act] {
			t.Fatalf("audit missing action %q: %v", act, seen)
		}
	}

	// GDPR 清理：删除版本正文/治理记录，保留脱敏审计墓碑；清理后目录/召回不再可见。
	cleanReason := "gdpr request by bob@example.com token=del-secret"
	res, err := gov2.CleanupAsset(ctx, author, "t1", "skill-persist", cleanReason)
	if err != nil {
		t.Fatalf("CleanupAsset: %v", err)
	}
	if res.DeletedVersions != 1 || res.DeletedEvidence != 1 || !res.AuditRetained {
		t.Fatalf("cleanup result=%+v", res)
	}
	if _, err := store2.GetCurrent(ctx, "t1", "skill-persist"); !errors.Is(err, ErrSkillNotFound) {
		t.Fatalf("GetCurrent after cleanup err=%v, want ErrSkillNotFound", err)
	}
	if _, err := gov2.loadRecord(ctx, "t1", "skill-persist", "1.0.0"); !errors.Is(err, ErrGovernanceNotFound) {
		t.Fatalf("governance record after cleanup err=%v, want ErrGovernanceNotFound", err)
	}
	auditAfter, err := gov2.ListAudit(ctx, govRole("t1", "aud", "auditor"), "t1", "skill-persist", 100)
	if err != nil {
		t.Fatalf("audit after cleanup: %v", err)
	}
	foundTombstone := false
	for _, e := range auditAfter {
		if strings.Contains(e.Reason+e.Detail, "敏感正文摘要不要进审计") || strings.Contains(e.Detail, "列出本次变更清单") {
			t.Fatalf("audit leaked body after cleanup: %+v", e)
		}
		if strings.Contains(e.Reason, "bob@example.com") || strings.Contains(e.Reason, "del-secret") {
			t.Fatalf("cleanup reason not redacted: %q", e.Reason)
		}
		if e.Action == "cleanup" {
			foundTombstone = true
			if e.AssetID != "skill-persist" || e.Actor != "u1" || e.CreatedAt.IsZero() || !strings.Contains(e.Detail, "versions=1") {
				t.Fatalf("tombstone entry=%+v", e)
			}
		}
	}
	if !foundTombstone {
		t.Fatalf("cleanup audit tombstone missing: %+v", auditAfter)
	}
	// cleanup 后目录为空，召回也不会带出已清理资产。
	entries, err = cat2.ListCatalog(ctx, govRole("t1", "adm", "admin"), AssetCatalogFilter{IncludeHistorical: true})
	if err != nil || len(entries) != 0 {
		t.Fatalf("catalog after cleanup=%+v err=%v", entries, err)
	}
	// 事务外可变状态未被清理破坏：t1 无资产，但旧表/其他租户数据不受影响（这里只断言清理接口幂等等待）。
	if _, err := gov2.CleanupAsset(ctx, author, "t1", "skill-persist", "again"); !errors.Is(err, ErrGovernanceNotFound) {
		t.Fatalf("second cleanup err=%v, want ErrGovernanceNotFound", err)
	}
}

// 确保 database/sql import 被使用（DBProvider.DB 返回 *sql.DB）。
var _ *sql.DB
