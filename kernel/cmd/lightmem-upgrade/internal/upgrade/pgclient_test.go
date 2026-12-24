package upgrade

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeScript(t *testing.T, dir, name, body string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

const fakePGScripts = `
name="$(basename "$0")"
echo "ARGS[$name]: $*" >> "$TEST_PG_LOG"
if [ "$1" = "--version" ]; then
  echo "$name (PostgreSQL) 18.4"
  exit 0
fi
if [ -n "$PGPASSWORD" ]; then
  echo "PGPASSWORD_ENV_SET=yes" >> "$TEST_PG_LOG"
else
  echo "PGPASSWORD_ENV_SET=no" >> "$TEST_PG_LOG"
fi
if [ -f "$PGPASSFILE" ]; then
  echo "PGPASSFILE_EXISTS=yes" >> "$TEST_PG_LOG"
  echo "PGPASSFILE_MODE=$(stat -f %Lp "$PGPASSFILE" 2>/dev/null || stat -c %a "$PGPASSFILE")" >> "$TEST_PG_LOG"
  printf 'PGPASSFILE_CONTENT=%s\n' "$(cat "$PGPASSFILE")" >> "$TEST_PG_LOG"
  echo "PGPASSFILE_PATH=$PGPASSFILE" >> "$TEST_PG_LOG"
else
  echo "PGPASSFILE_EXISTS=no" >> "$TEST_PG_LOG"
fi
case "$*" in
  *FAILME*)
    printf 'psql: error: authentication failed with %s\n' "$(cat "$PGPASSFILE" 2>/dev/null)" >&2
    exit 1
    ;;
esac
case "$name" in
  psql)
    case "$*" in
      *"SELECT 1"*) echo 1 ;;
      *"SELECT count"*) echo 42 ;;
      *) echo "ok" ;;
    esac
    ;;
  pg_dump)
    out=""
    prev=""
    for a in "$@"; do
      if [ "$prev" = "-f" ]; then out="$a"; fi
      prev="$a"
    done
    if [ -z "$out" ]; then echo "pg_dump: no -f output" >&2; exit 2; fi
    printf 'FAKE-DUMP-BYTES' > "$out"
    ;;
  pg_restore)
    last=""
    for a in "$@"; do last="$a"; done
    if [ ! -f "$last" ]; then echo "pg_restore: dump $last missing" >&2; exit 2; fi
    ;;
esac
`

func TestExecPGClientUsesPassfileAndNeverLeaksPassword(t *testing.T) {
	binDir := t.TempDir()
	for _, exe := range []string{"psql", "pg_dump", "pg_restore"} {
		writeScript(t, binDir, exe, fakePGScripts)
	}
	logPath := filepath.Join(t.TempDir(), "pg.log")
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	t.Setenv("TEST_PG_LOG", logPath)
	t.Setenv("PGPASSWORD", "") // 确保调用方环境里的 PGPASSWORD 不会泄漏给工具
	t.Setenv("PGPASSFILE", "")

	const pass = `Pg-App:S3cret\with:colon!fixture`
	c := PGConn{Host: "db.example", Port: 5544, User: "lightmem_app", Database: "lims_dsh", Password: pass}
	cli := &execPGClient{Timeout: 30 * time.Second}
	ctx := context.Background()

	if v, err := cli.QueryScalar(ctx, c, "SELECT 1"); err != nil || v != "1" {
		t.Fatalf("QueryScalar: v=%q err=%v", v, err)
	}
	if err := cli.Ping(ctx, c); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	dumpPath := filepath.Join(t.TempDir(), "dump.fc")
	if err := cli.Dump(ctx, c, dumpPath); err != nil {
		t.Fatalf("Dump: %v", err)
	}
	if readFileString(t, dumpPath) != "FAKE-DUMP-BYTES" {
		t.Fatalf("dump content unexpected")
	}
	if err := cli.Restore(ctx, c, dumpPath); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if err := cli.Exec(ctx, c, "DROP DATABASE IF EXISTS x"); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	vers, err := cli.ToolVersions(ctx)
	if err != nil || !strings.Contains(vers, "pg_dump (PostgreSQL) 18.4") || !strings.Contains(vers, "pg_restore") {
		t.Fatalf("ToolVersions: %q err=%v", vers, err)
	}

	log := readFileString(t, logPath)
	// 口令绝不出现在 argv / 环境（PGPASSWORD）里；只在工具自己读取的 0600 PGPASSFILE 内容中。
	for _, line := range strings.Split(log, "\n") {
		if strings.HasPrefix(line, "ARGS[") && strings.Contains(line, "S3cret") {
			t.Fatalf("password leaked into pg tool argv: %s", line)
		}
		if strings.HasPrefix(line, "ARGS[") && strings.Contains(line, "with:colon") {
			t.Fatalf("password leaked into pg tool argv: %s", line)
		}
	}
	if strings.Contains(log, "PGPASSWORD_ENV_SET=yes") {
		t.Fatalf("PGPASSWORD env must be unset for tool invocations:\n%s", log)
	}
	if !strings.Contains(log, "ARGS[psql]: -h db.example -p 5544 -U lightmem_app -d lims_dsh") {
		t.Fatalf("psql args unexpected:\n%s", log)
	}
	if !strings.Contains(log, "ARGS[pg_dump]: -h db.example -p 5544 -U lightmem_app -d lims_dsh --no-password -Fc -f "+dumpPath) {
		t.Fatalf("pg_dump args unexpected:\n%s", log)
	}
	if !strings.Contains(log, "ARGS[pg_restore]: -h db.example -p 5544 -U lightmem_app -d lims_dsh --no-password --no-owner --no-privileges --exit-on-error "+dumpPath) {
		t.Fatalf("pg_restore args unexpected:\n%s", log)
	}
	// PGPASSFILE: 0600，内容 host:port:db:user:password（冒号/反斜杠按 libpq 规则转义）。
	if strings.Contains(log, "PGPASSFILE_EXISTS=no") {
		t.Fatalf("PGPASSFILE missing:\n%s", log)
	}
	if !strings.Contains(log, "PGPASSFILE_MODE=600") {
		t.Fatalf("PGPASSFILE must be 0600:\n%s", log)
	}
	wantLine := `db.example:5544:lims_dsh:lightmem_app:Pg-App\:S3cret\\with\:colon!fixture`
	if !strings.Contains(log, "PGPASSFILE_CONTENT="+wantLine) {
		t.Fatalf("PGPASSFILE content mismatch; want %q in:\n%s", wantLine, log)
	}
	// 临时 PGPASSFILE 必须已清理（取最后一次记录路径）。
	idx := strings.LastIndex(log, "PGPASSFILE_PATH=")
	if idx < 0 {
		t.Fatalf("no passfile path logged")
	}
	line := strings.SplitN(log[idx:], "\n", 2)[0]
	pf := strings.TrimPrefix(line, "PGPASSFILE_PATH=")
	if _, err := os.Stat(pf); !os.IsNotExist(err) {
		t.Fatalf("temporary PGPASSFILE %q not cleaned up", pf)
	}

	// 失败路径：stderr 里的口令回显必须被兜底脱敏，且口令不进 error。
	_, err = cli.QueryScalar(ctx, c, "SELECT FAILME")
	if err == nil {
		t.Fatalf("expected failure")
	}
	if strings.Contains(err.Error(), "S3cret") {
		t.Fatalf("error leaked password: %v", err)
	}
	if !strings.Contains(err.Error(), "***") {
		t.Fatalf("error should redact password with ***: %v", err)
	}
}

func TestExecPGClientMissingTools(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	cli := &execPGClient{Timeout: 10 * time.Second}
	if _, err := cli.ToolVersions(context.Background()); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("expected missing tool error, got %v", err)
	}
}

