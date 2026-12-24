package upgrade

import (
	"context"
	"fmt"
)

// realPlanner 根据真实识别结果生成只读预演计划（不含副作用）。
type realPlanner struct{}

func (realPlanner) MakePlan(ctx context.Context, t *Target, opts Options) (*Plan, error) {
	if t == nil {
		return nil, fmt.Errorf("plan: nil target")
	}
	p := &Plan{
		Target:       t,
		SourceCommit: opts.Ref,
		Enable:       append([]string(nil), opts.Enable...),
		Warnings:     append([]string(nil), t.Warnings...),
		Actions: []string{
			fmt.Sprintf("preflight: verify layout %s, writable dirs, disk space and data reachability", t.InstallPrefix),
			fmt.Sprintf("backup: copy old kernel %s, profile %s, rc.d %s, rc.conf managed keys and tokens file copy (0600, private dir 0700, checksums)", t.BinaryPath, t.ProfilePath, t.RcScriptPath),
		},
		BackupNeeds: []string{
			"kernel binary " + t.BinaryPath,
			"profile " + t.ProfilePath,
			"rc.d script " + t.RcScriptPath,
			"rc.conf managed keys (" + t.RcConfPath + ")",
			"tokens file " + t.TokensFile,
		},
	}
	if t.MCP != nil && t.MCP.Installed {
		p.BackupNeeds = append(p.BackupNeeds, "lightmem-mcp binary "+t.MCP.BinaryPath+" and rc.d "+t.MCP.RcScriptPath)
		p.Actions = append(p.Actions, "backup: copy old lightmem-mcp binary and rc.d script")
	}
	switch {
	case t.PG != nil:
		p.Actions = append(p.Actions, fmt.Sprintf("backup: pg_dump -Fc of %s:%d/%s + isolated scratch database restore drill (sentinel tables/rows/content digest)", t.PG.Host, t.PG.Port, t.PG.Database))
		p.BackupNeeds = append(p.BackupNeeds, fmt.Sprintf("pg_dump database %s:%d/%s + isolated restore drill", t.PG.Host, t.PG.Port, t.PG.Database))
	case t.SQLite != nil:
		p.Actions = append(p.Actions, fmt.Sprintf("backup: sqlite VACUUM INTO online snapshot of %s (WAL-consistent) + isolated temp dir restore drill (integrity_check/tables/rows)", t.SQLite.Path))
		p.BackupNeeds = append(p.BackupNeeds, "sqlite online snapshot "+t.SQLite.Path+" + isolated restore drill")
	default:
		return nil, fmt.Errorf("plan: no data backend recognized")
	}
	switch {
	case t.Archive.Backend != "" && t.Archive.Backend != "local":
		p.Warnings = append(p.Warnings, fmt.Sprintf("archive backend %q blocked: remote archive backup not implemented", t.Archive.Backend))
	case t.Archive.Wired:
		p.Actions = append(p.Actions, "backup: tar.gz of local archive directory "+t.Archive.Path)
		p.BackupNeeds = append(p.BackupNeeds, "local archive directory "+t.Archive.Path)
	}
	p.Actions = append(p.Actions,
		"build: isolated git archive checkout and go build with injected BuildVersion",
		"changes: compare staged sha256 against installed files; skip install/restart on no-op",
		"install: same-filesystem atomic replace of changed files only",
		"restart: stop/start affected rc.d services (only changed ones)",
		"verify: /livez /readyz /healthz(version) + auth deny/allow + read-only data sentinel",
		"failure: automatic rollback of program and config only (data is never restored)",
	)
	return p, nil
}
