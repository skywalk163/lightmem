package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lightmem/kernel/cmd/lightmem-upgrade/internal/upgrade"
)

func TestCLIHelp(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"--help"}, &out, &errb)
	if code != 0 {
		t.Fatalf("help exit=%d", code)
	}
	h := out.String()
	for _, want := range []string{"USAGE", "plan", "apply", "rollback", "EXIT CODES", "--source", "--root", "--enable", "task-canvas", "loadout-budget", "--backup-dir", "--dry-run"} {
		if !strings.Contains(h, want) {
			t.Fatalf("help text missing %q", want)
		}
	}
	// 子命令 --help 同样成功
	out.Reset()
	if code := run([]string{"apply", "--help"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "USAGE") {
		t.Fatalf("apply --help: exit=%d", code)
	}
}

func TestCLIUsageErrors(t *testing.T) {
	cases := [][]string{
		{},
		{"explode"},
		{"plan"},                    // 缺 --source
		{"apply", "--root", "/tmp"}, // 缺 --source
		{"plan", "--dry-run", "--source", "/tmp"}, // plan 不支持 dry-run
		{"plan", "--unknown", "x", "--source", "/tmp"},
		{"rollback"}, // 缺 operation id
		{"rollback", "--source", "/tmp", "op-20261224t010203z-abcdef"},
		{"plan", "--source"}, // flag 缺值
		{"plan", "--source", "/tmp", "extra-positional"},
	}
	for _, args := range cases {
		var out, errb bytes.Buffer
		code := run(args, &out, &errb)
		if code != upgrade.ExitUsage {
			t.Fatalf("args %v: exit=%d want %d (stderr=%s)", args, code, upgrade.ExitUsage, errb.String())
		}
		if out.Len() != 0 {
			t.Fatalf("args %v: usage error should not write stdout", args)
		}
	}
}

// writeCLIFixture 在 root 下写出一套最小但完整的真实部署 fixture（solo/sqlite 或 family/pg）。
func writeCLIFixture(t *testing.T, root string, family bool) string {
	t.Helper()
	mustWrite := func(rel, data string, mode os.FileMode) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
	}
	rc := `lightmem_enable="YES"
lightmem_chdir="/usr/local/lightmem"
lightmem_user="workbuddy"
lightmem_listen=":18443"
lightmem_pg_host="10.0.10.10"
lightmem_pg_port="5432"
lightmem_pg_user="postgres"
lightmem_pg_db="lims_dsh"
lightmem_pg_secrets="/var/db/lightmem/pg_app.env"
lightmem_pg_super_secrets="/var/db/lightmem/pg_super.env"
lightmem_pidfile="/var/run/lightmem/lightmem.pid"
lightmem_tokens_file="/usr/local/lightmem/agent-tokens.json"
`
	if family {
		mustWrite("usr/local/lightmem/profiles/lims-family.profile.yaml", `profile: family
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
`, 0o644)
	} else {
		mustWrite("usr/local/lightmem/profiles/lims-family.profile.yaml", `profile: solo
storage_backend: sqlite
storage:
  sqlite:
    path: ./data/lims.sqlite
  archive:
    path: ./data/archive/
auth:
  agent_tokens: {}
`, 0o644)
		mustWrite("usr/local/lightmem/data/lims.sqlite", "not-empty", 0o600)
		if err := os.MkdirAll(filepath.Join(root, "usr/local/lightmem/data/archive"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("etc/rc.conf", rc, 0o644)
	mustWrite("usr/local/lightmem/lightmem-kernel", "old-binary", 0o755)
	mustWrite("usr/local/etc/rc.d/lightmem", "#!/bin/sh\n# fixture\n", 0o755)
	mustWrite("var/db/lightmem/pg_app.env", "LIMS_PG_PASSWORD=\"cli-fixture-app-pass\"\n", 0o600)
	mustWrite("var/db/lightmem/pg_super.env", "PGPASSWORD=\"cli-fixture-super-pass\"\n", 0o600)
	mustWrite("usr/local/lightmem/agent-tokens.json", "{\"t-cli-token-xyz\":{\"agent_id\":\"a\",\"tenant_id\":\"dshteam\"}}\n", 0o600)
	return filepath.Join(root, "usr/local/lightmem/lightmem-kernel")
}

func TestCLIPlanIsReadOnlyAndEmitsJSON(t *testing.T) {
	root := t.TempDir()
	src := t.TempDir()
	bin := writeCLIFixture(t, root, false)

	var out, errb bytes.Buffer
	code := run([]string{"plan", "--source", src, "--root", root, "--enable", "task-canvas"}, &out, &errb)
	if code != upgrade.ExitOK {
		t.Fatalf("plan exit=%d stderr=%s stdout=%s", code, errb.String(), out.String())
	}
	var rep upgrade.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("stdout is not a JSON report: %v\n%s", err, out.String())
	}
	if rep.Command != "plan" || rep.Status != string(upgrade.StatusPlanOK) || rep.ExitCode != 0 {
		t.Fatalf("report=%+v", rep)
	}
	if rep.Plan == nil || len(rep.Plan.Actions) == 0 {
		t.Fatalf("plan actions missing: %+v", rep.Plan)
	}
	if rep.Target == nil || rep.Target.Digest.BinarySHA256 == "" {
		t.Fatalf("plan should include detected target digest: %+v", rep.Target)
	}
	if rep.Target.Backend != "sqlite" || rep.Target.SQLite == nil || rep.Target.Digest.DataIdentity == "" || rep.Target.Digest.RcConfManagedSHA256 == "" {
		t.Fatalf("plan target not detected from real layout: %+v", rep.Target)
	}
	actions := strings.Join(rep.Plan.Actions, "\n")
	if !strings.Contains(actions, "VACUUM INTO") || !strings.Contains(actions, "isolated temp dir restore drill") {
		t.Fatalf("plan must describe sqlite online backup + isolated drill: %s", actions)
	}
	for _, p := range []string{"var/upgrade", "var/backups"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(p))); !os.IsNotExist(err) {
			t.Fatalf("plan created %s", p)
		}
	}
	b, _ := os.ReadFile(bin)
	if string(b) != "old-binary" {
		t.Fatalf("plan modified existing binary")
	}
	// 口令/token 原值不得出现在 stdout/stderr。
	all := out.String() + errb.String()
	for _, secret := range []string{"cli-fixture-app-pass", "cli-fixture-super-pass", "t-cli-token-xyz"} {
		if strings.Contains(all, secret) {
			t.Fatalf("plan output leaked secret %q", secret)
		}
	}
}

