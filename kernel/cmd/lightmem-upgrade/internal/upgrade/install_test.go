package upgrade

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const testNewCommit = "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1"

type installRig struct {
	f     *fixture
	tgt   *Target
	op    *Operation
	build *BuildResult
	br    *BackupResult
	cs    *ChangeSet
}

func stagedKernelBytes(tag string) []byte {
	m, ok := expectedELFMachine(runtime.GOARCH)
	if !ok {
		return append([]byte{0x7f, 'E', 'L', 'F'}, []byte(tag)...)
	}
	return append(elfHeader(m), []byte(tag)...)
}

func writeStagedBinary(t *testing.T, dir, name string, data []byte) *StagedBinary {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o755); err != nil {
		t.Fatal(err)
	}
	return &StagedBinary{Path: p, SHA256: SHA256Bytes(data), Size: int64(len(data)), Version: testNewCommit, ArchOK: true, Executable: true}
}

func backupCopyFile(t *testing.T, op *Operation, rel, src, purpose string) BackupEntry {
	t.Helper()
	dst, err := op.BackupPath(rel)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	return BackupEntry{
		Name:    filepath.Base(rel),
		Path:    rel,
		SHA256:  SHA256Bytes(data),
		Size:    int64(len(data)),
		Purpose: purpose,
		Mode:    fileModeString(fi.Mode().Perm()),
		Owner:   fileOwnerString(fi),
	}
}

func newInstallRig(t *testing.T, opts fixtureOpts) *installRig {
	t.Helper()
	if opts.backend == "" {
		opts.backend = "sqlite"
	}
	f := newFixture(t, opts)
	tgt := detectTarget(t, f)
	op := newBuildOp(t, f.root)
	staging := filepath.Join(op.Dir, "staging")
	b := &BuildResult{
		SourceCommit: testNewCommit,
		Toolchain:    "go version go1.25.14 freebsd/amd64",
		Kernel:       writeStagedBinary(t, staging, "lightmem-kernel", stagedKernelBytes("new-kernel-v2\n")),
	}
	if opts.mcp {
		if tgt.MCP == nil {
			t.Fatalf("fixture with mcp did not detect mcp target")
		}
		tgt.MCP.Running = true
		if sha, _, err := SHA256File(tgt.MCP.BinaryPath); err == nil {
			tgt.MCP.BinarySHA256 = sha
		}
		b.MCP = writeStagedBinary(t, staging, "lightmem-mcp", stagedKernelBytes("new-mcp-v2\n"))
	}
	cs, err := realChangePlanner{}.PlanChanges(context.Background(), tgt, b, Options{})
	if err != nil {
		t.Fatalf("plan changes: %v", err)
	}
	br := &BackupResult{RestoreDrill: &RestoreDrill{Performed: true, OK: true, Detail: "test drill"}}
	for _, ch := range cs.Changes {
		rel, ok := backupRelForPath(tgt, ch.Path)
		if !ok {
			t.Fatalf("no backup rel for %s", ch.Path)
		}
		br.Entries = append(br.Entries, backupCopyFile(t, op, rel, ch.Path, "test snapshot of "+ch.Path))
	}
	op.Manifest = &Manifest{
		ManifestVersion: ManifestVersion,
		OperationID:     op.ID,
		Command:         string(CommandApply),
		Root:            f.root,
		BackupDir:       op.BackupDir,
		Target:          tgt,
		Old:             tgt.Digest,
		Changes:         cs,
		Backups:         br,
		Status:          string(StatusInProgress),
	}
	return &installRig{f: f, tgt: tgt, op: op, build: b, br: br, cs: cs}
}

