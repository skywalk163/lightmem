package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPlanIsReadOnly(t *testing.T) {
	rig := newTestRig(t)
	// 放一个标记文件，确认 plan 前后目录树完全一致。
	marker := filepath.Join(rig.root, "usr", "local", "lightmem")
	if err := os.MkdirAll(marker, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(marker, "VERSION"), []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := snapshotTree(t, rig.root)

	rep := rig.engine.Run(context.Background(), Options{Command: CommandPlan, Root: rig.root, Source: rig.source})

	if rep.ExitCode != ExitOK || rep.Status != string(StatusPlanOK) {
		t.Fatalf("plan should succeed: status=%s exit=%d err=%s", rep.Status, rep.ExitCode, rep.Error)
	}
	if rep.Plan == nil || len(rep.Plan.Actions) == 0 || len(rep.Plan.BackupNeeds) == 0 {
		t.Fatalf("plan report missing actions/backup needs: %+v", rep.Plan)
	}
	after := snapshotTree(t, rig.root)
	if len(before) != len(after) {
		t.Fatalf("plan modified filesystem: before=%d after=%d", len(before), len(after))
	}
	for k, v := range before {
		if after[k] != v {
			t.Fatalf("plan modified %s", k)
		}
	}
	if _, err := os.Stat(StateRoot(rig.root)); !os.IsNotExist(err) {
		t.Fatalf("plan must not create state dir %s", StateRoot(rig.root))
	}
	if _, err := os.Stat(filepath.Join(rig.root, "var")); !os.IsNotExist(err) {
		t.Fatalf("plan must not create var dir")
	}
	for _, forbidden := range []string{"backup", "build", "install", "changes", "stop", "start", "verify:new", "restore"} {
		if rig.fake.count(forbidden) != 0 {
			t.Fatalf("plan called side-effect port %q: calls=%v", forbidden, rig.fake.Calls())
		}
	}
}

func TestApplySuccessFullFlow(t *testing.T) {
	rig := newTestRig(t)
	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.ExitCode != ExitOK || rep.Status != string(StatusSucceeded) {
		t.Fatalf("apply should succeed: status=%s exit=%d err=%s", rep.Status, rep.ExitCode, rep.Error)
	}
	if rep.OperationID == "" || !ValidOperationID(rep.OperationID) {
		t.Fatalf("bad operation id %q", rep.OperationID)
	}
	wantPhases := []Phase{PhasePreflight, PhasePlan, PhaseBackup, PhaseBuild, PhaseInstall, PhaseRestart, PhaseVerify}
	if len(rep.Phases) != len(wantPhases) {
		t.Fatalf("phases=%v", rep.Phases)
	}
	for i, p := range wantPhases {
		if rep.Phases[i].Phase != p || rep.Phases[i].Status != PhaseOK {
			t.Fatalf("phase[%d]=%s/%s want %s/ok", i, rep.Phases[i].Phase, rep.Phases[i].Status, p)
		}
	}

	dir := OperationDir(rig.root, rep.OperationID)
	m, err := LoadManifest(dir, rep.OperationID)
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	if m.Status != string(StatusSucceeded) || m.ExitCode != ExitOK {
		t.Fatalf("manifest status=%s exit=%d", m.Status, m.ExitCode)
	}
	if m.Old.BinarySHA256 != testOldSHA || m.New.BinarySHA256 != testNewSHA {
		t.Fatalf("old/new digests not recorded: old=%s new=%s", m.Old.BinarySHA256, m.New.BinarySHA256)
	}
	if m.Backups == nil || len(m.Backups.Entries) == 0 || m.Backups.RestoreDrill == nil || !m.Backups.RestoreDrill.OK {
		t.Fatalf("backup result not recorded: %+v", m.Backups)
	}
	if m.Build == nil || m.Build.Kernel == nil || m.Build.Kernel.Version != testSourceCommit {
		t.Fatalf("build result not recorded: %+v", m.Build)
	}
	if m.Verification == nil || !m.Verification.OK {
		t.Fatalf("verification not recorded: %+v", m.Verification)
	}
	if m.Changes == nil || len(m.Changes.Changes) != 1 || m.Changes.Changes[0].Kind != "binary" {
		t.Fatalf("changes not recorded: %+v", m.Changes)
	}

	// 操作目录 / 备份目录 root 私有（0700），文件 0600。
	assertPerm(t, dir, 0o700)
	assertPerm(t, filepath.Join(rig.root, "var", "backups", "lightmem", rep.OperationID), 0o700)
	for _, name := range []string{ManifestFileName, ReportFileName, LogFileName} {
		assertPerm(t, filepath.Join(dir, name), 0o600)
	}
	rrep, err := LoadReport(dir)
	if err != nil || rrep.ExitCode != ExitOK || rrep.OperationID != rep.OperationID {
		t.Fatalf("report.json: %v %+v", err, rrep)
	}

	calls := rig.fake.Calls()
	assertOrder(t, calls, []string{"preflight", "plan", "backup", "build", "changes", "install", "stop:lightmem", "start:lightmem", "verify:new"})

	// 锁已释放：可再次获取。
	lk, err := AcquireLock(StateRoot(rig.root), LockInfo{PID: 1})
	if err != nil {
		t.Fatalf("lock was not released: %v", err)
	}
	_ = lk.Release()
}

func TestApplyNoopSkipsInstallRestartVerify(t *testing.T) {
	rig := newTestRig(t)
	rig.fake.noChanges = true
	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.ExitCode != ExitOK || rep.Status != string(StatusNoop) {
		t.Fatalf("noop should succeed: status=%s exit=%d err=%s", rep.Status, rep.ExitCode, rep.Error)
	}
	m, err := LoadManifest(OperationDir(rig.root, rep.OperationID), rep.OperationID)
	if err != nil {
		t.Fatalf("noop manifest should be valid: %v", err)
	}
	if m.Status != string(StatusNoop) {
		t.Fatalf("manifest status=%s", m.Status)
	}
	done := map[Phase]PhaseStatus{}
	for _, p := range m.Phases {
		done[p.Phase] = p.Status
	}
	for _, p := range []Phase{PhaseInstall, PhaseRestart, PhaseVerify} {
		if done[p] != PhaseSkipped {
			t.Fatalf("phase %s should be skipped, got %s", p, done[p])
		}
	}
	for _, forbidden := range []string{"install", "stop", "start", "verify:new"} {
		if rig.fake.count(forbidden) != 0 {
			t.Fatalf("noop must not call %q: calls=%v", forbidden, rig.fake.Calls())
		}
	}
	if rig.fake.count("backup") != 1 || rig.fake.count("build") != 1 {
		t.Fatalf("noop should still have backup+build once: %v", rig.fake.Calls())
	}
}

func TestApplyInstallFailureAutoRollback(t *testing.T) {
	rig := newTestRig(t)
	rig.fake.installErr = errBoom
	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.ExitCode != ExitRolledBack || rep.Status != string(StatusRolledBack) {
		t.Fatalf("want rolled_back/10, got %s/%d err=%s", rep.Status, rep.ExitCode, rep.Error)
	}
	if rep.Rollback == nil || !rep.Rollback.Triggered || !rep.Rollback.Restored || !rep.Rollback.Verified {
		t.Fatalf("rollback info incomplete: %+v", rep.Rollback)
	}
	if rep.Rollback.DataRestored {
		t.Fatal("rollback must never restore data")
	}
	calls := rig.fake.Calls()
	assertOrder(t, calls, []string{"install", "stop:lightmem", "check_restore", "restore", "start:lightmem", "verify:rollback"})
	if rig.fake.count("verify:new") != 0 {
		t.Fatalf("verify:new must not run after install failure: %v", calls)
	}
	if rig.fake.count("backup") != 1 {
		t.Fatalf("rollback must not re-run backup: %v", calls)
	}
	dir := OperationDir(rig.root, rep.OperationID)
	m, err := LoadManifest(dir, rep.OperationID)
	if err != nil {
		t.Fatalf("rolled_back manifest invalid: %v", err)
	}
	if m.Status != string(StatusRolledBack) || m.Rollback == nil || !m.Rollback.Triggered {
		t.Fatalf("manifest rollback not recorded: %+v", m.Rollback)
	}
	last := m.Phases[len(m.Phases)-1]
	if last.Phase != PhaseRollback || last.Status != PhaseOK {
		t.Fatalf("last phase=%s/%s", last.Phase, last.Status)
	}
}

func TestApplyVerifyFailureAutoRollback(t *testing.T) {
	rig := newTestRig(t)
	rig.fake.verifyQueue = []*Verification{
		{OK: false, Checks: []VerifyCheck{{Name: "healthz_version", OK: false, Detail: "version mismatch"}}},
	}
	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.ExitCode != ExitRolledBack || rep.Status != string(StatusRolledBack) {
		t.Fatalf("want rolled_back/10, got %s/%d err=%s", rep.Status, rep.ExitCode, rep.Error)
	}
	calls := rig.fake.Calls()
	assertOrder(t, calls, []string{"verify:new", "stop:lightmem", "restore", "start:lightmem", "verify:rollback"})
	if !strings.Contains(rep.Rollback.Reason, "healthz_version") {
		t.Fatalf("rollback reason should carry failing check: %q", rep.Rollback.Reason)
	}
}

func TestApplyRollbackFailureReportsManualIntervention(t *testing.T) {
	rig := newTestRig(t)
	rig.fake.installErr = errBoom
	rig.fake.restoreErr = errors.New("restore: disk full")
	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.ExitCode != ExitRollbackFailed || rep.Status != string(StatusRollbackFailed) {
		t.Fatalf("want rollback_failed/11, got %s/%d", rep.Status, rep.ExitCode)
	}
	if rep.Rollback == nil || rep.Rollback.Restored || rep.Rollback.Verified {
		t.Fatalf("rollback should be marked failed: %+v", rep.Rollback)
	}
	m, err := LoadManifest(OperationDir(rig.root, rep.OperationID), rep.OperationID)
	if err != nil {
		t.Fatalf("rollback_failed manifest invalid: %v", err)
	}
	if m.Status != string(StatusRollbackFailed) || m.ExitCode != ExitRollbackFailed {
		t.Fatalf("manifest status=%s exit=%d", m.Status, m.ExitCode)
	}
	// 回滚失败后允许显式重试 rollback（同一 op）。
	rig.fake.restoreErr = nil
	rig.fake.checkRestoreErr = nil
	rep2 := rig.engine.Run(context.Background(), Options{Command: CommandRollback, Root: rig.root, OperationID: rep.OperationID})
	if rep2.ExitCode != ExitOK || rep2.Status != string(StatusRolledBack) {
		t.Fatalf("retry rollback should succeed: %s/%d err=%s", rep2.Status, rep2.ExitCode, rep2.Error)
	}
	if _, err := LoadManifest(OperationDir(rig.root, rep.OperationID), rep.OperationID); err != nil {
		t.Fatalf("manifest invalid after retried rollback: %v", err)
	}
}

func TestApplyBackupFailureExitsBeforeInstall(t *testing.T) {
	rig := newTestRig(t)
	rig.fake.backupErr = fmtErr("pg_dump failed: exit 1")
	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.ExitCode != ExitApplyFailed || rep.Status != string(StatusFailed) {
		t.Fatalf("want failed/5, got %s/%d", rep.Status, rep.ExitCode)
	}
	if rep.Rollback != nil {
		t.Fatalf("no rollback expected before install: %+v", rep.Rollback)
	}
	for _, forbidden := range []string{"build", "install", "restore", "stop", "start", "verify:new", "verify:rollback"} {
		if rig.fake.count(forbidden) != 0 {
			t.Fatalf("must not call %q: %v", forbidden, rig.fake.Calls())
		}
	}
	m, err := LoadManifest(OperationDir(rig.root, rep.OperationID), rep.OperationID)
	if err != nil {
		t.Fatalf("failed manifest invalid: %v", err)
	}
	if m.Status != string(StatusFailed) {
		t.Fatalf("manifest status=%s", m.Status)
	}
}

func TestApplyPreflightRejectedBeforeAnyMutation(t *testing.T) {
	rig := newTestRig(t)
	rig.fake.preflight = &PreflightResult{OK: false, Checks: []VerifyCheck{{Name: "disk_space", OK: false, Detail: "less than 2GiB free"}}}
	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.ExitCode != ExitRejected || rep.Status != string(StatusRejected) {
		t.Fatalf("want rejected/3, got %s/%d", rep.Status, rep.ExitCode)
	}
	if !strings.Contains(rep.Error, "disk_space") {
		t.Fatalf("error should mention failing check: %q", rep.Error)
	}
	for _, forbidden := range []string{"backup", "build", "install", "stop", "start"} {
		if rig.fake.count(forbidden) != 0 {
			t.Fatalf("preflight rejection must not call %q: %v", forbidden, rig.fake.Calls())
		}
	}
}

func TestApplyDetectFailureRejected(t *testing.T) {
	rig := newTestRig(t)
	rig.fake.detectErr = errors.New("layout ambiguous: two candidate profiles")
	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.ExitCode != ExitRejected || rep.Status != string(StatusRejected) {
		t.Fatalf("want rejected/3, got %s/%d", rep.Status, rep.ExitCode)
	}
	entries, err := os.ReadDir(StateRoot(rig.root))
	if err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "op-") {
				t.Fatalf("no operation dir should be created on detect failure: %s", e.Name())
			}
		}
	}
}

