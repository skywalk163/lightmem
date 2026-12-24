package upgrade

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testOpID = "op-20261224t010203z-abc123"

func newOpForTest(t *testing.T, root string) *Operation {
	t.Helper()
	id := testOpID
	dir := OperationDir(root, id)
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	bdir := DefaultBackupDir(root)
	if err := EnsurePrivateDir(filepath.Join(bdir, id)); err != nil {
		t.Fatal(err)
	}
	return &Operation{
		ID:        id,
		Root:      root,
		Dir:       dir,
		BackupDir: bdir,
		Manifest:  &Manifest{ManifestVersion: ManifestVersion, OperationID: id, Status: string(StatusInProgress)},
		Redactor:  NewRedactor(),
	}
}

func detectTarget(t *testing.T, f *fixture) *Target {
	t.Helper()
	tgt, err := testDetector().Detect(context.Background(), DetectRequest{Root: f.root})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	return tgt
}

func findEntry(br *BackupResult, rel string) *BackupEntry {
	for i := range br.Entries {
		if br.Entries[i].Path == rel {
			return &br.Entries[i]
		}
	}
	return nil
}

func fileMode(path string) os.FileMode {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Mode().Perm()
}

// initWALSQLite 创建 WAL 模式测试库：基线行已 checkpoint 进主库，
// 随后插入「只在 WAL 里」的行且不 checkpoint（连接保持打开）。
func initWALSQLite(t *testing.T, path string) (db *sql.DB, baseline, total int) {
	t.Helper()
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=wal_autocheckpoint(0)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open wal db: %v", err)
	}
	db.SetMaxOpenConns(1)
	stmts := []string{
		`CREATE TABLE memories (memory_id TEXT PRIMARY KEY, data TEXT NOT NULL)`,
		`INSERT INTO memories (memory_id, data) VALUES ('mem-001', '{"text":"base-1"}')`,
		`INSERT INTO memories (memory_id, data) VALUES ('mem-002', '{"text":"base-2"}')`,
		`PRAGMA wal_checkpoint(TRUNCATE)`,
		`INSERT INTO memories (memory_id, data) VALUES ('mem-wal-only', '{"text":"only-in-wal"}')`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
	if fi, err := os.Stat(path + "-wal"); err != nil || fi.Size() == 0 {
		t.Fatalf("expected non-empty WAL sidecar after insert: %v", err)
	}
	return db, 2, 3
}

