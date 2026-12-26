package upgrade

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testDetector() *realDetector {
	return &realDetector{Getenv: func(string) string { return "" }, SkipHTTP: true}
}

func TestDetectFixtureFamilyPG(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "pg"})
	tgt, err := testDetector().Detect(context.Background(), DetectRequest{Root: f.root})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if tgt.InstallPrefix != f.sys("usr/local/lightmem") {
		t.Fatalf("prefix=%q", tgt.InstallPrefix)
	}
	if tgt.ServiceName != "lightmem" || tgt.ServiceUser != "workbuddy" || tgt.Listen != ":18443" || tgt.Embedder != "hash" {
		t.Fatalf("service fields=%+v", tgt)
	}
	if tgt.Backend != "pgvector" {
		t.Fatalf("backend=%q", tgt.Backend)
	}
	if tgt.PG == nil {
		t.Fatalf("pg target missing")
	}
	if tgt.PG.Host != "10.0.10.10" || tgt.PG.Port != 5432 || tgt.PG.User != "postgres" || tgt.PG.Database != "lims_dsh" {
		t.Fatalf("pg=%+v", tgt.PG)
	}
	if tgt.PG.Password != "Pg-App-S3cret!fixture" {
		t.Fatalf("pg password not read into memory from secrets file")
	}
	if tgt.PG.SuperPassword != "Pg-Super-S3cret!fixture" || tgt.PG.SuperUser != "postgres" {
		t.Fatalf("pg super credentials not read")
	}
	if tgt.PG.SecretsFile != f.sys("var/db/lightmem/pg_app.env") || tgt.PG.SuperSecretsFile != f.sys("var/db/lightmem/pg_super.env") {
		t.Fatalf("pg secret paths=%q %q", tgt.PG.SecretsFile, tgt.PG.SuperSecretsFile)
	}
	if tgt.SQLite != nil {
		t.Fatalf("pg target must not have sqlite")
	}
	// T-1327 新语义：minio endpoint/bucket 有效且非离线时不再 BLOCKED，标记 wired+remote。
	if tgt.Archive.Backend != "minio" || !tgt.Archive.Wired || !tgt.Archive.Remote || tgt.Archive.Offline || tgt.Archive.Bucket != "lims-archive" || tgt.Archive.Endpoint != "http://10.0.10.40:9000" {
		t.Fatalf("archive=%+v", tgt.Archive)
	}
	for _, w := range tgt.Warnings {
		if strings.Contains(w, "BLOCKED") && strings.Contains(w, "minio") {
			t.Fatalf("configured minio archive must no longer be BLOCKED: %v", tgt.Warnings)
		}
	}
	if tgt.Running || tgt.PID != 0 {
		t.Fatalf("fixture has no live pidfile: running=%v pid=%d", tgt.Running, tgt.PID)
	}
	if tgt.MCP != nil {
		t.Fatalf("mcp must be nil when not enabled")
	}
	if tgt.Digest.BinarySHA256 == "" || tgt.Digest.ProfileSHA256 == "" || tgt.Digest.RcScriptSHA256 == "" || tgt.Digest.RcConfManagedSHA256 == "" || tgt.Digest.TokensSHA256 == "" {
		t.Fatalf("digest incomplete: %+v", tgt.Digest)
	}
	if tgt.Digest.DataIdentity != "pg:10.0.10.10:5432/lims_dsh" {
		t.Fatalf("data identity=%q", tgt.Digest.DataIdentity)
	}
	if tgt.Digest.BinaryMode != "0755" || tgt.Digest.BinarySize == 0 {
		t.Fatalf("binary digest mode/size: %+v", tgt.Digest)
	}
	// token 原值只进内存用于脱敏；序列化后的 target 不得泄漏口令或 token。
	tokJoined := strings.Join(tgt.TokenValues, ",")
	if !strings.Contains(tokJoined, "t-fixture-token-aaa") || !strings.Contains(tokJoined, "raw-secret-value-bbb") {
		t.Fatalf("token values not captured for redaction: %v", tgt.TokenValues)
	}
	b, _ := json.Marshal(tgt)
	js := string(b)
	for _, secret := range []string{"Pg-App-S3cret!fixture", "Pg-Super-S3cret!fixture", "t-fixture-token-aaa", "raw-secret-value-bbb"} {
		if strings.Contains(js, secret) {
			t.Fatalf("serialized target leaked secret %q", secret)
		}
	}
}

