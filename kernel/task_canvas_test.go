package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// ------------------------------------------------------------------
// Test helpers (package kernel, no external deps)
// ------------------------------------------------------------------

func openTaskCanvasTestBackend(t *testing.T, dbPath string) StorageBackend {
	t.Helper()
	be, err := newSQLiteBackend(context.Background(), &StorageConfig{
		SQLite: &SQLiteConfig{
			Path:          dbPath,
			WALMode:       true,
			FKEnabled:     true,
			BusyTimeoutMS: 5000,
		},
	})
	if err != nil {
		t.Fatalf("open sqlite backend: %v", err)
	}
	return be
}

func openTaskCanvasTestService(t *testing.T, dbPath, archiveDir string, refStore RefStore, opts TaskCanvasOptions) (StorageBackend, *TaskCanvasService, *LocalRefStore) {
	t.Helper()
	be := openTaskCanvasTestBackend(t, dbPath)
	refs, err := NewLocalRefStore(&ArchiveConfig{Path: archiveDir, Backend: "local"})
	if err != nil {
		_ = be.Close()
		t.Fatalf("open local refstore: %v", err)
	}
	if refStore == nil {
		refStore = refs
	}
	opts.RefStore = refStore
	svc, err := NewTaskCanvasService(context.Background(), be, refStore, opts)
	if err != nil {
		_ = be.Close()
		t.Fatalf("new task canvas service: %v", err)
	}
	return be, svc, refs
}

func putTaskCanvasTestRef(t *testing.T, store RefStore, body string) string {
	t.Helper()
	ref, _, err := store.Put(context.Background(), "test", []byte(body))
	if err != nil {
		t.Fatalf("put ref: %v", err)
	}
	return ref
}

func canvasTestActorA() CanvasActor {
	return CanvasActor{TenantID: "tenant-a", UserID: "alice", AgentID: "agent-a"}
}
func canvasTestActorA2() CanvasActor {
	return CanvasActor{TenantID: "tenant-a", UserID: "carol", AgentID: "agent-c"}
}
func canvasTestActorB() CanvasActor {
	return CanvasActor{TenantID: "tenant-b", UserID: "bob", AgentID: "agent-b"}
}

// ------------------------------------------------------------------
// Persistence / restart / views / ref content
// ------------------------------------------------------------------

