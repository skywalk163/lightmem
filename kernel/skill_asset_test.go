package kernel

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func testSkillAsset(id, tenant, owner string) *SkillAsset {
	return &SkillAsset{
		AssetID: id,
		Version: "1.0.0",
		Name:    "发布前核对清单",
		Summary: "在发布任务中按步骤核对并保留证据",
		Scope: SkillScope{
			TenantID:   tenant,
			Owner:      owner,
			ProjectID:  "proj-a",
			Visibility: VisTenant,
			Permission: Permission{Owner: owner},
		},
		Triggers: SkillTrigger{
			Keywords: []string{"发布"},
			Projects: []string{"proj-a"},
		},
		Boundary: SkillBoundary{ExcludeKeywords: []string{"回滚演练"}},
		Steps: []SkillStep{
			{Order: 1, Title: "检查变更", Instruction: "列出本次变更清单"},
			{Order: 2, Title: "运行测试", Instruction: "运行目标测试并记录退出码"},
		},
		ValidationRules: []SkillValidationRule{
			{ID: "r1", Description: "测试全绿", Kind: "equals", Pattern: "exit=0", Required: true},
		},
		EvidenceRefs: []SkillEvidenceRef{
			{Kind: "memory", Ref: "mem-source-1", Summary: "上次发布记录"},
		},
		LifecycleStatus: SkillStatusDraft,
		Confidence:      0.8,
		CreatedBy:       owner,
	}
}

func TestSkillValidateRejectsMalformed(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(a *SkillAsset)
		field  string
	}{
		{"missing asset_id", func(a *SkillAsset) { a.AssetID = "" }, "asset_id"},
		{"invalid version v-prefix", func(a *SkillAsset) { a.Version = "v1.0.0" }, "version"},
		{"invalid version short", func(a *SkillAsset) { a.Version = "1.0" }, "version"},
		{"invalid version leading zero", func(a *SkillAsset) { a.Version = "01.0.0" }, "version"},
		{"missing name", func(a *SkillAsset) { a.Name = " " }, "name"},
		{"missing summary", func(a *SkillAsset) { a.Summary = "" }, "summary"},
		{"missing tenant", func(a *SkillAsset) { a.Scope.TenantID = "" }, "scope.tenant_id"},
		{"missing owner", func(a *SkillAsset) { a.Scope.Owner = "" }, "scope.owner"},
		{"invalid visibility", func(a *SkillAsset) { a.Scope.Visibility = "world" }, "scope.visibility"},
		{"cross tenant without list", func(a *SkillAsset) { a.Scope.Visibility = VisCrossTenant }, "scope.shared_with_tenants"},
		{"permission owner mismatch", func(a *SkillAsset) { a.Scope.Permission.Owner = "other" }, "scope.permission.owner"},
		{"empty triggers", func(a *SkillAsset) { a.Triggers = SkillTrigger{} }, "triggers"},
		{"empty steps", func(a *SkillAsset) { a.Steps = nil }, "steps"},
		{"step missing instruction", func(a *SkillAsset) { a.Steps[0].Instruction = "" }, "steps[0].instruction"},
		{"duplicate step order", func(a *SkillAsset) { a.Steps[1].Order = 1 }, "steps[1].order"},
		{"empty validation rules", func(a *SkillAsset) { a.ValidationRules = nil }, "validation_rules"},
		{"bad validation kind", func(a *SkillAsset) { a.ValidationRules[0].Kind = "llm_judge" }, "validation_rules[0].kind"},
		{"empty evidence", func(a *SkillAsset) { a.EvidenceRefs = nil }, "evidence_refs"},
		{"bad evidence kind", func(a *SkillAsset) { a.EvidenceRefs[0].Kind = "rumor" }, "evidence_refs[0].kind"},
		{"evidence ref newline", func(a *SkillAsset) { a.EvidenceRefs[0].Ref = "mem-1\nmem-2" }, "evidence_refs[0].ref"},
		{"invalid status", func(a *SkillAsset) { a.LifecycleStatus = "published" }, "lifecycle_status"},
		{"confidence out of range", func(a *SkillAsset) { a.Confidence = 1.5 }, "confidence"},
		{"expires before created", func(a *SkillAsset) {
			now := time.Now().UTC()
			a.CreatedAt = now
			past := now.Add(-time.Hour)
			a.ExpiresAt = &past
		}, "expires_at"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := testSkillAsset("skill-malformed", "t1", "u1")
			tc.mutate(a)
			err := ValidateSkillAsset(a)
			if err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
			if !errors.Is(err, ErrSkillValidation) {
				t.Fatalf("error %v does not wrap ErrSkillValidation", err)
			}
			if !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("error %q should mention field %q", err.Error(), tc.field)
			}
		})
	}
}

func TestSkillValidateAcceptsValidAndVersionCompare(t *testing.T) {
	a := testSkillAsset("skill-valid", "t1", "u1")
	a.LifecycleStatus = SkillStatusActive
	if err := ValidateSkillAsset(a); err != nil {
		t.Fatalf("valid asset rejected: %v", err)
	}
	c, err := compareSkillVersion("1.2.0", "1.10.0")
	if err != nil || c >= 0 {
		t.Fatalf("semver compare 1.2.0 vs 1.10.0 = %d, err=%v", c, err)
	}
	if _, err := ParseSkillVersion("2.0.0"); err != nil {
		t.Fatalf("parse valid version: %v", err)
	}
}

