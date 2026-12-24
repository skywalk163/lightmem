package upgrade

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// StatFSFunc 抽象磁盘空间查询（测试可注入）。
type StatFSFunc func(path string) (total uint64, avail uint64, err error)

func defaultStatFS(path string) (uint64, uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return uint64(st.Blocks) * bsize, uint64(st.Bavail) * bsize, nil
}

// RealBackuper 是 T-1262 的真实备份实现：
//   - 旧程序/配置/rc.d/rc.conf/token 的私有副本（保留权限与属主信息，0600/0700 目录隔离，不改源权限）
//   - PG Family：pg_dump 一致性快照 + superuser 建 scratch DB 的隔离恢复演练
//   - Solo SQLite：VACUUM INTO 在线一致快照（含 WAL 语义）+ 临时目录隔离恢复演练
//   - 本地归档：仅 local 且 wired 时 tar；非 local 显式阻塞，绝不把目录 tar 冒充对象存储备份
type RealBackuper struct {
	PG     PGClient
	SQLite SQLiteOps
	StatFS StatFSFunc
	// SpaceReserveBytes 是磁盘空间检查的安全余量（默认 256MiB）。
	SpaceReserveBytes uint64
	// SkipArchive 为 true 时不打本地归档 tar（数据量过大场景由上层显式拒绝时可测）。
	SkipArchive bool
}

// NewRealBackuper 返回默认真实备份器。
func NewRealBackuper() *RealBackuper {
	return &RealBackuper{
		PG:                NewExecPGClient(),
		SQLite:            NewModerncSQLiteOps(),
		StatFS:            defaultStatFS,
		SpaceReserveBytes: 256 << 20,
	}
}

func (b *RealBackuper) statfs(path string) (uint64, uint64, error) {
	if b.StatFS != nil {
		return b.StatFS(path)
	}
	return defaultStatFS(path)
}

func (b *RealBackuper) checkSpace(path string, need uint64, what string) error {
	if need > ^uint64(0)/2 {
		need = ^uint64(0) / 2
	}
	require := need + b.SpaceReserveBytes + need/5 // 20% 余量 + 固定保留
	total, avail, err := b.statfs(path)
	if err != nil {
		// 无法查询空间时 fail-closed：不能在没有空间结论的情况下继续备份。
		return fmt.Errorf("disk space check for %s on %s failed: %w", what, path, err)
	}
	if avail < require {
		return fmt.Errorf("insufficient disk space for %s on %s: need %d bytes (incl. reserve), available %d of %d", what, path, require, avail, total)
	}
	return nil
}