func TestDetectFixtureSoloSQLiteLocalArchive(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "sqlite", hasArchive: true, archiveBackend: "local", archivePath: "./data/archive/"})
	tgt, err := testDetector().Detect(context.Background(), DetectRequest{Root: f.root})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if tgt.SQLite == nil {
		t.Fatalf("sqlite target missing")
	}
	wantDB := f.sys("usr/local/lightmem/data/lims.sqlite")
	if tgt.SQLite.Path != wantDB {
		t.Fatalf("sqlite path=%q want %q", tgt.SQLite.Path, wantDB)
	}
	if tgt.PG != nil {
		t.Fatalf("solo target must not have pg")
	}
	if !tgt.Archive.Wired || tgt.Archive.Backend != "" {
		t.Fatalf("archive=%+v", tgt.Archive)
	}
	wantArch := f.sys("usr/local/lightmem/data/archive")
	if tgt.Archive.Path != wantArch || tgt.SQLite.ArchivePath != wantArch {
		t.Fatalf("archive path=%q sqlite.archive=%q want %q", tgt.Archive.Path, tgt.SQLite.ArchivePath, wantArch)
	}
	if tgt.Digest.DataIdentity != "sqlite:"+wantDB {
		t.Fatalf("data identity=%q", tgt.Digest.DataIdentity)
	}
}

func TestDetectPGPrecedenceEnvOverRCConfOverDefaults(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "pg"})
	// 1) rc.conf 显式覆盖 rc.d 默认
	f.write("etc/rc.conf", strings.Replace(
		readFileString(t, f.sys("etc/rc.conf")),
		`lightmem_pg_host="10.0.10.10"`, `lightmem_pg_host="10.1.1.1"`, 1),
		0o644)
	f.write("etc/rc.conf", strings.Replace(
		readFileString(t, f.sys("etc/rc.conf")),
		`lightmem_pg_port="5432"`, `lightmem_pg_port="6543"`, 1),
		0o644)
	det := testDetector()
	tgt, err := det.Detect(context.Background(), DetectRequest{Root: f.root})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if tgt.PG.Host != "10.1.1.1" || tgt.PG.Port != 6543 {
		t.Fatalf("rc.conf override not applied: %+v", tgt.PG)
	}
	// 2) env LIMS_PG_* 优先于 rc.conf
	env := map[string]string{"LIMS_PG_HOST": "pg.env.local", "LIMS_PG_PORT": "7777", "LIMS_PG_USER": "envuser", "LIMS_PG_DB": "envdb"}
	det.Getenv = func(k string) string { return env[k] }
	tgt, err = det.Detect(context.Background(), DetectRequest{Root: f.root})
	if err != nil {
		t.Fatalf("detect env: %v", err)
	}
	if tgt.PG.Host != "pg.env.local" || tgt.PG.Port != 7777 || tgt.PG.User != "envuser" || tgt.PG.Database != "envdb" {
		t.Fatalf("env override not applied: %+v", tgt.PG)
	}
	if tgt.Digest.DataIdentity != "pg:pg.env.local:7777/envdb" {
		t.Fatalf("data identity must follow effective pg env: %q", tgt.Digest.DataIdentity)
	}
	// 3) rc.conf 未显式设置 → rc.d 默认（镜像脚本默认值）
	f2 := newFixture(t, fixtureOpts{backend: "pg", rcExtras: map[string]string{
		"lightmem_pg_host": "__DELETE__", "lightmem_pg_port": "__DELETE__", "lightmem_pg_user": "__DELETE__", "lightmem_pg_db": "__DELETE__",
	}})
	tgt, err = testDetector().Detect(context.Background(), DetectRequest{Root: f2.root})
	if err != nil {
		t.Fatalf("detect defaults: %v", err)
	}
	if tgt.PG.Host != "10.0.10.10" || tgt.PG.Port != 5432 || tgt.PG.User != "postgres" || tgt.PG.Database != "lims_dsh" {
		t.Fatalf("rc.d defaults not applied: %+v", tgt.PG)
	}
}

