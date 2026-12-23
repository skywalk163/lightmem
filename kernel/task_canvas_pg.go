package kernel

import (
	"context"
	"database/sql"
	"strings"
)

// ------------------------------------------------------------------
// T-1235: PostgreSQL additive schema (optional backend)
//
// 这个文件不修改既有迁移/旧 SQL；它只新增三张 task_canvas_* 表。
// 验证方式（真实 PG 环境）：
//   1) 对已有库执行 TaskCanvasPGSchemaSQL（或逐条 taskCanvasPGSchemaStatements）；
//   2) 用 NewTaskCanvasPGService(db, refStore, opts) 显式装配（同一 *sql.DB）；
//   3) 跑 TestTaskCanvasPGSchemaAdditive（纯文本校验，无 PG 也能跑）与
//      TestTaskCanvasPGLive（仅在设置 LIMS_TASK_CANVAS_PG_DSN 时运行真实 PG）。
//
// 注意：当前 kernel 的 pgBackend 没有暴露 DB()，因此
// NewTaskCanvasService(backend=pgvector) 会返回明确的 backend_unsupported
// 而不是假装可用；本文件提供显式 DB 入口，PG 真机尚未在本轮环境验证。
// ------------------------------------------------------------------

// TaskCanvasPGSchemaSQL 是可直接交给 psql 的独立 additive schema 文本。
const TaskCanvasPGSchemaSQL = `-- Additive, idempotent schema for optional task canvas (T-1235).
-- Does not drop/alter any existing table.
CREATE TABLE IF NOT EXISTS task_canvas_tasks (
	tenant_id TEXT NOT NULL,
	task_id TEXT NOT NULL,
	owner_id TEXT NOT NULL,
	visibility TEXT NOT NULL,
	scope_json TEXT NOT NULL,
	version BIGINT NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	expires_at TEXT,
	PRIMARY KEY (tenant_id, task_id)
);
CREATE INDEX IF NOT EXISTS idx_task_canvas_tasks_tenant_owner ON task_canvas_tasks (tenant_id, owner_id);

CREATE TABLE IF NOT EXISTS task_canvas_nodes (
	tenant_id TEXT NOT NULL,
	task_id TEXT NOT NULL,
	node_id TEXT NOT NULL,
	parent_id TEXT NOT NULL DEFAULT '',
	depends_on TEXT NOT NULL DEFAULT '[]',
	status TEXT NOT NULL,
	summary TEXT NOT NULL DEFAULT '',
	detail TEXT NOT NULL DEFAULT '',
	refs TEXT NOT NULL DEFAULT '[]',
	scope_json TEXT NOT NULL,
	version BIGINT NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (tenant_id, task_id, node_id)
);
CREATE INDEX IF NOT EXISTS idx_task_canvas_nodes_task ON task_canvas_nodes (tenant_id, task_id);

CREATE TABLE IF NOT EXISTS task_canvas_refs (
	tenant_id TEXT NOT NULL,
	task_id TEXT NOT NULL,
	node_id TEXT NOT NULL,
	ref TEXT NOT NULL,
	digest TEXT NOT NULL DEFAULT '',
	size_bytes BIGINT NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	PRIMARY KEY (tenant_id, task_id, node_id, ref)
);
CREATE INDEX IF NOT EXISTS idx_task_canvas_refs_ref ON task_canvas_refs (ref);
`

var taskCanvasPGSchemaStatements = splitTaskCanvasPGStatements(TaskCanvasPGSchemaSQL)

func splitTaskCanvasPGStatements(schema string) []string {
	parts := strings.Split(schema, ";")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		// 去掉整行 -- 注释后判断是否还有可用 SQL。
		lines := strings.Split(p, "\n")
		kept := make([]string, 0, len(lines))
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "--") {
				continue
			}
			kept = append(kept, line)
		}
		stmt := strings.TrimSpace(strings.Join(kept, "\n"))
		if stmt != "" {
			out = append(out, stmt)
		}
	}
	return out
}

// NewTaskCanvasPGService 使用显式 *sql.DB 装配 PG 任务画布（additive schema）。
// db 为 nil 时明确返回 backend_unsupported，不静默降级到内存。
func NewTaskCanvasPGService(ctx context.Context, db *sql.DB, refStore RefStore, opts TaskCanvasOptions) (*TaskCanvasService, error) {
	if db == nil {
		return nil, taskCanvasErr(TaskCanvasCodeBackendUnsupported, "task canvas: PostgreSQL *sql.DB is nil")
	}
	svc := newTaskCanvasServiceWithDB(db, "pg", refStore, opts)
	if err := svc.ensureSchema(ctx); err != nil {
		return nil, err
	}
	return svc, nil
}
