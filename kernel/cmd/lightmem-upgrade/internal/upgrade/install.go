package upgrade

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func strictUnmarshal(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return fmt.Errorf("trailing data")
	}
	return nil
}

// InstallStateFileName 是操作目录下的安装状态文件（0600），记录安装进度与结果，
// 用于审计与防止重复/并发覆盖；Never 标记尚未完成写入的文件为成功。
const InstallStateFileName = "install_state.json"

// InstallState 是安装/恢复阶段的可审计落盘状态。
type InstallState struct {
	OperationID string          `json:"operation_id"`
	Status      string          `json:"status"` // installing | installed | failed | restored
	Changes     []InstallChange `json:"changes,omitempty"`
	Completed   []string        `json:"completed,omitempty"`
	Error       string          `json:"error,omitempty"`
	StartedAt   string          `json:"started_at,omitempty"`
	UpdatedAt   string          `json:"updated_at,omitempty"`
}

// LoadInstallState 读取操作目录下的安装状态；不存在返回 (nil, nil)。
func LoadInstallState(opDir string) (*InstallState, error) {
	path := filepath.Join(opDir, InstallStateFileName)
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var st InstallState
	if err := strictUnmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("install state %s: %w", path, err)
	}
	return &st, nil
}

func writeInstallState(opDir string, st *InstallState) error {
	if st == nil {
		return fmt.Errorf("nil install state")
	}
	path := filepath.Join(opDir, InstallStateFileName)
	if err := WriteJSONAtomic(path, st); err != nil {
		return err
	}
	return nil
}

// InstallHooks 允许测试注入失败（rename/fsync 失败、只读目录等）；生产环境全为 nil。
type InstallHooks struct {
	BeforeRename func(dst string) error
	Rename       func(oldpath, newpath string) error
	SyncFile     func(f *os.File) error
	SyncDir      func(dir string) error
}

// realInstaller 是同文件系统原子替换与旧程序/配置恢复实现（T-1263 处理二进制；
// rc.d/rc.conf 的受控变更由后续卡片扩展，未知 kind 一律 fail-closed 拒绝）。
type realInstaller struct {
	Hooks InstallHooks
	Now   func() time.Time
}

// NewRealInstaller 返回默认安装/恢复器。
func NewRealInstaller() Installer { return &realInstaller{} }

func (in *realInstaller) now() time.Time {
	if in != nil && in.Now != nil {
		return in.Now()
	}
	return time.Now().UTC()
}

// backupRelForPath 把安装目标路径映射到本次操作备份中的快照相对路径。
func backupRelForPath(t *Target, path string) (string, bool) {
	if t == nil || path == "" {
		return "", false
	}
	clean := filepath.Clean(path)
	switch {
	case t.BinaryPath != "" && clean == filepath.Clean(t.BinaryPath):
		return "files/kernel.old", true
	case t.ProfilePath != "" && clean == filepath.Clean(t.ProfilePath):
		return "files/profile.yaml", true
	case t.RcScriptPath != "" && clean == filepath.Clean(t.RcScriptPath):
		return "files/rc.d/" + t.ServiceName, true
	case t.RcConfPath != "" && clean == filepath.Clean(t.RcConfPath):
		return "files/rc.conf", true
	case t.RcConfPath != "" && clean == filepath.Clean(filepath.Join(filepath.Dir(t.RcConfPath), "rc.conf.local")):
		return "files/rc.conf.local", true
	case t.TokensFile != "" && clean == filepath.Clean(t.TokensFile):
		return "files/agent-tokens.json", true
	case t.MCP != nil && t.MCP.BinaryPath != "" && clean == filepath.Clean(t.MCP.BinaryPath):
		return "files/mcp.old", true
	case t.MCP != nil && t.MCP.RcScriptPath != "" && clean == filepath.Clean(t.MCP.RcScriptPath):
		return "files/rc.d/" + filepath.Base(t.MCP.RcScriptPath), true
	}
	return "", false
}