func readFileString(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

func TestDetectRCConfLocalOverridesAndAbilities(t *testing.T) {
	f := newFixture(t, fixtureOpts{
		backend:   "sqlite",
		abilities: []string{AbilityLoadoutBudget},
		rcLocal:   map[string]string{"lightmem_listen": ":19999", "lightmem_task_canvas": "yes"},
	})
	tgt, err := testDetector().Detect(context.Background(), DetectRequest{Root: f.root})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if tgt.Listen != ":19999" {
		t.Fatalf("rc.conf.local override not applied: %q", tgt.Listen)
	}
	got := strings.Join(tgt.Abilities, ",")
	if got != "loadout-budget,task-canvas" {
		t.Fatalf("abilities=%q", got)
	}
	// rc.conf.local 的改动必须反映到受控键摘要（T-1264 改受控键时 old digest 依赖它）。
	d2 := ManagedRCConfDigest(map[string]string{"lightmem_listen": ":19999", "lightmem_task_canvas": "yes"})
	if tgt.Digest.RcConfManagedSHA256 == d2 {
		t.Fatalf("digest should be over merged rc.conf values not raw rc.conf.local")
	}
}

func TestDetectMCP(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "sqlite", mcp: true})
	tgt, err := testDetector().Detect(context.Background(), DetectRequest{Root: f.root})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if tgt.MCP == nil || !tgt.MCP.Installed || tgt.MCP.Running {
		t.Fatalf("mcp=%+v", tgt.MCP)
	}
	if tgt.MCP.Listen != ":18444" || tgt.MCP.RestBase != "http://127.0.0.1:18443" || !tgt.MCP.RequireAuth || tgt.MCP.RequireAuthIn != "YES" {
		t.Fatalf("mcp fields=%+v", tgt.MCP)
	}
	if tgt.MCP.BinarySHA256 == "" || tgt.MCP.RcScriptSHA == "" {
		t.Fatalf("mcp digests missing: %+v", tgt.MCP)
	}
	if tgt.Digest.MCPBinarySHA256 == "" || tgt.Digest.MCPScriptSHA256 == "" {
		t.Fatalf("target digest missing mcp hashes: %+v", tgt.Digest)
	}
	// 脚本缺失 → Installed=false + 告警（不阻断内核升级）
	f2 := newFixture(t, fixtureOpts{backend: "sqlite", mcp: true})
	if err := os.Remove(f2.sys("usr/local/etc/rc.d/lightmem_mcp")); err != nil {
		t.Fatal(err)
	}
	tgt2, err := testDetector().Detect(context.Background(), DetectRequest{Root: f2.root})
	if err != nil {
		t.Fatalf("detect mcp missing script: %v", err)
	}
	if tgt2.MCP == nil || tgt2.MCP.Installed {
		t.Fatalf("mcp should be not installed: %+v", tgt2.MCP)
	}
	warned := false
	for _, w := range tgt2.Warnings {
		if strings.Contains(w, "lightmem_mcp_enable") {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("missing mcp script should warn: %v", tgt2.Warnings)
	}
}

func TestDetectHealthzVersionWhenPidAlive(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().(*net.TCPAddr)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","version":"e51dda81"}`))
	}))
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	defer srv.Close()

	f := newFixture(t, fixtureOpts{
		backend:  "sqlite",
		pidAlive: true,
		rcExtras: map[string]string{"lightmem_listen": ":" + itoa(addr.Port)},
	})
	det := &realDetector{Getenv: func(string) string { return "" }, HTTPClient: &http.Client{}}
	tgt, err := det.Detect(context.Background(), DetectRequest{Root: f.root})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if !tgt.Running || tgt.PID != os.Getpid() {
		t.Fatalf("expected running with test pid: running=%v pid=%d", tgt.Running, tgt.PID)
	}
	if tgt.Digest.Version != "e51dda81" {
		t.Fatalf("healthz version=%q warnings=%v", tgt.Digest.Version, tgt.Warnings)
	}
}

