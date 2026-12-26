package upgrade

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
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
	// ArchiveHTTPClient 用于 minio 归档上传/校验（默认 60s 超时 http.Client；测试可注入）。
	ArchiveHTTPClient *http.Client
	// Getenv 默认 os.Getenv（归档凭据 / 离线开关 / region 读取，测试可注入）。
	Getenv func(string) string
	// ArchiveNow 默认 time.Now（SigV4 x-amz-date，测试可注入固定时间）。
	ArchiveNow func() time.Time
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

	// --- 本地归档（仅 local+wired；minio 在数据备份与清单落盘后上传；其余非 local 显式阻塞为 note，不冒充备份）。
	minioActive := false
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
	} else if strings.EqualFold(t.Archive.Backend, archiveBackendMinio) {
		offline := t.Archive.Offline || truthy(b.getenv(archiveEnvOffline)) || truthy(b.getenv("LIGHTMEM_ARCHIVE_OFFLINE"))
		if cfgErr := validateMinioArchiveConfig(t.Archive.Endpoint, t.Archive.Bucket); cfgErr != "" {
			res.Notes = append(res.Notes, fmt.Sprintf("BLOCKED: archive backend %q misconfigured (%s); no remote archive backup was taken (local tar never substitutes remote object storage)", t.Archive.Backend, cfgErr))
		} else if offline {
			res.Notes = append(res.Notes, fmt.Sprintf("BLOCKED: archive backend %q is offline (LIMS_ARCHIVE_OFFLINE); no remote archive backup was taken (local tar never substitutes remote object storage)", t.Archive.Backend))
		} else {
			minioActive = true
		}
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
	if minioActive {
		if err := b.archiveToMinio(ctx, op, t, res, mp); err != nil {
			return nil, fmt.Errorf("backup: minio archive upload: %w", err)
		}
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
	if ra := br.RemoteArchive; ra != nil {
		if !ra.Verified || ra.Bucket == "" || ra.Key == "" || ra.Size <= 0 || ra.SHA256 == "" {
			return fmt.Errorf("verify backup: remote archive record is incomplete or unverified")
		}
	}
	if br.RestoreDrill == nil || !br.RestoreDrill.Performed || !br.RestoreDrill.OK {
		return fmt.Errorf("verify backup: isolated restore drill not recorded as successful")
	}
	return nil
}

// archiveDirTarGz 把 srcDir 打包为 tar.gz（保留相对路径与权限位；不跟随符号链接）。
func archiveDirTarGz(srcDir, dstFile string) error {
	return archiveDirTarGzExclude(srcDir, dstFile, nil)
}

// archiveDirTarGzExclude 与 archiveDirTarGz 相同，但可跳过满足 skip(rel, fi) 的条目（rel 为斜杠分隔相对路径）。
func archiveDirTarGzExclude(srcDir, dstFile string, skip func(rel string, fi os.FileInfo) bool) error {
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
		if skip != nil && skip(filepath.ToSlash(rel), fi) {
			if fi.IsDir() {
				return filepath.SkipDir
			}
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

// ============================================================================
// T-1327: minio (S3 兼容) 远端归档后端
// ----------------------------------------------------------------------------
// - 仅使用 Go 标准库（crypto/hmac、crypto/sha256、net/http），零新增依赖；
// - 备份产物 tar.gz + 清单 + sha256 经 SigV4 PutObject 上传，并 HEAD(Content-Length)
//   + GET(流式 sha256) 校验一致后才记录成功；
// - 凭据读取：先环境变量 LIMS_ARCHIVE_ACCESS_KEY/SECRET_KEY（两者都须给出），
//   否则 storage.archive.credentials_file 或 LIMS_ARCHIVE_CREDENTIALS_FILE 指向的
//   0600 文件；任何错误信息都不包含密钥内容；
// - LIMS_ARCHIVE_OFFLINE / target 显式离线：不做任何上传，保持 BLOCKED note；
// - 配置缺失/凭据缺失/超时/非 2xx/校验不一致：备份直接返回错误，不静默、不以本地 tar
//   冒充远端归档。
// ============================================================================

const (
	archiveBackendMinio     = "minio"
	archiveEnvAccessKey     = "LIMS_ARCHIVE_ACCESS_KEY"
	archiveEnvSecretKey     = "LIMS_ARCHIVE_SECRET_KEY"
	archiveEnvRegion        = "LIMS_ARCHIVE_REGION"
	archiveEnvOffline       = "LIMS_ARCHIVE_OFFLINE"
	archiveEnvCredFile      = "LIMS_ARCHIVE_CREDENTIALS_FILE"
	defaultArchiveRegion    = "us-east-1"
	defaultArchiveKeyPrefix = "upgrade-backups"
	remoteBundleName        = "backup-bundle.tar.gz"
	remoteManifestName      = "backup-manifest.json"
	remoteBundleRelPath     = "data/backup-bundle.tar.gz"
	// SigV4 空 payload sha256（HEAD/GET 无请求体时使用）。
	s3EmptyPayloadSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

// getenv / archiveClient / archiveNow 为 RealBackuper 的 nil 安全回退。
func (b *RealBackuper) getenv(k string) string {
	if b != nil && b.Getenv != nil {
		return b.Getenv(k)
	}
	return os.Getenv(k)
}

func (b *RealBackuper) archiveClient() *http.Client {
	if b != nil && b.ArchiveHTTPClient != nil {
		return b.ArchiveHTTPClient
	}
	return &http.Client{Timeout: 60 * time.Second}
}

func (b *RealBackuper) archiveNow() time.Time {
	if b != nil && b.ArchiveNow != nil {
		return b.ArchiveNow()
	}
	return time.Now()
}

// validateMinioArchiveConfig 校验 minio 归档 endpoint(storage 绝对地址可转 hostPath)/bucket；
// 返回空串表示有效。
func validateMinioArchiveConfig(endpoint, bucket string) string {
	endpoint = strings.TrimSpace(endpoint)
	bucket = strings.TrimSpace(bucket)
	if endpoint == "" {
		return "endpoint is required"
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "endpoint must be http(s)://host[:port]"
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "endpoint scheme must be http or https"
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "endpoint must not contain query or fragment"
	}
	if bucket == "" {
		return "bucket is required"
	}
	if strings.ContainsAny(bucket, "/ \t\r\n") {
		return "bucket contains invalid characters"
	}
	return ""
}

type archiveCredentials struct {
	accessKey string
	secretKey string
	source    string
}

// loadArchiveCredentials 读取 minio 凭据：env 优先（两键都须给出），否则 0600 凭据文件。
func (b *RealBackuper) loadArchiveCredentials(t *Target) (*archiveCredentials, error) {
	ak := strings.TrimSpace(b.getenv(archiveEnvAccessKey))
	sk := strings.TrimSpace(b.getenv(archiveEnvSecretKey))
	if ak != "" || sk != "" {
		if ak == "" || sk == "" {
			return nil, fmt.Errorf("archive credentials incomplete: both %s and %s are required", archiveEnvAccessKey, archiveEnvSecretKey)
		}
		return &archiveCredentials{accessKey: ak, secretKey: sk, source: "env"}, nil
	}
	credFile := strings.TrimSpace(t.Archive.CredentialsFile)
	if credFile == "" {
		credFile = strings.TrimSpace(b.getenv(archiveEnvCredFile))
	}
	if credFile == "" {
		return nil, fmt.Errorf("archive credentials missing: set %s/%s or configure storage.archive.credentials_file (0600)", archiveEnvAccessKey, archiveEnvSecretKey)
	}
	return loadArchiveCredFile(credFile)
}

func loadArchiveCredFile(path string) (*archiveCredentials, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("archive credentials file %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("archive credentials file %s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("archive credentials file %s permissions %04o are too open (must be 0600)", path, fi.Mode().Perm())
	}
	ak, err := ReadSecretEnvFile(path, archiveEnvAccessKey)
	if err != nil {
		return nil, fmt.Errorf("read archive credentials file %s: %w", path, err)
	}
	sk, err := ReadSecretEnvFile(path, archiveEnvSecretKey)
	if err != nil {
		return nil, fmt.Errorf("read archive credentials file %s: %w", path, err)
	}
	if ak == "" || sk == "" {
		return nil, fmt.Errorf("archive credentials file %s missing %s/%s", path, archiveEnvAccessKey, archiveEnvSecretKey)
	}
	return &archiveCredentials{accessKey: ak, secretKey: sk, source: "file"}, nil
}

// archiveToMinio 打包备份根目录 -> SigV4 PutObject(bundle/manifest/sha256) -> HEAD+GET 校验。
// 任何失败返回 error（备份失败，不静默降级）。
func (b *RealBackuper) archiveToMinio(ctx context.Context, op *Operation, t *Target, res *BackupResult, manifestPath string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateMinioArchiveConfig(t.Archive.Endpoint, t.Archive.Bucket); err != "" {
		return fmt.Errorf("archive config invalid: %s", err)
	}
	creds, err := b.loadArchiveCredentials(t)
	if err != nil {
		return err
	}
	region := strings.TrimSpace(b.getenv(archiveEnvRegion))
	if region == "" {
		region = strings.TrimSpace(t.Archive.Region)
	}
	if region == "" {
		region = defaultArchiveRegion
	}
	prefix := strings.Trim(strings.TrimSpace(t.Archive.KeyPrefix), "/")
	if prefix == "" {
		prefix = defaultArchiveKeyPrefix
	}
	opID := strings.Trim(strings.TrimSpace(op.ID), "/")
	if opID == "" {
		return fmt.Errorf("empty operation id for remote archive key")
	}
	keyDir := prefix + "/" + opID

	bundlePath, err := op.BackupPath(remoteBundleRelPath)
	if err != nil {
		return err
	}
	if err := archiveDirTarGzExclude(op.BackupRoot(), bundlePath, func(rel string, fi os.FileInfo) bool {
		if rel == "backup_manifest.json" || rel == remoteBundleRelPath {
			return true
		}
		if strings.HasPrefix(filepath.Base(rel), ".archive-") {
			return true
		}
		return false
	}); err != nil {
		return fmt.Errorf("build backup bundle: %w", err)
	}
	sha, size, err := sha256HexFile(bundlePath)
	if err != nil {
		return err
	}

	s3c := &s3ArchiveClient{
		endpoint:  t.Archive.Endpoint,
		bucket:    t.Archive.Bucket,
		region:    region,
		accessKey: creds.accessKey,
		secretKey: creds.secretKey,
		client:    b.archiveClient(),
		now:       b.archiveNow,
	}

	bundleKey := keyDir + "/" + remoteBundleName
	manifestKey := keyDir + "/" + remoteManifestName
	checksumKey := keyDir + "/" + remoteBundleName + ".sha256"

	// 1) 上传 bundle 并 HEAD+GET 校验。
	if err := s3c.putFile(ctx, bundleKey, bundlePath, size, sha); err != nil {
		return fmt.Errorf("PUT %s: %w", bundleKey, err)
	}
	if err := s3c.verifyObject(ctx, bundleKey, size, sha); err != nil {
		return fmt.Errorf("verify %s: %w", bundleKey, err)
	}

	// 2) 上传 .sha256 并校验。
	cksumBody := []byte(fmt.Sprintf("%s  %s\n", sha, remoteBundleName))
	cksumSHA := sha256HexBytes(cksumBody)
	if err := s3c.putBytes(ctx, checksumKey, cksumBody); err != nil {
		return fmt.Errorf("PUT %s: %w", checksumKey, err)
	}
	if err := s3c.verifyObject(ctx, checksumKey, int64(len(cksumBody)), cksumSHA); err != nil {
		return fmt.Errorf("verify %s: %w", checksumKey, err)
	}

	// 3) 回填 remote_archive 与 entry/note，重写本地 manifest 后上传并校验。
	ra := &RemoteArchive{
		Backend:      archiveBackendMinio,
		Endpoint:     t.Archive.Endpoint,
		Region:       region,
		Bucket:       t.Archive.Bucket,
		Key:          bundleKey,
		Size:         size,
		SHA256:       sha,
		ManifestKey:  manifestKey,
		ChecksumKey:  checksumKey,
		Verified:     true,
		VerifyDetail: "HEAD Content-Length + GET streaming sha256 matched for bundle, manifest and sha256 objects",
		UploadedAt:   b.archiveNow().UTC().Format(time.RFC3339),
	}
	res.Entries = append(res.Entries, BackupEntry{
		Name:    remoteBundleName,
		Path:    remoteBundleRelPath,
		SHA256:  sha,
		Size:    size,
		Purpose: "minio remote archive bundle (tar.gz of this backup payload)",
		Mode:    "0600",
	})
	res.RemoteArchive = ra
	res.Notes = append(res.Notes, fmt.Sprintf("minio archive uploaded: backend=%s bucket=%s region=%s key=%s size=%d sha256=%s verified=true (remote archive backup active; minio archive is no longer blocked)", archiveBackendMinio, t.Archive.Bucket, region, bundleKey, size, sha))
	if err := WriteJSONAtomic(manifestPath, res); err != nil {
		return fmt.Errorf("rewrite manifest with remote archive: %w", err)
	}
	manifestBytes, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal final manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')
	manifestSHA := sha256HexBytes(manifestBytes)
	if err := s3c.putBytes(ctx, manifestKey, manifestBytes); err != nil {
		return fmt.Errorf("PUT %s: %w", manifestKey, err)
	}
	if err := s3c.verifyObject(ctx, manifestKey, int64(len(manifestBytes)), manifestSHA); err != nil {
		return fmt.Errorf("verify %s: %w", manifestKey, err)
	}
	return nil
}

func sha256HexBytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func sha256HexFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// s3ArchiveClient 是最小 path-style S3 客户端（仅 PUT/HEAD/GET + SigV4，零第三方依赖）。
// URL 形态：<endpoint><basePath>/<bucket>/<key>，签名头 host;x-amz-content-sha256;x-amz-date。
type s3ArchiveClient struct {
	endpoint  string
	bucket    string
	region    string
	accessKey string
	secretKey string
	client    *http.Client
	now       func() time.Time
}

func (c *s3ArchiveClient) endpointParts() (scheme, host, basePath string, err error) {
	u, err := url.Parse(strings.TrimSpace(c.endpoint))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", "", "", fmt.Errorf("invalid archive endpoint")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "", "", fmt.Errorf("archive endpoint scheme must be http or https")
	}
	return u.Scheme, u.Host, strings.TrimRight(u.Path, "/"), nil
}

// objectURI 返回 SigV4 规范 URI（路径分段 URI 编码）与完整请求 URL。
func (c *s3ArchiveClient) objectURI(key string) (canonicalURI, requestURL string, err error) {
	scheme, host, basePath, err := c.endpointParts()
	if err != nil {
		return "", "", err
	}
	canonicalURI = basePath + "/" + awsURIEncodeSegment(c.bucket) + "/" + awsURIEncodeKeyPath(key)
	return canonicalURI, scheme + "://" + host + canonicalURI, nil
}

// awsURIEncodeSegment 按 AWS SigV4 规则编码单个路径分段（保留 A-Za-z0-9-_.~）。
func awsURIEncodeSegment(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch >= 'A' && ch <= 'Z', ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9', ch == '-', ch == '_', ch == '.', ch == '~':
			b.WriteByte(ch)
		default:
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

func awsURIEncodeKeyPath(key string) string {
	parts := strings.Split(strings.Trim(key, "/"), "/")
	for i, p := range parts {
		parts[i] = awsURIEncodeSegment(p)
	}
	return strings.Join(parts, "/")
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// do 构造并签发一次 SigV4 请求。payloadSHA 必须与实际请求体一致（GET/HEAD 用空串 sha256）。
func (c *s3ArchiveClient) do(ctx context.Context, method, key string, body io.Reader, payloadSize int64, payloadSHA string) (*http.Response, error) {
	canonicalURI, requestURL, err := c.objectURI(key)
	if err != nil {
		return nil, err
	}
	_, host, _, err := c.endpointParts()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, requestURL, body)
	if err != nil {
		return nil, err
	}
	req.Host = host
	if body != nil {
		req.ContentLength = payloadSize
	} else if method == http.MethodPut {
		req.ContentLength = payloadSize
	}
	now := c.now().UTC()
	amzDate := now.Format("20060102T150405Z")
	date := now.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadSHA)
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	// 规范请求：CanonicalURI / 空 CanonicalQueryString / CanonicalHeaders / SignedHeaders / HashedPayload
	canonicalHeaders := "host:" + host + "\n" + "x-amz-content-sha256:" + payloadSHA + "\n" + "x-amz-date:" + amzDate + "\n"
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalRequest := strings.Join([]string{method, canonicalURI, "", canonicalHeaders, signedHeaders, payloadSHA}, "\n")
	scope := date + "/" + c.region + "/s3/aws4_request"
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256HexBytes([]byte(canonicalRequest))
	kDate := hmacSHA256([]byte("AWS4"+c.secretKey), date)
	kRegion := hmacSHA256(kDate, c.region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", c.accessKey, scope, signedHeaders, signature))
	return c.client.Do(req)
}

func s3ErrorSnippet(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 256))
	txt := strings.TrimSpace(string(b))
	if len(txt) > 200 {
		txt = txt[:200]
	}
	if txt == "" {
		return "(empty body)"
	}
	return txt
}

func (c *s3ArchiveClient) putFile(ctx context.Context, key, path string, size int64, shaHex string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	resp, err := c.do(ctx, http.MethodPut, key, f, size, shaHex)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, s3ErrorSnippet(resp.Body))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	return nil
}

func (c *s3ArchiveClient) putBytes(ctx context.Context, key string, payload []byte) error {
	resp, err := c.do(ctx, http.MethodPut, key, bytes.NewReader(payload), int64(len(payload)), sha256HexBytes(payload))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, s3ErrorSnippet(resp.Body))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	return nil
}