func lookupBackupEntry(br *BackupResult, rel string) *BackupEntry {
	if br == nil {
		return nil
	}
	for i := range br.Entries {
		if br.Entries[i].Path == rel {
			return &br.Entries[i]
		}
	}
	return nil
}

// stagedSourceForChange 找到某个变更对应的暂存产物路径。
func stagedSourceForChange(t *Target, b *BuildResult, c InstallChange) (string, error) {
	switch c.Kind {
	case "binary":
		if t != nil && t.BinaryPath != "" && filepath.Clean(c.Path) == filepath.Clean(t.BinaryPath) {
			if b == nil || b.Kernel == nil {
				return "", fmt.Errorf("no staged kernel binary in build result")
			}
			return b.Kernel.Path, nil
		}
		if t != nil && t.MCP != nil && t.MCP.BinaryPath != "" && filepath.Clean(c.Path) == filepath.Clean(t.MCP.BinaryPath) {
			if b == nil || b.MCP == nil {
				return "", fmt.Errorf("no staged mcp binary in build result")
			}
			return b.MCP.Path, nil
		}
		return "", fmt.Errorf("change path %s does not match any staged binary", c.Path)
	default:
		return "", fmt.Errorf("change kind %q has no staged build artifact (known: binary)", c.Kind)
	}
}

func parseModeString(s string) (os.FileMode, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil {
		return 0, false
	}
	return os.FileMode(v) & os.ModePerm, true
}

func parseOwnerString(s string) (int, int) {
	uidStr, gidStr, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok {
		return -1, -1
	}
	uid, err1 := strconv.Atoi(uidStr)
	gid, err2 := strconv.Atoi(gidStr)
	if err1 != nil || err2 != nil || uid < 0 || gid < 0 {
		return -1, -1
	}
	return uid, gid
}

// atomicReplaceFile 用 src 的数据原子替换 dst：
// 同目录临时文件 → 写入 → chmod(perm) → chown(uid,gid) → fsync 文件 → rename → fsync 目录。
// 失败时清理临时文件；rename 之后失败（fsync 目录）时 dst 已是新内容，由调用方按失败记录并回滚。
func atomicReplaceFile(h InstallHooks, srcPath, dstPath string, perm os.FileMode, uid, gid int) error {
	dir := filepath.Dir(dstPath)
	in, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("open staged source: %w", err)
	}
	defer in.Close()

	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dstPath)+".lmupg-*")
	if err != nil {
		return fmt.Errorf("create temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp: %w", err)
	}
	if uid >= 0 && gid >= 0 && (uid != os.Getuid() || gid != os.Getgid()) {
		if err := tmp.Chown(uid, gid); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("chown temp to %d:%d: %w", uid, gid, err)
		}
	}
	syncFile := h.SyncFile
	if syncFile == nil {
		syncFile = func(f *os.File) error { return f.Sync() }
	}
	if err := syncFile(tmp); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp: %w", err)
	}
	if h.BeforeRename != nil {
		if err := h.BeforeRename(dstPath); err != nil {
			return fmt.Errorf("before rename: %w", err)
		}
	}
	rename := h.Rename
	if rename == nil {
		rename = os.Rename
	}
	if err := rename(tmpName, dstPath); err != nil {
		return fmt.Errorf("rename: %w", err)
	}
	cleanup = false
	syncDir := h.SyncDir
	if syncDir == nil {
		syncDir = fsyncDir
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("fsync dir %s: %w", dir, err)
	}
	return nil
}