func TestDetectHealthzNonLightmemIsNotRunningVersion(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().(*net.TCPAddr)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"hello":"world"}`))
	}))
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	defer srv.Close()
	f := newFixture(t, fixtureOpts{backend: "sqlite", pidAlive: true, rcExtras: map[string]string{"lightmem_listen": ":" + itoa(addr.Port)}})
	det := &realDetector{Getenv: func(string) string { return "" }, HTTPClient: &http.Client{}}
	tgt, err := det.Detect(context.Background(), DetectRequest{Root: f.root})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if tgt.Digest.Version != "" {
		t.Fatalf("foreign service must not provide version: %q", tgt.Digest.Version)
	}
}

func TestDetectRejectsBadLayouts(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, f *fixture)
		opts   fixtureOpts
		want   string
	}{
		{"missing rc.conf", func(t *testing.T, f *fixture) { _ = os.Remove(f.sys("etc/rc.conf")) }, fixtureOpts{}, "rc.conf"},
		{"disabled service", func(t *testing.T, f *fixture) {
			f.write("etc/rc.conf", strings.Replace(readFileString(t, f.sys("etc/rc.conf")), `lightmem_enable="YES"`, `lightmem_enable="NO"`, 1), 0o644)
		}, fixtureOpts{}, "lightmem_enable"},
		{"missing chdir", func(t *testing.T, f *fixture) { _ = os.RemoveAll(f.sys("usr/local/lightmem")) }, fixtureOpts{}, "install prefix"},
		{"missing binary", func(t *testing.T, f *fixture) { _ = os.Remove(f.sys("usr/local/lightmem/lightmem-kernel")) }, fixtureOpts{}, "kernel binary"},
		{"missing profile", func(t *testing.T, f *fixture) {
			_ = os.Remove(f.sys("usr/local/lightmem/profiles/lims-family.profile.yaml"))
		}, fixtureOpts{}, "profile"},
		{"missing rc.d script", func(t *testing.T, f *fixture) { _ = os.Remove(f.sys("usr/local/etc/rc.d/lightmem")) }, fixtureOpts{}, "rc.d script"},
		{"bad yaml profile", func(t *testing.T, f *fixture) {
			f.write("usr/local/lightmem/profiles/lims-family.profile.yaml", "storage_backend: [oops\n", 0o644)
		}, fixtureOpts{}, "parse profile"},
		{"unsupported backend", func(t *testing.T, f *fixture) {
			f.write("usr/local/lightmem/profiles/lims-family.profile.yaml", "storage_backend: duckdb\n", 0o644)
		}, fixtureOpts{}, "unsupported storage_backend"},
		{"sqlite memory refused", func(t *testing.T, f *fixture) {
			f.write("usr/local/lightmem/profiles/lims-family.profile.yaml", "storage_backend: sqlite\nstorage:\n  sqlite:\n    path: \":memory:\"\n", 0o644)
		}, fixtureOpts{}, "in-memory"},
		{"sqlite missing db", func(t *testing.T, f *fixture) { _ = os.Remove(f.sys("usr/local/lightmem/data/lims.sqlite")) }, fixtureOpts{}, "sqlite database"},
		{"remote archive with local path ambiguous", func(t *testing.T, f *fixture) {
			f.write("usr/local/lightmem/profiles/lims-family.profile.yaml", "storage_backend: sqlite\nstorage:\n  sqlite:\n    path: ./data/lims.sqlite\n  archive:\n    backend: minio\n    path: ./data/archive/\n", 0o644)
		}, fixtureOpts{}, "ambiguous"},
		{"bad tokens json", func(t *testing.T, f *fixture) {
			f.write("usr/local/lightmem/agent-tokens.json", "{not-json", 0o600)
		}, fixtureOpts{}, "tokens file"},
		{"missing pg secrets", func(t *testing.T, f *fixture) {
			_ = os.Remove(f.sys("var/db/lightmem/pg_app.env"))
		}, fixtureOpts{backend: "pg"}, "pg secrets"},
		{"empty pg secrets", func(t *testing.T, f *fixture) {
			f.write("var/db/lightmem/pg_app.env", "# empty\n", 0o600)
		}, fixtureOpts{backend: "pg"}, "LIMS_PG_PASSWORD"},
		{"relative binary path refused", func(t *testing.T, f *fixture) {
			f.write("etc/rc.conf", readFileString(t, f.sys("etc/rc.conf"))+`lightmem_binary="relative/kernel"`+"\n", 0o644)
		}, fixtureOpts{}, "absolute"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			if opts.backend == "" {
				opts.backend = "sqlite"
			}
			f := newFixture(t, opts)
			tc.mutate(t, f)
			_, err := testDetector().Detect(context.Background(), DetectRequest{Root: f.root})
			if err == nil {
				t.Fatalf("expected fail-closed error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestDetectMissingSuperSecretIsWarningNotFatal(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "pg", noSuperSecret: true})
	tgt, err := testDetector().Detect(context.Background(), DetectRequest{Root: f.root})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if tgt.PG.SuperPassword != "" {
		t.Fatalf("super password should be empty")
	}
	found := false
	for _, w := range tgt.Warnings {
		if strings.Contains(w, "restore drill will be blocked") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing super secret must warn: %v", tgt.Warnings)
	}
}

func TestDetectProfileOverride(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "sqlite"})
	alt := f.write("usr/local/lightmem/profiles/alt-family.profile.yaml", fixtureFamilyProfile, 0o644)
	tgt, err := testDetector().Detect(context.Background(), DetectRequest{Root: f.root, ProfileOverride: "/usr/local/lightmem/profiles/alt-family.profile.yaml"})
	if err != nil {
		t.Fatalf("detect with override: %v", err)
	}
	if tgt.ProfilePath != alt {
		t.Fatalf("profile override path=%q want %q", tgt.ProfilePath, alt)
	}
	if tgt.Backend != "pgvector" || tgt.PG == nil {
		t.Fatalf("override profile not applied: backend=%q", tgt.Backend)
	}
}

func TestDetectIsReadOnly(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "pg"})
	if _, err := testDetector().Detect(context.Background(), DetectRequest{Root: f.root}); err != nil {
		t.Fatalf("detect: %v", err)
	}
	for _, p := range []string{f.sys("var/upgrade"), f.sys("var/backups")} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("detect created %s", p)
		}
	}
}

func TestManagedRCConfDigestScopedToManagedKeys(t *testing.T) {
	base := map[string]string{"lightmem_listen": ":18443", "unrelated_key": "a"}
	d1 := ManagedRCConfDigest(base)
	changed := map[string]string{"lightmem_listen": ":18443", "unrelated_key": "b", "another": "x"}
	if ManagedRCConfDigest(changed) != d1 {
		t.Fatalf("digest must ignore non-managed keys")
	}
	changed["lightmem_listen"] = ":18444"
	if ManagedRCConfDigest(changed) == d1 {
		t.Fatalf("digest must change when managed key changes")
	}
	if !IsManagedRCConfKey("lightmem_task_canvas") || IsManagedRCConfKey("path") {
		t.Fatalf("managed key whitelist mismatch")
	}
}

func TestRCConfParsing(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "rc.conf")
	content := `# comment
