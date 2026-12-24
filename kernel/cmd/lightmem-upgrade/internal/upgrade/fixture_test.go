package upgrade

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

// fixtureOpts 控制测试部署 fixture 的形态（全部在 t.TempDir() 的 root 下，模拟系统绝对路径）。
type fixtureOpts struct {
	// backend: "sqlite"（默认）或 "pg"（pgvector family）。
	backend string
	// archiveBackend / archivePath 覆盖 profile 的 storage.archive。
	archiveBackend string
	archivePath    string
	hasArchive     bool
	// mcp 启用 lightmem_mcp 并落盘脚本/二进制。
	mcp bool
	// abilities 写入 rc.conf 的能力开关（task-canvas / loadout-budget）。
	abilities []string
	// rcExtras 追加/覆盖 rc.conf 行（key → value）。
	rcExtras map[string]string
	// rcLocal 写入 etc/rc.conf.local 的覆盖。
	rcLocal map[string]string
	// pidAlive 把 pidfile 写成当前测试进程 pid。
	pidAlive bool
	// noSuperSecret 不创建 pg_super.env。
	noSuperSecret bool
	// tokensJSON 覆盖 agent-tokens.json 内容。
	tokensJSON string
}

type fixture struct {
	t    *testing.T
	root string
	opts fixtureOpts
}

// sys 把系统视角绝对路径映射为测试机上的真实路径。
func (f *fixture) sys(p string) string { return filepath.Join(f.root, filepath.FromSlash(p)) }

func (f *fixture) write(rel string, data string, mode os.FileMode) string {
	f.t.Helper()
	p := f.sys(rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(data), mode); err != nil {
		f.t.Fatalf("write %s: %v", p, err)
	}
	if err := os.Chmod(p, mode); err != nil {
		f.t.Fatalf("chmod %s: %v", p, err)
	}
	return p
}

const fixtureTokens = `{
  "t-fixture-token-aaa": {"agent_id":"agent-a","user_id":"u1","tenant_id":"dshteam"},
  "t-fixture-token-bbb": "raw-secret-value-bbb"
}
`

const fixtureFamilyProfile = `profile: family
storage_backend: pgvector
storage:
  pg:
    host: 10.0.10.10
    port: 5432
    user: postgres
    database: lims
  archive:
    backend: minio
    endpoint: http://10.0.10.40:9000
    bucket: lims-archive
auth:
  agent_tokens: {}
`

const fixtureSoloProfile = `profile: solo
storage_backend: sqlite
storage:
  sqlite:
    path: ./data/lims.sqlite
    wal: true
  archive:
    path: ./data/archive/
auth:
  agent_tokens: {}
`