func TestConcurrentLockRejectsSecondApply(t *testing.T) {
	rig := newTestRig(t)
	held, err := AcquireLock(StateRoot(rig.root), LockInfo{PID: 999, OperationID: "op-20261224t000000z-000000", StartedAt: "2026-12-24T00:00:00Z"})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer held.Release()

	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.ExitCode != ExitRejected || rep.Status != string(StatusRejected) {
		t.Fatalf("want rejected/3 while locked, got %s/%d", rep.Status, rep.ExitCode)
	}
	if !strings.Contains(rep.Error, "lock") {
		t.Fatalf("error should explain lock contention: %q", rep.Error)
	}
	if rig.fake.count("detect")+rig.fake.count("backup")+rig.fake.count("install") != 0 {
		t.Fatalf("locked apply must not touch detector/backup/install: %v", rig.fake.Calls())
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	rep2 := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep2.ExitCode != ExitOK || rep2.Status != string(StatusSucceeded) {
		t.Fatalf("apply after unlock should succeed: %s/%d err=%s", rep2.Status, rep2.ExitCode, rep2.Error)
	}
}

func TestRepeatedApplyIsIdempotentAndKeepsOldBackups(t *testing.T) {
	rig := newTestRig(t)
	ids := 0
	rig.engine.NewID = func(now time.Time) string {
		ids++
		return fmt.Sprintf("op-20261224t010203z-%06x", ids)
	}
	rep1 := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep1.Status != string(StatusSucceeded) {
		t.Fatalf("first apply: %s/%d err=%s", rep1.Status, rep1.ExitCode, rep1.Error)
	}
	op1Dir := OperationDir(rig.root, rep1.OperationID)
	op1Before, err := os.ReadFile(filepath.Join(op1Dir, ManifestFileName))
	if err != nil {
		t.Fatal(err)
	}

	// 第二次 apply：无变化 -> noop，不重启，不动第一次的备份与 manifest。
	rig.fake.noChanges = true
	rep2 := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep2.Status != string(StatusNoop) || rep2.ExitCode != ExitOK {
		t.Fatalf("second apply should be noop: %s/%d err=%s", rep2.Status, rep2.ExitCode, rep2.Error)
	}
	if rep2.OperationID == rep1.OperationID {
		t.Fatalf("second apply must use a new operation id")
	}
	op1After, err := os.ReadFile(filepath.Join(op1Dir, ManifestFileName))
	if err != nil {
		t.Fatal(err)
	}
	if string(op1Before) != string(op1After) {
		t.Fatalf("second apply modified first operation manifest")
	}
	if rig.fake.count("install") != 1 || rig.fake.count("stop") != 1 || rig.fake.count("verify:new") != 1 {
		t.Fatalf("noop apply must not reinstall/restart/verify: %v", rig.fake.Calls())
	}
}

func TestExplicitRollbackSuccessAndIdempotentRepeat(t *testing.T) {
	rig := newTestRig(t)
	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.Status != string(StatusSucceeded) {
		t.Fatalf("apply: %s/%d", rep.Status, rep.ExitCode)
	}
	id := rep.OperationID

	rb := rig.engine.Run(context.Background(), Options{Command: CommandRollback, Root: rig.root, OperationID: id})
	if rb.ExitCode != ExitOK || rb.Status != string(StatusRolledBack) {
		t.Fatalf("rollback should succeed: %s/%d err=%s", rb.Status, rb.ExitCode, rb.Error)
	}
	if rb.Rollback == nil || !rb.Rollback.Explicit || !rb.Rollback.Restored || !rb.Rollback.Verified || rb.Rollback.DataRestored {
		t.Fatalf("rollback info: %+v", rb.Rollback)
	}
	m, err := LoadManifest(OperationDir(rig.root, id), id)
	if err != nil {
		t.Fatalf("manifest after rollback: %v", err)
	}
	if m.Status != string(StatusRolledBack) || m.Rollback == nil || !m.Rollback.Explicit {
		t.Fatalf("manifest not updated: %+v", m.Rollback)
	}
	// 回滚期间只恢复程序/配置：backup 不重跑，无数据恢复调用。
	if rig.fake.count("backup") != 1 {
		t.Fatalf("rollback must not re-run backup: %v", rig.fake.Calls())
	}
	// 重复 rollback：幂等 noop 成功。
	callsBefore := len(rig.fake.Calls())
	rb2 := rig.engine.Run(context.Background(), Options{Command: CommandRollback, Root: rig.root, OperationID: id})
	if rb2.ExitCode != ExitOK || rb2.Status != string(StatusNoop) {
		t.Fatalf("repeat rollback should be noop: %s/%d", rb2.Status, rb2.ExitCode)
	}
	if len(rig.fake.Calls()) != callsBefore {
		t.Fatalf("repeat rollback should not touch services: %v", rig.fake.Calls()[callsBefore:])
	}
	if rig.fake.count("stop") != 2 {
		t.Fatalf("expected one apply stop + one rollback stop, got %d", rig.fake.count("stop"))
	}
}

func TestExplicitRollbackChecksumMismatchFailsWithoutRestore(t *testing.T) {
	rig := newTestRig(t)
	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.Status != string(StatusSucceeded) {
		t.Fatalf("apply: %s/%d", rep.Status, rep.ExitCode)
	}
	rig.fake.checkRestoreErr = errors.New("backup checksum mismatch for kernel_binary")
	rb := rig.engine.Run(context.Background(), Options{Command: CommandRollback, Root: rig.root, OperationID: rep.OperationID})
	if rb.ExitCode != ExitRollbackFailed || rb.Status != string(StatusRollbackFailed) {
		t.Fatalf("want rollback_failed/11, got %s/%d", rb.Status, rb.ExitCode)
	}
	if rig.fake.count("restore") != 0 {
		t.Fatalf("restore must not be attempted when backup checksum fails: %v", rig.fake.Calls())
	}
	if rig.fake.count("stop") != 1 {
		t.Fatalf("service must not be stopped when restore precheck fails: %v", rig.fake.Calls())
	}
	m, err := LoadManifest(OperationDir(rig.root, rep.OperationID), rep.OperationID)
	if err != nil {
		t.Fatalf("manifest after failed rollback: %v", err)
	}
	if m.Status != string(StatusRollbackFailed) {
		t.Fatalf("manifest status=%s", m.Status)
	}
}

func TestExplicitRollbackRejectsUnknownCorruptAndUnexpectedManifests(t *testing.T) {
	rig := newTestRig(t)
	root := rig.root
	sr := StateRoot(root)
	if err := EnsurePrivateDir(sr); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		id   string
		body string
	}{
		{"unknown operation", "op-20261224t010203z-abcdef", ""},
		{"corrupt json", "op-20261224t010203z-abcdee", "{not json"},
		{"unknown field", "op-20261224t010203z-abcdeb", `{"manifest_version":1,"operation_id":"op-20261224t010203z-abcdeb","command":"apply","status":"succeeded","phase":"verify","extra_field":true,"phases":[]}`},
		{"wrong version", "op-20261224t010203z-abcdec", `{"manifest_version":2,"operation_id":"op-20261224t010203z-abcdec","command":"apply","status":"succeeded","phase":"verify","phases":[]}`},
		{"unfinished success", "op-20261224t010203z-abcdee", `{"manifest_version":1,"operation_id":"op-20261224t010203z-abcdee","command":"apply","status":"succeeded","phase":"build","phases":[{"phase":"preflight","status":"ok"},{"phase":"plan","status":"ok"}],"new":{"binary_sha256":""}}`},
		{"path traversal backup", "op-20261224t010203z-abcdef", `{"manifest_version":1,"operation_id":"op-20261224t010203z-abcdef","command":"apply","status":"rejected","phase":"preflight","phases":[{"phase":"preflight","status":"failed"}],"backups":{"entries":[{"name":"x","path":"../etc/passwd","sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","size":1}]}}`},
	}
	for i, c := range cases {
		c := c
		if c.body != "" {
			dir := filepath.Join(sr, c.id)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, ManifestFileName), []byte(c.body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		_ = i
		rb := rig.engine.Run(context.Background(), Options{Command: CommandRollback, Root: root, OperationID: c.id})
		if rb.ExitCode != ExitRejected || rb.Status != string(StatusRejected) {
			t.Fatalf("%s: want rejected/3, got %s/%d", c.name, rb.Status, rb.ExitCode)
		}
		if rig.fake.count("restore") != 0 || rig.fake.count("stop") != 0 {
			t.Fatalf("%s: rejected rollback must not touch services: %v", c.name, rig.fake.Calls())
		}
	}

	// 非法 operation id（路径穿越尝试）直接拒绝。
	rb := rig.engine.Run(context.Background(), Options{Command: CommandRollback, Root: root, OperationID: "../../etc"})
	if rb.ExitCode != ExitRejected {
		t.Fatalf("bad op id should be rejected: %s/%d", rb.Status, rb.ExitCode)
	}
}

func TestRollbackRejectedForFailedAndInProgressOperations(t *testing.T) {
	rig := newTestRig(t)
	// backup 失败 -> failed（未改安装），rollback 应被拒。
	rig.fake.backupErr = errBoom
	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.Status != string(StatusFailed) {
		t.Fatalf("setup: %s", rep.Status)
	}
	rb := rig.engine.Run(context.Background(), Options{Command: CommandRollback, Root: rig.root, OperationID: rep.OperationID})
	if rb.ExitCode != ExitRejected {
		t.Fatalf("rollback of failed-no-change op should be rejected: %s/%d", rb.Status, rb.ExitCode)
	}

	// in_progress -> 拒绝（并发/崩溃残留）。
	id := "op-20261224t010203z-000001"
	dir := OperationDir(rig.root, id)
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	body := `{"manifest_version":1,"operation_id":"` + id + `","command":"apply","status":"in_progress","phase":"build","phases":[{"phase":"preflight","status":"ok"},{"phase":"plan","status":"ok"},{"phase":"backup","status":"ok"},{"phase":"build","status":"running"}]}`
	if err := os.WriteFile(filepath.Join(dir, ManifestFileName), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	rb2 := rig.engine.Run(context.Background(), Options{Command: CommandRollback, Root: rig.root, OperationID: id})
	if rb2.ExitCode != ExitRejected {
		t.Fatalf("rollback of in_progress op should be rejected: %s/%d", rb2.Status, rb2.ExitCode)
	}
}

func TestSecretsNeverAppearInReportManifestOrLog(t *testing.T) {
	rig := newTestRig(t)
	// 让失败信息里带出真实口令，验证脱敏覆盖错误消息/日志/manifest/report。
	rig.fake.installErr = fmt.Errorf("install failed after connecting with password=%s ; PGPASSWORD=%s ; token=tk-abcdef123456", testPGPassword, testPGPassword)
	rep := rig.engine.Run(context.Background(), rig.applyOpts())

	dir := OperationDir(rig.root, rep.OperationID)
	parts := map[string][]byte{}
	b, _ := json.Marshal(rep)
	parts["report-stdout"] = b
	for _, name := range []string{ManifestFileName, ReportFileName, LogFileName} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		parts[name] = raw
	}
	for src, raw := range parts {
		for _, secret := range []string{testPGPassword, testPGSuperPass, "tk-abcdef123456"} {
			if idx := strings.Index(string(raw), secret); idx >= 0 {
				s := string(raw)
				lo, hi := idx-120, idx+120
				if lo < 0 {
					lo = 0
				}
				if hi > len(s) {
					hi = len(s)
				}
				t.Fatalf("secret %q leaked into %s: ...%s...", secret, src, s[lo:hi])
			}
		}
	}
	all := string(parts[ManifestFileName]) + string(parts[ReportFileName]) + string(parts[LogFileName])
	if !strings.Contains(all, "[REDACTED]") {
		t.Fatalf("expected redaction marker in report/manifest/log")
	}
	// manifest 中 PG 密码字段永远不序列化。
	m, err := LoadManifest(dir, rep.OperationID)
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	if m.Target != nil && m.Target.PG != nil && m.Target.PG.Password != "" {
		t.Fatal("PG password must not be persisted in manifest")
	}
}

func TestDryRunHasNoSideEffects(t *testing.T) {
	rig := newTestRig(t)
	opts := rig.applyOpts()
	opts.DryRun = true
	rep := rig.engine.Run(context.Background(), opts)
	if rep.ExitCode != ExitOK || rep.Status != string(StatusPlanOK) {
		t.Fatalf("dry-run should be plan_ok/0: %s/%d err=%s", rep.Status, rep.ExitCode, rep.Error)
	}
	if rep.Plan == nil {
		t.Fatal("dry-run should include plan")
	}
	if _, err := os.Stat(filepath.Join(rig.root, "var")); !os.IsNotExist(err) {
		t.Fatalf("dry-run must not create var dir")
	}
	for _, forbidden := range []string{"backup", "build", "install", "stop", "start"} {
		if rig.fake.count(forbidden) != 0 {
			t.Fatalf("dry-run must not call %q: %v", forbidden, rig.fake.Calls())
		}
	}
}

func TestEnableAbilitiesDeltaAndWhitelist(t *testing.T) {
	rig := newTestRig(t)
	opts := rig.applyOpts()
	opts.Enable = []string{"task-canvas"}
	rep := rig.engine.Run(context.Background(), opts)
	if rep.Status != string(StatusSucceeded) {
		t.Fatalf("apply with enable: %s/%d err=%s", rep.Status, rep.ExitCode, rep.Error)
	}
	m, err := LoadManifest(OperationDir(rig.root, rep.OperationID), rep.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Capabilities.Added; len(got) != 1 || got[0] != "task-canvas" {
		t.Fatalf("capabilities added=%v", got)
	}
	if len(m.New.Abilities) != 1 || m.New.Abilities[0] != "task-canvas" {
		t.Fatalf("new abilities=%v", m.New.Abilities)
	}

	// 未知能力必须在任何副作用前拒绝。
	rig2 := newTestRig(t)
	bad := rig2.applyOpts()
	bad.Enable = []string{"shell;rm -rf /"}
	rep2 := rig2.engine.Run(context.Background(), bad)
	if rep2.ExitCode != ExitRejected {
		t.Fatalf("unknown ability should be rejected: %s/%d", rep2.Status, rep2.ExitCode)
	}
	if _, err := os.Stat(filepath.Join(rig2.root, "var")); !os.IsNotExist(err) {
		t.Fatalf("rejected enable must not create state dirs")
	}
}

func TestRunRejectsUnknownCommandAndMissingSource(t *testing.T) {
	rig := newTestRig(t)
	rep := rig.engine.Run(context.Background(), Options{Command: "explode", Root: rig.root, Source: rig.source})
	if rep.ExitCode != ExitRejected {
		t.Fatalf("unknown command: %s/%d", rep.Status, rep.ExitCode)
	}
	rep2 := rig.engine.Run(context.Background(), Options{Command: CommandApply, Root: rig.root})
	if rep2.ExitCode != ExitRejected {
		t.Fatalf("missing source: %s/%d", rep2.Status, rep2.ExitCode)
	}
}

// ---------- helpers ----------

func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if info.IsDir() {
			out[rel] = "dir:" + info.Mode().String()
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		out[rel] = "file:" + info.Mode().String() + ":" + SHA256Bytes(b)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

func assertPerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if st.Mode().Perm() != want {
		t.Fatalf("%s perm=%04o want %04o", path, st.Mode().Perm(), want)
	}
}

// assertOrder 断言 calls 中存在按给定顺序出现的子序列（允许中间夹杂其它调用）。
func assertOrder(t *testing.T, calls, want []string) {
	t.Helper()
	i := 0
	for _, c := range calls {
		if i < len(want) && c == want[i] {
			i++
		}
	}
	if i != len(want) {
		t.Fatalf("call order missing %q; got calls=%v", want[i:], calls)
	}
}
