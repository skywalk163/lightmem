package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type canvasHTTPTestClient struct {
	t     *testing.T
	h     http.Handler
	token string
}

func (c canvasHTTPTestClient) do(method, path string, body any) (int, map[string]any, string) {
	c.t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(body)
		if err != nil {
			c.t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	raw := rec.Body.String()
	var decoded map[string]any
	_ = json.Unmarshal([]byte(raw), &decoded)
	return rec.Code, decoded, raw
}

func canvasHTTPTestCode(decoded map[string]any) string {
	if decoded == nil {
		return ""
	}
	if code, ok := decoded["code"].(string); ok {
		return code
	}
	return ""
}

// TestTaskCanvasHTTPAuthIsolationAndFlow drives the real HTTP path through AuthMiddleware +
// RequireIdentity with bearer tokens, checking tenant isolation, body spoofing, bounded views,
// ref drill-down, structured errors, mutation concurrency, delete and cleanup.
func TestTaskCanvasHTTPAuthIsolationAndFlow(t *testing.T) {
	dir := t.TempDir()
	be, svc, refs := openTaskCanvasTestService(t, filepath.Join(dir, "lims.sqlite"), filepath.Join(dir, "archive"), nil, TaskCanvasOptions{})
	defer be.Close()
	resetAuthState(t)
	InitAgentTokens(map[string]AgentIdentity{
		"tok-a": {AgentID: "agent-a", UserID: "alice", TenantID: "tenant-a"},
		"tok-c": {AgentID: "agent-c", UserID: "carol", TenantID: "tenant-a"},
		"tok-b": {AgentID: "agent-b", UserID: "bob", TenantID: "tenant-b"},
	})

	mux := http.NewServeMux()
	RegisterTaskCanvasHandlers(mux, svc)
	h := AuthMiddleware(RequireIdentity(mux))
	a := canvasHTTPTestClient{t: t, h: h, token: "tok-a"}
	a2 := canvasHTTPTestClient{t: t, h: h, token: "tok-c"}
	b := canvasHTTPTestClient{t: t, h: h, token: "tok-b"}
	anon := canvasHTTPTestClient{t: t, h: h}

	// Missing auth → 401 before handler.
	code, decoded, raw := anon.do(http.MethodPost, "/task-canvas/tasks", map[string]any{"task_id": "http-task"})
	if code != http.StatusUnauthorized {
		t.Fatalf("missing token want 401, got %d raw=%s", code, raw)
	}
	_ = decoded

	rawText := "HTTP RAW OUTPUT " + strings.Repeat("payload-", 80)
	ref1 := putTaskCanvasTestRef(t, refs, rawText)
	ref2 := putTaskCanvasTestRef(t, refs, "second-http-ref")
	secretDetail := "HTTP PRIVATE DETAIL must stay out of summary"
	dangling := "lims://local/" + strings.Repeat("b", 32)

	// Create task while spoofing tenant_id/user_id in body: server identity must win.
	code, decoded, raw = a.do(http.MethodPost, "/task-canvas/tasks", map[string]any{
		"task_id": "http-task", "visibility": "private", "tenant_id": "tenant-b", "user_id": "mallory",
	})
	if code != http.StatusCreated {
		t.Fatalf("create task want 201, got %d raw=%s", code, raw)
	}
	taskObj, _ := decoded["task"].(map[string]any)
	if taskObj["tenant_id"] != "tenant-a" || taskObj["owner_id"] != "alice" || taskObj["visibility"] != "private" {
		t.Fatalf("server identity not enforced: %v", taskObj)
	}
	if taskObj["task_id"] != "http-task" || taskObj["updated_at"] == nil || taskObj["version"] == nil {
		t.Fatalf("task response missing required fields: %v", taskObj)
	}

	// Cross-tenant read/write → 404 task_not_found (existence not leaked).
	code, decoded, _ = b.do(http.MethodGet, "/task-canvas/tasks/http-task", nil)
	if code != http.StatusNotFound || canvasHTTPTestCode(decoded) != string(TaskCanvasCodeTaskNotFound) {
		t.Fatalf("tenant B GET: want 404 task_not_found, got %d %v", code, decoded)
	}
	code, decoded, _ = b.do(http.MethodPost, "/task-canvas/tasks/http-task/nodes", map[string]any{"node_id": "evil", "summary": "x"})
	if code != http.StatusNotFound || canvasHTTPTestCode(decoded) != string(TaskCanvasCodeTaskNotFound) {
		t.Fatalf("tenant B POST node: want 404 task_not_found, got %d %v", code, decoded)
	}
	// Same tenant non-owner on private task → 404.
	code, decoded, _ = a2.do(http.MethodGet, "/task-canvas/tasks/http-task", nil)
	if code != http.StatusNotFound || canvasHTTPTestCode(decoded) != string(TaskCanvasCodeTaskNotFound) {
		t.Fatalf("same-tenant private GET: want 404 task_not_found, got %d %v", code, decoded)
	}

	// Add node with spoofed scope + dangling ref rejection.
	code, decoded, raw = a.do(http.MethodPost, "/task-canvas/tasks/http-task/nodes", map[string]any{
		"node_id": "n1", "summary": "short http summary", "detail": secretDetail,
		"refs": []string{ref1}, "tenant_id": "tenant-b", "scope": map[string]any{"tenant_id": "tenant-b"},
	})
	if code != http.StatusCreated {
		t.Fatalf("add node want 201, got %d raw=%s", code, raw)
	}
	nodeObj, _ := decoded["node"].(map[string]any)
	nodeScope, _ := nodeObj["scope"].(map[string]any)
	if nodeScope["tenant_id"] != "tenant-a" {
		t.Fatalf("node scope spoof accepted: %v", nodeScope)
	}
	code, decoded, _ = a.do(http.MethodPost, "/task-canvas/tasks/http-task/nodes", map[string]any{
		"node_id": "badref", "summary": "x", "refs": []string{dangling},
	})
	if code != http.StatusConflict || canvasHTTPTestCode(decoded) != string(TaskCanvasCodeDanglingRef) {
		t.Fatalf("dangling ref: want 409 dangling_ref, got %d %v", code, decoded)
	}

	// Summary view: bounded fields, no detail or raw body.
	code, decoded, raw = a.do(http.MethodGet, "/task-canvas/tasks/http-task/view?expand=summary", nil)
	if code != http.StatusOK {
		t.Fatalf("summary view want 200, got %d raw=%s", code, raw)
	}
	if strings.Contains(raw, secretDetail) || strings.Contains(raw, "payload-") {
		t.Fatalf("summary view leaked detail/raw body: %s", raw)
	}
	if !strings.Contains(raw, `"node_id":"n1"`) || !strings.Contains(raw, `"ref_count":1`) {
		t.Fatalf("summary view missing node/ref index: %s", raw)
	}
	code, decoded, raw2 := a.do(http.MethodGet, "/task-canvas/tasks/http-task/view?expand=summary", nil)
	if code != http.StatusOK || raw2 != raw {
		t.Fatalf("summary view not byte-deterministic: %q vs %q", raw, raw2)
	}
	_ = decoded

	// Detail view: one node, detail present, raw ref body absent.
	code, decoded, raw = a.do(http.MethodGet, "/task-canvas/tasks/http-task/nodes/n1", nil)
	if code != http.StatusOK || !strings.Contains(raw, secretDetail) {
		t.Fatalf("detail view want 200 + detail, got %d raw=%s", code, raw)
	}
	if strings.Contains(raw, "payload-") {
		t.Fatalf("detail view leaked raw ref body: %s", raw)
	}
	code, decoded, _ = a.do(http.MethodGet, "/task-canvas/tasks/http-task/view?expand=detail", nil)
	if code != http.StatusBadRequest || canvasHTTPTestCode(decoded) != string(TaskCanvasCodeDetailNodeRequired) {
		t.Fatalf("detail without node_id: want 400 detail_node_required, got %d %v", code, decoded)
	}
	code, decoded, _ = a.do(http.MethodGet, "/task-canvas/tasks/http-task/nodes/missing", nil)
	if code != http.StatusNotFound || canvasHTTPTestCode(decoded) != string(TaskCanvasCodeNodeNotFound) {
		t.Fatalf("missing node detail: want 404 node_not_found, got %d %v", code, decoded)
	}

	// Status update with optimistic version + ref append.
	code, decoded, raw = a.do(http.MethodPatch, "/task-canvas/tasks/http-task/nodes/n1/status", map[string]any{
		"status": "done", "expected_version": 1,
	})
	if code != http.StatusOK {
		t.Fatalf("patch status want 200, got %d raw=%s", code, raw)
	}
	code, decoded, _ = a.do(http.MethodPatch, "/task-canvas/tasks/http-task/nodes/n1/status", map[string]any{
		"status": "failed", "expected_version": 1,
	})
	if code != http.StatusConflict || canvasHTTPTestCode(decoded) != string(TaskCanvasCodeVersionConflict) {
		t.Fatalf("stale version: want 409 version_conflict, got %d %v", code, decoded)
	}
	code, decoded, raw = a.do(http.MethodPost, "/task-canvas/tasks/http-task/nodes/n1/refs", map[string]any{"ref": ref2})
	if code != http.StatusOK {
		t.Fatalf("append ref want 200, got %d raw=%s", code, raw)
	}

	// Ref drill-down: authorized full/truncated, unauthorized guess rejected.
	code, decoded, raw = a.do(http.MethodGet, "/task-canvas/tasks/http-task/nodes/n1/ref?ref="+url.QueryEscape(ref1), nil)
	if code != http.StatusOK {
		t.Fatalf("get ref want 200, got %d raw=%s", code, raw)
	}
	if decoded["content"] != rawText || decoded["truncated"] != false || decoded["total_bytes"].(float64) != float64(len(rawText)) {
		t.Fatalf("unexpected ref content response: %v", decoded)
	}
	code, decoded, raw = a.do(http.MethodGet, "/task-canvas/tasks/http-task/nodes/n1/ref?max_bytes=8&ref="+url.QueryEscape(ref1), nil)
	if code != http.StatusOK || decoded["truncated"] != true || decoded["content"] != rawText[:8] {
		t.Fatalf("truncated ref content: code=%d raw=%s", code, raw)
	}
	code, decoded, raw = a.do(http.MethodPost, "/task-canvas/tasks/http-task/nodes", map[string]any{"node_id": "n2", "summary": "no refs"})
	if code != http.StatusCreated {
		t.Fatalf("add n2 want 201, got %d raw=%s", code, raw)
	}
	code, decoded, raw = a.do(http.MethodGet, "/task-canvas/tasks/http-task/nodes/n2/ref?ref="+url.QueryEscape(ref1), nil)
	if code != http.StatusNotFound || canvasHTTPTestCode(decoded) != string(TaskCanvasCodeRefNotAttached) || strings.Contains(raw, `"content"`) {
		t.Fatalf("unattached ref: want 404 ref_not_found without content, got %d %s", code, raw)
	}
	code, decoded, raw = b.do(http.MethodGet, "/task-canvas/tasks/http-task/nodes/n1/ref?ref="+url.QueryEscape(ref1), nil)
	if code != http.StatusNotFound || canvasHTTPTestCode(decoded) != string(TaskCanvasCodeTaskNotFound) || strings.Contains(raw, "payload-") {
		t.Fatalf("cross-tenant ref read: want 404 task_not_found without content, got %d %s", code, raw)
	}

	// Corrupt/missing original ref via HTTP: explicit error, no empty content masquerade.
	code, _, raw = a.do(http.MethodPost, "/task-canvas/tasks/http-task/nodes/n1/refs", map[string]any{"ref": putTaskCanvasTestRef(t, refs, "will-vanish-http")})
	if code != http.StatusOK {
		t.Fatalf("append soon-missing ref: %d %s", code, raw)
	}
	view, err := svc.GetNodeDetail(context.Background(), canvasTestActorA(), "http-task", "n1")
	if err != nil {
		t.Fatalf("detail for missing ref: %v", err)
	}
	var missingRef string
	for _, r := range view.View.Detail.Refs {
		if r != ref1 && r != ref2 {
			missingRef = r
		}
	}
	if missingRef == "" {
		t.Fatalf("could not find appended ref in detail: %+v", view.View.Detail.Refs)
	}
	if err := refs.Delete(context.Background(), missingRef); err != nil {
		t.Fatalf("delete missing ref file: %v", err)
	}
	code, decoded, raw = a.do(http.MethodGet, "/task-canvas/tasks/http-task/nodes/n1/ref?ref="+url.QueryEscape(missingRef), nil)
	if code != http.StatusNotFound || canvasHTTPTestCode(decoded) != string(TaskCanvasCodeRefMissing) || strings.Contains(raw, `"content"`) {
		t.Fatalf("missing ref over HTTP: want 404 ref_missing without content, got %d %s", code, raw)
	}

	// Tenant-visible task: same-tenant other user reads, write forbidden; tenant B still hidden.
	code, _, raw = a.do(http.MethodPost, "/task-canvas/tasks", map[string]any{"task_id": "shared-tenant", "visibility": "tenant"})
	if code != http.StatusCreated {
		t.Fatalf("create tenant-visible: %d %s", code, raw)
	}
	code, _, raw = a.do(http.MethodPost, "/task-canvas/tasks/shared-tenant/nodes", map[string]any{"node_id": "s1", "summary": "shared"})
	if code != http.StatusCreated {
		t.Fatalf("add shared node: %d %s", code, raw)
	}
	code, _, raw = a2.do(http.MethodGet, "/task-canvas/tasks/shared-tenant/view?expand=summary", nil)
	if code != http.StatusOK {
		t.Fatalf("same-tenant read tenant-visible: %d %s", code, raw)
	}
	code, decoded, _ = a2.do(http.MethodPost, "/task-canvas/tasks/shared-tenant/nodes", map[string]any{"node_id": "s2", "summary": "x"})
	if code != http.StatusForbidden || canvasHTTPTestCode(decoded) != string(TaskCanvasCodeForbidden) {
		t.Fatalf("same-tenant write tenant-visible: want 403 forbidden, got %d %v", code, decoded)
	}
	code, decoded, _ = b.do(http.MethodGet, "/task-canvas/tasks/shared-tenant/view?expand=summary", nil)
	if code != http.StatusNotFound || canvasHTTPTestCode(decoded) != string(TaskCanvasCodeTaskNotFound) {
		t.Fatalf("tenant-visible cross-tenant: want 404 task_not_found, got %d %v", code, decoded)
	}

	// Delete + expired cleanup over HTTP.
	code, decoded, raw = a.do(http.MethodDelete, "/task-canvas/tasks/http-task", nil)
	if code != http.StatusOK || decoded["deleted"] != true {
		t.Fatalf("delete task: want 200 deleted=true, got %d %s", code, raw)
	}
	code, decoded, _ = a.do(http.MethodGet, "/task-canvas/tasks/http-task", nil)
	if code != http.StatusNotFound || canvasHTTPTestCode(decoded) != string(TaskCanvasCodeTaskNotFound) {
		t.Fatalf("deleted task GET: want 404 task_not_found, got %d %v", code, decoded)
	}
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	code, _, raw = a.do(http.MethodPost, "/task-canvas/tasks", map[string]any{"task_id": "exp-http", "expires_at": past})
	if code != http.StatusCreated {
		t.Fatalf("create expired task over HTTP: %d %s", code, raw)
	}
	code, decoded, raw = a.do(http.MethodPost, "/task-canvas/cleanup", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("cleanup: %d %s", code, raw)
	}
	deletedTasks, _ := decoded["deleted_tasks"].([]any)
	if len(deletedTasks) != 1 || deletedTasks[0] != "exp-http" {
		t.Fatalf("unexpected cleanup response: %s", raw)
	}
}