// newFixture 在临时 root 下创建一整套与 0.88 真实部署同形的文件布局。
func newFixture(t *testing.T, opts fixtureOpts) *fixture {
	t.Helper()
	if opts.backend == "" {
		opts.backend = "sqlite"
	}
	root := t.TempDir()
	f := &fixture{t: t, root: root, opts: opts}

	rc := map[string]string{
		"lightmem_enable":           "YES",
		"lightmem_chdir":            "/usr/local/lightmem",
		"lightmem_user":             "workbuddy",
		"lightmem_listen":           ":18443",
		"lightmem_pg_host":          "10.0.10.10",
		"lightmem_pg_port":          "5432",
		"lightmem_pg_user":          "postgres",
		"lightmem_pg_db":            "lims_dsh",
		"lightmem_pg_secrets":       "/var/db/lightmem/pg_app.env",
		"lightmem_pg_super_secrets": "/var/db/lightmem/pg_super.env",
		"lightmem_log":              "/var/log/lightmem.log",
		"lightmem_pidfile":          "/var/run/lightmem/lightmem.pid",
		"lightmem_tokens_file":      "/usr/local/lightmem/agent-tokens.json",
	}
	for _, a := range opts.abilities {
		switch a {
		case AbilityTaskCanvas:
			rc["lightmem_task_canvas"] = "YES"
		case AbilityLoadoutBudget:
			rc["lightmem_loadout_budget"] = "YES"
		}
	}
	if opts.mcp {
		rc["lightmem_mcp_enable"] = "YES"
		rc["lightmem_mcp_chdir"] = "/usr/local/lightmem"
		rc["lightmem_mcp_user"] = "workbuddy"
		rc["lightmem_mcp_listen"] = ":18444"
		rc["lightmem_mcp_rest_base"] = "http://127.0.0.1:18443"
		rc["lightmem_mcp_tokens_file"] = "/usr/local/lightmem/agent-tokens.json"
		rc["lightmem_mcp_require_auth"] = "YES"
		rc["lightmem_mcp_log"] = "/var/log/lightmem-mcp.log"
		rc["lightmem_mcp_pidfile"] = "/var/run/lightmem/lightmem-mcp.pid"
	}
	for k, v := range opts.rcExtras {
		if v == "__DELETE__" {
			delete(rc, k)
			continue
		}
		rc[k] = v
	}
	var rcText string
	for k, v := range rc {
		rcText += k + `="` + v + `"` + "\n"
	}
	f.write("etc/rc.conf", "# fixture rc.conf\n"+rcText, 0o644)
	if len(opts.rcLocal) > 0 {
		var lt string
		for k, v := range opts.rcLocal {
			lt += k + `="` + v + `"` + "\n"
		}
		f.write("etc/rc.conf.local", lt, 0o644)
	}

	// 安装前缀与二进制。
	f.write("usr/local/lightmem/lightmem-kernel", "old-kernel-binary\n", 0o755)
	if opts.backend == "pg" {
		f.write("usr/local/lightmem/profiles/lims-family.profile.yaml", fixtureFamilyProfile, 0o644)
		if opts.hasArchive && opts.archiveBackend == "local" {
			// 覆盖 archive 段为本地路径。
			f.write("usr/local/lightmem/profiles/lims-family.profile.yaml", `profile: family
storage_backend: pgvector
storage:
  pg:
    host: 10.0.10.10
    port: 5432
    user: postgres
    database: lims
  archive:
    path: `+opts.archivePath+`
auth:
  agent_tokens: {}
`, 0o644)
		}
	} else {
		prof := fixtureSoloProfile
		if opts.hasArchive {
			if opts.archiveBackend == "" || opts.archiveBackend == "local" {
				prof = `profile: solo
storage_backend: sqlite
storage:
  sqlite:
    path: ./data/lims.sqlite
  archive:
    path: "` + opts.archivePath + `"
auth:
  agent_tokens: {}
`
			} else {
				prof = `profile: solo
storage_backend: sqlite
storage:
  sqlite:
    path: ./data/lims.sqlite
  archive:
    backend: ` + opts.archiveBackend + `
    endpoint: http://10.0.10.40:9000
    bucket: lims-archive
auth:
  agent_tokens: {}
`
			}
		}
		f.write("usr/local/lightmem/profiles/lims-family.profile.yaml", prof, 0o644)
		dbPath := f.sys("usr/local/lightmem/data/lims.sqlite")
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if !fileExists(dbPath) {
			initSQLiteFixture(t, dbPath)
		}
		if err := os.MkdirAll(f.sys("usr/local/lightmem/data/archive"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// rc.d 脚本。
	f.write("usr/local/etc/rc.d/lightmem", "#!/bin/sh\n# fixture rc.d lightmem\n", 0o755)
	if opts.mcp {
		f.write("usr/local/lightmem/lightmem-mcp", "old-mcp-binary\n", 0o755)
		f.write("usr/local/etc/rc.d/lightmem_mcp", "#!/bin/sh\n# fixture rc.d lightmem_mcp\n", 0o755)
	}

	// secrets 文件（仅 fixture 假口令）。
	f.write("var/db/lightmem/pg_app.env", "LIMS_PG_PASSWORD=\"Pg-App-S3cret!fixture\"\n", 0o600)
	if !opts.noSuperSecret {
		f.write("var/db/lightmem/pg_super.env", "PGPASSWORD=\"Pg-Super-S3cret!fixture\"\nLIGHTMEM_PG_PASSWORD=\"Pg-Super-S3cret!fixture\"\n", 0o600)
	}

	// tokens 文件。
	tok := fixtureTokens
	if opts.tokensJSON != "" {
		tok = opts.tokensJSON
	}
	f.write("usr/local/lightmem/agent-tokens.json", tok, 0o600)

	// pidfile（可选存活）。
	pidPath := f.sys("var/run/lightmem/lightmem.pid")
	if err := os.MkdirAll(filepath.Dir(pidPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if opts.pidAlive {
		f.write("var/run/lightmem/lightmem.pid", itoa(os.Getpid())+"\n", 0o644)
	}
	return f
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// initSQLiteFixture 创建一个真实的 SQLite 测试库（memories 表 + 几行数据）。
func initSQLiteFixture(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open sqlite fixture: %v", err)
	}
	defer db.Close()
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS memories (memory_id TEXT PRIMARY KEY, data TEXT NOT NULL)`,
		`INSERT OR REPLACE INTO memories (memory_id, data) VALUES ('mem-001', '{"text":"alpha"}')`,
		`INSERT OR REPLACE INTO memories (memory_id, data) VALUES ('mem-002', '{"text":"beta"}')`,
		`INSERT OR REPLACE INTO memories (memory_id, data) VALUES ('mem-003', '{"text":"gamma"}')`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("sqlite fixture exec %q: %v", s, err)
		}
	}
}