func TestPGConnHelpers(t *testing.T) {
	if _, err := PGConnFromTarget(&Target{}); err == nil {
		t.Fatalf("target without pg must fail")
	}
	tgt := &Target{PG: &PGTarget{Host: "h", Port: 5432, User: "u", Database: "d"}}
	if _, err := PGConnFromTarget(tgt); err == nil {
		t.Fatalf("empty password must fail")
	}
	tgt.PG.Password = "pw"
	c, err := PGConnFromTarget(tgt)
	if err != nil || c.String() != "u@h:5432/d" || strings.Contains(c.String(), "pw") {
		t.Fatalf("conn=%v err=%v", c, err)
	}
	if _, err := PGAdminConnFromTarget(tgt); err == nil || !strings.Contains(err.Error(), "isolated restore drill blocked") {
		t.Fatalf("missing super password must explain drill block: %v", err)
	}
	tgt.PG.SuperPassword = "spw"
	admin, err := PGAdminConnFromTarget(tgt)
	if err != nil || admin.User != "postgres" || admin.Database != "postgres" || admin.Password != "spw" {
		t.Fatalf("admin=%+v err=%v", admin, err)
	}
}

func TestScratchDBNameAndSQLHelpers(t *testing.T) {
	name := ScratchDBName("op-20261224T010203Z-AbC123")
	for _, r := range name {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_') {
			t.Fatalf("scratch db name has unsafe char %q: %q", r, name)
		}
	}
	if len(name) > 63 || !strings.HasPrefix(name, "lm_upg_scratch_op_") {
		t.Fatalf("scratch db name=%q", name)
	}
	if got := sqlQuoteLiteral("mem'1"); got != "'mem''1'" {
		t.Fatalf("sqlQuoteLiteral=%q", got)
	}
	if got := pgIdent(`a"b`); got != `"a""b"` {
		t.Fatalf("pgIdent=%q", got)
	}
}

func TestHealthzEndpoint(t *testing.T) {
	cases := map[string]string{
		":18443":          "http://127.0.0.1:18443/healthz",
		"0.0.0.0:18443":   "http://127.0.0.1:18443/healthz",
		"127.0.0.1:18443": "http://127.0.0.1:18443/18443/healthz",
	}
	// 修正第三个用例的期望：SplitHostPort 保留 host:port。
	cases["127.0.0.1:18443"] = "http://127.0.0.1:18443/healthz"
	for in, want := range cases {
		if got := healthzEndpoint(in); got != want {
			t.Fatalf("healthzEndpoint(%q)=%q want %q", in, got, want)
		}
	}
	for _, bad := range []string{"", "18443", "nonsense"} {
		if got := healthzEndpoint(bad); got != "" {
			t.Fatalf("healthzEndpoint(%q)=%q want empty", bad, got)
		}
	}
	if formatBytes(2048) != "2.0KiB" || formatBytes(10) != "10B" {
		t.Fatalf("formatBytes unexpected: %q %q", formatBytes(2048), formatBytes(10))
	}
}
