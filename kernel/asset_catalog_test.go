package kernel

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestGovernanceStateCatalogAndGovernedRecall(t *testing.T) {
	ctx := context.Background()
	_, b, gov, cat := newGovernanceTest(t)
	now := time.Now().UTC()
	govTestMemory(t, b, "t1", "u1", "mem-cat-valid", "有效发布证据")
	govTestMemory(t, b, "t1", "u1", "mem-cat-deleted", "即将失效的发布证据")
	govTestMemory(t, b, "t2", "t2user", "mem-cat-t2", "租户2证据")

	author := govAuthor("t1", "u1")
	reviewer := govRole("t1", "rev", "reviewer")
	reader := govAuthor("t1", "u2")
	auditor := govRole("t1", "aud", "auditor")

	// 当前有效 active（ID 靠后，用于验证 topK 前先做证据过滤）。
	valid := govTestAsset("skill-z-active", "1.0.0", "t1", "u1", "mem-cat-valid")
	valid.Summary = "发布前逐项核对的有效做法"
	govMustActive(t, gov, author, reviewer, valid)

	// active 但证据来源后来被删除 → 刷新为 deleted，普通目录/召回都不得返回。
	deleted := govTestAsset("skill-a-deleted-evidence", "1.0.0", "t1", "u1", "mem-cat-deleted")
	deleted.Summary = "来源已删除的发布做法"
	govMustActive(t, gov, author, reviewer, deleted)
	provider := b.(DBProvider)
	if _, err := provider.DB().ExecContext(ctx, `DELETE FROM memories WHERE memory_id = ?`, "mem-cat-deleted"); err != nil {
		t.Fatalf("delete evidence memory: %v", err)
	}
	if _, err := gov.RefreshEvidence(ctx, author, "t1", deleted.AssetID, "1.0.0", "source removed"); err != nil {
		t.Fatalf("refresh deleted evidence: %v", err)
	}

	// 已过期 active：不在目录/召回中出现。
	expired := govTestAsset("skill-b-expired", "1.0.0", "t1", "u1", "mem-cat-valid")
	expired.CreatedAt = now.Add(-2 * time.Hour)
	exp := now.Add(-1 * time.Hour)
	expired.ExpiresAt = &exp
	expired.Summary = "过期的发布做法"
	govMustActive(t, gov, author, reviewer, expired)

	// 仅 draft、未审核：普通目录与召回不可见。
	draft := govTestAsset("skill-c-draft", "1.0.0", "t1", "u1", "mem-cat-valid")
	draft.Summary = "草稿发布做法"
	if _, err := gov.CreateGovernedDraft(ctx, author, draft); err != nil {
		t.Fatalf("create draft: %v", err)
	}

	// 跨租户 active：t1 调用方不可见。
	t2Author := govAuthor("t2", "t2user")
	t2Reviewer := govRole("t2", "rev2", "reviewer")
	t2Asset := govTestAsset("skill-d-t2", "1.0.0", "t2", "t2user", "mem-cat-t2")
	govMustActive(t, gov, t2Author, t2Reviewer, t2Asset)

	// 私有 active（owner u3）：非 owner 不可见，即使 active 且证据有效。
	govTestMemory(t, b, "t1", "u3", "mem-cat-private", "私有发布证据")
	private := govTestAsset("skill-e-private", "1.0.0", "t1", "u3", "mem-cat-private")
	private.Scope.Visibility = VisPrivate
	private.Scope.Permission = Permission{Owner: "u3"}
	private.Summary = "私有发布做法"
	govMustActive(t, gov, govAuthor("t1", "u3"), reviewer, private)

	// 普通成员目录：仅当前 active、在范围/权限内、未过期、证据有效。
	entries, err := cat.ListCatalog(ctx, reader, AssetCatalogFilter{})
	if err != nil {
		t.Fatalf("ListCatalog reader: %v", err)
	}
	if len(entries) != 1 || entries[0].Asset.AssetID != "skill-z-active" || !entries[0].Current {
		t.Fatalf("reader catalog=%+v, want only skill-z-active", entries)
	}
	if entries[0].Governance == nil || entries[0].Governance.Lifecycle != SkillStatusActive ||
		len(entries[0].Evidence) != 1 || entries[0].Evidence[0].State != EvidenceValid ||
		entries[0].EvidenceSummary != "真实发布记录证据" || entries[0].Trust.Level == "" {
		t.Fatalf("catalog entry missing governance/evidence summary: %+v", entries[0])
	}
	// 项目过滤：proj-a 命中，proj-b 为空。
	if got, err := cat.ListCatalog(ctx, reader, AssetCatalogFilter{ProjectID: "proj-b"}); err != nil || len(got) != 0 {
		t.Fatalf("project filter proj-b=%+v err=%v, want empty", got, err)
	}
	// 普通目录查询非 active 状态返回稳定空集；显式历史需要权限。
	if got, err := cat.ListCatalog(ctx, reader, AssetCatalogFilter{Status: SkillStatusDraft}); err != nil || len(got) != 0 {
		t.Fatalf("reader draft filter=%+v err=%v, want empty", got, err)
	}
	if _, err := cat.ListCatalog(ctx, reader, AssetCatalogFilter{IncludeHistorical: true}); !errors.Is(err, ErrGovernanceForbidden) {
		t.Fatalf("reader include_history err=%v, want forbidden", err)
	}
	// 私有资产 owner 自己可以看到（同时可见租户内其他 active 资产）。
	privEntries, err := cat.ListCatalog(ctx, govAuthor("t1", "u3"), AssetCatalogFilter{})
	if err != nil || len(privEntries) != 2 {
		t.Fatalf("owner private catalog=%+v err=%v, want 2", privEntries, err)
	}
	sawPrivate := false
	for _, e := range privEntries {
		if e.Asset.AssetID == "skill-e-private" {
			sawPrivate = true
		}
	}
	if !sawPrivate {
		t.Fatalf("owner private catalog missing skill-e-private: %+v", privEntries)
	}

	// 治理角色历史目录：可以看到 draft/expired/evidence-deleted 条目及真实状态。
	hist, err := cat.ListCatalog(ctx, reviewer, AssetCatalogFilter{IncludeHistorical: true, ProjectID: "proj-a"})
	if err != nil {
		t.Fatalf("reviewer historical catalog: %v", err)
	}
	byID := map[string]AssetCatalogEntry{}
	for _, e := range hist {
		byID[e.Asset.AssetID] = e
		if e.Asset.Scope.TenantID != "t1" {
			t.Fatalf("historical catalog leaked cross tenant asset: %+v", e.Asset)
		}
	}
	for _, id := range []string{"skill-z-active", "skill-a-deleted-evidence", "skill-b-expired", "skill-c-draft"} {
		if _, ok := byID[id]; !ok {
			t.Fatalf("historical catalog missing %s; got=%v", id, byID)
		}
	}
	if _, ok := byID["skill-d-t2"]; ok {
		t.Fatalf("historical catalog leaked t2 asset")
	}
	if _, ok := byID["skill-e-private"]; ok {
		t.Fatalf("historical catalog leaked private asset to reviewer")
	}
	if byID["skill-a-deleted-evidence"].Evidence[0].State != EvidenceDeleted {
		t.Fatalf("deleted evidence state=%s", byID["skill-a-deleted-evidence"].Evidence[0].State)
	}
	if byID["skill-c-draft"].Current {
		t.Fatalf("draft should not be marked current: %+v", byID["skill-c-draft"])
	}
	// 历史状态过滤可用。
	drafts, err := cat.ListCatalog(ctx, reviewer, AssetCatalogFilter{IncludeHistorical: true, Status: SkillStatusDraft})
	if err != nil || len(drafts) != 1 || drafts[0].Asset.AssetID != "skill-c-draft" {
		t.Fatalf("historical status filter drafts=%+v err=%v", drafts, err)
	}

	// 证据链：active 普通成员可读；draft 普通成员不可读，审计角色可读且带摘要/引用。
	view, err := cat.GetEvidenceChain(ctx, reader, "t1", "skill-z-active", "1.0.0")
	if err != nil {
		t.Fatalf("active evidence chain reader: %v", err)
	}
	if len(view.Evidence) != 1 || view.Evidence[0].Ref != "mem-cat-valid" || view.Summary != "真实发布记录证据" || view.Resolver == "" {
		t.Fatalf("active evidence chain=%+v", view)
	}
	if _, err := cat.GetEvidenceChain(ctx, reader, "t1", "skill-c-draft", "1.0.0"); !errors.Is(err, ErrGovernanceForbidden) {
		t.Fatalf("reader draft evidence chain err=%v, want forbidden", err)
	}
	if _, err := cat.GetEvidenceChain(ctx, auditor, "t1", "skill-c-draft", "1.0.0"); err != nil {
		t.Fatalf("auditor draft evidence chain: %v", err)
	}

	// 治理召回：只返回当前 active + 权限内 + 证据有效 + 触发匹配的候选。
	recall, err := cat.RecallGovernedActive(ctx, reader, SkillRecallRequest{
		TenantID: "t1", Query: "发布", ProjectID: "proj-a", TopK: 1,
	})
	if err != nil {
		t.Fatalf("RecallGovernedActive: %v", err)
	}
	if len(recall.Candidates) != 1 || recall.Candidates[0].AssetID != "skill-z-active" || recall.Candidates[0].Version != "1.0.0" {
		t.Fatalf("governed recall topK=1 candidates=%+v, want z-active", recall.Candidates)
	}
	if recall.ExcludedByEvidence < 1 {
		t.Fatalf("expected evidence-deleted active candidate excluded, got %+v", recall)
	}
	c := recall.Candidates[0]
	if c.Status != SkillStatusActive || c.Score <= 0 || len(c.EvidenceRefs) == 0 || c.EvidenceSummary != "真实发布记录证据" || c.Trust.Level == "" {
		t.Fatalf("governed candidate missing fields: %+v", c)
	}
	for _, ev := range c.EvidenceRefs {
		if ev.Kind != "memory" || ev.Ref == "" {
			t.Fatalf("candidate evidence ref invalid: %+v", ev)
		}
	}
	// 跨租户召回请求被拒绝。
	if _, err := cat.RecallGovernedActive(ctx, reader, SkillRecallRequest{TenantID: "t2", Query: "发布"}); !errors.Is(err, ErrGovernanceForbidden) {
		t.Fatalf("cross tenant recall err=%v, want forbidden", err)
	}
	// 无匹配时稳定空集（非 nil）。
	empty, err := cat.RecallGovernedActive(ctx, reader, SkillRecallRequest{Query: "回滚演练", ProjectID: "proj-a"})
	if err != nil {
		t.Fatalf("no-match recall: %v", err)
	}
	if empty.Candidates == nil || len(empty.Candidates) != 0 {
		t.Fatalf("no-match candidates=%#v, want non-nil empty", empty.Candidates)
	}
}
