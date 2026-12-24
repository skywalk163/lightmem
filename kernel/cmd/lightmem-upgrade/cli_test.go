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
		{"plan"},                                    // 缺 --source
		{"apply", "--root", "/tmp"},                 // 缺 --source
		{"plan", "--dry-run", "--source", "/tmp"},   // plan 不支持 dry-run
		{"plan", "--unknown", "x", "--source", "/tmp"},
		{"rollback"},                                // 缺 operation id
		{"rollback", "--source", "/tmp", "op-20261224t010203z-abcdef"},
		{"plan", "--source"},                        // flag 缺值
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

func TestCLIPlanIsReadOnlyAndEmitsJSON(t *testing.T) {
	root := t.TempDir()
	src := t.TempDir()
	// root 下放一个现有部署的占位二进制，确认 plan 不改动它。
	prefix := filepath.Join(root, "usr", "local", "lightmem")
	if err := os.MkdirAll(prefix, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(prefix, "lightmem-kernel")
	if err := os.WriteFile(bin, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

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
	if _, err := os.Stat(filepath.Join(root, "var")); !os.IsNotExist(err) {
		t.Fatalf("plan created var dir")
	}
	b, _ := os.ReadFile(bin)
	if string(b) != "old-binary" {
		t.Fatalf("plan modified existing binary")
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