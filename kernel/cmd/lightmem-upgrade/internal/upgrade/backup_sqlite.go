package upgrade

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite"
)

// SQLiteStats 是从 SQLite 数据库读到的只读统计（用于基线与快照比对）。
type SQLiteStats struct {
	Tables    int    `json:"tables"`
	Memories  int64  `json:"memories"`
	Integrity string `json:"integrity,omitempty"`
}

// SQLiteOps 抽象 SQLite 在线备份/校验（真实实现基于 modernc.org/sqlite；测试可注入 fake）。
type SQLiteOps interface {
	// Inspect 只读读取活库的表数与 memories 行数（不写、不建文件）。
	Inspect(ctx context.Context, path string) (SQLiteStats, error)
	// Backup 在线一致性备份 src → dest（VACUUM INTO；包含 WAL 中的已提交事务）。
	Backup(ctx context.Context, src, dest string) (SQLiteStats, error)
	// Verify 打开快照只读执行 PRAGMA integrity_check 并统计。
	Verify(ctx context.Context, path string) (SQLiteStats, error)
}

// sqliteDSN 构造带 mode 与 busy_timeout 的 file: URI。
func sqliteDSN(path, mode string) string {
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("mode", mode)
	q.Set("_pragma", "busy_timeout(5000)")
	u.RawQuery = q.Encode()
	return u.String()
}

// checkSQLitePath 拒绝 :memory: / 空路径（禁止把内存库当持久数据备份）。
func checkSQLitePath(path string) error {
	p := strings.TrimSpace(path)
	if p == "" {
		return fmt.Errorf("sqlite path is empty")
	}
	low := strings.ToLower(p)
	if low == ":memory:" || strings.HasPrefix(low, "file::memory:") || strings.Contains(low, "mode=memory") {
		return fmt.Errorf("sqlite path %q is in-memory; refusing", path)
	}
	return nil
}

type moderncSQLiteOps struct{}

// NewModerncSQLiteOps 返回基于 modernc.org/sqlite（纯 Go，无 cgo）的真实实现。
func NewModerncSQLiteOps() SQLiteOps { return moderncSQLiteOps{} }

func openSQLite(ctx context.Context, path, mode string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", sqliteDSN(path, mode))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func sqliteStats(ctx context.Context, db *sql.DB, withIntegrity bool) (SQLiteStats, error) {
	var st SQLiteStats
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`).Scan(&st.Tables); err != nil {
		return st, fmt.Errorf("count tables: %w", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM memories`).Scan(&st.Memories); err != nil {
		return st, fmt.Errorf("count memories: %w", err)
	}
	if withIntegrity {
		var res string
		if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&res); err != nil {
			return st, fmt.Errorf("integrity_check: %w", err)
		}
		st.Integrity = strings.TrimSpace(res)
		if st.Integrity != "ok" {
			return st, fmt.Errorf("integrity_check failed: %s", st.Integrity)
		}
	}
	return st, nil
}

func (moderncSQLiteOps) Inspect(ctx context.Context, path string) (SQLiteStats, error) {
	if err := checkSQLitePath(path); err != nil {
		return SQLiteStats{}, err
	}
	if fi, err := os.Stat(path); err != nil || fi.IsDir() {
		return SQLiteStats{}, fmt.Errorf("sqlite database %s missing or not a regular file", path)
	}
	db, err := openSQLite(ctx, path, "ro")
	if err != nil {
		return SQLiteStats{}, fmt.Errorf("open sqlite %s read-only: %w", path, err)
	}
	defer db.Close()
	return sqliteStats(ctx, db, false)
}

func (moderncSQLiteOps) Backup(ctx context.Context, src, dest string) (SQLiteStats, error) {
	if err := checkSQLitePath(src); err != nil {
		return SQLiteStats{}, err
	}
	if err := checkSQLitePath(dest); err != nil {
		return SQLiteStats{}, err
	}
	if _, err := os.Stat(dest); err == nil {
		return SQLiteStats{}, fmt.Errorf("sqlite snapshot destination %s already exists", dest)
	}
	db, err := openSQLite(ctx, src, "ro")
	if err != nil {
		return SQLiteStats{}, fmt.Errorf("open sqlite %s read-only: %w", src, err)
	}
	defer db.Close()
	stmt := fmt.Sprintf("VACUUM INTO '%s'", strings.ReplaceAll(dest, "'", "''"))
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		return SQLiteStats{}, fmt.Errorf("sqlite VACUUM INTO failed: %w", err)
	}
	if err := os.Chmod(dest, 0o600); err != nil {
		return SQLiteStats{}, fmt.Errorf("chmod sqlite snapshot: %w", err)
	}
	vdb, err := openSQLite(ctx, dest, "ro")
	if err != nil {
		return SQLiteStats{}, fmt.Errorf("open sqlite snapshot %s: %w", dest, err)
	}
	defer vdb.Close()
	return sqliteStats(ctx, vdb, true)
}

