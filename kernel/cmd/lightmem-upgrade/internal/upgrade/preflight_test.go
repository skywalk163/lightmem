package upgrade

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

func TestRealPreflightSoloOK(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "sqlite", pidAlive: true})
	tgt := detectTarget(t, f)
	pf, err := NewRealPreflight().Preflight(context.Background(), tgt, Options{})
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if !pf.OK {
		t.Fatalf("expected ok preflight, checks=%+v", pf.Checks)
	}
	names := map[string]bool{}
	for _, c := range pf.Checks {
		names[c.Name] = true
	}
	for _, want := range []string{"deployment_layout", "disk_space", "sqlite_readable", "archive_boundary"} {
		if !names[want] {
			t.Fatalf("missing check %q in %+v", want, pf.Checks)
		}
	}
}

func TestRealPreflightFailures(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, f *fixture, tgt **Target)
		pfMod  func(p *realPreflight)
		want   string
	}{
		{"missing rc.d", func(t *testing.T, f *fixture, tgt **Target) {
			_ = os.Remove((*tgt).RcScriptPath)
		}, nil, "deployment_layout"},
		{"unwritable dir", func(t *testing.T, f *fixture, tgt **Target) {
			if os.Geteuid() == 0 {
				t.Skip("running as root: permission bits do not block writes")
			}
			dir := f.sys("usr/local/etc/rc.d")
			if err := os.Chmod(dir, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		}, nil, "writable:"},
		{"low disk", nil, func(p *realPreflight) {
			p.StatFS = func(string) (uint64, uint64, error) { return 1 << 30, 100, nil }
		}, "disk_space"},
		{"statfs error", nil, func(p *realPreflight) {
			p.StatFS = func(string) (uint64, uint64, error) { return 0, 0, errors.New("nope") }
		}, "disk_space"},
		{"sqlite unreadable", func(t *testing.T, f *fixture, tgt **Target) {
			if err := os.WriteFile((*tgt).SQLite.Path, []byte("this is not a sqlite database"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, nil, "sqlite_readable"},
		{"service not running", func(t *testing.T, f *fixture, tgt **Target) {
			(*tgt).Running = false
			(*tgt).PID = 0
		}, nil, "service_running"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, fixtureOpts{backend: "sqlite", pidAlive: true})
			tgt := detectTarget(t, f)
			if tc.mutate != nil {
				tc.mutate(t, f, &tgt)
			}
			p := NewRealPreflight().(*realPreflight)
			if tc.pfMod != nil {
				tc.pfMod(p)
			}
			pf, err := p.Preflight(context.Background(), tgt, Options{})
			if err != nil {
				t.Fatalf("preflight returned error: %v", err)
			}
			if pf.OK {
				t.Fatalf("expected preflight failure for %s", tc.name)
			}
			found := false
			for _, c := range pf.Checks {
				if !c.OK && strings.Contains(c.Name, tc.want) {
					found = true
				}
			}
			if !found {
				t.Fatalf("no failing check containing %q: %+v", tc.want, pf.Checks)
			}
			if pf.Detail == "" {
				t.Fatalf("failing preflight must include detail")
			}
		})
	}
}

func TestRealPreflightPGFailures(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		noSuper bool
		mutate  func(p *fakePG)
		want    string
	}{
		{"tools missing", false, func(p *fakePG) { p.toolErr = errors.New("pg_dump missing") }, "pg_tools"},
		{"connect fails", false, func(p *fakePG) { p.pingErr = errors.New("connection refused") }, "pg_connect"},
		{"super secret missing", true, nil, "pg_restore_drill_credentials"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, fixtureOpts{backend: "pg", noSuperSecret: tc.noSuper})
			tgt := detectTarget(t, f)
			fake := newFakePG()
			if tc.mutate != nil {
				tc.mutate(fake)
			}
			p := &realPreflight{PG: fake, StatFS: defaultStatFS, MinFreeBytes: 1 << 30}
			pf, err := p.Preflight(ctx, tgt, Options{})
			if err != nil {
				t.Fatalf("preflight: %v", err)
			}
			if pf.OK {
				t.Fatalf("expected failure")
			}
			found := false
			for _, c := range pf.Checks {
				if c.Name == tc.want && !c.OK {
					found = true
				}
			}
			if !found {
				t.Fatalf("no failing check %q: %+v", tc.want, pf.Checks)
			}
		})
	}
	// 正常 PG fixture + fake 全部通过。
	f := newFixture(t, fixtureOpts{backend: "pg", pidAlive: true})
	tgt := detectTarget(t, f)
	pf, err := (&realPreflight{PG: newFakePG(), StatFS: defaultStatFS, MinFreeBytes: 1 << 30}).Preflight(ctx, tgt, Options{})
	if err != nil || !pf.OK {
		t.Fatalf("expected ok pg preflight: err=%v checks=%+v", err, pf.Checks)
	}
	// pg 口令不得出现在 preflight 结果里。
	for _, c := range pf.Checks {
		if strings.Contains(c.Detail, "Pg-App-S3cret") || strings.Contains(c.Detail, "Pg-Super-S3cret") {
			t.Fatalf("preflight detail leaked secret: %+v", c)
		}
	}
}

func TestRealPlannerProducesConcreteReadOnlyPlan(t *testing.T) {
	f := newFixture(t, fixtureOpts{backend: "sqlite", mcp: true, abilities: []string{AbilityTaskCanvas}})
	tgt := detectTarget(t, f)
	pl, err := realPlanner{}.MakePlan(context.Background(), tgt, Options{Ref: "abc123", Enable: []string{AbilityTaskCanvas}})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	joined := strings.Join(pl.Actions, "\n") + "\n" + strings.Join(pl.BackupNeeds, "\n")
	for _, want := range []string{tgt.BinaryPath, tgt.ProfilePath, tgt.RcScriptPath, "VACUUM INTO", "isolated temp dir restore drill", tgt.SQLite.Path, "local archive", tgt.MCP.BinaryPath} {
		if !strings.Contains(joined, want) {
			t.Fatalf("plan missing %q:\n%s", want, joined)
		}
	}
	if pl.Target != tgt || pl.SourceCommit != "abc123" {
		t.Fatalf("plan target/ref mismatch")
	}
	if _, err := os.Stat(f.sys("var/upgrade")); !os.IsNotExist(err) {
		t.Fatalf("planner must be read-only")
	}
	pg := newFixture(t, fixtureOpts{backend: "pg"})
	ptgt := detectTarget(t, pg)
	ppl, err := realPlanner{}.MakePlan(context.Background(), ptgt, Options{})
	if err != nil {
		t.Fatalf("plan pg: %v", err)
	}
	jp := strings.Join(ppl.Actions, "\n")
	if !strings.Contains(jp, "pg_dump -Fc") || !strings.Contains(jp, "scratch database restore drill") {
		t.Fatalf("pg plan missing pg_dump/drill steps: %s", jp)
	}
	if !strings.Contains(strings.Join(ppl.Warnings, "\n"), "minio") {
		t.Fatalf("pg plan should carry minio blocked warning: %v", ppl.Warnings)
	}
}