lightmem_enable="YES"
lightmem_user='workbuddy'
lightmem_listen=:18443
lightmem_log="/var/log/x.log" # trailing comment
unrelated="value"
`
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	rc, err := ParseRCConf(p)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if rc["lightmem_enable"] != "YES" || rc["lightmem_user"] != "workbuddy" || rc["lightmem_listen"] != ":18443" || rc["lightmem_log"] != "/var/log/x.log" || rc["unrelated"] != "value" {
		t.Fatalf("parsed=%v", rc)
	}
	if err := os.WriteFile(p, []byte("lightmem_enable=\"unterminated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseRCConf(p); err == nil {
		t.Fatalf("unterminated quote must fail")
	}
}

func TestReadSecretEnvFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "s.env")
	if err := os.WriteFile(p, []byte("export PGPASSWORD='it\\'s'\nLIGHTMEM_PG_PASSWORD=\"second\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 单引号里含转义引号不算合法闭合场景：这里只验证顺序取键与普通引号。
	if err := os.WriteFile(p, []byte("# c\nexport PGPASSWORD='first'\nLIGHTMEM_PG_PASSWORD=\"second\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	v, err := ReadSecretEnvFile(p, "LIGHTMEM_PG_PASSWORD", "PGPASSWORD")
	if err != nil || v != "second" {
		t.Fatalf("v=%q err=%v", v, err)
	}
	v, err = ReadSecretEnvFile(p, "PGPASSWORD")
	if err != nil || v != "first" {
		t.Fatalf("v=%q err=%v", v, err)
	}
	if _, err := ReadSecretEnvFile(filepath.Join(dir, "missing.env"), "PGPASSWORD"); !os.IsNotExist(err) {
		t.Fatalf("missing file should return IsNotExist, got %v", err)
	}
}

// ---- T-1327: minio 归档检测语义（离线/配置缺失仍 BLOCKED；未知后端仍 BLOCKED） ----

func warningsContain(t *testing.T, warns []string, wants ...string) bool {
	t.Helper()
	for _, w := range warns {
		ok := true
		for _, want := range wants {
			if !strings.Contains(w, want) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func TestDetectMinioArchiveOfflineKeepsBlocked(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "pg"})
	d := testDetector()
	d.Getenv = func(k string) string {
		if k == "LIMS_ARCHIVE_OFFLINE" {
			return "1"
		}
		return ""
	}
	tgt, err := d.Detect(context.Background(), DetectRequest{Root: f.root})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if tgt.Archive.Backend != "minio" || tgt.Archive.Wired || tgt.Archive.Remote || !tgt.Archive.Offline {
		t.Fatalf("offline minio archive must stay unwired/blocked: %+v", tgt.Archive)
	}
	if !warningsContain(t, tgt.Warnings, "BLOCKED", "minio", "LIMS_ARCHIVE_OFFLINE") {
		t.Fatalf("offline minio archive must warn BLOCKED: %v", tgt.Warnings)
	}
}

func TestDetectMinioArchiveMisconfiguredKeepsBlocked(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "sqlite", hasArchive: true, archiveBackend: "minio"})
	f.write("usr/local/lightmem/profiles/lims-family.profile.yaml", `profile: solo