// Install 原子替换变更集中所有变化的文件（T-1263：仅二进制）。
// 前置校验全部通过后才开始写入；每个文件写完后校验 sha256/mode 并更新 install_state.json。
func (in *realInstaller) Install(ctx context.Context, op *Operation, t *Target, b *BuildResult, cs *ChangeSet) error {
	if op == nil || t == nil || b == nil || cs == nil {
		return fmt.Errorf("install: missing operation/target/build/changeset")
	}
	if op.Dir == "" || !isDir(op.Dir) {
		return fmt.Errorf("install: operation dir %q missing", op.Dir)
	}
	if cs.NoChanges || len(cs.Changes) == 0 {
		return fmt.Errorf("install: change set is empty/no-op; nothing to install")
	}
	if prev, err := LoadInstallState(op.Dir); err != nil {
		return fmt.Errorf("install: %w", err)
	} else if prev != nil && (prev.Status == "installed" || prev.Status == "installing") {
		return fmt.Errorf("install: operation %s already in install state %q; refusing duplicate install", op.ID, prev.Status)
	}

	type replacement struct {
		ch   InstallChange
		src  string
		mode os.FileMode
		uid  int
		gid  int
	}
	plan := make([]replacement, 0, len(cs.Changes))
	var stagedTemps []string
	defer func() {
		for _, p := range stagedTemps {
			_ = os.Remove(p)
		}
	}()
	for _, ch := range cs.Changes {
		// A) 变更类型与路径边界（未知 kind 一律 fail-closed）。
		switch ch.Kind {
		case "binary":
			if _, err := stagedSourceForChange(t, b, ch); err != nil {
				return fmt.Errorf("install: %w", err)
			}
		case "rc.conf":
			if t.RcConfPath == "" || filepath.Clean(ch.Path) != filepath.Clean(t.RcConfPath) {
				return fmt.Errorf("install: rc.conf change path %s does not match target rc.conf %q", ch.Path, t.RcConfPath)
			}
		default:
			return fmt.Errorf("install: change kind %q is not supported by this installer (known: binary, rc.conf)", ch.Kind)
		}
		// B) 当前安装状态必须仍等于记录的旧校验和（防止重复/并发覆盖）。
		fi, statErr := os.Stat(ch.Path)
		curSha, _, shaErr := SHA256File(ch.Path)
		switch {
		case ch.OldSHA256 == "":
			if statErr == nil {
				return fmt.Errorf("install: %s exists but no old checksum recorded; refusing overwrite", ch.Path)
			}
		case statErr != nil:
			return fmt.Errorf("install: current file %s missing: %w", ch.Path, statErr)
		case shaErr != nil:
			return fmt.Errorf("install: cannot checksum current %s: %w", ch.Path, shaErr)
		case curSha != ch.OldSHA256:
			return fmt.Errorf("install: installed state changed for %s (now %s, expected old %s); refusing overwrite (duplicate or concurrent install?)", ch.Path, shortDigest(curSha), shortDigest(ch.OldSHA256))
		}
		// C) 准备暂存源并校验新校验和。
		var src string
		switch ch.Kind {
		case "binary":
			var serr error
			src, serr = stagedSourceForChange(t, b, ch)
			if serr != nil {
				return fmt.Errorf("install: %w", serr)
			}
			sha, size, err := SHA256File(src)
			if err != nil {
				return fmt.Errorf("install: staged artifact for %s unreadable: %w", ch.Path, err)
			}
			if sha != ch.NewSHA256 {
				return fmt.Errorf("install: staged artifact checksum mismatch for %s (want %s got %s)", ch.Path, shortDigest(ch.NewSHA256), shortDigest(sha))
			}
			if size == 0 {
				return fmt.Errorf("install: staged binary for %s is empty", ch.Path)
			}
			if err := checkELFArch(src, hostGOARCH()); err != nil {
				return fmt.Errorf("install: staged binary for %s arch check failed: %w", ch.Path, err)
			}
		case "rc.conf":
			// 在已核对旧校验和的当前内容上重新计算受控最小改写，并与变更集的新校验和比对。
			data, changed, rerr := rcConfWithAbilities(ch.Path, rcConfLocalPath(t), cs.New.Abilities)
			if rerr != nil {
				return fmt.Errorf("install: rc.conf: %w", rerr)
			}
			if !changed {
				return fmt.Errorf("install: rc.conf already has requested abilities; change set is stale")
			}
			if got := SHA256Bytes(data); got != ch.NewSHA256 {
				return fmt.Errorf("install: rc.conf rewritten content checksum mismatch (want %s got %s); change set is stale", shortDigest(ch.NewSHA256), shortDigest(got))
			}
			stagingDir := filepath.Join(op.Dir, "staging")
			if err := EnsurePrivateDir(stagingDir); err != nil {
				return fmt.Errorf("install: create staging dir: %w", err)
			}
			src = filepath.Join(stagingDir, "rc.conf.next")
			if err := WriteFileAtomic(src, data, 0o600, -1, -1); err != nil {
				return fmt.Errorf("install: stage rc.conf: %w", err)
			}
			stagedTemps = append(stagedTemps, src)
		}
		perm := os.FileMode(0o644)
		var uid, gid = -1, -1
		if fi != nil {
			perm = fi.Mode().Perm()
			uid, gid = fileUIDGID(fi)
		}
		if ch.Kind == "binary" && perm&0o111 == 0 {
			perm = 0o755
			if fi != nil {
				perm = fi.Mode().Perm() | 0o111
			}
		}
		plan = append(plan, replacement{ch: ch, src: src, mode: perm, uid: uid, gid: gid})
	}

	st := &InstallState{
		OperationID: op.ID,
		Status:      "installing",
		Changes:     append([]InstallChange(nil), cs.Changes...),
		StartedAt:   in.now().Format(time.RFC3339),
		UpdatedAt:   in.now().Format(time.RFC3339),
	}
	if err := writeInstallState(op.Dir, st); err != nil {
		return fmt.Errorf("install: write install state: %w", err)
	}

	fail := func(err error) error {
		st.Status = "failed"
		st.Error = err.Error()
		st.UpdatedAt = in.now().Format(time.RFC3339)
		if werr := writeInstallState(op.Dir, st); werr != nil {
			op.Logf("install: record failed state: %v", werr)
		}
		return err
	}

	for _, p := range plan {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return fail(fmt.Errorf("install: aborted before %s: %w", p.ch.Path, err))
			}
		}
		if err := atomicReplaceFile(in.Hooks, p.src, p.ch.Path, p.mode, p.uid, p.gid); err != nil {
			return fail(fmt.Errorf("install: replace %s: %w", p.ch.Path, err))
		}
		gotSha, _, verr := SHA256File(p.ch.Path)
		if verr != nil || gotSha != p.ch.NewSHA256 {
			return fail(fmt.Errorf("install: post-write verification failed for %s (sha=%s want %s): %v", p.ch.Path, shortDigest(gotSha), shortDigest(p.ch.NewSHA256), verr))
		}
		fi, serr := os.Stat(p.ch.Path)
		if serr != nil || fi.Mode().Perm() != p.mode {
			gotMode := os.FileMode(0)
			if fi != nil {
				gotMode = fi.Mode().Perm()
			}
			return fail(fmt.Errorf("install: post-write mode mismatch for %s (got %s want %s): %v", p.ch.Path, fileModeString(gotMode), fileModeString(p.mode), serr))
		}
		st.Completed = append(st.Completed, p.ch.Path)
		st.UpdatedAt = in.now().Format(time.RFC3339)
		if err := writeInstallState(op.Dir, st); err != nil {
			return fail(fmt.Errorf("install: update install state: %w", err))
		}
		op.Logf("install: replaced %s (sha256=%s mode=%s owner=%d:%d)", p.ch.Path, shortDigest(p.ch.NewSHA256), fileModeString(p.mode), p.uid, p.gid)
	}
	st.Status = "installed"
	st.UpdatedAt = in.now().Format(time.RFC3339)
	if err := writeInstallState(op.Dir, st); err != nil {
		return fail(fmt.Errorf("install: write final install state: %w", err))
	}
	return nil
}