func TestCLIPlanFamilyPGAndMinioBoundary(t *testing.T) {
	root := t.TempDir()
	src := t.TempDir()
	writeCLIFixture(t, root, true)
	var out, errb bytes.Buffer
	code := run([]string{"plan", "--source", src, "--root", root}, &out, &errb)
	if code != upgrade.ExitOK {
		t.Fatalf("plan exit=%d stderr=%s stdout=%s", code, errb.String(), out.String())
	}
	var rep upgrade.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("stdout not JSON: %v", err)
	}
	if rep.Target == nil || rep.Target.PG == nil || rep.Target.PG.Host != "10.0.10.10" || rep.Target.PG.Database != "lims_dsh" {
		t.Fatalf("pg target not detected: %+v", rep.Target)
	}
	// T-1327：配置有效的 minio 归档 target 不再 BLOCKED（wired+remote），
	// 且计划不包含本地归档 tar 动作（远端归档由 backup 阶段 SigV4 上传）。
	if rep.Target.Archive.Backend != "minio" || !rep.Target.Archive.Wired || !rep.Target.Archive.Remote || rep.Target.Archive.Offline {
		t.Fatalf("archive=%+v", rep.Target.Archive)
	}
	targetWarns := strings.Join(rep.Target.Warnings, "\n")
	if strings.Contains(targetWarns, "BLOCKED") {
		t.Fatalf("configured minio archive target must not be BLOCKED: %s", targetWarns)
	}
	if actions := strings.Join(rep.Plan.Actions, "\n"); strings.Contains(actions, "archive.tar.gz") {
		t.Fatalf("minio plan must not include local archive tar action: %s", actions)
	}
	if strings.Join(rep.Plan.Actions, "\n") == "" || !strings.Contains(strings.Join(rep.Plan.BackupNeeds, "\n"), "pg_dump") {
		t.Fatalf("pg plan missing pg_dump backup need: %+v", rep.Plan)
	}
	// 计划里不得包含口令。
	all := out.String() + errb.String()
	for _, secret := range []string{"cli-fixture-app-pass", "cli-fixture-super-pass"} {
		if strings.Contains(all, secret) {
			t.Fatalf("plan leaked secret %q", secret)
		}
	}
}

func TestCLIPlanRejectsUnknownLayout(t *testing.T) {
	root := t.TempDir()
	src := t.TempDir()
	var out, errb bytes.Buffer
	code := run([]string{"plan", "--source", src, "--root", root}, &out, &errb)
	if code != upgrade.ExitRejected {
		t.Fatalf("unknown layout plan exit=%d want %d; stdout=%s", code, upgrade.ExitRejected, out.String())
	}
	var rep upgrade.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("stdout not JSON: %v", err)
	}
	if rep.Status != string(upgrade.StatusRejected) || !strings.Contains(rep.Error, "rc.conf") {
		t.Fatalf("report=%+v", rep)
	}
	for _, p := range []string{"var/upgrade", "var/backups"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(p))); !os.IsNotExist(err) {
			t.Fatalf("rejected plan must not create %s", p)
		}
	}
}

func TestCLIRollbackRejectsBadOperationID(t *testing.T) {
	root := t.TempDir()
	var out, errb bytes.Buffer
	code := run([]string{"rollback", "../../etc", "--root", root}, &out, &errb)
	if code != upgrade.ExitRejected {
		t.Fatalf("bad op id exit=%d want %d; stdout=%s err=%s", code, upgrade.ExitRejected, out.String(), errb.String())
	}
	var rep upgrade.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("stdout not JSON: %v", err)
	}
	if rep.Status != string(upgrade.StatusRejected) {
		t.Fatalf("report status=%s", rep.Status)
	}
	if _, err := os.Stat(filepath.Join(root, "var")); !os.IsNotExist(err) {
		t.Fatalf("rejected rollback must not create state dirs")
	}
}

func TestCLIApplyRequiresRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root; admin rejection path not observable")
	}
	root := t.TempDir()
	src := t.TempDir()
	var out, errb bytes.Buffer
	code := run([]string{"apply", "--source", src, "--root", root}, &out, &errb)
	if code != upgrade.ExitRejected {
		t.Fatalf("non-root apply exit=%d want %d; stdout=%s", code, upgrade.ExitRejected, out.String())
	}
	var rep upgrade.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("stdout not JSON: %v", err)
	}
	if !strings.Contains(rep.Error, "root") {
		t.Fatalf("error should mention root requirement: %q", rep.Error)
	}
}