func TestRealBackupSoloSQLiteEndToEnd(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "sqlite"})
	dbPath := f.sys("usr/local/lightmem/data/lims.sqlite")
	_ = os.Remove(dbPath)
	for _, s := range []string{dbPath + "-wal", dbPath + "-shm"} {
		_ = os.Remove(s)
	}
	live, baseline, total := initWALSQLite(t, dbPath)
	defer live.Close()
	// 归档目录里的文件，验证 local archive tar 入备份。
	f.write("usr/local/lightmem/data/archive/note.txt", "archive-content\n", 0o644)

	// 证明「只拷贝主库文件」会丢 WAL 数据（本测试的意义所在）。
	rawDir := t.TempDir()
	rawCopy := filepath.Join(rawDir, "raw.sqlite")
	src, err := os.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	dst, err := os.Create(rawCopy)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(dst, src)
	_ = src.Close()
	_ = dst.Close()
	rawDB, err := sql.Open("sqlite", rawCopy)
	if err != nil {
		t.Fatal(err)
	}
	var rawCount int
	if err := rawDB.QueryRow(`SELECT count(*) FROM memories`).Scan(&rawCount); err != nil {
		t.Fatalf("raw copy query: %v", err)
	}
	_ = rawDB.Close()
	if rawCount != baseline {
		t.Fatalf("raw file copy should miss WAL row (got %d want %d)", rawCount, baseline)
	}

	tgt := detectTarget(t, f)
	op := newOpForTest(t, f.root)
	b := NewRealBackuper()
	br, err := b.Backup(context.Background(), op, tgt)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if br.RestoreDrill == nil || !br.RestoreDrill.Performed || !br.RestoreDrill.OK {
		t.Fatalf("restore drill missing/not ok: %+v", br.RestoreDrill)
	}
	for _, rel := range []string{
		"files/kernel.old", "files/profile.yaml", "files/rc.d/lightmem", "files/rc.conf",
		"files/agent-tokens.json", "data/lims.sqlite", "data/archive.tar.gz",
	} {
		if findEntry(br, rel) == nil {
			t.Fatalf("missing backup entry %q; got %+v", rel, br.Entries)
		}
	}
	if findEntry(br, "files/rc.conf.local") != nil {
		t.Fatalf("rc.conf.local does not exist in fixture; must not be recorded")
	}

	// 备份目录与文件权限：0700 私有目录，保留源权限位/0600。
	broot := op.BackupRoot()
	if fileMode(broot) != 0o700 {
		t.Fatalf("backup root mode=%o want 700", fileMode(broot))
	}
	if findEntry(br, "files/kernel.old").Mode != "0755" || fileMode(filepath.Join(broot, "files/kernel.old")) != 0o755 {
		t.Fatalf("kernel.old mode not preserved")
	}
	if findEntry(br, "files/agent-tokens.json").Mode != "0600" || fileMode(filepath.Join(broot, "files/agent-tokens.json")) != 0o600 {
		t.Fatalf("tokens copy mode not preserved")
	}
	if fileMode(filepath.Join(broot, "data/lims.sqlite")) != 0o600 {
		t.Fatalf("sqlite snapshot should be 0600")
	}
	// 源文件权限/内容不变。
	if fileMode(tgt.BinaryPath) != 0o755 || readFileString(t, tgt.BinaryPath) != "old-kernel-binary\n" {
		t.Fatalf("source binary was modified by backup")
	}
	if fileMode(tgt.TokensFile) != 0o600 {
		t.Fatalf("source tokens file permission changed")
	}

	// 快照内容：WAL 已提交数据在快照中，且 integrity_check=ok。
	snapPath := filepath.Join(broot, "data/lims.sqlite")
	ops := NewModerncSQLiteOps()
	st, err := ops.Verify(context.Background(), snapPath)
	if err != nil {
		t.Fatalf("verify snapshot: %v", err)
	}
	if st.Memories != int64(total) || st.Tables != 1 || st.Integrity != "ok" {
		t.Fatalf("snapshot stats=%+v want memories=%d", st, total)
	}
	sdb, err := sql.Open("sqlite", snapPath)
	if err != nil {
		t.Fatal(err)
	}
	var walRow string
	if err := sdb.QueryRow(`SELECT data FROM memories WHERE memory_id='mem-wal-only'`).Scan(&walRow); err != nil {
		t.Fatalf("WAL-only row missing from snapshot: %v", err)
	}
	_ = sdb.Close()
	if !strings.Contains(walRow, "only-in-wal") {
		t.Fatalf("unexpected wal row content %q", walRow)
	}
	if !strings.Contains(br.RestoreDrill.Detail, fmt.Sprintf("memories=%d", total)) {
		t.Fatalf("drill detail=%q", br.RestoreDrill.Detail)
	}

	// 本地归档 tar 内含归档文件。
	gz, err := os.Open(filepath.Join(broot, "data/archive.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(gz)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	foundNote := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar read: %v", err)
		}
		if h.Name == "note.txt" {
			foundNote = true
			buf := make([]byte, h.Size)
			_, _ = io.ReadFull(tr, buf)
			if string(buf) != "archive-content\n" {
				t.Fatalf("archive content=%q", string(buf))
			}
		}
	}
	_ = zr.Close()
	_ = gz.Close()
	if !foundNote {
		t.Fatalf("local archive tar missing note.txt")
	}

	// 清单自检通过；篡改 → 失败。
	m := &Manifest{Backups: br}
	if err := b.VerifyBackup(context.Background(), op, m); err != nil {
		t.Fatalf("VerifyBackup: %v", err)
	}
	// 同大小内容篡改 → checksum mismatch
	content := []byte(readFileString(t, snapPath))
	flipped := append([]byte(nil), content...)
	flipped[len(flipped)/2] ^= 0xff
	if err := os.WriteFile(snapPath, flipped, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.VerifyBackup(context.Background(), op, m); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}
	// 恢复原内容后：追加字节 → size mismatch
	_ = os.WriteFile(snapPath, content, 0o600)
	if err := os.WriteFile(snapPath, append(append([]byte(nil), content...), 'x'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := b.VerifyBackup(context.Background(), op, m); err == nil || !strings.Contains(err.Error(), "size mismatch") {
		t.Fatalf("expected size mismatch, got %v", err)
	}
	_ = os.Remove(snapPath)
	if err := b.VerifyBackup(context.Background(), op, m); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("expected missing entry error, got %v", err)
	}
	_ = os.WriteFile(snapPath, content, 0o600)

	// 无恢复演练记录 / 不安全路径 / 重复路径 → 拒绝。
	bad := *br
	bad.RestoreDrill = nil
	if err := VerifyBackupResult(op, &bad); err == nil || !strings.Contains(err.Error(), "restore drill") {
		t.Fatalf("expected drill error, got %v", err)
	}
	bad = *br
	bad.Entries = append(append([]BackupEntry(nil), br.Entries...), BackupEntry{Name: "x", Path: "../evil", SHA256: strings.Repeat("a", 64), Size: 1})
	if err := VerifyBackupResult(op, &bad); err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("expected unsafe path error, got %v", err)
	}
	bad = *br
	bad.Entries = append(append([]BackupEntry(nil), br.Entries...), br.Entries[0])
	if err := VerifyBackupResult(op, &bad); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate error, got %v", err)
	}
	if err := VerifyBackupResult(op, nil); err == nil {
		t.Fatalf("nil result must fail")
	}
}