// CheckRestore 只读校验：备份完整、快照与记录的旧校验和一致、当前安装状态未遭第三方改写。
// 允许当前文件等于旧或新校验和（缺失按可恢复处理）。
func (in *realInstaller) CheckRestore(ctx context.Context, op *Operation, t *Target, m *Manifest) error {
	if op == nil || t == nil || m == nil {
		return fmt.Errorf("check restore: missing operation/target/manifest")
	}
	if m.Backups == nil {
		return fmt.Errorf("check restore: manifest has no backup record")
	}
	if err := VerifyBackupResult(op, m.Backups); err != nil {
		return fmt.Errorf("check restore: backup verification failed: %w", err)
	}
	if m.Changes == nil {
		return fmt.Errorf("check restore: manifest has no change set")
	}
	for _, ch := range m.Changes.Changes {
		rel, ok := backupRelForPath(t, ch.Path)
		if !ok {
			return fmt.Errorf("check restore: no rollback snapshot mapping for %s", ch.Path)
		}
		entry := lookupBackupEntry(m.Backups, rel)
		if entry == nil {
			return fmt.Errorf("check restore: backup entry %q missing for %s", rel, ch.Path)
		}
		if ch.OldSHA256 != "" && entry.SHA256 != ch.OldSHA256 {
			return fmt.Errorf("check restore: backup snapshot %s sha %s does not match recorded old %s", rel, shortDigest(entry.SHA256), shortDigest(ch.OldSHA256))
		}
		curSha, _, err := SHA256File(ch.Path)
		if err == nil {
			if ch.OldSHA256 != "" && curSha != ch.OldSHA256 && curSha != ch.NewSHA256 {
				return fmt.Errorf("check restore: %s was modified after operation (sha=%s); manual intervention required", ch.Path, shortDigest(curSha))
			}
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("check restore: cannot inspect %s: %w", ch.Path, err)
		}
	}
	if st, err := LoadInstallState(op.Dir); err == nil && st != nil && st.Status == "installing" {
		// 中断在半安装态：可审计且可恢复（Restore 按当前校验和只恢复被改写的文件）。
		op.Logf("check restore: operation %s has interrupted install state; files in new state will be restored", op.ID)
	}
	return nil
}

