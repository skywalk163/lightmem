package upgrade

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func saveRetentionManifest(t *testing.T, root, id, status string, withBackup bool) string {
	t.Helper()
	dir := OperationDir(root, id)
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	bdir := DefaultBackupDir(root)
	opts := Options{Command: CommandApply, Root: root, BackupDir: bdir}
	m := newManifest(opts, id, time.Now(), bdir)
	switch Status(status) {
	case StatusSucceeded:
		m.Phases = okApplyPhases()
		m.Phase = string(PhaseVerify)
		m.New.BinarySHA256 = testNewSHA
		m.Verification = &Verification{OK: true}
		m.ExitCode = ExitOK
	case StatusNoop:
		m.Phases = []PhaseRecord{
			{Phase: PhasePreflight, Status: PhaseOK},
			{Phase: PhasePlan, Status: PhaseOK},
			{Phase: PhaseBackup, Status: PhaseOK},
			{Phase: PhaseBuild, Status: PhaseOK},
			{Phase: PhaseInstall, Status: PhaseSkipped},
			{Phase: PhaseRestart, Status: PhaseSkipped},
			{Phase: PhaseVerify, Status: PhaseSkipped},
		}
		m.Phase = string(PhaseBuild)
		m.ExitCode = ExitOK
	case StatusRolledBack, StatusRollbackFailed:
		m.Phases = okApplyPhases()
		m.Phase = string(PhaseVerify)
		m.Rollback = &RollbackInfo{Triggered: true, DataRestored: false}
		m.ExitCode = ExitRolledBack
	case StatusFailed:
		m.Phases = []PhaseRecord{{Phase: PhasePreflight, Status: PhaseOK}, {Phase: PhasePlan, Status: PhaseFailed}}
		m.Phase = string(PhasePlan)
		m.ExitCode = ExitApplyFailed
	case StatusRejected:
		m.Phases = []PhaseRecord{{Phase: PhasePreflight, Status: PhaseFailed}}
		m.Phase = string(PhasePreflight)
		m.ExitCode = ExitRejected
	case StatusInProgress, StatusPlanOK:
		m.Phases = []PhaseRecord{{Phase: PhasePreflight, Status: PhaseRunning}}
		m.Phase = string(PhasePreflight)
		m.ExitCode = 0
	}
	m.Status = status
	if err := SaveManifest(dir, m); err != nil {
		t.Fatalf("save manifest %s: %v", id, err)
	}
	if withBackup {
		bd := filepath.Join(bdir, id)
		if err := EnsurePrivateDir(bd); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bd, "kernel.old"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestPruneOperationsSafetyAndOrdering(t *testing.T) {
	root := t.TempDir()
	bdir := DefaultBackupDir(root)
	if err := EnsurePrivateDir(bdir); err != nil {
		t.Fatal(err)
	}
	ids := []string{
		"op-20260101t000001z-aaaaaa",
		"op-20260101t000002z-bbbbbb",
		"op-20260101t000003z-cccccc",
		"op-20260101t000004z-dddddd",
		"op-20260101t000005z-eeeeee",
		"op-20260101t000006z-ffffff",
		"op-20260101t000007z-111111",
	}
	dirs := map[string]string{}
	dirs[ids[0]] = saveRetentionManifest(t, root, ids[0], string(StatusSucceeded), true)
	dirs[ids[1]] = saveRetentionManifest(t, root, ids[1], string(StatusRolledBack), true)
	dirs[ids[2]] = saveRetentionManifest(t, root, ids[2], string(StatusFailed), true)
	dirs[ids[3]] = saveRetentionManifest(t, root, ids[3], string(StatusNoop), true)
	dirs[ids[4]] = saveRetentionManifest(t, root, ids[4], string(StatusSucceeded), true)
	dirs[ids[5]] = saveRetentionManifest(t, root, ids[5], string(StatusSucceeded), true)
	dirs[ids[6]] = saveRetentionManifest(t, root, ids[6], string(StatusInProgress), true)

	// 非本工具命名目录、损坏 manifest 目录、普通文件：一律不得触碰。
	foreign := filepath.Join(StateRoot(root), "manual-backup")
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	foreignFile := filepath.Join(foreign, "keep.txt")
	_ = os.WriteFile(foreignFile, []byte("user data"), 0o644)
	corruptID := "op-20260202t000001z-deadbe"
	corruptDir := OperationDir(root, corruptID)
	_ = os.MkdirAll(corruptDir, 0o755)
	_ = os.WriteFile(filepath.Join(corruptDir, ManifestFileName), []byte("{broken"), 0o600)
	corruptBak := filepath.Join(bdir, corruptID)
	_ = os.MkdirAll(corruptBak, 0o755)
	strayFile := filepath.Join(StateRoot(root), "op-20260202t000001z-deadbe.txt")
	_ = os.WriteFile(strayFile, []byte("x"), 0o644)
	// 备份目录里不匹配 operation id 的东西也不得触碰。
	_ = os.MkdirAll(filepath.Join(bdir, "not-an-op"), 0o755)

	if _, err := PruneOperations(root, "", 0); err == nil {
		t.Fatalf("keep=0 must be refused")
	}

	pruned, err := PruneOperations(root, "", 2)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	// 终态操作按 id 排序：aaaa..(succeeded) bbbb..(rolled_back) cccc..(failed) dddd..(noop) eeee..(succeeded) ffff..(succeeded)；in_progress 永不清理。
	// keep=2 → 保留 eeee、ffff；清理 aaaa、bbbb、cccc、dddd。
	if len(pruned) != 4 {
		t.Fatalf("pruned=%d want 4: %+v", len(pruned), pruned)
	}
	prunedIDs := map[string]bool{}
	for _, p := range pruned {
		prunedIDs[p.OperationID] = true
		if p.RemovedDir != dirs[p.OperationID] {
			t.Fatalf("removed dir mismatch for %s: %q", p.OperationID, p.RemovedDir)
		}
		if p.RemovedBak == "" {
			t.Fatalf("backup dir should be removed for %s", p.OperationID)
		}
		if _, err := os.Stat(p.RemovedDir); !os.IsNotExist(err) {
			t.Fatalf("state dir still exists: %s", p.RemovedDir)
		}
		if _, err := os.Stat(p.RemovedBak); !os.IsNotExist(err) {
			t.Fatalf("backup dir still exists: %s", p.RemovedBak)
		}
	}
	for _, id := range []string{ids[0], ids[1], ids[2], ids[3]} {
		if !prunedIDs[id] {
			t.Fatalf("expected %s pruned", id)
		}
	}
	for _, id := range []string{ids[4], ids[5], ids[6], corruptID} {
		if _, err := os.Stat(dirs[id]); err != nil && id != corruptID {
			t.Fatalf("kept op dir missing: %s", id)
		}
		if prunedIDs[id] {
			t.Fatalf("%s must not be pruned", id)
		}
		if _, err := os.Stat(filepath.Join(bdir, id)); err != nil {
			t.Fatalf("kept backup dir missing: %s", id)
		}
	}
	// in_progress 及其备份保留
	if _, err := os.Stat(dirs[ids[6]]); err != nil {
		t.Fatalf("in_progress dir must be kept")
	}
	if _, err := os.Stat(filepath.Join(bdir, ids[6], "kernel.old")); err != nil {
		t.Fatalf("in_progress backup must be kept")
	}
	// 外来内容全部保留
	if _, err := os.Stat(foreignFile); err != nil {
		t.Fatalf("foreign dir touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(corruptDir, ManifestFileName)); err != nil {
		t.Fatalf("corrupt manifest dir touched: %v", err)
	}
	if _, err := os.Stat(corruptBak); err != nil {
		t.Fatalf("corrupt op backup dir touched: %v", err)
	}
	if _, err := os.Stat(strayFile); err != nil {
		t.Fatalf("stray file touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bdir, "not-an-op")); err != nil {
		t.Fatalf("non-op backup dir touched: %v", err)
	}
	// 再跑一次 keep=2：没有更多可删（只剩 2 个终态）。
	pruned2, err := PruneOperations(root, "", 2)
	if err != nil || len(pruned2) != 0 {
		t.Fatalf("second prune: %v %+v", err, pruned2)
	}
	// keep=1 → 清理 eeee（保留最新的 ffff 与 in_progress）。
	pruned3, err := PruneOperations(root, "", 1)
	if err != nil || len(pruned3) != 1 || pruned3[0].OperationID != ids[4] {
		t.Fatalf("third prune: %v %+v", err, pruned3)
	}
}

func TestPruneOperationsEmptyRoot(t *testing.T) {
	out, err := PruneOperations(t.TempDir(), "", 3)
	if err != nil || len(out) != 0 {
		t.Fatalf("empty root: %v %+v", err, out)
	}
}
