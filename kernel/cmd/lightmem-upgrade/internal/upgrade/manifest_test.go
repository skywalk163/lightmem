package upgrade

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func okApplyPhases() []PhaseRecord {
	var recs []PhaseRecord
	for _, p := range ApplyPhaseOrder {
		recs = append(recs, PhaseRecord{Phase: p, Status: PhaseOK})
	}
	return recs
}

func baseManifest() *Manifest {
	opts := Options{Command: CommandApply, Root: "/", Source: "/src"}
	now := time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC)
	m := newManifest(opts, "op-20261224t010203z-abcdef", now, DefaultBackupDir("/"))
	m.Phases = okApplyPhases()
	m.Phase = string(PhaseVerify)
	m.Status = string(StatusSucceeded)
	m.ExitCode = ExitOK
	m.Old = StateDigest{Version: "old", BinarySHA256: testOldSHA, DataIdentity: "data-1"}
	m.New = StateDigest{Version: "new", BinarySHA256: testNewSHA, DataIdentity: "data-1"}
	m.Verification = &Verification{OK: true}
	return m
}

func TestValidateManifestAcceptsValidSuccessAndNoop(t *testing.T) {
	m := baseManifest()
	if err := ValidateManifest(m); err != nil {
		t.Fatalf("valid success manifest rejected: %v", err)
	}

	noop := baseManifest()
	noop.Status = string(StatusNoop)
	noop.ExitCode = ExitOK
	noop.Phases = []PhaseRecord{
		{Phase: PhasePreflight, Status: PhaseOK},
		{Phase: PhasePlan, Status: PhaseOK},
		{Phase: PhaseBackup, Status: PhaseOK},
		{Phase: PhaseBuild, Status: PhaseOK},
		{Phase: PhaseInstall, Status: PhaseSkipped},
		{Phase: PhaseRestart, Status: PhaseSkipped},
		{Phase: PhaseVerify, Status: PhaseSkipped},
	}
	noop.Verification = nil
	noop.New = StateDigest{}
	if err := ValidateManifest(noop); err != nil {
		t.Fatalf("valid noop manifest rejected: %v", err)
	}
}

func TestValidateManifestRejectsUnfinishedOrInconsistentStates(t *testing.T) {
	// 1) 声称 succeeded 但没有 verify ok
	m := baseManifest()
	m.Phases = []PhaseRecord{
		{Phase: PhasePreflight, Status: PhaseOK},
		{Phase: PhasePlan, Status: PhaseOK},
		{Phase: PhaseBackup, Status: PhaseOK},
		{Phase: PhaseBuild, Status: PhaseOK},
	}
	if err := ValidateManifest(m); err == nil || !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("incomplete success must be rejected, got %v", err)
	}

	// 2) verify 失败却声称 succeeded
	m = baseManifest()
	m.Phases[len(m.Phases)-1].Status = PhaseFailed
	if err := ValidateManifest(m); err == nil {
		t.Fatal("failed verify cannot be succeeded")
	}

	// 3) 中间有 skipped 仍声称 succeeded
	m = baseManifest()
	m.Phases[4].Status = PhaseSkipped
	if err := ValidateManifest(m); err == nil {
		t.Fatal("skipped install cannot be succeeded")
	}

	// 4) succeeded 但 verification 缺失/失败
	m = baseManifest()
	m.Verification = &Verification{OK: false}
	if err := ValidateManifest(m); err == nil {
		t.Fatal("succeeded requires verification.ok=true")
	}

	// 5) succeeded 但没有 new.binary_sha256
	m = baseManifest()
	m.New.BinarySHA256 = ""
	if err := ValidateManifest(m); err == nil {
		t.Fatal("succeeded requires new.binary_sha256")
	}

	// 6) 乱序阶段
	m = baseManifest()
	m.Phases[1], m.Phases[2] = m.Phases[2], m.Phases[1]
	if err := ValidateManifest(m); err == nil {
		t.Fatal("out-of-order phases must be rejected")
	}

	// 7) rollback 声称恢复数据
	m = baseManifest()
	m.Status = string(StatusRolledBack)
	m.Rollback = &RollbackInfo{Triggered: true, Restored: true, Verified: true, DataRestored: true}
	if err := ValidateManifest(m); err == nil {
		t.Fatal("rollback with data_restored=true must be rejected")
	}

	// 8) rolled_back 却没有 rollback 记录
	m = baseManifest()
	m.Status = string(StatusRolledBack)
	if err := ValidateManifest(m); err == nil {
		t.Fatal("rolled_back requires rollback info")
	}

	// 9) 中间态里仍有 running 阶段但后面还有记录 -> 拒绝（未完成中间态不可被当作完成）
	m = baseManifest()
	m.Status = string(StatusInProgress)
	m.Phases = []PhaseRecord{
		{Phase: PhasePreflight, Status: PhaseOK},
		{Phase: PhasePlan, Status: PhaseRunning},
		{Phase: PhaseBackup, Status: PhaseOK},
	}
	if err := ValidateManifest(m); err == nil {
		t.Fatal("running phase followed by more records must be rejected")
	}

	// 10) 未知版本 / 非法 operation id / 未知阶段 / 未知状态
	m = baseManifest()
	m.ManifestVersion = 99
	if err := ValidateManifest(m); err == nil {
		t.Fatal("unknown manifest_version must be rejected")
	}
	m = baseManifest()
	m.OperationID = "../../x"
	if err := ValidateManifest(m); err == nil {
		t.Fatal("bad operation id must be rejected")
	}
	m = baseManifest()
	m.Phase = "teleport"
	if err := ValidateManifest(m); err == nil {
		t.Fatal("unknown phase must be rejected")
	}
	m = baseManifest()
	m.Status = "great"
	if err := ValidateManifest(m); err == nil {
		t.Fatal("unknown status must be rejected")
	}
}

func TestLoadManifestStrictnessAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	m := baseManifest()
	m.Backups = &BackupResult{Entries: []BackupEntry{{
		Name: "kernel_binary", Path: "backup/kernel.old", SHA256: testOldSHA, Size: 10,
	}}}
	if err := SaveManifest(dir, m); err != nil {
		t.Fatal(err)
	}
	got, err := LoadManifest(dir, m.OperationID)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if got.OperationID != m.OperationID || got.New.BinarySHA256 != testNewSHA {
		t.Fatalf("round trip mismatch: %+v", got)
	}

	// 未知字段必须拒绝（manifest 是严格版本化协议）。
	raw, _ := os.ReadFile(filepath.Join(dir, ManifestFileName))
	var withExtra map[string]any
	if err := json.Unmarshal(raw, &withExtra); err != nil {
		t.Fatal(err)
	}
	withExtra["mystery"] = 1
	extra, _ := json.Marshal(withExtra)
	if err := os.WriteFile(filepath.Join(dir, ManifestFileName), extra, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifest(dir, m.OperationID); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("unknown field must be rejected, got %v", err)
	}

	// operation id 与目录不一致必须拒绝
	if err := SaveManifest(dir, m); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifest(dir, "op-20261224t010203z-000000"); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("operation id mismatch must be rejected, got %v", err)
	}

	// 备份路径穿越 / 非法 sha / 负 size 必须拒绝
	bad := baseManifest()
	bad.Backups = &BackupResult{Entries: []BackupEntry{{Name: "x", Path: "../escape", SHA256: testOldSHA, Size: 1}}}
	if err := ValidateManifest(bad); err == nil {
		t.Fatal("path traversal backup must be rejected")
	}
	bad = baseManifest()
	bad.Backups = &BackupResult{Entries: []BackupEntry{{Name: "x", Path: "backup/x", SHA256: "not-a-sha", Size: 1}}}
	if err := ValidateManifest(bad); err == nil {
		t.Fatal("bad sha256 must be rejected")
	}
	bad = baseManifest()
	bad.Backups = &BackupResult{Entries: []BackupEntry{{Name: "x", Path: "backup/x", SHA256: testOldSHA, Size: -1}}}
	if err := ValidateManifest(bad); err == nil {
		t.Fatal("negative size must be rejected")
	}

	// 缺失 manifest
	if _, err := LoadManifest(t.TempDir(), "op-20261224t010203z-abcdef"); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("missing manifest: %v", err)
	}

	// 损坏 json
	dir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir2, ManifestFileName), []byte("{oops"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifest(dir2, ""); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("corrupt manifest: %v", err)
	}
}

func TestOperationIDAndBackupPathSafety(t *testing.T) {
	now := time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC)
	id := NewOperationID(now, "a1b2c3")
	if id != "op-20261224t010203z-a1b2c3" || !ValidOperationID(id) {
		t.Fatalf("id=%q", id)
	}
	for _, bad := range []string{"", "op-", "../op-20261224t010203z-a1b2c3", "op-20261224T010203Z-a1b2c3", "op-20261224t010203z-a1b2c", "op-20261224t010203z-a1b2c3/x", "op-20261224t010203z-zzzzzz"} {
		if ValidOperationID(bad) {
			t.Fatalf("id %q must be invalid", bad)
		}
	}
	op := &Operation{ID: id, BackupDir: "/var/backups/lightmem"}
	if p, err := op.BackupPath("backup/kernel.old"); err != nil || !strings.HasPrefix(p, "/var/backups/lightmem/"+id) {
		t.Fatalf("backup path: %q %v", p, err)
	}
	for _, bad := range []string{"../x", "/etc/passwd", "a/../../x", ""} {
		if _, err := op.BackupPath(bad); err == nil {
			t.Fatalf("unsafe backup path %q must be rejected", bad)
		}
	}
}

func TestWriteFileAtomicKeepsModeAndReplaces(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	if err := WriteFileAtomic(path, []byte("v1"), 0o600, -1, -1); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(path, []byte("v2"), 0o640, -1, -1); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "v2" {
		t.Fatalf("content=%q err=%v", b, err)
	}
	assertPerm(t, path, 0o640)
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("atomic write left temp files behind: %v", entries)
	}
}