func TestTaskCanvasPersistenceRestartAndViews(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "lims.sqlite")
	archiveDir := filepath.Join(dir, "archive")
	be, svc, refs := openTaskCanvasTestService(t, dbPath, archiveDir, nil, TaskCanvasOptions{})
	ctx := context.Background()
	actor := canvasTestActorA()

	rawBody := "LONG RAW TOOL OUTPUT " + strings.Repeat("secret-body-", 50)
	ref1 := putTaskCanvasTestRef(t, refs, rawBody)
	ref2 := putTaskCanvasTestRef(t, refs, "second raw body")

	task, err := svc.CreateTask(ctx, actor, CreateTaskRequest{TaskID: "task-1"})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if task.TenantID != actor.TenantID || task.OwnerID != actor.UserID || task.Visibility != VisPrivate {
		t.Fatalf("unexpected task metadata: %+v", task)
	}
	if task.Version != 1 || task.CreatedAt.IsZero() || task.UpdatedAt.IsZero() {
		t.Fatalf("unexpected task version/time: %+v", task)
	}

	n1, err := svc.AddNode(ctx, actor, "task-1", CanvasNode{
		NodeID:  "n1",
		Status:  CanvasStatusRunning,
		Summary: "short summary 1",
		Detail:  "PRIVATE DETAIL 1 must not leak in summary",
		Refs:    []string{ref1},
		Scope:   ContextScope{TenantID: "spoofed-tenant", UserID: "spoofed-user"},
	})
	if err != nil {
		t.Fatalf("add n1: %v", err)
	}
	if n1.Scope.TenantID != actor.TenantID || n1.Scope.UserID != actor.UserID {
		t.Fatalf("node scope must be derived from task, got %+v", n1.Scope)
	}
	if n1.Version != 1 || n1.TaskID != "task-1" || n1.UpdatedAt.IsZero() {
		t.Fatalf("unexpected node metadata: %+v", n1)
	}

	if _, err := svc.AddNode(ctx, actor, "task-1", CanvasNode{
		NodeID: "n2", ParentID: "n1", DependsOn: []string{"n1"}, Summary: "short summary 2",
	}); err != nil {
		t.Fatalf("add n2: %v", err)
	}

	updated, err := svc.UpdateNodeStatus(ctx, actor, "task-1", "n1", CanvasStatusDone, 1)
	if err != nil {
		t.Fatalf("update status: %v", err)
	}
	if updated.Version != 2 || updated.Status != CanvasStatusDone {
		t.Fatalf("unexpected updated node: %+v", updated)
	}
	if _, err := svc.UpdateNodeStatus(ctx, actor, "task-1", "n1", CanvasStatusFailed, 1); !IsTaskCanvasCode(err, TaskCanvasCodeVersionConflict) {
		t.Fatalf("expected version_conflict for stale expected_version, got %v", err)
	}

	n2, err := svc.AppendRef(ctx, actor, "task-1", "n2", ref2)
	if err != nil {
		t.Fatalf("append ref: %v", err)
	}
	if n2.Version != 2 || len(n2.Refs) != 1 || n2.Refs[0] != ref2 {
		t.Fatalf("unexpected n2 after append: %+v", n2)
	}
	// 幂等 append 不涨版本。
	again, err := svc.AppendRef(ctx, actor, "task-1", "n2", ref2)
	if err != nil || again.Version != n2.Version {
		t.Fatalf("idempotent append ref changed state/err: %+v err=%v", again, err)
	}

	// Summary view: no detail and no raw ref body; deterministic order.
	v1, err := svc.GetView(ctx, actor, "task-1", CanvasViewOptions{Expand: CanvasExpandSummary})
	if err != nil {
		t.Fatalf("get summary: %v", err)
	}
	if v1.View.Expand != CanvasExpandSummary || v1.View.Detail != nil {
		t.Fatalf("summary view must not include detail: %+v", v1.View)
	}
	if len(v1.View.Nodes) != 2 {
		t.Fatalf("want 2 summary nodes, got %d", len(v1.View.Nodes))
	}
	if v1.View.Nodes[0].NodeID != "n1" || v1.View.Nodes[1].NodeID != "n2" {
		t.Fatalf("summary order not topological: %+v", v1.View.Nodes)
	}
	if v1.View.Nodes[0].RefCount != 1 || len(v1.View.Nodes[0].Refs) != 1 {
		t.Fatalf("summary refs index missing: %+v", v1.View.Nodes[0])
	}
	viewJSON, _ := json.Marshal(v1.View)
	if strings.Contains(string(viewJSON), "PRIVATE DETAIL 1") || strings.Contains(string(viewJSON), "secret-body") {
		t.Fatalf("summary view leaked detail/raw body: %s", viewJSON)
	}
	v2, err := svc.GetView(ctx, actor, "task-1", CanvasViewOptions{Expand: CanvasExpandSummary})
	if err != nil || !reflect.DeepEqual(v1.View, v2.View) {
		t.Fatalf("summary view not deterministic: %+v vs %+v err=%v", v1.View, v2.View, err)
	}

	// Detail view: only selected node; refs remain index, not body.
	detail, err := svc.GetNodeDetail(ctx, actor, "task-1", "n1")
	if err != nil {
		t.Fatalf("get node detail: %v", err)
	}
	if detail.View.Detail == nil || detail.View.Detail.NodeID != "n1" {
		t.Fatalf("missing detail for n1: %+v", detail.View)
	}
	if detail.View.Detail.Detail != "PRIVATE DETAIL 1 must not leak in summary" {
		t.Fatalf("unexpected detail: %q", detail.View.Detail.Detail)
	}
	detailJSON, _ := json.Marshal(detail.View)
	if strings.Contains(string(detailJSON), "secret-body") {
		t.Fatalf("detail view leaked raw ref content: %s", detailJSON)
	}

	// Ref content: full, then truncated.
	rc, err := svc.GetRefContent(ctx, actor, "task-1", "n1", ref1, 0)
	if err != nil {
		t.Fatalf("get ref content: %v", err)
	}
	if rc.Content != rawBody || rc.Truncated || rc.TotalBytes != len(rawBody) || rc.Bytes != len(rawBody) {
		t.Fatalf("unexpected full ref content result: %+v", rc)
	}
	rcSmall, err := svc.GetRefContent(ctx, actor, "task-1", "n1", ref1, 5)
	if err != nil {
		t.Fatalf("get truncated ref content: %v", err)
	}
	if !rcSmall.Truncated || rcSmall.Content != rawBody[:5] || rcSmall.MaxBytes != 5 || rcSmall.TotalBytes != len(rawBody) {
		t.Fatalf("unexpected truncated ref content result: %+v", rcSmall)
	}

	// Restart: reopen the same DB + archive directory; metadata and ref recover.
	if err := be.Close(); err != nil {
		t.Fatalf("close backend: %v", err)
	}
	be2, svc2, refs2 := openTaskCanvasTestService(t, dbPath, archiveDir, nil, TaskCanvasOptions{})
	defer be2.Close()

	gotTask, err := svc2.GetTask(ctx, actor, "task-1")
	if err != nil {
		t.Fatalf("get task after restart: %v", err)
	}
	if gotTask.Version != task.Version+4 { // add n1/n2, update n1, append ref n2
		t.Fatalf("task version not persisted: got %d want %d", gotTask.Version, task.Version+4)
	}
	gotDetail, err := svc2.GetNodeDetail(ctx, actor, "task-1", "n1")
	if err != nil {
		t.Fatalf("detail after restart: %v", err)
	}
	if gotDetail.View.Detail == nil || gotDetail.View.Detail.Status != CanvasStatusDone || gotDetail.View.Detail.Version != 2 {
		t.Fatalf("node state not persisted: %+v", gotDetail.View.Detail)
	}
	if gotDetail.View.Detail.Detail != "PRIVATE DETAIL 1 must not leak in summary" {
		t.Fatalf("detail content not persisted: %+v", gotDetail.View.Detail)
	}
	rc2, err := svc2.GetRefContent(ctx, actor, "task-1", "n1", ref1, 0)
	if err != nil {
		t.Fatalf("ref content after restart: %v", err)
	}
	if rc2.Content != rawBody {
		t.Fatalf("ref content mismatch after restart")
	}
	if _, err := refs2.Stat(ctx, ref2); err != nil {
		t.Fatalf("second ref should persist: %v", err)
	}
}

