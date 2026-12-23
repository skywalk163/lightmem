package kernel

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
)

// TestTaskCanvasPGSchemaAdditive 是纯文本校验（无需真实 PG）：
// schema 必须是幂等、additive、不触碰旧表的；不能出现 DROP / ALTER / 无 IF NOT EXISTS 的裸 CREATE TABLE。
func TestTaskCanvasPGSchemaAdditive(t *testing.T) {
	schema := TaskCanvasPGSchemaSQL
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS task_canvas_tasks",
		"CREATE TABLE IF NOT EXISTS task_canvas_nodes",
		"CREATE TABLE IF NOT EXISTS task_canvas_refs",
		"CREATE INDEX IF NOT EXISTS idx_task_canvas_tasks_tenant_owner",
		"CREATE INDEX IF NOT EXISTS idx_task_canvas_nodes_task",
		"CREATE INDEX IF NOT EXISTS idx_task_canvas_refs_ref",
		"PRIMARY KEY (tenant_id, task_id)",
		"PRIMARY KEY (tenant_id, task_id, node_id)",
	} {
		if !strings.Contains(schema, want) {
			t.Fatalf("PG schema missing %q", want)
		}
	}
	upper := strings.ToUpper(schema)
	for _, forbidden := range []string{"DROP ", "ALTER TABLE", "TRUNCATE "} {
		if strings.Contains(upper, forbidden) {
			t.Fatalf("PG schema must be additive, found %q", forbidden)
		}
	}
	if strings.Contains(upper, "CREATE TABLE TASK_CANVAS_") {
		t.Fatalf("PG schema must use CREATE TABLE IF NOT EXISTS")
	}
	if len(taskCanvasPGSchemaStatements) != 6 {
		t.Fatalf("want 6 PG schema statements (3 tables + 3 indexes), got %d", len(taskCanvasPGSchemaStatements))
	}
	// SQLite schema is also additive (existing *sql.DB new tables only).
	sqlite := strings.Join(taskCanvasSQLiteSchemaStatements, ";\n")
	if strings.Contains(strings.ToUpper(sqlite), "DROP ") || strings.Contains(strings.ToUpper(sqlite), "ALTER TABLE") {
		t.Fatalf("SQLite schema must be additive")
	}
}

func TestTaskCanvasPlaceholderRebind(t *testing.T) {
	in := "SELECT a FROM t WHERE x = ? AND y = ?"
	if got := rebindTaskCanvasPlaceholders("sqlite", in); got != in {
		t.Fatalf("sqlite placeholders changed: %q", got)
	}
	want := "SELECT a FROM t WHERE x = $1 AND y = $2"
	if got := rebindTaskCanvasPlaceholders("pg", in); got != want {
		t.Fatalf("pg rebind: got %q want %q", got, want)
	}
}

// TestTaskCanvasPGLive 仅在显式提供真实 PostgreSQL DSN 时运行。
// 未设置 LIMS_TASK_CANVAS_PG_DSN ⇒ Skip（本轮交付不得把跳过写成真机 PASS）。
func TestTaskCanvasPGLive(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("LIMS_TASK_CANVAS_PG_DSN"))
	if dsn == "" {
		t.Skip("LIMS_TASK_CANVAS_PG_DSN not set; real PostgreSQL backend not exercised in this environment")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open pg: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("ping pg: %v", err)
	}
	svc, err := NewTaskCanvasPGService(ctx, db, nil, TaskCanvasOptions{})
	if err != nil {
		t.Fatalf("new pg canvas service: %v", err)
	}
	actor := CanvasActor{TenantID: "pg-tenant", UserID: "pg-user"}
	taskID := "pg-live-task"
	_, _ = svc.DeleteTask(ctx, actor, taskID)
	if _, err := svc.CreateTask(ctx, actor, CreateTaskRequest{TaskID: taskID}); err != nil {
		t.Fatalf("create task on pg: %v", err)
	}
	if _, err := svc.AddNode(ctx, actor, taskID, CanvasNode{NodeID: "n1", Summary: "pg node"}); err != nil {
		t.Fatalf("add node on pg: %v", err)
	}
	if _, err := svc.UpdateNodeStatus(ctx, actor, taskID, "n1", CanvasStatusDone, 1); err != nil {
		t.Fatalf("update node on pg: %v", err)
	}
	view, err := svc.GetView(ctx, actor, taskID, CanvasViewOptions{})
	if err != nil || len(view.View.Nodes) != 1 {
		t.Fatalf("view on pg: %+v err=%v", view, err)
	}
	if _, err := svc.DeleteTask(ctx, actor, taskID); err != nil {
		t.Fatalf("delete task on pg: %v", err)
	}
}