func TestPlanChangesDetectsBinaryChangeAndNoop(t *testing.T) {
	rig := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	if rig.cs.NoChanges || len(rig.cs.Changes) != 1 {
		t.Fatalf("expected one binary change, got %+v", rig.cs)
	}
	ch := rig.cs.Changes[0]
	if ch.Kind != "binary" || filepath.Clean(ch.Path) != filepath.Clean(rig.tgt.BinaryPath) {
		t.Fatalf("unexpected change: %+v", ch)
	}
	if ch.NewSHA256 != rig.build.Kernel.SHA256 || ch.OldSHA256 != rig.tgt.Digest.BinarySHA256 {
		t.Fatalf("change checksums wrong: %+v", ch)
	}
	if len(rig.cs.ServicesToRestart) != 1 || rig.cs.ServicesToRestart[0] != rig.tgt.ServiceName {
		t.Fatalf("services to restart = %v", rig.cs.ServicesToRestart)
	}
	if rig.cs.New.Version != testNewCommit || rig.cs.New.BinarySHA256 != rig.build.Kernel.SHA256 || rig.cs.New.BinarySize != rig.build.Kernel.Size {
		t.Fatalf("new digest not updated: %+v", rig.cs.New)
	}
	if rig.cs.New.DataIdentity != rig.tgt.Digest.DataIdentity || rig.cs.New.Listen != rig.tgt.Digest.Listen {
		t.Fatalf("new digest must preserve data identity/listen: %+v", rig.cs.New)
	}

	// 同内容（sha 相同）→ NoChanges，不重启。
	same := *rig.build
	same.Kernel = &StagedBinary{
		Path:       filepath.Join(t.TempDir(), "kernel-same"),
		SHA256:     rig.tgt.Digest.BinarySHA256,
		Size:       rig.tgt.Digest.BinarySize,
		Version:    testNewCommit,
		ArchOK:     true,
		Executable: true,
	}
	oldBytes, err := os.ReadFile(rig.tgt.BinaryPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(same.Kernel.Path, oldBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	same.Kernel.SHA256 = SHA256Bytes(oldBytes)
	same.Kernel.Size = int64(len(oldBytes))
	noop, err := realChangePlanner{}.PlanChanges(context.Background(), rig.tgt, &same, Options{})
	if err != nil {
		t.Fatalf("noop plan: %v", err)
	}
	if !noop.NoChanges || len(noop.Changes) != 0 || len(noop.ServicesToRestart) != 0 {
		t.Fatalf("expected no-op change set, got %+v", noop)
	}

	// 暂存产物被篡改 / 未通过校验 / 缺版本证据 → 拒绝。
	tampered := *rig.build
	tk := *rig.build.Kernel
	tk.SHA256 = strings.Repeat("0", 64)
	tampered.Kernel = &tk
	if _, err := (realChangePlanner{}).PlanChanges(context.Background(), rig.tgt, &tampered, Options{}); err == nil || !strings.Contains(err.Error(), "checksum changed") {
		t.Fatalf("expected tampered staged binary rejection, got %v", err)
	}
	badArch := *rig.build
	bk := *rig.build.Kernel
	bk.ArchOK = false
	badArch.Kernel = &bk
	if _, err := (realChangePlanner{}).PlanChanges(context.Background(), rig.tgt, &badArch, Options{}); err == nil {
		t.Fatalf("expected arch failure rejection")
	}
	noVer := *rig.build
	nk := *rig.build.Kernel
	nk.Version = ""
	noVer.Kernel = &nk
	if _, err := (realChangePlanner{}).PlanChanges(context.Background(), rig.tgt, &noVer, Options{}); err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("expected missing version rejection, got %v", err)
	}
}

func TestPlanChangesMCPBoundaries(t *testing.T) {
	ctx := context.Background()

	// MCP 已安装且运行且二进制变化 → 纳入并加入重启列表。
	rig := newInstallRig(t, fixtureOpts{backend: "sqlite", mcp: true})
	if len(rig.cs.Changes) != 2 {
		t.Fatalf("expected kernel+mcp changes, got %+v", rig.cs.Changes)
	}
	if len(rig.cs.ServicesToRestart) != 2 || rig.cs.ServicesToRestart[1] != "lightmem_mcp" {
		t.Fatalf("services to restart = %v", rig.cs.ServicesToRestart)
	}
	if rig.cs.New.MCPBinarySHA256 != rig.build.MCP.SHA256 {
		t.Fatalf("new digest mcp sha not updated: %+v", rig.cs.New)
	}

	// MCP 已安装但未运行 → 不纳入，明确跳过并说明。
	rig2 := newInstallRig(t, fixtureOpts{backend: "sqlite", mcp: true})
	rig2.tgt.MCP.Running = false
	cs2, err := realChangePlanner{}.PlanChanges(ctx, rig2.tgt, rig2.build, Options{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(cs2.Changes) != 1 {
		t.Fatalf("expected only kernel change when mcp stopped: %+v", cs2.Changes)
	}
	if len(cs2.ServicesToRestart) != 1 || !strings.Contains(cs2.Detail, "not running") {
		t.Fatalf("expected mcp skipped detail: %+v", cs2)
	}

	// MCP 运行但 sha 相同 → 不纳入。
	rig3 := newInstallRig(t, fixtureOpts{backend: "sqlite", mcp: true})
	mcpBytes, err := os.ReadFile(rig3.tgt.MCP.BinaryPath)
	if err != nil {
		t.Fatal(err)
	}
	sameMCP := *rig3.build
	sm := *rig3.build.MCP
	sm.SHA256 = SHA256Bytes(mcpBytes)
	sm.Size = int64(len(mcpBytes))
	sameMCP.MCP = &sm
	// 让暂存文件与记录一致
	if err := os.WriteFile(sm.Path, mcpBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	cs3, err := realChangePlanner{}.PlanChanges(ctx, rig3.tgt, &sameMCP, Options{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(cs3.Changes) != 1 || len(cs3.ServicesToRestart) != 1 {
		t.Fatalf("unchanged mcp must be skipped: %+v", cs3)
	}
}

func TestInstallAtomicReplaceAndState(t *testing.T) {
	rig := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	// 旧二进制改成非默认可执行权限（0750），验证安装保留原权限。
	if err := os.Chmod(rig.tgt.BinaryPath, 0o750); err != nil {
		t.Fatal(err)
	}
	oldSha, _, _ := SHA256File(rig.tgt.BinaryPath)
	rig.cs.Changes[0].OldSHA256 = oldSha
	rig.br.Entries[0] = backupCopyFile(t, rig.op, "files/kernel.old", rig.tgt.BinaryPath, "old kernel")

	if err := NewRealInstaller().Install(context.Background(), rig.op, rig.tgt, rig.build, rig.cs); err != nil {
		t.Fatalf("install: %v", err)
	}
	got, err := os.ReadFile(rig.tgt.BinaryPath)
	if err != nil {
		t.Fatal(err)
	}
	if SHA256Bytes(got) != rig.build.Kernel.SHA256 {
		t.Fatalf("installed binary content mismatch")
	}
	fi, err := os.Stat(rig.tgt.BinaryPath)
	if err != nil || fi.Mode().Perm() != 0o750 {
		t.Fatalf("install must preserve original mode 0750, got %v (%v)", fi.Mode().Perm(), err)
	}
	returnedUid, returnedGid := fileUIDGID(fi)
	origSha, _, _ := SHA256File(rig.op.BackupPathMust(t, "files/kernel.old"))
	if origSha != oldSha {
		t.Fatalf("backup snapshot must keep old binary")
	}

	st, err := LoadInstallState(rig.op.Dir)
	if err != nil || st == nil {
		t.Fatalf("install state: %v %v", st, err)
	}
	if st.Status != "installed" || len(st.Completed) != 1 || st.Completed[0] != rig.tgt.BinaryPath || st.Error != "" {
		t.Fatalf("unexpected install state: %+v", st)
	}
	if st.OperationID != rig.op.ID {
		t.Fatalf("install state op id = %q", st.OperationID)
	}
	// 无残留临时文件。
	entries, err := os.ReadDir(filepath.Dir(rig.tgt.BinaryPath))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".lmupg-") || strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("leftover temp file %s", e.Name())
		}
	}
	// 权限/属主保持（属主在测试里为当前用户）。
	if returnedUid != os.Getuid() {
		t.Fatalf("owner changed: uid=%d want %d", returnedUid, os.Getuid())
	}
	_ = returnedGid

	// 重复安装同一操作 → 拒绝（防止重复覆盖）。
	err = NewRealInstaller().Install(context.Background(), rig.op, rig.tgt, rig.build, rig.cs)
	if err == nil || !strings.Contains(err.Error(), "refusing duplicate install") {
		t.Fatalf("expected duplicate install rejection, got %v", err)
	}
}

func TestInstallRefusesStaleInstalledState(t *testing.T) {
	rig := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	// 外部进程改写了当前二进制（sha 不等于记录的 old）→ 拒绝覆盖且不留安装状态。
	if err := os.WriteFile(rig.tgt.BinaryPath, []byte("concurrently-modified\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := NewRealInstaller().Install(context.Background(), rig.op, rig.tgt, rig.build, rig.cs)
	if err == nil || !strings.Contains(err.Error(), "installed state changed") {
		t.Fatalf("expected stale state rejection, got %v", err)
	}
	b, _ := os.ReadFile(rig.tgt.BinaryPath)
	if string(b) != "concurrently-modified\n" {
		t.Fatalf("refused install must not touch file: %q", b)
	}
	if _, serr := LoadInstallState(rig.op.Dir); serr != nil {
		t.Fatalf("load state: %v", serr)
	} else if st, _ := LoadInstallState(rig.op.Dir); st != nil {
		t.Fatalf("refused install must not write install state: %+v", st)
	}
}

func TestInstallRejectsBadChangeSets(t *testing.T) {
	ctx := context.Background()
	rig := newInstallRig(t, fixtureOpts{backend: "sqlite"})

	// NoChanges / 空变更集。
	if err := NewRealInstaller().Install(ctx, rig.op, rig.tgt, rig.build, &ChangeSet{NoChanges: true}); err == nil {
		t.Fatalf("expected rejection for no-op change set")
	}
	// 未支持的 kind（rc.d 脚本变更尚未实现）为 fail-closed。
	badKind := *rig.cs
	badKind.Changes = []InstallChange{{Path: rig.tgt.RcScriptPath, Kind: "rc.d", OldSHA256: rig.tgt.Digest.BinarySHA256, NewSHA256: rig.build.Kernel.SHA256}}
	if err := NewRealInstaller().Install(ctx, rig.op, rig.tgt, rig.build, &badKind); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("expected unsupported kind rejection, got %v", err)
	}
	// 路径与目标不匹配。
	badPath := *rig.cs
	badPath.Changes = []InstallChange{{Path: "/usr/local/bin/other", Kind: "binary", OldSHA256: rig.cs.Changes[0].OldSHA256, NewSHA256: rig.build.Kernel.SHA256}}
	if err := NewRealInstaller().Install(ctx, rig.op, rig.tgt, rig.build, &badPath); err == nil || !strings.Contains(err.Error(), "does not match any staged binary") {
		t.Fatalf("expected mismatched path rejection, got %v", err)
	}
	// 暂存产物缺失。
	missing := *rig.build
	mk := *rig.build.Kernel
	mk.Path = filepath.Join(t.TempDir(), "gone")
	missing.Kernel = &mk
	if err := NewRealInstaller().Install(ctx, rig.op, rig.tgt, &missing, rig.cs); err == nil {
		t.Fatalf("expected missing staged artifact rejection")
	}
	// 暂存产物校验和不符。
	wrongSha := *rig.cs
	wrongSha.Changes = append([]InstallChange(nil), rig.cs.Changes...)
	wrongSha.Changes[0].NewSHA256 = strings.Repeat("9", 64)
	if err := NewRealInstaller().Install(ctx, rig.op, rig.tgt, rig.build, &wrongSha); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected staged checksum mismatch rejection, got %v", err)
	}
	if _, serr := LoadInstallState(rig.op.Dir); serr != nil {
		t.Fatalf("load state: %v", serr)
	}
	if st, _ := LoadInstallState(rig.op.Dir); st != nil {
		t.Fatalf("failed preconditions must not leave install state: %+v", st)
	}
	// 当前文件缺失。
	rig2 := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	if err := os.Remove(rig2.tgt.BinaryPath); err != nil {
		t.Fatal(err)
	}
	if err := NewRealInstaller().Install(ctx, rig2.op, rig2.tgt, rig2.build, rig2.cs); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("expected missing target rejection, got %v", err)
	}
}

func TestInstallFailureInjectionAndRecovery(t *testing.T) {
	ctx := context.Background()
	oldBytesOf := func(t *testing.T, p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	type tc struct {
		name    string
		hooks   func() InstallHooks
		wantErr string
		// afterFailNew 表示失败后文件是否已被替换为新内容（例如 fsync 目录失败发生在 rename 之后）。
		afterFailNew bool
	}
	cases := []tc{
		{"rename fails leaves old intact", func() InstallHooks {
			return InstallHooks{Rename: func(a, b string) error { return errors.New("rename: simulated EIO") }}
		}, "rename", false},
		{"fsync file fails", func() InstallHooks {
			return InstallHooks{SyncFile: func(f *os.File) error { return errors.New("fsync: simulated EIO") }}
		}, "fsync temp", false},
		{"before rename hook fails", func() InstallHooks {
			return InstallHooks{BeforeRename: func(dst string) error { return errors.New("hook: simulated failure") }}
		}, "before rename", false},
		{"fsync dir fails after rename", func() InstallHooks {
			failed := false
			return InstallHooks{SyncDir: func(dir string) error {
				if !failed {
					failed = true
					return errors.New("fsync dir: simulated EIO")
				}
				return fsyncDir(dir)
			}}
		}, "fsync dir", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rig := newInstallRig(t, fixtureOpts{backend: "sqlite"})
			oldContent := oldBytesOf(t, rig.tgt.BinaryPath)
			inst := &realInstaller{Hooks: c.hooks()}
			err := inst.Install(ctx, rig.op, rig.tgt, rig.build, rig.cs)
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("want error containing %q, got %v", c.wantErr, err)
			}
			nowContent := oldBytesOf(t, rig.tgt.BinaryPath)
			if c.afterFailNew {
				if nowContent == oldContent {
					t.Fatalf("expected new content after post-rename failure")
				}
			} else if nowContent != oldContent {
				t.Fatalf("failed install must leave old binary intact")
			}
			// 失败必须记录为 failed（可审计），绝不标 installed。
			st, serr := LoadInstallState(rig.op.Dir)
			if serr != nil || st == nil || st.Status != "failed" || st.Error == "" {
				t.Fatalf("failed install state not auditable: %+v err=%v", st, serr)
			}
			// 无临时文件残留。
			entries, _ := os.ReadDir(filepath.Dir(rig.tgt.BinaryPath))
			for _, e := range entries {
				if strings.Contains(e.Name(), ".lmupg-") {
					t.Fatalf("leftover temp file %s", e.Name())
				}
			}
			// 回滚路径：CheckRestore 通过，Restore 恢复旧内容。
			if err := inst.CheckRestore(ctx, rig.op, rig.tgt, rig.op.Manifest); err != nil {
				t.Fatalf("CheckRestore after failed install: %v", err)
			}
			if err := inst.Restore(ctx, rig.op, rig.tgt); err != nil {
				t.Fatalf("Restore after failed install: %v", err)
			}
			if got := oldBytesOf(t, rig.tgt.BinaryPath); got != oldContent {
				t.Fatalf("restore did not bring back old binary")
			}
			st, _ = LoadInstallState(rig.op.Dir)
			if st == nil || st.Status != "restored" || st.Error != "" {
				t.Fatalf("restore state not recorded: %+v", st)
			}
		})
	}

	// 只读目录：无法在目标目录创建临时文件。
	if os.Geteuid() != 0 {
		t.Run("read-only target dir", func(t *testing.T) {
			rig := newInstallRig(t, fixtureOpts{backend: "sqlite"})
			dir := filepath.Dir(rig.tgt.BinaryPath)
			oldContent := oldBytesOf(t, rig.tgt.BinaryPath)
			if err := os.Chmod(dir, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			err := NewRealInstaller().Install(ctx, rig.op, rig.tgt, rig.build, rig.cs)
			if err == nil || !strings.Contains(err.Error(), "create temp") {
				t.Fatalf("expected read-only dir failure, got %v", err)
			}
			if got := oldBytesOf(t, rig.tgt.BinaryPath); got != oldContent {
				t.Fatalf("old binary changed in read-only failure")
			}
			_ = os.Chmod(dir, 0o755)
			st, _ := LoadInstallState(rig.op.Dir)
			if st == nil || st.Status != "failed" {
				t.Fatalf("read-only failure state: %+v", st)
			}
		})
	}
}

func TestRestoreAfterSuccessIsIdempotentAndPreservesMode(t *testing.T) {
	ctx := context.Background()
	rig := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	if err := os.Chmod(rig.tgt.BinaryPath, 0o750); err != nil {
		t.Fatal(err)
	}
	oldSha, _, _ := SHA256File(rig.tgt.BinaryPath)
	rig.cs.Changes[0].OldSHA256 = oldSha
	rig.br.Entries[0] = backupCopyFile(t, rig.op, "files/kernel.old", rig.tgt.BinaryPath, "old kernel")
	oldBytes, _ := os.ReadFile(rig.tgt.BinaryPath)

	inst := NewRealInstaller()
	if err := inst.Install(ctx, rig.op, rig.tgt, rig.build, rig.cs); err != nil {
		t.Fatalf("install: %v", err)
	}
	// 显式回滚：CheckRestore + Restore 恢复旧二进制与旧权限。
	if err := inst.CheckRestore(ctx, rig.op, rig.tgt, rig.op.Manifest); err != nil {
		t.Fatalf("CheckRestore: %v", err)
	}
	if err := inst.Restore(ctx, rig.op, rig.tgt); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	got, _ := os.ReadFile(rig.tgt.BinaryPath)
	if string(got) != string(oldBytes) {
		t.Fatalf("restore content mismatch")
	}
	fi, err := os.Stat(rig.tgt.BinaryPath)
	if err != nil || fi.Mode().Perm() != 0o750 {
		t.Fatalf("restore mode = %v (%v), want 0750 from backup manifest", fi.Mode().Perm(), err)
	}
	st, _ := LoadInstallState(rig.op.Dir)
	if st == nil || st.Status != "restored" {
		t.Fatalf("restore state = %+v", st)
	}
	// 重复 Restore 幂等（已为旧校验和则跳过），不报错不破坏内容。
	before, _ := os.Stat(rig.tgt.BinaryPath)
	if err := inst.Restore(ctx, rig.op, rig.tgt); err != nil {
		t.Fatalf("second Restore: %v", err)
	}
	after, _ := os.Stat(rig.tgt.BinaryPath)
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("idempotent restore must not rewrite an already-old file")
	}
	if got, _ := os.ReadFile(rig.tgt.BinaryPath); string(got) != string(oldBytes) {
		t.Fatalf("content changed by idempotent restore")
	}
}

// op.BackupPathMust 是测试便捷方法：必须存在的备份路径。
func (o *Operation) BackupPathMust(t *testing.T, rel string) string {
	t.Helper()
	p, err := o.BackupPath(rel)
	if err != nil {
		t.Fatalf("backup path %s: %v", rel, err)
	}
	return p
}

func TestRestoreConfigAndOtherFilesWithoutTouchingData(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, fixtureOpts{backend: "sqlite"})
	tgt := detectTarget(t, f)
	op := newBuildOp(t, f.root)

	// 手写变更集：rc.conf 与 profile 配置（模拟它们被安装阶段替换过）。
	rcOld, _ := os.ReadFile(tgt.RcConfPath)
	profOld, _ := os.ReadFile(tgt.ProfilePath)
	rcEntry := backupCopyFile(t, op, "files/rc.conf", tgt.RcConfPath, "rc.conf snapshot")
	profEntry := backupCopyFile(t, op, "files/profile.yaml", tgt.ProfilePath, "profile snapshot")
	br := &BackupResult{Entries: []BackupEntry{rcEntry, profEntry}, RestoreDrill: &RestoreDrill{Performed: true, OK: true}}
	changes := &ChangeSet{
		Changes: []InstallChange{
			{Path: tgt.RcConfPath, Kind: "rc.conf", OldSHA256: rcEntry.SHA256, NewSHA256: SHA256Bytes([]byte("rc-new\n"))},
			{Path: tgt.ProfilePath, Kind: "config", OldSHA256: profEntry.SHA256, NewSHA256: SHA256Bytes([]byte("profile-new\n"))},
		},
	}
	op.Manifest = &Manifest{
		ManifestVersion: ManifestVersion, OperationID: op.ID, Command: string(CommandApply),
		Root: f.root, BackupDir: op.BackupDir, Target: tgt, Old: tgt.Digest,
		Changes: changes, Backups: br, Status: string(StatusSucceeded),
	}

	// 模拟安装后：配置文件被换成新内容且权限变化（rc.conf 0600、profile 0600）。
	rcModeBefore := func() os.FileMode { fi, _ := os.Stat(tgt.RcConfPath); return fi.Mode().Perm() }()
	_ = rcModeBefore
	if err := os.WriteFile(tgt.RcConfPath, []byte("rc-new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tgt.ProfilePath, []byte("profile-new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tokensShaBefore, _, _ := SHA256File(tgt.TokensFile)
	sqliteShaBefore, _, _ := SHA256File(tgt.SQLite.Path)

	inst := NewRealInstaller()
	if err := inst.CheckRestore(ctx, op, tgt, op.Manifest); err != nil {
		t.Fatalf("CheckRestore: %v", err)
	}
	if err := inst.Restore(ctx, op, tgt); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if got, _ := os.ReadFile(tgt.RcConfPath); string(got) != string(rcOld) {
		t.Fatalf("rc.conf not restored to old bytes")
	}
	if got, _ := os.ReadFile(tgt.ProfilePath); string(got) != string(profOld) {
		t.Fatalf("profile not restored to old bytes")
	}
	if fi, _ := os.Stat(tgt.RcConfPath); fi.Mode().Perm() != 0o644 {
		t.Fatalf("rc.conf mode not restored to snapshot mode 0644: %v", fi.Mode().Perm())
	}
	if fi, _ := os.Stat(tgt.ProfilePath); fi.Mode().Perm() != 0o644 {
		t.Fatalf("profile mode not restored to 0644: %v", fi.Mode().Perm())
	}
	// token 与 SQLite 数据文件绝不被回滚触碰。
	if sha, _, _ := SHA256File(tgt.TokensFile); sha != tokensShaBefore {
		t.Fatalf("tokens file changed during program/config restore")
	}
	if sha, _, _ := SHA256File(tgt.SQLite.Path); sha != sqliteShaBefore {
		t.Fatalf("sqlite data file changed during program/config restore")
	}
}

func TestCheckRestoreAndRestoreFailureModes(t *testing.T) {
	ctx := context.Background()

	// 1) manifest 无备份/无变更集。
	rig := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	inst := NewRealInstaller()
	noBackup := *rig.op.Manifest
	noBackup.Backups = nil
	if err := inst.CheckRestore(ctx, rig.op, rig.tgt, &noBackup); err == nil || !strings.Contains(err.Error(), "no backup record") {
		t.Fatalf("expected no-backup rejection, got %v", err)
	}
	noChanges := *rig.op.Manifest
	noChanges.Changes = nil
	if err := inst.CheckRestore(ctx, rig.op, rig.tgt, &noChanges); err == nil || !strings.Contains(err.Error(), "no change set") {
		t.Fatalf("expected no-changes rejection, got %v", err)
	}

	// 2) 无快照映射的路径。
	unmapped := *rig.op.Manifest
	unmapped.Changes = &ChangeSet{Changes: []InstallChange{{Path: "/etc/passwd", Kind: "config", OldSHA256: strings.Repeat("a", 64), NewSHA256: strings.Repeat("b", 64)}}}
	if err := inst.CheckRestore(ctx, rig.op, rig.tgt, &unmapped); err == nil || !strings.Contains(err.Error(), "no rollback snapshot mapping") {
		t.Fatalf("expected unmapped path rejection, got %v", err)
	}
	// Restore 同样拒绝无映射路径。
	rigUn := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	rigUn.op.Manifest.Changes = unmapped.Changes
	if err := inst.Restore(ctx, rigUn.op, rigUn.tgt); err == nil || !strings.Contains(err.Error(), "no rollback snapshot mapping") {
		t.Fatalf("expected Restore unmapped rejection, got %v", err)
	}

	// 3) 备份快照被篡改（内容变了）→ 校验失败。
	rigTamper := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	if err := inst.Install(ctx, rigTamper.op, rigTamper.tgt, rigTamper.build, rigTamper.cs); err != nil {
		t.Fatalf("install: %v", err)
	}
	bp := rigTamper.op.BackupPathMust(t, "files/kernel.old")
	if err := os.WriteFile(bp, []byte("tampered-snapshot\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := inst.CheckRestore(ctx, rigTamper.op, rigTamper.tgt, rigTamper.op.Manifest); err == nil || !strings.Contains(err.Error(), "backup verification failed") {
		t.Fatalf("expected tampered backup rejection, got %v", err)
	}
	if err := inst.Restore(ctx, rigTamper.op, rigTamper.tgt); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected Restore snapshot checksum rejection, got %v", err)
	}

	// 4) 安装后被第三方改写（既非旧也非新校验和）→ CheckRestore/Restore 均拒绝。
	rigMod := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	if err := inst.Install(ctx, rigMod.op, rigMod.tgt, rigMod.build, rigMod.cs); err != nil {
		t.Fatalf("install: %v", err)
	}
	if err := os.WriteFile(rigMod.tgt.BinaryPath, []byte("third-party-binary\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := inst.CheckRestore(ctx, rigMod.op, rigMod.tgt, rigMod.op.Manifest); err == nil || !strings.Contains(err.Error(), "modified after operation") {
		t.Fatalf("expected third-party modification rejection, got %v", err)
	}
	if err := inst.Restore(ctx, rigMod.op, rigMod.tgt); err == nil || !strings.Contains(err.Error(), "modified since operation") {
		t.Fatalf("expected Restore third-party rejection, got %v", err)
	}
	if b, _ := os.ReadFile(rigMod.tgt.BinaryPath); string(b) != "third-party-binary\n" {
		t.Fatalf("refused restore must not overwrite third-party file")
	}
}

func TestRestoreRecreatesMissingBinaryAndRejectsOldShaMismatch(t *testing.T) {
	ctx := context.Background()
	rig := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	inst := NewRealInstaller()
	if err := inst.Install(ctx, rig.op, rig.tgt, rig.build, rig.cs); err != nil {
		t.Fatalf("install: %v", err)
	}
	// 模拟半安装中断：新二进制丢失 → CheckRestore 允许（按可恢复处理），Restore 从备份重建。
	if err := os.Remove(rig.tgt.BinaryPath); err != nil {
		t.Fatal(err)
	}
	if err := inst.CheckRestore(ctx, rig.op, rig.tgt, rig.op.Manifest); err != nil {
		t.Fatalf("CheckRestore with missing installed file: %v", err)
	}
	if err := inst.Restore(ctx, rig.op, rig.tgt); err != nil {
		t.Fatalf("Restore missing file: %v", err)
	}
	gotSha, _, err := SHA256File(rig.tgt.BinaryPath)
	if err != nil || gotSha != rig.cs.Changes[0].OldSHA256 {
		t.Fatalf("recreated binary sha=%s want old %s err=%v", gotSha, rig.cs.Changes[0].OldSHA256, err)
	}

	// 记录的 old 校验和与备份快照不一致 → CheckRestore/Restore 拒绝。
	rig2 := newInstallRig(t, fixtureOpts{backend: "sqlite"})
	rig2.cs.Changes[0].OldSHA256 = strings.Repeat("d", 64)
	// 重新生成对应备份（快照 sha 仍是原旧文件 sha，与变更记录的 old 不一致）。
	if err := os.WriteFile(rig2.tgt.BinaryPath, []byte("new-installed\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := inst.CheckRestore(ctx, rig2.op, rig2.tgt, rig2.op.Manifest); err == nil || !strings.Contains(err.Error(), "does not match recorded old") {
		t.Fatalf("expected old-sha mismatch rejection, got %v", err)
	}
	if err := inst.Restore(ctx, rig2.op, rig2.tgt); err == nil {
		t.Fatalf("expected Restore old-sha mismatch rejection")
	}
}