storage_backend: sqlite
storage:
  sqlite:
    path: ./data/lims.sqlite
  archive:
    backend: minio
    endpoint: ""
    bucket: ""
auth:
  agent_tokens: {}
`, 0o644)
	tgt, err := testDetector().Detect(context.Background(), DetectRequest{Root: f.root})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if tgt.Archive.Wired || tgt.Archive.Remote || tgt.Archive.Offline {
		t.Fatalf("misconfigured minio archive must not be wired: %+v", tgt.Archive)
	}
	if !warningsContain(t, tgt.Warnings, "BLOCKED", "minio", "misconfigured") {
		t.Fatalf("misconfigured minio archive must warn BLOCKED: %v", tgt.Warnings)
	}
}

func TestDetectUnknownArchiveBackendStillBlocked(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "sqlite", hasArchive: true, archiveBackend: "s3"})
	tgt, err := testDetector().Detect(context.Background(), DetectRequest{Root: f.root})
	if err != nil {
		t.Fatalf("detect: %v", err)
	}
	if tgt.Archive.Backend != "s3" || tgt.Archive.Wired || tgt.Archive.Remote || tgt.Archive.Offline {
		t.Fatalf("unknown backend must stay unwired: %+v", tgt.Archive)
	}
	if !warningsContain(t, tgt.Warnings, "BLOCKED", "s3", "not supported") {
		t.Fatalf("unknown backend must warn BLOCKED: %v", tgt.Warnings)
	}
}

func TestValidateMinioArchiveConfig(t *testing.T) {
	cases := []struct {
		endpoint, bucket string
		ok               bool
	}{
		{"http://10.0.10.40:9000", "lims-archive", true},
		{"https://minio.example.com", "b", true},
		{"", "lims-archive", false},
		{"http://10.0.10.40:9000", "", false},
		{"ftp://10.0.10.40:9000", "lims-archive", false},
		{"minio:9000", "lims-archive", false},
		{"http://10.0.10.40:9000/?x=1", "lims-archive", false},
		{"http://10.0.10.40:9000", "lims/archive", false},
	}
	for _, tc := range cases {
		got := validateMinioArchiveConfig(tc.endpoint, tc.bucket)
		if tc.ok && got != "" {
			t.Fatalf("config (%q,%q) should be valid, got %q", tc.endpoint, tc.bucket, got)
		}
		if !tc.ok && got == "" {
			t.Fatalf("config (%q,%q) should be invalid", tc.endpoint, tc.bucket)
		}
	}
}
