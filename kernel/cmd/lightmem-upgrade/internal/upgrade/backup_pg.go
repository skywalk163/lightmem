package upgrade

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ScratchDBName 由 operation id 派生隔离恢复演练用的临时数据库名（严格小写字母数字下划线）。
func ScratchDBName(opID string) string {
	s := strings.ToLower(opID)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return "lm_upg_scratch_" + b.String()
}

func sqlQuoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func pgIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// backupPG 做 PG Family 的一致性 pg_dump 备份 + 隔离 scratch DB 恢复演练。
func (b *RealBackuper) backupPG(ctx context.Context, op *Operation, t *Target) ([]BackupEntry, *RestoreDrill, []string, error) {
	appConn, err := PGConnFromTarget(t)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("pg backup: %w", err)
	}
	adminConn, err := PGAdminConnFromTarget(t)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("pg backup: %w", err)
	}
	cli := b.PG
	if cli == nil {
		cli = NewExecPGClient()
	}

	// 1) 依赖检查：psql / pg_dump / pg_restore 必须全部存在。
	vers, err := cli.ToolVersions(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("pg backup: missing required postgres client tools: %w", err)
	}
	op.Logf("backup: postgres tools: %s", vers)

	// 2) 连接检查（应用身份）。
	if err := cli.Ping(ctx, appConn); err != nil {
		return nil, nil, nil, fmt.Errorf("pg backup: cannot connect as %s: %w", appConn.String(), err)
	}

	// 3) 基线统计（只读查询）。
	tables, err := cli.QueryScalar(ctx, appConn, `SELECT count(*) FROM information_schema.tables WHERE table_schema='public' AND table_type='BASE TABLE'`)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("pg backup: baseline table count failed: %w", err)
	}
	memories, err := cli.QueryScalar(ctx, appConn, `SELECT count(*) FROM memories`)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("pg backup: baseline memories count failed: %w", err)
	}
	// 内容哨兵：对按 memory_id 排序的前 50 条做 md5 摘要（两侧比对，验证数据内容而非仅行数）。
	// 真实 memories 表的内容列是 fact（不是 data，T-1267 0.88 真机发现 schema 不匹配）；NULL 统一按空串。
	const sentinelQuery = `SELECT md5(coalesce(string_agg(memory_id || ':' || coalesce(fact, ''), '|' ORDER BY memory_id), '')) FROM (SELECT memory_id, fact FROM memories ORDER BY memory_id LIMIT 50) s`
	sentinel, err := cli.QueryScalar(ctx, appConn, sentinelQuery)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("pg backup: baseline sentinel digest failed: %w", err)
	}
	var sampleID string
	if memories != "0" && memories != "" {
		id, ierr := cli.QueryScalar(ctx, appConn, `SELECT memory_id FROM memories ORDER BY memory_id LIMIT 1`)
		if ierr != nil {
			return nil, nil, nil, fmt.Errorf("pg backup: baseline sentinel id failed: %w", ierr)
		}
		sampleID = id
	}
	dbSizeStr, err := cli.QueryScalar(ctx, appConn, `SELECT pg_database_size(current_database())`)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("pg backup: database size query failed: %w", err)
	}
	var dbSize uint64
	if _, serr := fmt.Sscanf(strings.TrimSpace(dbSizeStr), "%d", &dbSize); serr != nil {
		return nil, nil, nil, fmt.Errorf("pg backup: unexpected database size %q", dbSizeStr)
	}

	// 4) 变更前空间检查。
	if err := b.checkSpace(op.BackupRoot(), dbSize*2, "pg_dump"); err != nil {
		return nil, nil, nil, fmt.Errorf("pg backup: %w", err)
	}

	// 5) 一致性备份：pg_dump -Fc（自定义格式，单事务快照）。
	rel := "data/pg_dump.fc"
	dest, err := op.BackupPath(rel)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return nil, nil, nil, err
	}
	_ = os.Remove(dest)
	if err := cli.Dump(ctx, appConn, dest); err != nil {
		return nil, nil, nil, fmt.Errorf("pg backup: pg_dump failed: %w", err)
	}
	if fi, serr := os.Stat(dest); serr != nil || fi.Size() == 0 {
		return nil, nil, nil, fmt.Errorf("pg backup: pg_dump produced no output at %s", dest)
	}
	if err := os.Chmod(dest, 0o600); err != nil {
		return nil, nil, nil, fmt.Errorf("pg backup: chmod dump: %w", err)
	}
	sha, size, err := SHA256File(dest)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("pg backup: checksum dump: %w", err)
	}
	op.Logf("backup: pg_dump %s -> %s (%d bytes, sha256=%s)", appConn.String(), rel, size, sha)
	entries := []BackupEntry{{
		Name:    "pg_dump.fc",
		Path:    rel,
		SHA256:  sha,
		Size:    size,
		Purpose: "pg_dump custom-format snapshot (pgvector family database)",
		Mode:    "0600",
	}}

	// 6) 隔离恢复演练：superuser 建 scratch DB → pg_restore → 校验表/行数/哨兵 → 始终 DROP。
	scratch := ScratchDBName(op.ID)
	dropScratch := func() error {
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if derr := cli.Exec(cctx, adminConn, fmt.Sprintf(`DROP DATABASE IF EXISTS %s WITH (FORCE)`, pgIdent(scratch))); derr != nil {
			return fmt.Errorf("drop scratch db %s: %w", scratch, derr)
		}
		return nil
	}
	// 先清掉同名残留（仅可能是同一 operation id 的崩溃重试产生的）。
	if err := dropScratch(); err != nil {
		return nil, nil, nil, fmt.Errorf("pg restore drill: pre-clean: %w", err)
	}
	if err := cli.Exec(ctx, adminConn, fmt.Sprintf(`CREATE DATABASE %s`, pgIdent(scratch))); err != nil {
		return nil, nil, nil, fmt.Errorf("pg restore drill: create scratch db %s: %w", scratch, err)
	}
	drillOK := false
	defer func() {
		if !drillOK {
			_ = dropScratch()
		}
	}()

	scratchConn := adminConn
	scratchConn.Database = scratch
	if err := cli.Restore(ctx, scratchConn, dest); err != nil {
		return nil, nil, nil, fmt.Errorf("pg restore drill: pg_restore into %s failed: %w", scratch, err)
	}
	tables2, err := cli.QueryScalar(ctx, scratchConn, `SELECT count(*) FROM information_schema.tables WHERE table_schema='public' AND table_type='BASE TABLE'`)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("pg restore drill: scratch table count failed: %w", err)
	}
	memories2, err := cli.QueryScalar(ctx, scratchConn, `SELECT count(*) FROM memories`)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("pg restore drill: scratch memories count failed: %w", err)
	}
	if tables2 != tables || memories2 != memories {
		return nil, nil, nil, fmt.Errorf("pg restore drill: mismatch (tables scratch/live %s/%s, memories %s/%s)", tables2, tables, memories2, memories)
	}
	sentinel2, err := cli.QueryScalar(ctx, scratchConn, sentinelQuery)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("pg restore drill: scratch sentinel digest failed: %w", err)
	}
	if sentinel2 != sentinel {
		return nil, nil, nil, fmt.Errorf("pg restore drill: sentinel content digest mismatch")
	}
	if sampleID != "" {
		got, err := cli.QueryScalar(ctx, scratchConn, fmt.Sprintf(`SELECT count(*) FROM memories WHERE memory_id = %s`, sqlQuoteLiteral(sampleID)))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("pg restore drill: sentinel row lookup failed: %w", err)
		}
		if strings.TrimSpace(got) != "1" {
			return nil, nil, nil, fmt.Errorf("pg restore drill: sentinel row %q not found in scratch db", sampleID)
		}
	}
	// 始终清理 scratch DB；清理失败则整体失败（不允许留下演练库）。
	if err := dropScratch(); err != nil {
		return nil, nil, nil, fmt.Errorf("pg restore drill: %w", err)
	}
	drillOK = true

	drill := &RestoreDrill{
		Performed: true,
		OK:        true,
		Detail:    fmt.Sprintf("scratch db %s restored and dropped: tables=%s memories=%s sentinel=%s", scratch, tables2, memories2, "match"),
	}
	notes := []string{
		"pg: password supplied only via 0600 PGPASSFILE (never in argv, logs or report)",
		"pg: restore drill ran in an isolated scratch database and was dropped afterwards; live database was only read",
		"pg: rollback restores program/config only, never data",
	}
	return entries, drill, notes, nil
}