func (moderncSQLiteOps) Verify(ctx context.Context, path string) (SQLiteStats, error) {
	if err := checkSQLitePath(path); err != nil {
		return SQLiteStats{}, err
	}
	db, err := openSQLite(ctx, path, "ro")
	if err != nil {
		return SQLiteStats{}, fmt.Errorf("open sqlite %s read-only: %w", path, err)
	}
	defer db.Close()
	return sqliteStats(ctx, db, true)
}

// backupSQLite 做 Solo 档 SQLite 在线一致备份 + 临时目录隔离恢复演练。
func (b *RealBackuper) backupSQLite(ctx context.Context, op *Operation, t *Target) ([]BackupEntry, *RestoreDrill, []string, error) {
	if t.SQLite == nil {
		return nil, nil, nil, fmt.Errorf("sqlite backup: target has no sqlite configuration")
	}
	src := t.SQLite.Path
	if err := checkSQLitePath(src); err != nil {
		return nil, nil, nil, fmt.Errorf("sqlite backup: %w", err)
	}
	if fi, err := os.Stat(src); err != nil || fi.IsDir() {
		return nil, nil, nil, fmt.Errorf("sqlite backup: database %s missing or not a regular file", src)
	}
	ops := b.SQLite
	if ops == nil {
		ops = NewModerncSQLiteOps()
	}

	// 1) 基线（只读活库）。
	base, err := ops.Inspect(ctx, src)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("sqlite backup: baseline inspect failed: %w", err)
	}

	// 2) 变更前空间检查（快照需要与活库同量级空间，WAL 可能让实际占用更大）。
	var need uint64
	for _, p := range sqliteSidecars(src) {
		if fi, serr := os.Stat(p); serr == nil && fi.Mode().IsRegular() {
			need += uint64(fi.Size())
		}
	}
	if err := b.checkSpace(op.BackupRoot(), need*2, "sqlite snapshot"); err != nil {
		return nil, nil, nil, fmt.Errorf("sqlite backup: %w", err)
	}

	// 3) VACUUM INTO 在线一致快照（读取事务快照，包含 WAL 已提交内容；不直接拷贝主库文件）。
	rel := "data/lims.sqlite"
	dest, err := op.BackupPath(rel)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return nil, nil, nil, err
	}
	snap, err := ops.Backup(ctx, src, dest)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("sqlite backup: %w", err)
	}
	if snap.Tables != base.Tables || snap.Memories != base.Memories {
		return nil, nil, nil, fmt.Errorf("sqlite backup: snapshot inconsistent with live baseline (tables %d/%d, memories %d/%d)", snap.Tables, base.Tables, snap.Memories, base.Memories)
	}
	sha, size, err := SHA256File(dest)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("sqlite backup: checksum snapshot: %w", err)
	}
	op.Logf("backup: sqlite snapshot %s -> %s (%d bytes, tables=%d memories=%d, integrity=%s)", src, rel, size, snap.Tables, snap.Memories, snap.Integrity)
	entries := []BackupEntry{{
		Name:    "lims.sqlite",
		Path:    rel,
		SHA256:  sha,
		Size:    size,
		Purpose: "sqlite online snapshot (VACUUM INTO, WAL-consistent)",
		Mode:    "0600",
	}}

	// 4) 隔离恢复演练：把快照复制到独立临时目录并只读校验完整性与行数。
	drillDir, err := os.MkdirTemp("", "lm-upg-sqlite-drill-")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("sqlite restore drill: create temp dir: %w", err)
	}
	defer os.RemoveAll(drillDir)
	drillPath := filepath.Join(drillDir, "lims.sqlite")
	if _, _, err := copyFilePreserve(dest, drillPath); err != nil {
		return nil, nil, nil, fmt.Errorf("sqlite restore drill: copy snapshot: %w", err)
	}
	dr, err := ops.Verify(ctx, drillPath)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("sqlite restore drill failed: %w", err)
	}
	if dr.Tables != base.Tables || dr.Memories != base.Memories {
		return nil, nil, nil, fmt.Errorf("sqlite restore drill mismatch (tables %d/%d, memories %d/%d)", dr.Tables, base.Tables, dr.Memories, base.Memories)
	}
	drill := &RestoreDrill{
		Performed: true,
		OK:        true,
		Detail:    fmt.Sprintf("sqlite snapshot restored in isolated temp dir: integrity=ok tables=%d memories=%d", dr.Tables, dr.Memories),
	}
	notes := []string{
		"sqlite: WAL/SHM sidecar files are not copied directly; snapshot comes from VACUUM INTO (transactionally consistent, includes committed WAL content)",
		"sqlite restore drill ran only in an isolated temp directory; live database was opened read-only",
	}
	return entries, drill, notes, nil
}