// fakeSQLiteOps 用于注入失败场景。
type fakeSQLiteOps struct {
	inspectStats SQLiteStats
	backupStats  SQLiteStats
	verifyStats  SQLiteStats
	inspectErr   error
	backupErr    error
	verifyErr    error
	backupCalls  int
}

func (f *fakeSQLiteOps) Inspect(ctx context.Context, path string) (SQLiteStats, error) {
	return f.inspectStats, f.inspectErr
}
func (f *fakeSQLiteOps) Backup(ctx context.Context, src, dest string) (SQLiteStats, error) {
	f.backupCalls++
	if f.backupErr != nil {
		return SQLiteStats{}, f.backupErr
	}
	if err := os.WriteFile(dest, []byte("fake-sqlite-snapshot"), 0o600); err != nil {
		return SQLiteStats{}, err
	}
	return f.backupStats, nil
}
func (f *fakeSQLiteOps) Verify(ctx context.Context, path string) (SQLiteStats, error) {
	return f.verifyStats, f.verifyErr
}

func TestRealBackupSQLiteFailureModes(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		ops  *fakeSQLiteOps
		fs   StatFSFunc
		want string
	}{
		{"baseline inspect fails", &fakeSQLiteOps{inspectErr: errors.New("boom")}, nil, "baseline inspect failed"},
		{"space low", &fakeSQLiteOps{inspectStats: SQLiteStats{Tables: 1, Memories: 3}}, func(string) (uint64, uint64, error) { return 1 << 30, 1024, nil }, "insufficient disk space"},
		{"statfs error", &fakeSQLiteOps{inspectStats: SQLiteStats{Tables: 1, Memories: 3}}, func(string) (uint64, uint64, error) { return 0, 0, errors.New("statfs nope") }, "disk space check"},
		{"vacuum fails", &fakeSQLiteOps{inspectStats: SQLiteStats{Tables: 1, Memories: 3}, backupErr: errors.New("database is locked")}, nil, "database is locked"},
		{"snapshot rows mismatch", &fakeSQLiteOps{inspectStats: SQLiteStats{Tables: 1, Memories: 3}, backupStats: SQLiteStats{Tables: 1, Memories: 2, Integrity: "ok"}}, nil, "inconsistent with live baseline"},
		{"drill verify fails", &fakeSQLiteOps{inspectStats: SQLiteStats{Tables: 1, Memories: 3}, backupStats: SQLiteStats{Tables: 1, Memories: 3, Integrity: "ok"}, verifyErr: errors.New("corrupt")}, nil, "restore drill failed"},
		{"drill rows mismatch", &fakeSQLiteOps{inspectStats: SQLiteStats{Tables: 1, Memories: 3}, backupStats: SQLiteStats{Tables: 1, Memories: 3, Integrity: "ok"}, verifyStats: SQLiteStats{Tables: 1, Memories: 1}}, nil, "restore drill mismatch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, fixtureOpts{backend: "sqlite"})
			tgt := detectTarget(t, f)
			op := newOpForTest(t, f.root)
			b := &RealBackuper{SQLite: tc.ops, StatFS: tc.fs}
			if tc.fs == nil {
				b.StatFS = defaultStatFS
			}
			_, err := b.Backup(ctx, op, tgt)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v want contains %q", err, tc.want)
			}
		})
	}
}