func (c *s3ArchiveClient) headObject(ctx context.Context, key string) (int64, error) {
	resp, err := c.do(ctx, http.MethodHead, key, nil, 0, s3EmptyPayloadSHA256)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength < 0 {
		return 0, fmt.Errorf("missing Content-Length header")
	}
	return resp.ContentLength, nil
}

func (c *s3ArchiveClient) getObjectSHA256(ctx context.Context, key string) (int64, string, error) {
	resp, err := c.do(ctx, http.MethodGet, key, nil, 0, s3EmptyPayloadSHA256)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, s3ErrorSnippet(resp.Body))
	}
	h := sha256.New()
	n, err := io.Copy(h, resp.Body)
	if err != nil {
		return n, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// verifyObject 对远端对象做 HEAD(Content-Length) + GET(流式 sha256) 双重校验。
func (c *s3ArchiveClient) verifyObject(ctx context.Context, key string, wantSize int64, wantSHA string) error {
	headSize, err := c.headObject(ctx, key)
	if err != nil {
		return fmt.Errorf("HEAD object: %w", err)
	}
	if headSize != wantSize {
		return fmt.Errorf("HEAD size mismatch: remote=%d local=%d", headSize, wantSize)
	}
	gotSize, gotSHA, err := c.getObjectSHA256(ctx, key)
	if err != nil {
		return fmt.Errorf("GET object: %w", err)
	}
	if gotSize != wantSize {
		return fmt.Errorf("GET size mismatch: remote=%d local=%d", gotSize, wantSize)
	}
	if gotSHA != wantSHA {
		return fmt.Errorf("GET sha256 mismatch: remote=%s local=%s", gotSHA, wantSHA)
	}
	return nil
}
