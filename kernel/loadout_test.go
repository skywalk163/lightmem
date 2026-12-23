package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func loadoutTestConfig(id, version, tenant string, role, task string, isDefault bool) *LoadoutConfig {
	return &LoadoutConfig{
		LoadoutID:   id,
		Version:     version,
		Description: "test loadout",
		Scope: LoadoutScope{
			TenantID: tenant,
			Role:     role,
			Task:     task,
		},
		IsDefault: isDefault,
		Categories: []LoadoutCategory{
			{Name: "skill", AssetKind: "skill", Priority: 100, MaxItems: 1, MaxChars: 400},
			{Name: "fact", AssetKind: "memory", MemoryKinds: []MemoryKind{KindFact}, Priority: 50, MaxItems: 3},
			{Name: "procedure", AssetKind: "memory", MemoryKinds: []MemoryKind{KindProcedure}, Priority: 40},
		},
	}
}

func TestLoadoutValidationVersioningIsolationAndMatching(t *testing.T) {
	ctx := context.Background()
	_, b, _, _ := newGovernanceTest(t)
	store, err := NewLoadoutStore(b)
	if err != nil {
		t.Fatalf("NewLoadoutStore: %v", err)
	}
	admin := govRole("t1", "adm", "admin")
	coder := govRole("t1", "u1", "coder")
	unauth := SkillPrincipal{TenantID: "t1", UserID: "u1"}
	t2admin := govRole("t2", "adm2", "admin")

	// 写权限：未认证/普通角色/跨租户均 403；校验错误显式 422 类型。
	if _, err := store.PublishLoadout(ctx, unauth, loadoutTestConfig("base", "1.0.0", "t1", "legacy-role", "", false)); !errors.Is(err, ErrLoadoutForbidden) {
		t.Fatalf("unauth publish err=%v, want forbidden", err)
	}
	if _, err := store.PublishLoadout(ctx, coder, loadoutTestConfig("base", "1.0.0", "t1", "legacy-role", "", false)); !errors.Is(err, ErrLoadoutForbidden) {
		t.Fatalf("coder publish err=%v, want forbidden", err)
	}
	if _, err := store.PublishLoadout(ctx, admin, loadoutTestConfig("base", "1.0.0", "t2", "coder", "", false)); !errors.Is(err, ErrLoadoutForbidden) {
		t.Fatalf("cross tenant publish err=%v, want forbidden", err)
	}
	bad := loadoutTestConfig("base", "1.0.0", "t1", "legacy-role", "", false)
	bad.Categories[0].Priority = -1
	if _, err := store.PublishLoadout(ctx, admin, bad); !errors.Is(err, ErrLoadoutValidation) {
		t.Fatalf("negative priority err=%v, want validation", err)
	}
	bad = loadoutTestConfig("base", "1.0.0", "t1", "legacy-role", "", false)
	bad.Categories[1].MemoryKinds = []MemoryKind{KindGoal, KindGoal}
	if _, err := store.PublishLoadout(ctx, admin, bad); !errors.Is(err, ErrLoadoutValidation) {
		t.Fatalf("duplicate memory kind err=%v, want validation", err)
	}
	bad = loadoutTestConfig("base", "1.0.0", "t1", "legacy-role", "", false)
	bad.Categories = append(bad.Categories, LoadoutCategory{Name: "skill2", AssetKind: "skill", Priority: 1})
	if _, err := store.PublishLoadout(ctx, admin, bad); !errors.Is(err, ErrLoadoutValidation) {
		t.Fatalf("duplicate skill category err=%v, want validation", err)
	}
	bad = loadoutTestConfig("base", "not-semver", "t1", "coder", "", false)
	if _, err := store.PublishLoadout(ctx, admin, bad); !errors.Is(err, ErrLoadoutValidation) {
		t.Fatalf("bad semver err=%v, want validation", err)
	}

	// 版本不可变 + 严格递增 + 租户隔离。
	v1, err := store.PublishLoadout(ctx, admin, loadoutTestConfig("base", "1.0.0", "t1", "legacy-role", "", false))
	if err != nil {
		t.Fatalf("publish v1: %v", err)
	}
	if v1.CreatedBy != "adm" || v1.CreatedAt == "" {
		t.Fatalf("published metadata=%+v", v1)
	}
	if _, err := store.PublishLoadout(ctx, admin, loadoutTestConfig("base", "1.0.0", "t1", "legacy-role", "", false)); !errors.Is(err, ErrLoadoutExists) {
		t.Fatalf("duplicate version err=%v, want exists", err)
	}
	if _, err := store.PublishLoadout(ctx, admin, loadoutTestConfig("base", "0.9.0", "t1", "coder", "", false)); !errors.Is(err, ErrLoadoutNotNewer) {
		t.Fatalf("older version err=%v, want not newer", err)
	}
	// 发布者伪造 CreatedBy 被拒绝。
	forged := loadoutTestConfig("base", "1.1.0", "t1", "legacy-role", "", false)
	forged.CreatedBy = "someone-else"
	if _, err := store.PublishLoadout(ctx, admin, forged); !errors.Is(err, ErrLoadoutForbidden) {
		t.Fatalf("forged created_by err=%v, want forbidden", err)
	}
	v2 := loadoutTestConfig("base", "1.1.0", "t1", "legacy-role", "", false)
	v2.Description = "second immutable version"
	v2.Categories[0].MaxChars = 200
	if _, err := store.PublishLoadout(ctx, admin, v2); err != nil {
		t.Fatalf("publish v2: %v", err)
	}
	gotV1, err := store.GetLoadout(ctx, coder, "t1", "base", "1.0.0")
	if err != nil {
		t.Fatalf("get v1: %v", err)
	}
	if gotV1.Description != "test loadout" || gotV1.Categories[0].MaxChars != 400 {
		t.Fatalf("v1 mutated: %+v", gotV1)
	}
	cur, err := store.GetLoadout(ctx, coder, "t1", "base", "")
	if err != nil || cur.Version != "1.1.0" || cur.Categories[0].MaxChars != 200 {
		t.Fatalf("current=%+v err=%v, want v2", cur, err)
	}
	versions, err := store.ListLoadoutVersions(ctx, coder, "t1", "base")
	if err != nil || len(versions) != 2 || versions[0].Version != "1.0.0" || versions[1].Version != "1.1.0" {
		t.Fatalf("versions=%+v err=%v", versions, err)
	}
	// 跨租户读取/列表隔离。
	if _, err := store.GetLoadout(ctx, coder, "t2", "base", ""); !errors.Is(err, ErrLoadoutForbidden) {
		t.Fatalf("cross tenant get err=%v, want forbidden", err)
	}
	if _, err := store.GetLoadout(ctx, t2admin, "t1", "base", ""); !errors.Is(err, ErrLoadoutForbidden) {
		t.Fatalf("t2 get t1 err=%v, want forbidden", err)
	}
	if list, err := store.ListLoadouts(ctx, t2admin, "t2"); err != nil || len(list) != 0 {
		t.Fatalf("t2 list=%+v err=%v, want empty", list, err)
	}
	// 未认证同租户读取允许（透传兼容），但不能跨租户。
	anon := SkillPrincipal{TenantID: "t1"}
	if got, err := store.GetLoadout(ctx, anon, "t1", "base", "1.0.0"); err != nil || got.LoadoutID != "base" {
		t.Fatalf("anon same tenant read=%+v err=%v", got, err)
	}
	if _, err := store.GetLoadout(ctx, anon, "t2", "base", ""); !errors.Is(err, ErrLoadoutForbidden) {
		t.Fatalf("anon cross tenant read err=%v, want forbidden", err)
	}

	// 匹配：角色/任务特定度优先，默认只在无普通匹配时回退，歧义显式报错，缺失不放开全量。
	roleCfg, err := store.PublishLoadout(ctx, admin, loadoutTestConfig("role-coder", "1.0.0", "t1", "coder", "", false))
	if err != nil {
		t.Fatalf("publish role cfg: %v", err)
	}
	taskCfg, err := store.PublishLoadout(ctx, admin, loadoutTestConfig("task-release", "1.0.0", "t1", "coder", "release", false))
	if err != nil {
		t.Fatalf("publish task cfg: %v", err)
	}
	defaultCfg := loadoutTestConfig("tenant-default", "1.0.0", "t1", "", "", true)
	if _, err := store.PublishLoadout(ctx, admin, defaultCfg); err != nil {
		t.Fatalf("publish default cfg: %v", err)
	}
	resolved, err := store.ResolveLoadout(ctx, LoadoutMatch{TenantID: "t1", Role: "coder", Task: "release"})
	if err != nil || resolved.LoadoutID != taskCfg.LoadoutID || resolved.LoadoutID == roleCfg.LoadoutID {
		t.Fatalf("resolve specific=%+v err=%v, want task-release", resolved, err)
	}
	resolved, err = store.ResolveLoadout(ctx, LoadoutMatch{TenantID: "t1", Role: "coder", Task: "other"})
	if err != nil || resolved.LoadoutID != roleCfg.LoadoutID {
		t.Fatalf("resolve role=%+v err=%v, want role-coder", resolved, err)
	}
	resolved, err = store.ResolveLoadout(ctx, LoadoutMatch{TenantID: "t1", Role: "reviewer"})
	if err != nil || resolved.LoadoutID != "tenant-default" {
		t.Fatalf("resolve default=%+v err=%v, want tenant-default", resolved, err)
	}
	// 角色比较不区分大小写。
	resolved, err = store.ResolveLoadout(ctx, LoadoutMatch{TenantID: "t1", Role: "CODER", Task: "release"})
	if err != nil || resolved.LoadoutID != taskCfg.LoadoutID {
		t.Fatalf("resolve case-insensitive=%+v err=%v", resolved, err)
	}
	// 显式 loadout_id/version 绕过匹配但保持租户边界。
	resolved, err = store.ResolveLoadout(ctx, LoadoutMatch{TenantID: "t1", LoadoutID: "base", LoadoutVersion: "1.0.0"})
	if err != nil || resolved.Version != "1.0.0" {
		t.Fatalf("resolve explicit=%+v err=%v", resolved, err)
	}
	if _, err := store.ResolveLoadout(ctx, LoadoutMatch{TenantID: "t2", LoadoutID: "base"}); !errors.Is(err, ErrLoadoutNotFound) {
		t.Fatalf("resolve explicit cross tenant err=%v, want not found", err)
	}
	// 无任何配置的租户：显式失败，绝不静默放开。
	if _, err := store.ResolveLoadout(ctx, LoadoutMatch{TenantID: "t-none"}); !errors.Is(err, ErrLoadoutNotFound) {
		t.Fatalf("resolve missing tenant err=%v, want not found", err)
	}
	// 同特定度歧义。
	if _, err := store.PublishLoadout(ctx, admin, loadoutTestConfig("role-coder-2", "1.0.0", "t1", "coder", "", false)); err != nil {
		t.Fatalf("publish ambiguous peer: %v", err)
	}
	if _, err := store.ResolveLoadout(ctx, LoadoutMatch{TenantID: "t1", Role: "coder", Task: "other"}); !errors.Is(err, ErrLoadoutAmbiguous) {
		t.Fatalf("resolve ambiguous err=%v, want ambiguous", err)
	}
	// 多个默认回退同样歧义。
	if _, err := store.PublishLoadout(ctx, admin, loadoutTestConfig("tenant-default-2", "1.0.0", "t1", "", "", true)); err != nil {
		t.Fatalf("publish second default: %v", err)
	}
	if _, err := store.ResolveLoadout(ctx, LoadoutMatch{TenantID: "t1", Role: "reviewer"}); !errors.Is(err, ErrLoadoutAmbiguous) {
		t.Fatalf("resolve default ambiguous err=%v, want ambiguous", err)
	}

	// Loadout 配置 JSON 往返稳定（不含内部状态）。
	raw, err := json.Marshal(resolved)
	if err != nil {
		t.Fatalf("marshal resolved: %v", err)
	}
	var round LoadoutConfig
	if err := json.Unmarshal(raw, &round); err != nil || !reflect.DeepEqual(round.LoadoutID, resolved.LoadoutID) || len(round.Categories) != 3 {
		t.Fatalf("roundtrip=%+v err=%v", round, err)
	}
}