func TestRealBackupSQLiteRefusesMemoryPath(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "sqlite"})
	tgt := detectTarget(t, f)
	tgt.SQLite = &SQLiteTarget{Path: ":memory:"}
	op := newOpForTest(t, f.root)
	ops := &fakeSQLiteOps{inspectStats: SQLiteStats{Tables: 1, Memories: 1}}
	b := &RealBackuper{SQLite: ops}
	if _, err := b.Backup(context.Background(), op, tgt); err == nil || !strings.Contains(err.Error(), "in-memory") {
		t.Fatalf("expected in-memory refusal, got %v", err)
	}
	if ops.backupCalls != 0 {
		t.Fatalf("backup must not be called for :memory:")
	}
}

func TestRealBackupMissingRequiredFileFails(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "sqlite"})
	tgt := detectTarget(t, f)
	_ = os.Remove(tgt.ProfilePath)
	op := newOpForTest(t, f.root)
	b := NewRealBackuper()
	if _, err := b.Backup(context.Background(), op, tgt); err == nil || !strings.Contains(err.Error(), "profile") {
		t.Fatalf("expected missing profile error, got %v", err)
	}
}

// ---- PostgreSQL fake client ----

type fakePG struct {
	calls       []string
	toolErr     error
	pingErr     error
	dumpErr     error
	restoreErr  error
	dropErr     error
	createErr   error
	queryErr    error
	queryErrOn  string
	tables      string
	memories    string
	sentinel    string
	sampleID    string
	dbSize      string
	scrTables   string
	scrMemories string
	scrSentinel string

	pings        int
	dumps        int
	restores     int
	restoreDB    string
	createCount  int
	dropCount    int
	execStmts    []string
	dumpFilePath string
}

func newFakePG() *fakePG {
	return &fakePG{
		tables: "7", memories: "500", sentinel: "md5-sentinel-1", sampleID: "mem-001", dbSize: "1048576",
		scrTables: "7", scrMemories: "500", scrSentinel: "md5-sentinel-1",
	}
}

func (p *fakePG) isScratch(c PGConn) bool {
	return c.Database != "lims_dsh" && c.Database != "postgres"
}

func (p *fakePG) ToolVersions(ctx context.Context) (string, error) {
	if p.toolErr != nil {
		return "", p.toolErr
	}
	return "psql 18.4; pg_dump 18.4; pg_restore 18.4", nil
}

func (p *fakePG) Ping(ctx context.Context, c PGConn) error {
	p.pings++
	if p.pingErr != nil {
		return p.pingErr
	}
	return nil
}

func (p *fakePG) QueryScalar(ctx context.Context, c PGConn, q string) (string, error) {
	scratch := p.isScratch(c)
	if p.queryErr != nil && (p.queryErrOn == "" || strings.Contains(q, p.queryErrOn)) {
		return "", p.queryErr
	}
	switch {
	case strings.Contains(q, "information_schema.tables"):
		if scratch {
			return p.scrTables, nil
		}
		return p.tables, nil
	case strings.Contains(q, "pg_database_size"):
		return p.dbSize, nil
	case strings.Contains(q, "SELECT count(*) FROM memories WHERE memory_id"):
		if !scratch {
			return "1", nil
		}
		return "1", nil
	case strings.Contains(q, "SELECT memory_id FROM memories ORDER BY memory_id LIMIT 1"):
		return p.sampleID, nil
	case strings.Contains(q, "string_agg"):
		// 回归守卫：哨兵摘要必须查询真实 memories 表的 fact 列，不能引用不存在的 data 列
		// （0.88 真机：ERROR: column "data" does not exist；fakePG 之前放行任意 string_agg 所以漏网）。
		if strings.Contains(q, "data") || !strings.Contains(q, "fact") {
			return "", fmt.Errorf("fakePG: sentinel digest query must use memories.fact (not data): %s", q)
		}
		if scratch {
			return p.scrSentinel, nil
		}
		return p.sentinel, nil
	case strings.Contains(q, "count(*) FROM memories"):
		if scratch {
			return p.scrMemories, nil
		}
		return p.memories, nil
	}
	return "", fmt.Errorf("fakePG: unexpected query %s", q)
}