// copyFilePreserve 把 src 复制为 dst（0600 临时文件 + fsync + rename），
// 复制源文件的权限位与属主（尽力而为），不修改源文件本身。
func copyFilePreserve(src, dst string) (os.FileMode, string, error) {
	fi, err := os.Stat(src)
	if err != nil {
		return 0, "", err
	}
	if fi.IsDir() {
		return 0, "", fmt.Errorf("%s is a directory", src)
	}
	perm := fi.Mode().Perm()
	owner := fileOwnerString(fi)
	in, err := os.Open(src)
	if err != nil {
		return 0, "", err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return 0, "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".copy-*")
	if err != nil {
		return 0, "", err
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
		return 0, "", err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return 0, "", err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		// 尽力保留属主；非 root 运行测试时 chown 失败可忽略（root 私有目录 0700 已隔离）。
		_ = tmp.Chown(int(st.Uid), int(st.Gid))
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return 0, "", err
	}
	if err := tmp.Close(); err != nil {
		return 0, "", err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return 0, "", err
	}
	cleanup = false
	return perm, owner, nil
}

// Backup 执行完整备份并返回带校验和的清单与恢复演练结果。
func (b *RealBackuper) Backup(ctx context.Context, op *Operation, t *Target) (*BackupResult, error) {
	if op == nil || t == nil {
		return nil, fmt.Errorf("backup: nil operation or target")
	}
	if !isDir(op.Dir) {
		return nil, fmt.Errorf("backup: operation dir %s missing", op.Dir)
	}
	if err := EnsurePrivateDir(op.BackupRoot()); err != nil {
		return nil, fmt.Errorf("backup: create backup root: %w", err)
	}
	res := &BackupResult{}

	addFile := func(rel, src, purpose string, required bool) error {
		if _, err := os.Stat(src); err != nil {
			if os.IsNotExist(err) && !required {
				return nil
			}
			return fmt.Errorf("backup: %s: %w", src, err)
		}
		dst, err := op.BackupPath(rel)
		if err != nil {
			return err
		}
		perm, owner, err := copyFilePreserve(src, dst)
		if err != nil {
			return fmt.Errorf("backup: copy %s: %w", src, err)
		}
		sha, size, err := SHA256File(dst)
		if err != nil {
			return fmt.Errorf("backup: checksum %s: %w", dst, err)
		}
		res.Entries = append(res.Entries, BackupEntry{
			Name:    filepath.Base(src),
			Path:    rel,
			SHA256:  sha,
			Size:    size,
			Purpose: purpose,
			Mode:    fileModeString(perm),
			Owner:   owner,
		})
		op.Logf("backup: %s -> %s (%d bytes, mode %s, owner %s)", src, rel, size, fileModeString(perm), owner)
		return nil
	}

	// --- 程序与配置（只读副本，不改源权限）。
	if err := addFile("files/kernel.old", t.BinaryPath, "old kernel binary (rollback target)", true); err != nil {
		return nil, err
	}
	if err := addFile("files/profile.yaml", t.ProfilePath, "kernel profile", true); err != nil {
		return nil, err
	}
	if err := addFile("files/rc.d/"+t.ServiceName, t.RcScriptPath, "FreeBSD rc.d script ("+t.ServiceName+")", true); err != nil {
		return nil, err
	}
	if t.RcConfPath != "" {
		if err := addFile("files/rc.conf", t.RcConfPath, "rc.conf (managed keys snapshot)", true); err != nil {
			return nil, err
		}
		if err := addFile("files/rc.conf.local", filepath.Join(filepath.Dir(t.RcConfPath), "rc.conf.local"), "rc.conf.local (if present)", false); err != nil {
			return nil, err
		}
	}
	if t.TokensFile != "" {
		if err := addFile("files/agent-tokens.json", t.TokensFile, "agent tokens file (0600 copy, never logged)", false); err != nil {
			return nil, err
		}
	}
	if t.MCP != nil && t.MCP.Installed {
		if err := addFile("files/mcp.old", t.MCP.BinaryPath, "old lightmem-mcp binary", false); err != nil {
			return nil, err
		}
		if err := addFile("files/rc.d/"+filepath.Base(t.MCP.RcScriptPath), t.MCP.RcScriptPath, "FreeBSD rc.d script (lightmem_mcp)", false); err != nil {
			return nil, err
		}
	}

	// --- 本地归档（仅 local+wired；非 local 显式阻塞为 note，不冒充备份）。
	if t.Archive.Wired && t.Archive.Path != "" && !b.SkipArchive {
		if !isDir(t.Archive.Path) {
			return nil, fmt.Errorf("backup: local archive path %s changed (no longer a directory)", t.Archive.Path)
		}
		rel := "data/archive.tar.gz"
		dst, err := op.BackupPath(rel)
		if err != nil {
			return nil, err
		}
		if _, _, err := b.statfs(op.BackupRoot()); err != nil {
			return nil, fmt.Errorf("backup: disk space check for local archive failed: %w", err)
		}
		if err := archiveDirTarGz(t.Archive.Path, dst); err != nil {
			return nil, fmt.Errorf("backup: archive %s: %w", t.Archive.Path, err)
		}
		sha, size, err := SHA256File(dst)
		if err != nil {
			return nil, fmt.Errorf("backup: checksum archive: %w", err)
		}
		res.Entries = append(res.Entries, BackupEntry{
			Name:    "archive.tar.gz",
			Path:    rel,
			SHA256:  sha,
			Size:    size,
			Purpose: "local archive (L3 refstore directory)",
		})
		op.Logf("backup: local archive %s -> %s (%d bytes)", t.Archive.Path, rel, size)
	} else if t.Archive.Backend != "" && t.Archive.Backend != "local" {
		res.Notes = append(res.Notes, fmt.Sprintf("BLOCKED: archive backend %q is not implemented; no remote archive backup was taken (local tar never substitutes remote object storage)", t.Archive.Backend))
	} else if !t.Archive.Wired {
		res.Notes = append(res.Notes, "local archive not wired or not present: archive data not covered")
	}

	// --- 数据备份 + 隔离恢复演练。
	var drill *RestoreDrill
	var dataEntries []BackupEntry
	var notes []string
	var err error
	switch {
	case t.PG != nil:
		dataEntries, drill, notes, err = b.backupPG(ctx, op, t)
	case t.SQLite != nil:
		dataEntries, drill, notes, err = b.backupSQLite(ctx, op, t)
	default:
		err = fmt.Errorf("backup: no data backend recognized (neither pg nor sqlite)")
	}
	if err != nil {
		return nil, err
	}
	res.Entries = append(res.Entries, dataEntries...)
	res.Notes = append(res.Notes, notes...)
	res.RestoreDrill = drill

	// --- 落盘清单并自检（校验和/大小/路径边界）。
	manifestRel := "backup_manifest.json"
	mp, err := op.BackupPath(manifestRel)
	if err != nil {
		return nil, err
	}
	if err := WriteJSONAtomic(mp, res); err != nil {
		return nil, fmt.Errorf("backup: write manifest snapshot: %w", err)
	}
	if err := VerifyBackupResult(op, res); err != nil {
		return nil, fmt.Errorf("backup: self-verify: %w", err)
	}
	op.Logf("backup: %d entries verified, restore drill ok=%v", len(res.Entries), drill != nil && drill.OK)
	return res, nil
}

// VerifyBackup 重新校验一次操作的备份清单：路径边界、大小与 sha256、恢复演练记录。
func (b *RealBackuper) VerifyBackup(ctx context.Context, op *Operation, m *Manifest) error {
	if op == nil || m == nil {
		return fmt.Errorf("verify backup: nil operation or manifest")
	}
	if m.Backups == nil {
		return fmt.Errorf("verify backup: manifest has no backup result")
	}
	return VerifyBackupResult(op, m.Backups)
}

// VerifyBackupResult 是 VerifyBackup 的核心（可对未落 manifest 的结果直接校验）。
func VerifyBackupResult(op *Operation, br *BackupResult) error {
	if br == nil || len(br.Entries) == 0 {
		return fmt.Errorf("verify backup: no backup entries recorded")
	}
	broot := op.BackupRoot()
	seen := map[string]bool{}
	for _, e := range br.Entries {
		if !validRelPath(e.Path) {
			return fmt.Errorf("verify backup: unsafe entry path %q", e.Path)
		}
		if seen[e.Path] {
			return fmt.Errorf("verify backup: duplicate entry path %q", e.Path)
		}
		seen[e.Path] = true
		p, err := op.BackupPath(e.Path)
		if err != nil {
			return fmt.Errorf("verify backup: %w", err)
		}
		rel, err := filepath.Rel(broot, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("verify backup: entry %q escapes backup root", e.Path)
		}
		fi, err := os.Stat(p)
		if err != nil {
			return fmt.Errorf("verify backup: entry %q missing: %w", e.Path, err)
		}
		if fi.Size() != e.Size {
			return fmt.Errorf("verify backup: entry %q size mismatch (recorded %d, actual %d)", e.Path, e.Size, fi.Size())
		}
		sha, _, err := SHA256File(p)
		if err != nil {
			return fmt.Errorf("verify backup: checksum %q: %w", e.Path, err)
		}
		if sha != e.SHA256 {
			return fmt.Errorf("verify backup: entry %q checksum mismatch", e.Path)
		}
	}
	if br.RestoreDrill == nil || !br.RestoreDrill.Performed || !br.RestoreDrill.OK {
		return fmt.Errorf("verify backup: isolated restore drill not recorded as successful")
	}
	return nil
}

// archiveDirTarGz 把 srcDir 打包为 tar.gz（保留相对路径与权限位；不跟随符号链接）。
func archiveDirTarGz(srcDir, dstFile string) error {
	if err := os.MkdirAll(filepath.Dir(dstFile), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dstFile), ".archive-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	gz := gzip.NewWriter(tmp)
	tw := tar.NewWriter(gz)
	base := filepath.Clean(srcDir)
	err = filepath.Walk(base, func(path string, fi os.FileInfo, werr error) error {
		if werr != nil {
			return werr
		}
		rel, rerr := filepath.Rel(base, path)
		if rerr != nil {
			return rerr
		}
		if rel == "." {
			return nil
		}
		var link string
		if fi.Mode()&os.ModeSymlink != 0 {
			l, lerr := os.Readlink(path)
			if lerr != nil {
				return lerr
			}
			link = l
		} else if !fi.Mode().IsRegular() && !fi.IsDir() {
			return nil // 跳过设备/套接字等特殊文件
		}
		hdr, herr := tar.FileInfoHeader(fi, link)
		if herr != nil {
			return herr
		}
		hdr.Name = filepath.ToSlash(rel)
		if fi.IsDir() {
			hdr.Name += "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			f, oerr := os.Open(path)
			if oerr != nil {
				return oerr
			}
			_, cerr := io.Copy(tw, f)
			_ = f.Close()
			if cerr != nil {
				return cerr
			}
		}
		return nil
	})
	if err != nil {
		_ = tw.Close()
		_ = gz.Close()
		_ = tmp.Close()
		return err
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		_ = tmp.Close()
		return err
	}
	if err := gz.Close(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dstFile); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// formatBytes 用于可读提示。
func formatBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// sqliteFilePath 返回 SQLite 数据库文件路径（含 WAL 伴随文件的辅助判断）。
func sqliteSidecars(path string) []string {
	return []string{path, path + "-wal", path + "-shm", path + "-journal"}
}

func dirSizeBytes(dir string) (uint64, error) {
	var total uint64
	err := filepath.Walk(dir, func(_ string, fi os.FileInfo, werr error) error {
		if werr != nil {
			return werr
		}
		if fi.Mode().IsRegular() {
			total += uint64(fi.Size())
		}
		return nil
	})
	return total, err
}
