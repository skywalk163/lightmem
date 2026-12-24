package upgrade

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRCConfWithAbilitiesMinimalRewrite(t *testing.T) {
	dir := t.TempDir()
	rcPath := filepath.Join(dir, "rc.conf")
	localPath := filepath.Join(dir, "rc.conf.local")
	orig := `# managed rc.conf
lightmem_enable="YES"
lightmem_listen=":18443"
lightmem_task_canvas="NO"
other_key="untouched"
`
	if err := os.WriteFile(rcPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}

	// task-canvas：就地改写为 YES，其余行/注释原样。
	out, changed, err := rcConfWithAbilities(rcPath, localPath, []string{AbilityTaskCanvas})
	if err != nil || !changed {
		t.Fatalf("rewrite: changed=%v err=%v", changed, err)
	}
	want := strings.Replace(orig, `lightmem_task_canvas="NO"`, `lightmem_task_canvas="YES"`, 1)
	if string(out) != want {
		t.Fatalf("unexpected rc.conf rewrite:\n--- got ---\n%s\n--- want ---\n%s", out, want)
	}
	// 再算一次：已启用 → 无变化。
	out2, changed2, err := rcConfWithAbilities(rcPath, localPath, []string{AbilityTaskCanvas, AbilityLoadoutBudget})
	if err != nil || !changed2 {
		t.Fatalf("append second ability: changed=%v err=%v", changed2, err)
	}
	if !strings.HasSuffix(string(out2), "lightmem_loadout_budget=\"YES\"\n") {
		t.Fatalf("missing appended loadout key:\n%s", out2)
	}
	if !strings.Contains(string(out2), "other_key=\"untouched\"") || !strings.Contains(string(out2), "# managed rc.conf") {
		t.Fatalf("unrelated lines must be preserved:\n%s", out2)
	}
	// 未知能力拒绝。
	if _, _, err := rcConfWithAbilities(rcPath, localPath, []string{"evil-ability"}); err == nil || !strings.Contains(err.Error(), "unsupported ability") {
		t.Fatalf("expected unsupported ability error, got %v", err)
	}

	// 无引号值/注释行尾/无尾换行：最小改写且补齐换行。
	p2 := filepath.Join(dir, "rc2.conf")
	if err := os.WriteFile(p2, []byte("# c\nlightmem_task_canvas=no # off\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out3, changed3, err := rcConfWithAbilities(p2, localPath, []string{AbilityTaskCanvas})
	if err != nil || !changed3 {
		t.Fatalf("rewrite bare value: changed=%v err=%v", changed3, err)
	}
	if string(out3) != "# c\nlightmem_task_canvas=\"YES\"\n" {
		t.Fatalf("bare value rewrite unexpected: %q", out3)
	}

	// 重复赋值拒绝。
	p3 := filepath.Join(dir, "rc3.conf")
	_ = os.WriteFile(p3, []byte("lightmem_task_canvas=\"NO\"\nlightmem_task_canvas=\"NO\"\n"), 0o644)
	if _, _, err := rcConfWithAbilities(p3, localPath, []string{AbilityTaskCanvas}); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate assignment rejection, got %v", err)
	}
	// 无法解析的赋值拒绝。
	p4 := filepath.Join(dir, "rc4.conf")
	_ = os.WriteFile(p4, []byte("lightmem_task_canvas=\"unterminated\n"), 0o644)
	if _, _, err := rcConfWithAbilities(p4, localPath, []string{AbilityTaskCanvas}); err == nil || !strings.Contains(err.Error(), "cannot parse") {
		t.Fatalf("expected unparsable assignment rejection, got %v", err)
	}

	// rc.conf.local 显式关闭 → fail-closed 拒绝；显式开启 → 已启用无需改写。
	if err := os.WriteFile(localPath, []byte("lightmem_task_canvas=\"NO\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rcConfWithAbilities(rcPath, localPath, []string{AbilityTaskCanvas}); err == nil || !strings.Contains(err.Error(), "rc.conf.local") {
		t.Fatalf("expected rc.conf.local override rejection, got %v", err)
	}
	if err := os.WriteFile(localPath, []byte("lightmem_task_canvas=\"YES\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fresh := "lightmem_enable=\"YES\"\n"
	_ = os.WriteFile(p2, []byte(fresh), 0o644)
	if _, changed, err := rcConfWithAbilities(p2, localPath, []string{AbilityTaskCanvas}); err != nil || changed {
		t.Fatalf("local override enabling ability should mean no rewrite: changed=%v err=%v", changed, err)
	}
}

func TestRCConfDigestWithAbilities(t *testing.T) {
	rig := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	oldDigest := rig.tgt.Digest.RcConfManagedSHA256
	dig, err := rcConfDigestWithAbilities(rig.tgt, []string{AbilityTaskCanvas, AbilityLoadoutBudget})
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	if dig == oldDigest || len(dig) != 64 {
		t.Fatalf("digest should change after enabling abilities: old=%s new=%s", oldDigest, dig)
	}
	rc, err := ParseRCConf(rig.tgt.RcConfPath)
	if err != nil {
		t.Fatal(err)
	}
	rc["lightmem_task_canvas"] = "YES"
	rc["lightmem_loadout_budget"] = "YES"
	if want := ManagedRCConfDigest(rc); dig != want {
		t.Fatalf("digest mismatch: got %s want %s", dig, want)
	}
}

func planChangesForTest(t *testing.T, rig *installRig, opts Options) *ChangeSet {
	t.Helper()
	cs, err := (realChangePlanner{}).PlanChanges(context.Background(), rig.tgt, rig.build, opts)
	if err != nil {
		t.Fatalf("PlanChanges(%+v): %v", opts, err)
	}
	br := &BackupResult{RestoreDrill: &RestoreDrill{Performed: true, OK: true, Detail: "test drill"}}
	for _, ch := range cs.Changes {
		rel, ok := backupRelForPath(rig.tgt, ch.Path)
		if !ok {
			t.Fatalf("no backup rel for %s", ch.Path)
		}
		br.Entries = append(br.Entries, backupCopyFile(t, rig.op, rel, ch.Path, "test snapshot of "+ch.Path))
	}
	rig.cs = cs
	rig.br = br
	rig.op.Manifest.Changes = cs
	rig.op.Manifest.Backups = br
	return cs
}

func findChange(cs *ChangeSet, kind, path string) *InstallChange {
	for i := range cs.Changes {
		if cs.Changes[i].Kind == kind && filepath.Clean(cs.Changes[i].Path) == filepath.Clean(path) {
			return &cs.Changes[i]
		}
	}
	return nil
}

func TestPlanChangesEnableWritesWhitelistedRCConfKey(t *testing.T) {
	ctx := context.Background()

	// 1) 请求启用 task-canvas：产生 rc.conf 变更（与二进制变更一起），文件本身不被改写。
	rig := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	origRC, _ := os.ReadFile(rig.tgt.RcConfPath)
	cs := planChangesForTest(t, rig, Options{Enable: []string{AbilityTaskCanvas}})
	rcCh := findChange(cs, "rc.conf", rig.tgt.RcConfPath)
	if rcCh == nil {
		t.Fatalf("expected rc.conf change, got %+v", cs.Changes)
	}
	if rcCh.OldSHA256 != SHA256Bytes(origRC) {
		t.Fatalf("rc.conf old sha mismatch")
	}
	wantData, _, err := rcConfWithAbilities(rig.tgt.RcConfPath, rcConfLocalPath(rig.tgt), []string{AbilityTaskCanvas})
	if err != nil {
		t.Fatal(err)
	}
	if rcCh.NewSHA256 != SHA256Bytes(wantData) {
		t.Fatalf("rc.conf new sha does not match minimal rewrite")
	}
	if got, _ := os.ReadFile(rig.tgt.RcConfPath); string(got) != string(origRC) {
		t.Fatalf("PlanChanges must be read-only for rc.conf")
	}
	if !sameStringSet(cs.New.Abilities, []string{AbilityTaskCanvas}) {
		t.Fatalf("new abilities = %v", cs.New.Abilities)
	}
	if cs.New.RcConfManagedSHA256 == rig.tgt.Digest.RcConfManagedSHA256 || len(cs.New.RcConfManagedSHA256) != 64 {
		t.Fatalf("rc.conf managed digest not updated: %s", cs.New.RcConfManagedSHA256)
	}
	if !containsString(cs.ServicesToRestart, rig.tgt.ServiceName) {
		t.Fatalf("kernel service must restart: %v", cs.ServicesToRestart)
	}

	// 2) 两个能力：单个 rc.conf 变更同时包含两键。
	rig2 := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	cs2 := planChangesForTest(t, rig2, Options{Enable: []string{AbilityTaskCanvas, AbilityLoadoutBudget}})
	rcCh2 := findChange(cs2, "rc.conf", rig2.tgt.RcConfPath)
	if rcCh2 == nil {
		t.Fatalf("expected rc.conf change for two abilities")
	}
	data2, _, _ := rcConfWithAbilities(rig2.tgt.RcConfPath, rcConfLocalPath(rig2.tgt), []string{AbilityTaskCanvas, AbilityLoadoutBudget})
	if rcCh2.NewSHA256 != SHA256Bytes(data2) {
		t.Fatalf("two-ability rc.conf new sha mismatch")
	}
	if !sameStringSet(cs2.New.Abilities, []string{AbilityTaskCanvas, AbilityLoadoutBudget}) {
		t.Fatalf("new abilities = %v", cs2.New.Abilities)
	}
	if len(cs2.Changes) != 2 {
		t.Fatalf("expected kernel + rc.conf changes only: %+v", cs2.Changes)
	}

	// 3) 能力已启用：不重复写 rc.conf。
	rig3 := newInstallRig(t, fixtureOpts{backend: "sqlite", abilities: []string{AbilityTaskCanvas}})
	cs3 := planChangesForTest(t, rig3, Options{Enable: []string{AbilityTaskCanvas}})
	if findChange(cs3, "rc.conf", rig3.tgt.RcConfPath) != nil {
		t.Fatalf("already-enabled ability must not rewrite rc.conf: %+v", cs3.Changes)
	}

	// 4) 非法能力名拒绝（白名单）。
	rig4 := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	if _, err := (realChangePlanner{}).PlanChanges(ctx, rig4.tgt, rig4.build, Options{Enable: []string{"evil; rm -rf /"}}); err == nil {
		t.Fatalf("expected whitelist rejection for unknown ability")
	}

	// 5) rc.conf.local 显式关闭该能力 → 非破坏性失败。
	rig5 := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	localPath := filepath.Join(filepath.Dir(rig5.tgt.RcConfPath), "rc.conf.local")
	if err := os.WriteFile(localPath, []byte("lightmem_task_canvas=\"NO\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rig5.tgt.Digest.RcConfManagedSHA256 = ""
	if _, err := (realChangePlanner{}).PlanChanges(ctx, rig5.tgt, rig5.build, Options{Enable: []string{AbilityTaskCanvas}}); err == nil || !strings.Contains(err.Error(), "rc.conf.local") {
		t.Fatalf("expected local-override rejection, got %v", err)
	}
}

func TestPlanChangesWithoutEnableNeverTouchesMCPAuthOrRCConf(t *testing.T) {
	rig := newInstallRig(t, fixtureOpts{backend: "sqlite", mcp: true})
	cs := planChangesForTest(t, rig, Options{})
	if findChange(cs, "rc.conf", rig.tgt.RcConfPath) != nil {
		t.Fatalf("no --enable must not change rc.conf: %+v", cs.Changes)
	}
	if cs.New.RcConfManagedSHA256 != rig.tgt.Digest.RcConfManagedSHA256 {
		t.Fatalf("rc.conf digest must stay unchanged without --enable")
	}
	if len(cs.New.Abilities) != 0 {
		t.Fatalf("abilities must stay empty: %v", cs.New.Abilities)
	}
}

func TestInstallAppliesRCConfAbilitiesPreservesAuthTokensAndRestores(t *testing.T) {
	ctx := context.Background()
	rig := newInstallRig(t, fixtureOpts{backend: "sqlite", mcp: true})
	// fixture mcp 默认 lightmem_mcp_require_auth="YES"；把 rc.conf 设成特殊权限验证权限保留。
	if err := os.Chmod(rig.tgt.RcConfPath, 0o640); err != nil {
		t.Fatal(err)
	}
	origRC, _ := os.ReadFile(rig.tgt.RcConfPath)
	if !strings.Contains(string(origRC), `lightmem_mcp_require_auth="YES"`) {
		t.Fatalf("fixture should start with require_auth=YES")
	}
	tokensSha, _, _ := SHA256File(rig.tgt.TokensFile)
	cs := planChangesForTest(t, rig, Options{Enable: []string{AbilityTaskCanvas, AbilityLoadoutBudget}})
	if len(cs.Changes) != 3 {
		t.Fatalf("expected kernel+mcp+rc.conf changes, got %+v", cs.Changes)
	}

	inst := NewRealInstaller()
	if err := inst.Install(ctx, rig.op, rig.tgt, rig.build, cs); err != nil {
		t.Fatalf("install: %v", err)
	}
	newRC, err := os.ReadFile(rig.tgt.RcConfPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`lightmem_task_canvas="YES"`, `lightmem_loadout_budget="YES"`, `lightmem_mcp_require_auth="YES"`, "# fixture rc.conf"} {
		if !strings.Contains(string(newRC), want) {
			t.Fatalf("installed rc.conf missing %q:\n%s", want, newRC)
		}
	}
	if strings.Contains(string(newRC), `lightmem_mcp_require_auth="NO"`) {
		t.Fatalf("installer must never flip lightmem_mcp_require_auth to NO")
	}
	if fi, err := os.Stat(rig.tgt.RcConfPath); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("rc.conf mode must be preserved (0640): %v %v", fi.Mode().Perm(), err)
	}
	if sha, _, _ := SHA256File(rig.tgt.TokensFile); sha != tokensSha {
		t.Fatalf("tokens file must be untouched by install")
	}
	st, err := LoadInstallState(rig.op.Dir)
	if err != nil || st == nil || st.Status != "installed" || len(st.Completed) != 3 {
		t.Fatalf("install state unexpected: %+v err=%v", st, err)
	}
	// 暂存 rc.conf 临时文件清理。
	if fileExists(filepath.Join(rig.op.Dir, "staging", "rc.conf.next")) {
		t.Fatalf("staged rc.conf temp should be cleaned after install")
	}

	// 回滚：rc.conf 字节与权限恢复原样，token 不变。
	if err := inst.CheckRestore(ctx, rig.op, rig.tgt, rig.op.Manifest); err != nil {
		t.Fatalf("CheckRestore: %v", err)
	}
	if err := inst.Restore(ctx, rig.op, rig.tgt); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restoredRC, _ := os.ReadFile(rig.tgt.RcConfPath)
	if string(restoredRC) != string(origRC) {
		t.Fatalf("rc.conf not restored byte-identically")
	}
	if fi, _ := os.Stat(rig.tgt.RcConfPath); fi.Mode().Perm() != 0o640 {
		t.Fatalf("rc.conf mode after restore = %v want 0640", fi.Mode().Perm())
	}
	if sha, _, _ := SHA256File(rig.tgt.TokensFile); sha != tokensSha {
		t.Fatalf("tokens file changed during restore")
	}
}

func TestInstallRCConfFailuresAreNonDestructive(t *testing.T) {
	ctx := context.Background()

	// 1) 计划后 rc.conf 被外部改写 → 拒绝整个安装（二进制也不得被替换）。
	rig := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	cs := planChangesForTest(t, rig, Options{Enable: []string{AbilityTaskCanvas}})
	oldBinSha, _, _ := SHA256File(rig.tgt.BinaryPath)
	origRC, _ := os.ReadFile(rig.tgt.RcConfPath)
	if err := os.WriteFile(rig.tgt.RcConfPath, append(origRC, []byte("# external edit\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	err := NewRealInstaller().Install(ctx, rig.op, rig.tgt, rig.build, cs)
	if err == nil || !strings.Contains(err.Error(), "installed state changed") {
		t.Fatalf("expected stale rc.conf rejection, got %v", err)
	}
	if sha, _, _ := SHA256File(rig.tgt.BinaryPath); sha != oldBinSha {
		t.Fatalf("non-destructive failure: binary must remain old when rc.conf precondition fails")
	}

	// 2) 变更集的 rc.conf 新校验和被篡改 → 拒绝。
	rig2 := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	cs2 := planChangesForTest(t, rig2, Options{Enable: []string{AbilityTaskCanvas}})
	tampered := *cs2
	tampered.Changes = append([]InstallChange(nil), cs2.Changes...)
	for i := range tampered.Changes {
		if tampered.Changes[i].Kind == "rc.conf" {
			tampered.Changes[i].NewSHA256 = strings.Repeat("e", 64)
		}
	}
	if err := NewRealInstaller().Install(ctx, rig2.op, rig2.tgt, rig2.build, &tampered); err == nil || !strings.Contains(err.Error(), "rewritten content checksum mismatch") {
		t.Fatalf("expected rc.conf content checksum mismatch, got %v", err)
	}

	// 3) rc.conf 变更但新目标能力集合为空（陈旧变更集）→ 拒绝。
	rig3 := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	cs3 := planChangesForTest(t, rig3, Options{Enable: []string{AbilityTaskCanvas}})
	stale := *cs3
	stale.New.Abilities = nil
	if err := NewRealInstaller().Install(ctx, rig3.op, rig3.tgt, rig3.build, &stale); err == nil || !strings.Contains(err.Error(), "already has requested abilities") {
		t.Fatalf("expected stale change set rejection, got %v", err)
	}
	// 以上失败均不得留下 installed 状态。
	for _, dir := range []string{rig.op.Dir, rig2.op.Dir, rig3.op.Dir} {
		if st, _ := LoadInstallState(dir); st != nil && st.Status == "installed" {
			t.Fatalf("failed install must never record installed: %+v", st)
		}
	}
}