func (p *fakePG) Exec(ctx context.Context, c PGConn, stmt string) error {
	p.calls = append(p.calls, "exec:"+stmt)
	p.execStmts = append(p.execStmts, stmt)
	switch {
	case strings.HasPrefix(stmt, "CREATE DATABASE"):
		if p.createErr != nil {
			return p.createErr
		}
		p.createCount++
	case strings.HasPrefix(stmt, "DROP DATABASE"):
		if p.dropErr != nil {
			return p.dropErr
		}
		p.dropCount++
	}
	return nil
}

func (p *fakePG) Dump(ctx context.Context, c PGConn, outPath string) error {
	p.calls = append(p.calls, "dump")
	p.dumps++
	p.dumpFilePath = outPath
	if p.dumpErr != nil {
		return p.dumpErr
	}
	return os.WriteFile(outPath, []byte("FAKE-PG-DUMP-DATA"), 0o644)
}

func (p *fakePG) Restore(ctx context.Context, c PGConn, dumpPath string) error {
	p.calls = append(p.calls, "restore:"+c.Database)
	p.restores++
	p.restoreDB = c.Database
	if _, err := os.Stat(dumpPath); err != nil {
		return fmt.Errorf("dump missing: %w", err)
	}
	return p.restoreErr
}

func TestRealBackupPGWithFakeClient(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "pg"})
	tgt := detectTarget(t, f)
	op := newOpForTest(t, f.root)
	fake := newFakePG()
	b := &RealBackuper{PG: fake}
	br, err := b.Backup(context.Background(), op, tgt)
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	scratch := ScratchDBName(testOpID)
	if len(scratch) > 63 {
		t.Fatalf("scratch db name too long: %d", len(scratch))
	}
	e := findEntry(br, "data/pg_dump.fc")
	if e == nil || e.SHA256 == "" || e.Size == 0 {
		t.Fatalf("pg dump entry missing: %+v", br.Entries)
	}
	if fake.dumps != 1 || fake.restores != 1 || fake.restoreDB != scratch {
		t.Fatalf("fake calls: dumps=%d restores=%d restoreDB=%q want %q", fake.dumps, fake.restores, fake.restoreDB, scratch)
	}
	if fake.createCount != 1 || fake.dropCount < 2 {
		t.Fatalf("create=%d drop=%d (want 1 create and preclean+final drop)", fake.createCount, fake.dropCount)
	}
	if br.RestoreDrill == nil || !br.RestoreDrill.Performed || !br.RestoreDrill.OK {
		t.Fatalf("drill=%+v", br.RestoreDrill)
	}
	if !strings.Contains(br.RestoreDrill.Detail, scratch) || !strings.Contains(br.RestoreDrill.Detail, "dropped") {
		t.Fatalf("drill detail=%q", br.RestoreDrill.Detail)
	}
	joinedNotes := strings.Join(br.Notes, "\n")
	for _, want := range []string{"PGPASSFILE", "scratch", "rollback restores program/config only"} {
		if !strings.Contains(joinedNotes, want) {
			t.Fatalf("notes missing %q: %v", want, br.Notes)
		}
	}
	// 口令不进入任何条目/笔记/演练详情。
	blob := fmt.Sprintf("%+v", br)
	for _, secret := range []string{"Pg-App-S3cret!fixture", "Pg-Super-S3cret!fixture"} {
		if strings.Contains(blob, secret) {
			t.Fatalf("backup result leaked secret %q", secret)
		}
	}
	// minio 归档显式阻塞，不产生 archive.tar.gz。
	if findEntry(br, "data/archive.tar.gz") != nil {
		t.Fatalf("minio archive must not produce a tar entry")
	}
	blocked := false
	for _, n := range br.Notes {
		if strings.Contains(n, "BLOCKED") && strings.Contains(n, "minio") {
			blocked = true
		}
	}
	if !blocked {
		t.Fatalf("minio archive must be recorded as BLOCKED: %v", br.Notes)
	}
	m := &Manifest{Backups: br}
	if err := b.VerifyBackup(context.Background(), op, m); err != nil {
		t.Fatalf("VerifyBackup: %v", err)
	}
	// 仅程序/配置恢复的数据边界：Backuper 没有 Restore 数据方法（接口层面即如此）。
	var _ Backuper = b
}