func TestSkillPermissionMatrix(t *testing.T) {
	a := testSkillAsset("skill-perm", "t1", "u1")
	a.Scope.Visibility = VisPrivate
	owner := SkillPrincipal{TenantID: "t1", UserID: "u1", Authenticated: true}
	otherUser := SkillPrincipal{TenantID: "t1", UserID: "u2", Authenticated: true}
	otherTenantAdmin := SkillPrincipal{TenantID: "t2", UserID: "u1", Roles: []string{"admin"}, Authenticated: true}
	if !SkillCanRead(a, owner) {
		t.Fatal("private owner should read")
	}
	if SkillCanRead(a, otherUser) {
		t.Fatal("private non-owner must not read")
	}
	if SkillCanRead(a, otherTenantAdmin) || SkillCanWrite(a, otherTenantAdmin) {
		t.Fatal("cross-tenant admin must not read/write private skill")
	}

	a.Scope.Visibility = VisSharedUser
	a.Scope.Permission.Readers = []string{"u2"}
	if !SkillCanRead(a, otherUser) {
		t.Fatal("shared_user reader should read")
	}
	a.Scope.Permission.Writers = []string{"u2"}
	if !SkillCanWrite(a, otherUser) {
		t.Fatal("shared_user writer should write")
	}
	if SkillCanGovern(a, otherUser) {
		t.Fatal("writer without reviewer/admin role must not govern")
	}

	a.Scope.Visibility = VisTenant
	if !SkillCanRead(a, otherUser) {
		t.Fatal("tenant member should read tenant skill")
	}
	if SkillCanRead(a, SkillPrincipal{TenantID: "t2", UserID: "u2", Authenticated: true}) {
		t.Fatal("other tenant must not read tenant skill")
	}

	a.Scope.Visibility = VisCrossTenant
	a.Scope.SharedWithTenants = []string{"t3"}
	if !SkillCanRead(a, SkillPrincipal{TenantID: "t3", UserID: "u3", Authenticated: true}) {
		t.Fatal("shared tenant should read cross_tenant skill")
	}
	if SkillCanRead(a, SkillPrincipal{TenantID: "t4", UserID: "u4", Authenticated: true}) {
		t.Fatal("unshared tenant must not read cross_tenant skill")
	}

	a.Scope.Visibility = VisPublic
	if !SkillCanRead(a, SkillPrincipal{TenantID: "t9", UserID: "u9", Authenticated: true}) {
		t.Fatal("public skill should be readable by any identified actor")
	}
	if SkillCanRead(a, SkillPrincipal{TenantID: "t9"}) {
		t.Fatal("public skill still requires an identified actor")
	}

	// role 维度：Scope.Roles 非空时必须命中；审核角色不等于跨租户通行证。
	a.Scope.Roles = []string{"coder"}
	coder := SkillPrincipal{TenantID: "t1", UserID: "u2", Roles: []string{"coder"}, Authenticated: true}
	if !SkillCanRead(a, coder) {
		t.Fatal("coder role should pass role gate")
	}
	if SkillCanRead(a, SkillPrincipal{TenantID: "t1", UserID: "u2", Roles: []string{"reviewer"}, Authenticated: true}) {
		t.Fatal("reviewer role outside allowed roles must be denied")
	}
	reviewer := SkillPrincipal{TenantID: "t1", UserID: "rev", Roles: []string{"reviewer"}, Authenticated: true}
	if !SkillCanGovern(a, reviewer) {
		t.Fatal("reviewer should govern own-tenant skill")
	}
	if SkillCanGovern(a, otherTenantAdmin) {
		t.Fatal("governance must be tenant-scoped")
	}
}

func TestSkillTriggerBoundaryMatching(t *testing.T) {
	a := testSkillAsset("skill-trigger", "t1", "u1")
	base := SkillRecallRequest{TenantID: "t1", Query: "准备发布", ProjectID: "proj-a"}
	if _, ok := skillMatchTriggers(a, base); !ok {
		t.Fatal("same project + keyword should match")
	}
	if _, ok := skillMatchTriggers(a, SkillRecallRequest{TenantID: "t1", Query: "准备发布", ProjectID: "proj-b"}); ok {
		t.Fatal("different project must not match")
	}
	if _, ok := skillMatchTriggers(a, SkillRecallRequest{TenantID: "t1", Query: "无关内容", ProjectID: "proj-a"}); ok {
		t.Fatal("missing keyword must not match")
	}
	if _, ok := skillMatchTriggers(a, SkillRecallRequest{TenantID: "t1", Query: "回滚演练发布", ProjectID: "proj-a"}); ok {
		t.Fatal("exclude keyword must block recall")
	}
	// 多维度（任务+标签）需同时满足。
	a.Triggers.Tasks = []string{"release"}
	a.Triggers.Tags = []string{"ops"}
	if _, ok := skillMatchTriggers(a, SkillRecallRequest{Query: "发布", ProjectID: "proj-a", Task: "release", Tags: []string{"ops"}}); !ok {
		t.Fatal("task+tag should match")
	}
	if _, ok := skillMatchTriggers(a, SkillRecallRequest{Query: "发布", ProjectID: "proj-a", Task: "release"}); ok {
		t.Fatal("missing tag must not match")
	}
}