// Restore 只恢复程序与配置（严格来自备份快照），绝不触碰数据库/归档数据。
// 幂等：当前文件已是旧校验和时跳过；重复调用安全。
func (in *realInstaller) Restore(ctx context.Context, op *Operation, t *Target) error {
	if op == nil || t == nil {
		return fmt.Errorf("restore: missing operation/target")
	}
	m := op.Manifest
	if m == nil {
		return fmt.Errorf("restore: operation has no manifest")
	}
	if m.Backups == nil {
		return fmt.Errorf("restore: manifest has no backup record")
	}
	if m.Changes == nil {
		return fmt.Errorf("restore: manifest has no change set")
	}
	if len(m.Changes.Changes) == 0 {
		return nil
	}
	st, err := LoadInstallState(op.Dir)
	if err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	if st == nil {
		st = &InstallState{OperationID: op.ID}
	}
	st.Changes = append([]InstallChange(nil), m.Changes.Changes...)

	fail := func(err error) error {
		st.Status = "failed"
		st.Error = err.Error()
		st.UpdatedAt = in.now().Format(time.RFC3339)
		if werr := writeInstallState(op.Dir, st); werr != nil {
			op.Logf("restore: record failed state: %v", werr)
		}
		return err
	}

	for _, ch := range m.Changes.Changes {
		rel, ok := backupRelForPath(t, ch.Path)
		if !ok {
			return fail(fmt.Errorf("restore: no rollback snapshot mapping for %s", ch.Path))
		}
		entry := lookupBackupEntry(m.Backups, rel)
		if entry == nil {
			return fail(fmt.Errorf("restore: backup entry %q missing for %s", rel, ch.Path))
		}
		src, perr := op.BackupPath(entry.Path)
		if perr != nil {
			return fail(fmt.Errorf("restore: %w", perr))
		}
		srcSha, _, serr := SHA256File(src)
		if serr != nil {
			return fail(fmt.Errorf("restore: backup snapshot %s unreadable: %w", rel, serr))
		}
		if srcSha != entry.SHA256 || (ch.OldSHA256 != "" && srcSha != ch.OldSHA256) {
			return fail(fmt.Errorf("restore: backup snapshot %s checksum mismatch (snapshot=%s recorded old=%s)", rel, shortDigest(srcSha), shortDigest(ch.OldSHA256)))
		}
		curSha, _, curErr := SHA256File(ch.Path)
		if curErr == nil && ch.OldSHA256 != "" && curSha == ch.OldSHA256 {
			op.Logf("restore: %s already at old checksum; skipping", ch.Path)
			continue
		}
		if curErr == nil && ch.OldSHA256 != "" && curSha != ch.NewSHA256 && curSha != ch.OldSHA256 {
			return fail(fmt.Errorf("restore: %s modified since operation (sha=%s); refusing to overwrite", ch.Path, shortDigest(curSha)))
		}
		if curErr != nil && !os.IsNotExist(curErr) {
			return fail(fmt.Errorf("restore: cannot inspect %s: %w", ch.Path, curErr))
		}
		mode, okMode := parseModeString(entry.Mode)
		if !okMode {
			if ch.Kind == "binary" {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		uid, gid := parseOwnerString(entry.Owner)
		if err := os.MkdirAll(filepath.Dir(ch.Path), 0o755); err != nil {
			return fail(fmt.Errorf("restore: prepare dir for %s: %w", ch.Path, err))
		}
		if err := atomicReplaceFile(in.Hooks, src, ch.Path, mode, uid, gid); err != nil {
			return fail(fmt.Errorf("restore: replace %s: %w", ch.Path, err))
		}
		gotSha, _, verr := SHA256File(ch.Path)
		if verr != nil || (ch.OldSHA256 != "" && gotSha != ch.OldSHA256) || gotSha != entry.SHA256 {
			return fail(fmt.Errorf("restore: post-write verification failed for %s (sha=%s want %s): %v", ch.Path, shortDigest(gotSha), shortDigest(entry.SHA256), verr))
		}
		if fi, serr := os.Stat(ch.Path); serr != nil || fi.Mode().Perm() != mode {
			gotMode := os.FileMode(0)
			if fi != nil {
				gotMode = fi.Mode().Perm()
			}
			return fail(fmt.Errorf("restore: mode mismatch for %s (got %s want %s): %v", ch.Path, fileModeString(gotMode), fileModeString(mode), serr))
		}
		if !st.restoredContains(ch.Path) {
			st.Completed = append(st.Completed, ch.Path)
		}
		st.UpdatedAt = in.now().Format(time.RFC3339)
		if err := writeInstallState(op.Dir, st); err != nil {
			return fail(fmt.Errorf("restore: update install state: %w", err))
		}
		op.Logf("restore: restored %s from backup %s (sha256=%s mode=%s)", ch.Path, rel, shortDigest(srcSha), fileModeString(mode))
	}
	st.Status = "restored"
	st.Error = ""
	st.UpdatedAt = in.now().Format(time.RFC3339)
	if err := writeInstallState(op.Dir, st); err != nil {
		return fail(fmt.Errorf("restore: write final install state: %w", err))
	}
	return nil
}

func (st *InstallState) restoredContains(path string) bool {
	for _, p := range st.Completed {
		if p == path {
			return true
		}
	}
	return false
}