// ------------------------------------------------------------------
// Tenant / owner / guessing isolation
// ------------------------------------------------------------------

func TestTaskCanvasTenantIsolationAndGuessing(t *testing.T) {
	dir := t.TempDir()
	be, svc, refs := openTaskCanvasTestService(t, filepath.Join(dir, "lims.sqlite"), filepath.Join(dir, "archive"), nil, TaskCanvasOptions{})
	defer be.Close()
	ctx := context.Background()
	a, a2, b := canvasTestActorA(), canvasTestActorA2(), canvasTestActorB()

	secretRef := putTaskCanvasTestRef(t, refs, "tenant-a secret output")
	if _, err := svc.CreateTask(ctx, a, CreateTaskRequest{TaskID: "same-id"}); err != nil {
		t.Fatalf("create task a: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "same-id", CanvasNode{NodeID: "n1", Summary: "tenant-a node", Detail: "tenant-a detail", Refs: []string{secretRef}}); err != nil {
		t.Fatalf("add node a: %v", err)
	}

	// Cross-tenant every operation is indistinguishable from not found.
	if _, err := svc.GetTask(ctx, b, "same-id"); !IsTaskCanvasCode(err, TaskCanvasCodeTaskNotFound) {
		t.Fatalf("tenant B get task: want task_not_found, got %v", err)
	}
	if _, err := svc.GetView(ctx, b, "same-id", CanvasViewOptions{}); !IsTaskCanvasCode(err, TaskCanvasCodeTaskNotFound) {
		t.Fatalf("tenant B view: want task_not_found, got %v", err)
	}
	if _, err := svc.AddNode(ctx, b, "same-id", CanvasNode{NodeID: "evil", Summary: "x"}); !IsTaskCanvasCode(err, TaskCanvasCodeTaskNotFound) {
		t.Fatalf("tenant B add node: want task_not_found, got %v", err)
	}
	if _, err := svc.UpdateNodeStatus(ctx, b, "same-id", "n1", CanvasStatusDone, 0); !IsTaskCanvasCode(err, TaskCanvasCodeTaskNotFound) {
		t.Fatalf("tenant B update: want task_not_found, got %v", err)
	}
	if _, err := svc.AppendRef(ctx, b, "same-id", "n1", secretRef); !IsTaskCanvasCode(err, TaskCanvasCodeTaskNotFound) {
		t.Fatalf("tenant B append ref: want task_not_found, got %v", err)
	}
	if _, err := svc.GetRefContent(ctx, b, "same-id", "n1", secretRef, 0); !IsTaskCanvasCode(err, TaskCanvasCodeTaskNotFound) {
		t.Fatalf("tenant B read ref: want task_not_found, got %v", err)
	}
	if _, err := svc.DeleteTask(ctx, b, "same-id"); !IsTaskCanvasCode(err, TaskCanvasCodeTaskNotFound) {
		t.Fatalf("tenant B delete: want task_not_found, got %v", err)
	}

	// Same tenant, private task, different user: hidden.
	if _, err := svc.GetTask(ctx, a2, "same-id"); !IsTaskCanvasCode(err, TaskCanvasCodeTaskNotFound) {
		t.Fatalf("same-tenant private get: want task_not_found, got %v", err)
	}
	if _, err := svc.GetView(ctx, a2, "same-id", CanvasViewOptions{}); !IsTaskCanvasCode(err, TaskCanvasCodeTaskNotFound) {
		t.Fatalf("same-tenant private view: want task_not_found, got %v", err)
	}
	if _, err := svc.GetRefContent(ctx, a2, "same-id", "n1", secretRef, 0); !IsTaskCanvasCode(err, TaskCanvasCodeTaskNotFound) {
		t.Fatalf("same-tenant private ref: want task_not_found, got %v", err)
	}

	// Tenant B may reuse the same task_id; no cross-tenant collision / leak.
	if _, err := svc.CreateTask(ctx, b, CreateTaskRequest{TaskID: "same-id"}); err != nil {
		t.Fatalf("tenant B create same task_id should be allowed: %v", err)
	}
	if _, err := svc.AddNode(ctx, b, "same-id", CanvasNode{NodeID: "n1", Summary: "tenant-b node"}); err != nil {
		t.Fatalf("tenant B own node: %v", err)
	}
	aView, err := svc.GetView(ctx, a, "same-id", CanvasViewOptions{})
	if err != nil {
		t.Fatalf("tenant A view after B writes: %v", err)
	}
	if len(aView.View.Nodes) != 1 || aView.View.Nodes[0].Summary != "tenant-a node" {
		t.Fatalf("tenant A canvas polluted: %+v", aView.View.Nodes)
	}
	if _, err := svc.CreateTask(ctx, a, CreateTaskRequest{TaskID: "same-id"}); !IsTaskCanvasCode(err, TaskCanvasCodeTaskExists) {
		t.Fatalf("duplicate task in same tenant: want task_exists, got %v", err)
	}

	// Guess node id within own task / from another task.
	if _, err := svc.GetNodeDetail(ctx, a, "same-id", "missing-node"); !IsTaskCanvasCode(err, TaskCanvasCodeNodeNotFound) {
		t.Fatalf("guess node: want node_not_found, got %v", err)
	}
	if _, err := svc.CreateTask(ctx, a, CreateTaskRequest{TaskID: "task-2"}); err != nil {
		t.Fatalf("create task-2: %v", err)
	}
	if _, err := svc.GetNodeDetail(ctx, a, "task-2", "n1"); !IsTaskCanvasCode(err, TaskCanvasCodeNodeNotFound) {
		t.Fatalf("cross-task node guess: want node_not_found, got %v", err)
	}
	if _, err := svc.GetRefContent(ctx, a, "same-id", "missing-node", secretRef, 0); !IsTaskCanvasCode(err, TaskCanvasCodeNodeNotFound) {
		t.Fatalf("guess node ref: want node_not_found, got %v", err)
	}
	// Ref exists in global content-addressed pool but is not attached to another node.
	if _, err := svc.AddNode(ctx, a, "same-id", CanvasNode{NodeID: "n2", Summary: "no ref"}); err != nil {
		t.Fatalf("add n2: %v", err)
	}
	if _, err := svc.GetRefContent(ctx, a, "same-id", "n2", secretRef, 0); !IsTaskCanvasCode(err, TaskCanvasCodeRefNotAttached) {
		t.Fatalf("unattached ref guess: want ref_not_found, got %v", err)
	}

	// Tenant-visible task: same-tenant non-owner may read, never write; public still not cross-tenant.
	if _, err := svc.CreateTask(ctx, a, CreateTaskRequest{TaskID: "tenant-visible", Visibility: VisTenant}); err != nil {
		t.Fatalf("create tenant-visible: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "tenant-visible", CanvasNode{NodeID: "v1", Summary: "shared"}); err != nil {
		t.Fatalf("add tenant-visible node: %v", err)
	}
	if _, err := svc.GetView(ctx, a2, "tenant-visible", CanvasViewOptions{}); err != nil {
		t.Fatalf("same-tenant non-owner should read tenant-visible: %v", err)
	}
	if _, err := svc.AddNode(ctx, a2, "tenant-visible", CanvasNode{NodeID: "v2", Summary: "x"}); !IsTaskCanvasCode(err, TaskCanvasCodeForbidden) {
		t.Fatalf("non-owner write tenant-visible: want forbidden, got %v", err)
	}
	if _, err := svc.DeleteTask(ctx, a2, "tenant-visible"); !IsTaskCanvasCode(err, TaskCanvasCodeForbidden) {
		t.Fatalf("non-owner delete tenant-visible: want forbidden, got %v", err)
	}
	if _, err := svc.CreateTask(ctx, a, CreateTaskRequest{TaskID: "public-task", Visibility: VisPublic}); err != nil {
		t.Fatalf("create public: %v", err)
	}
	if _, err := svc.GetTask(ctx, b, "public-task"); !IsTaskCanvasCode(err, TaskCanvasCodeTaskNotFound) {
		t.Fatalf("public task must never cross tenant: want task_not_found, got %v", err)
	}
}

// ------------------------------------------------------------------
// Validation, DAG errors, detail requirements, cycle detection
// ------------------------------------------------------------------

func TestTaskCanvasValidationAndDAG(t *testing.T) {
	dir := t.TempDir()
	be, svc, refs := openTaskCanvasTestService(t, filepath.Join(dir, "lims.sqlite"), filepath.Join(dir, "archive"), nil, TaskCanvasOptions{})
	defer be.Close()
	ctx := context.Background()
	a := canvasTestActorA()

	if _, err := svc.CreateTask(ctx, a, CreateTaskRequest{TaskID: "bad id!"}); !IsTaskCanvasCode(err, TaskCanvasCodeInvalidTaskID) {
		t.Fatalf("bad task id: %v", err)
	}
	if _, err := svc.CreateTask(ctx, a, CreateTaskRequest{TaskID: "t-val", Visibility: Visibility("weird")}); !IsTaskCanvasCode(err, TaskCanvasCodeInvalidVisibility) {
		t.Fatalf("bad visibility: %v", err)
	}
	if _, err := svc.CreateTask(ctx, a, CreateTaskRequest{TaskID: "t-val"}); err != nil {
		t.Fatalf("create t-val: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "t-val", CanvasNode{NodeID: "bad node!"}); !IsTaskCanvasCode(err, TaskCanvasCodeInvalidNodeID) {
		t.Fatalf("bad node id: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "t-val", CanvasNode{NodeID: "dup", Summary: "first"}); err != nil {
		t.Fatalf("add dup: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "t-val", CanvasNode{NodeID: "dup", Summary: "second"}); !IsTaskCanvasCode(err, TaskCanvasCodeDuplicateNode) {
		t.Fatalf("duplicate node: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "t-val", CanvasNode{NodeID: "p", ParentID: "nope"}); !IsTaskCanvasCode(err, TaskCanvasCodeUnknownParent) {
		t.Fatalf("unknown parent: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "t-val", CanvasNode{NodeID: "p", ParentID: "p"}); !IsTaskCanvasCode(err, TaskCanvasCodeSelfReference) {
		t.Fatalf("self parent: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "t-val", CanvasNode{NodeID: "d", DependsOn: []string{"nope"}}); !IsTaskCanvasCode(err, TaskCanvasCodeUnknownDependency) {
		t.Fatalf("unknown dependency: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "t-val", CanvasNode{NodeID: "d", DependsOn: []string{"d"}}); !IsTaskCanvasCode(err, TaskCanvasCodeSelfReference) {
		t.Fatalf("self dependency: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "t-val", CanvasNode{NodeID: "badstatus", Status: CanvasNodeStatus("weird")}); !IsTaskCanvasCode(err, TaskCanvasCodeInvalidStatus) {
		t.Fatalf("invalid status: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "t-val", CanvasNode{NodeID: "badref", Refs: []string{"../../etc/passwd"}}); !IsTaskCanvasCode(err, TaskCanvasCodeInvalidRef) {
		t.Fatalf("invalid ref: %v", err)
	}
	missingRef := "lims://local/" + strings.Repeat("a", 32)
	if _, err := svc.AddNode(ctx, a, "t-val", CanvasNode{NodeID: "dangling", Refs: []string{missingRef}}); !IsTaskCanvasCode(err, TaskCanvasCodeDanglingRef) {
		t.Fatalf("dangling ref on add node: %v", err)
	}
	if _, err := svc.AppendRef(ctx, a, "t-val", "dup", missingRef); !IsTaskCanvasCode(err, TaskCanvasCodeDanglingRef) {
		t.Fatalf("dangling ref on append: %v", err)
	}
	if _, err := svc.AppendRef(ctx, a, "t-val", "missing", putTaskCanvasTestRef(t, refs, "x")); !IsTaskCanvasCode(err, TaskCanvasCodeNodeNotFound) {
		t.Fatalf("append unknown node: %v", err)
	}
	if _, err := svc.UpdateNodeStatus(ctx, a, "t-val", "missing", CanvasStatusDone, 0); !IsTaskCanvasCode(err, TaskCanvasCodeNodeNotFound) {
		t.Fatalf("update unknown node: %v", err)
	}

	if _, err := svc.GetView(ctx, a, "t-val", CanvasViewOptions{Expand: CanvasExpandDetail}); !IsTaskCanvasCode(err, TaskCanvasCodeDetailNodeRequired) {
		t.Fatalf("detail without node: %v", err)
	}
	if _, err := svc.GetView(ctx, a, "t-val", CanvasViewOptions{Expand: CanvasExpandMode("bogus")}); !IsTaskCanvasCode(err, TaskCanvasCodeInvalidExpandMode) {
		t.Fatalf("invalid expand: %v", err)
	}
	if _, err := svc.GetView(ctx, a, "t-val", CanvasViewOptions{Expand: CanvasExpandDetail, NodeID: "nope"}); !IsTaskCanvasCode(err, TaskCanvasCodeNodeNotFound) {
		t.Fatalf("detail unknown node: %v", err)
	}

	// Illegal cycle persisted directly in metadata must be rejected on next read.
	if _, err := svc.AddNode(ctx, a, "t-val", CanvasNode{NodeID: "c2", DependsOn: []string{"dup"}}); err != nil {
		t.Fatalf("add c2: %v", err)
	}
	if _, err := svc.db.ExecContext(ctx, `UPDATE task_canvas_nodes SET depends_on = '["c2"]' WHERE task_id = 't-val' AND node_id = 'dup'`); err != nil {
		t.Fatalf("inject cycle: %v", err)
	}
	if _, err := svc.GetView(ctx, a, "t-val", CanvasViewOptions{}); !IsTaskCanvasCode(err, TaskCanvasCodeCycleDetected) {
		t.Fatalf("cycle snapshot: want cycle_detected, got %v", err)
	}
}

// ------------------------------------------------------------------
// Concurrency (run with -race too)
// ------------------------------------------------------------------

func TestTaskCanvasConcurrency(t *testing.T) {
	dir := t.TempDir()
	be, svc, refs := openTaskCanvasTestService(t, filepath.Join(dir, "lims.sqlite"), filepath.Join(dir, "archive"), nil, TaskCanvasOptions{})
	defer be.Close()
	ctx := context.Background()
	a := canvasTestActorA()

	if _, err := svc.CreateTask(ctx, a, CreateTaskRequest{TaskID: "race-task"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "race-task", CanvasNode{NodeID: "n1", Summary: "race"}); err != nil {
		t.Fatalf("add node: %v", err)
	}

	const workers = 8
	var wg sync.WaitGroup
	errs := make([]error, workers)
	statuses := []CanvasNodeStatus{CanvasStatusRunning, CanvasStatusDone, CanvasStatusBlocked, CanvasStatusFailed, CanvasStatusPending, CanvasStatusRunning, CanvasStatusDone, CanvasStatusCancelled}
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = svc.UpdateNodeStatus(ctx, a, "race-task", "n1", statuses[i], 1)
		}(i)
	}
	wg.Wait()
	successes := 0
	conflicts := 0
	for _, err := range errs {
		if err == nil {
			successes++
			continue
		}
		if IsTaskCanvasCode(err, TaskCanvasCodeVersionConflict) {
			conflicts++
			continue
		}
		t.Fatalf("unexpected concurrent update error: %v", err)
	}
	if successes != 1 || conflicts != workers-1 {
		t.Fatalf("optimistic concurrency: want 1 success/%d conflicts, got %d/%d", workers-1, successes, conflicts)
	}
	detail, err := svc.GetNodeDetail(ctx, a, "race-task", "n1")
	if err != nil || detail.View.Detail == nil || detail.View.Detail.Version != 2 {
		t.Fatalf("unexpected node after concurrent status updates: %+v err=%v", detail, err)
	}

	// Concurrent AppendRef with distinct refs: all serialize without lost updates.
	const refWorkers = 10
	refsList := make([]string, refWorkers)
	for i := range refsList {
		refsList[i] = putTaskCanvasTestRef(t, refs, fmt.Sprintf("concurrent-body-%d", i))
	}
	for i := 0; i < refWorkers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, err := svc.AppendRef(ctx, a, "race-task", "n1", refsList[i]); err != nil {
				t.Errorf("concurrent append ref %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	detail, err = svc.GetNodeDetail(ctx, a, "race-task", "n1")
	if err != nil {
		t.Fatalf("detail after concurrent refs: %v", err)
	}
	if detail.View.Detail == nil || detail.View.Detail.RefCount != refWorkers {
		t.Fatalf("lost refs under concurrency: ref_count=%v", detail.View.Detail)
	}
	if detail.View.Detail.Version != 2+refWorkers {
		t.Fatalf("lost version bumps under concurrency: version=%d", detail.View.Detail.Version)
	}
	// Read concurrently with writes to exercise -race.
	var rwg sync.WaitGroup
	for i := 0; i < 6; i++ {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			_, _ = svc.GetView(ctx, a, "race-task", CanvasViewOptions{Expand: CanvasExpandSummary, MaxNodes: 5})
		}()
	}
	rwg.Wait()
}

// ------------------------------------------------------------------
// Delete / shared ref counting / expiry cleanup
// ------------------------------------------------------------------

func TestTaskCanvasDeleteCleanupAndRefCount(t *testing.T) {
	dir := t.TempDir()
	be, svc, refs := openTaskCanvasTestService(t, filepath.Join(dir, "lims.sqlite"), filepath.Join(dir, "archive"), nil, TaskCanvasOptions{})
	defer be.Close()
	ctx := context.Background()
	a, b := canvasTestActorA(), canvasTestActorB()

	shared := putTaskCanvasTestRef(t, refs, "shared body")
	if _, err := svc.CreateTask(ctx, a, CreateTaskRequest{TaskID: "del-1"}); err != nil {
		t.Fatalf("create del-1: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "del-1", CanvasNode{NodeID: "n1", Summary: "one", Refs: []string{shared}}); err != nil {
		t.Fatalf("add del-1 node: %v", err)
	}
	if _, err := svc.CreateTask(ctx, a, CreateTaskRequest{TaskID: "del-2"}); err != nil {
		t.Fatalf("create del-2: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "del-2", CanvasNode{NodeID: "m1", Summary: "two", Refs: []string{shared}}); err != nil {
		t.Fatalf("add del-2 node: %v", err)
	}

	res1, err := svc.DeleteTask(ctx, a, "del-1")
	if err != nil {
		t.Fatalf("delete del-1: %v", err)
	}
	if res1.DeletedNodes != 1 || res1.KeptSharedRefs != 1 || res1.DeletedRefs != 0 {
		t.Fatalf("unexpected delete result shared: %+v", res1)
	}
	if _, err := refs.Stat(ctx, shared); err != nil {
		t.Fatalf("shared ref must remain after deleting first task: %v", err)
	}
	var orphanNodes, orphanRefs int
	if err := svc.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM task_canvas_nodes WHERE tenant_id = ? AND task_id = 'del-1'`, a.TenantID).Scan(&orphanNodes); err != nil || orphanNodes != 0 {
		t.Fatalf("orphan nodes remain: %d err=%v", orphanNodes, err)
	}
	if err := svc.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM task_canvas_refs WHERE tenant_id = ? AND task_id = 'del-1'`, a.TenantID).Scan(&orphanRefs); err != nil || orphanRefs != 0 {
		t.Fatalf("orphan ref rows remain: %d err=%v", orphanRefs, err)
	}
	rc, err := svc.GetRefContent(ctx, a, "del-2", "m1", shared, 0)
	if err != nil || rc.Content != "shared body" {
		t.Fatalf("shared ref unreadable from remaining task: %+v err=%v", rc, err)
	}

	res2, err := svc.DeleteTask(ctx, a, "del-2")
	if err != nil {
		t.Fatalf("delete del-2: %v", err)
	}
	if res2.DeletedRefs != 1 || res2.KeptSharedRefs != 0 {
		t.Fatalf("unexpected delete result last: %+v", res2)
	}
	if _, err := refs.Stat(ctx, shared); err == nil {
		t.Fatalf("last reference deletion must remove RefStore object")
	}
	if _, err := svc.GetTask(ctx, a, "del-2"); !IsTaskCanvasCode(err, TaskCanvasCodeTaskNotFound) {
		t.Fatalf("deleted task still visible: %v", err)
	}

	// Expiry cleanup is explicit, actor-scoped, and leaves future/other-tenant tasks.
	past := time.Now().Add(-time.Hour)
	future := time.Now().Add(time.Hour)
	if _, err := svc.CreateTask(ctx, a, CreateTaskRequest{TaskID: "expired-a", ExpiresAt: &past}); err != nil {
		t.Fatalf("create expired-a: %v", err)
	}
	if _, err := svc.AddNode(ctx, a, "expired-a", CanvasNode{NodeID: "e1", Summary: "expired"}); err != nil {
		t.Fatalf("add expired node: %v", err)
	}
	if _, err := svc.CreateTask(ctx, a, CreateTaskRequest{TaskID: "future-a", ExpiresAt: &future}); err != nil {
		t.Fatalf("create future-a: %v", err)
	}
	if _, err := svc.CreateTask(ctx, b, CreateTaskRequest{TaskID: "expired-b", ExpiresAt: &past}); err != nil {
		t.Fatalf("create expired-b: %v", err)
	}
	cleanRes, err := svc.CleanupExpired(ctx, a, time.Now())
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if !reflect.DeepEqual(cleanRes.DeletedTasks, []string{"expired-a"}) || cleanRes.DeletedNodes != 1 {
		t.Fatalf("unexpected cleanup result: %+v", cleanRes)
	}
	if _, err := svc.GetTask(ctx, a, "expired-a"); !IsTaskCanvasCode(err, TaskCanvasCodeTaskNotFound) {
		t.Fatalf("expired task not removed: %v", err)
	}
	if _, err := svc.GetTask(ctx, a, "future-a"); err != nil {
		t.Fatalf("future task must remain: %v", err)
	}
	if _, err := svc.GetTask(ctx, b, "expired-b"); err != nil {
		t.Fatalf("other tenant expired task must remain untouched: %v", err)
	}
	// No-op cleanup when nothing is due.
	cleanAgain, err := svc.CleanupExpired(ctx, a, time.Now())
	if err != nil || len(cleanAgain.DeletedTasks) != 0 {
		t.Fatalf("second cleanup should be no-op: %+v err=%v", cleanAgain, err)
	}
}

// ------------------------------------------------------------------
// Ref corruption / missing / unsupported backends / default-off regression
// ------------------------------------------------------------------

func TestTaskCanvasRefIntegrityErrors(t *testing.T) {
	dir := t.TempDir()
	be, svc, refs := openTaskCanvasTestService(t, filepath.Join(dir, "lims.sqlite"), filepath.Join(dir, "archive"), nil, TaskCanvasOptions{})
	defer be.Close()
	ctx := context.Background()
	a := canvasTestActorA()

	if _, err := svc.CreateTask(ctx, a, CreateTaskRequest{TaskID: "integrity"}); err != nil {
		t.Fatalf("create: %v", err)
	}

	missingBodyRef := putTaskCanvasTestRef(t, refs, "will-disappear")
	badRef := putTaskCanvasTestRef(t, refs, "will-be-corrupted")
	if _, err := svc.AddNode(ctx, a, "integrity", CanvasNode{NodeID: "n1", Refs: []string{missingBodyRef, badRef}}); err != nil {
		t.Fatalf("add node: %v", err)
	}

	// Missing body -> ref_missing, nil result (no empty string masquerade).
	if err := refs.Delete(ctx, missingBodyRef); err != nil {
		t.Fatalf("delete ref file: %v", err)
	}
	rc, err := svc.GetRefContent(ctx, a, "integrity", "n1", missingBodyRef, 0)
	if !IsTaskCanvasCode(err, TaskCanvasCodeRefMissing) || rc != nil {
		t.Fatalf("missing body: want ref_missing/nil, got %+v err=%v", rc, err)
	}

	// Corrupted body with same length -> ref_corrupted.
	corruptPath, err := refs.refToPath(badRef)
	if err != nil {
		t.Fatalf("ref path: %v", err)
	}
	if err := os.WriteFile(corruptPath, []byte(strings.Repeat("X", len("will-be-corrupted"))), 0o644); err != nil {
		t.Fatalf("corrupt ref file: %v", err)
	}
	rc, err = svc.GetRefContent(ctx, a, "integrity", "n1", badRef, 0)
	if !IsTaskCanvasCode(err, TaskCanvasCodeRefCorrupted) || rc != nil {
		t.Fatalf("corrupted body: want ref_corrupted/nil, got %+v err=%v", rc, err)
	}
}

func TestTaskCanvasBackendUnsupportedAndNilRefStore(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"qdrant", "qdrant-v2", "pgvector"} {
		be := fakeTaskCanvasBackend{name: name}
		if _, err := NewTaskCanvasService(ctx, be, nil, TaskCanvasOptions{}); !IsTaskCanvasCode(err, TaskCanvasCodeBackendUnsupported) {
			t.Fatalf("backend %q: want backend_unsupported, got %v", name, err)
		}
	}
	if _, err := NewTaskCanvasService(ctx, nil, nil, TaskCanvasOptions{}); !IsTaskCanvasCode(err, TaskCanvasCodeBackendUnsupported) {
		t.Fatalf("nil backend: want backend_unsupported, got %v", err)
	}
	if _, err := NewTaskCanvasPGService(ctx, nil, nil, TaskCanvasOptions{}); !IsTaskCanvasCode(err, TaskCanvasCodeBackendUnsupported) {
		t.Fatalf("nil PG db: want backend_unsupported, got %v", err)
	}

	// SQLite + nil RefStore: metadata-only operations work; ref operations fail explicitly.
	dir := t.TempDir()
	be, svc, _ := openTaskCanvasTestService(t, filepath.Join(dir, "lims.sqlite"), filepath.Join(dir, "archive"), nil, TaskCanvasOptions{})
	defer be.Close()
	// Rebuild with nil refstore to prove explicit failure.
	svcNilRefs, err := NewTaskCanvasService(ctx, be, nil, TaskCanvasOptions{})
	if err != nil {
		t.Fatalf("nil refstore service: %v", err)
	}
	a := canvasTestActorA()
	if _, err := svcNilRefs.CreateTask(ctx, a, CreateTaskRequest{TaskID: "meta-only"}); err != nil {
		t.Fatalf("create meta-only: %v", err)
	}
	if _, err := svcNilRefs.AddNode(ctx, a, "meta-only", CanvasNode{NodeID: "n1", Summary: "ok"}); err != nil {
		t.Fatalf("add metadata node: %v", err)
	}
	ref := putTaskCanvasTestRef(t, svc.refs, "body")
	if _, err := svcNilRefs.AppendRef(ctx, a, "meta-only", "n1", ref); !IsTaskCanvasCode(err, TaskCanvasCodeRefStoreUnavailable) {
		t.Fatalf("nil refstore append: want ref_store_unavailable, got %v", err)
	}
}

type fakeTaskCanvasBackend struct {
	StorageBackend
	name string
}

func (f fakeTaskCanvasBackend) Name() string { return f.name }

func TestTaskCanvasLegacySwitchOffZeroChange(t *testing.T) {
	dir := t.TempDir()
	be, svc, _ := openTaskCanvasTestService(t, filepath.Join(dir, "lims.sqlite"), filepath.Join(dir, "archive"), nil, TaskCanvasOptions{})
	defer be.Close()

	beforeHooks := len(routeHooks)
	_ = be
	srv := NewAPIServer(&Profile{Profile: TierSolo, StorageBackend: BackendSQLite}, be)
	handler := srv.Handler()
	if len(routeHooks) != beforeHooks {
		t.Fatalf("default-off handler must not touch routeHooks: %d -> %d", beforeHooks, len(routeHooks))
	}
	req := httptest.NewRequest(http.MethodGet, "/task-canvas/tasks/x", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("task canvas route should be absent by default, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Explicit EnableTaskCanvas adds exactly one hook; restore global routeHooks after test.
	EnableTaskCanvas(svc)
	defer func() { routeHooks = routeHooks[:beforeHooks] }()
	if len(routeHooks) != beforeHooks+1 {
		t.Fatalf("EnableTaskCanvas should append one hook: %d -> %d", beforeHooks, len(routeHooks))
	}
	srv2 := NewAPIServer(&Profile{Profile: TierSolo, StorageBackend: BackendSQLite}, be)
	h2 := srv2.Handler()
	req2 := httptest.NewRequest(http.MethodGet, "/task-canvas/tasks/x", nil)
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("enabled route without identity should 401, got %d body=%s", rec2.Code, rec2.Body.String())
	}
	// Unknown error wrapper sanity.
	var tce *TaskCanvasError
	if !errors.As(taskCanvasErr(TaskCanvasCodeInvalidRequest, "x"), &tce) || tce.Code != TaskCanvasCodeInvalidRequest {
		t.Fatalf("TaskCanvasError errors.As failed")
	}
}