func TestRealBackupPGFailureModes(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name       string
		noSuper    bool
		mutate     func(p *fakePG)
		want       string
		noDump     bool
		noCreate   bool
		expectDrop bool
	}{
		{"missing super secret blocks drill", true, nil, "isolated restore drill blocked", true, true, false},
		{"tools missing", false, func(p *fakePG) { p.toolErr = errors.New("pg_dump not found") }, "postgres client tools", true, true, false},
		{"connect fails", false, func(p *fakePG) { p.pingErr = errors.New("connection refused") }, "cannot connect", true, true, false},
		{"baseline query fails", false, func(p *fakePG) { p.queryErr = errors.New("permission denied"); p.queryErrOn = "memories" }, "baseline", true, true, false},
		{"database size invalid", false, func(p *fakePG) { p.dbSize = "not-a-number" }, "unexpected database size", true, true, false},
		{"dump fails", false, func(p *fakePG) { p.dumpErr = errors.New("permission denied for table") }, "pg_dump failed", false, true, false},
		{"restore fails", false, func(p *fakePG) { p.restoreErr = errors.New("pg_restore: error") }, "pg_restore", false, false, true},
		{"scratch tables mismatch", false, func(p *fakePG) { p.scrTables = "6" }, "mismatch", false, false, true},
		{"scratch rows mismatch", false, func(p *fakePG) { p.scrMemories = "499" }, "mismatch", false, false, true},
		{"sentinel digest mismatch", false, func(p *fakePG) { p.scrSentinel = "different" }, "sentinel content digest mismatch", false, false, true},
		{"drop fails", false, func(p *fakePG) { p.dropErr = errors.New("cannot drop") }, "drop scratch db", false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, fixtureOpts{backend: "pg", noSuperSecret: tc.noSuper})
			tgt := detectTarget(t, f)
			op := newOpForTest(t, f.root)
			fake := newFakePG()
			if tc.mutate != nil {
				tc.mutate(fake)
			}
			b := &RealBackuper{PG: fake}
			_, err := b.Backup(ctx, op, tgt)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v want contains %q", err, tc.want)
			}
			if tc.noDump && fake.dumps != 0 {
				t.Fatalf("dump must not run, got %d", fake.dumps)
			}
			if !tc.noDump && fake.dumps == 0 {
				t.Fatalf("expected dump attempt")
			}
			if tc.noCreate && fake.createCount != 0 {
				t.Fatalf("scratch db must not be created, got %d", fake.createCount)
			}
			if tc.expectDrop && fake.dropCount == 0 {
				t.Fatalf("scratch db must be dropped on failure (dropCount=0)")
			}
		})
	}
}

func TestRealBackupPGStatFSFailure(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "pg"})
	tgt := detectTarget(t, f)
	op := newOpForTest(t, f.root)
	fake := newFakePG()
	b := &RealBackuper{PG: fake, StatFS: func(string) (uint64, uint64, error) { return 1 << 40, 10, nil }}
	_, err := b.Backup(context.Background(), op, tgt)
	if err == nil || !strings.Contains(err.Error(), "insufficient disk space") {
		t.Fatalf("err=%v", err)
	}
	if fake.dumps != 0 {
		t.Fatalf("dump must not run when space is insufficient")
	}
}

func TestRecoverAndArchiveHelpers(t *testing.T) {
	// archiveDirTarGz 空目录可打包、不跟随符号链接（仅记录链接本身）。
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(src, "sub", "a.txt"), []byte("A"), 0o640)
	_ = os.Symlink("/etc/passwd", filepath.Join(src, "link"))
	out := filepath.Join(dir, "out.tar.gz")
	if err := archiveDirTarGz(src, out); err != nil {
		t.Fatalf("archive: %v", err)
	}
	f, _ := os.Open(out)
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	names := map[string]byte{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names[h.Name] = h.Typeflag
	}
	if names["sub/a.txt"] != tar.TypeReg || names["link"] != tar.TypeSymlink {
		t.Fatalf("tar entries=%v", names)
	}
	var buf bytes.Buffer
	_ = buf
}
