package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ------------------------------------------------------------------
// T-1235: HTTP 接缝（默认关闭；由 main.go 显式 EnableTaskCanvas 开启）
//
// 路由（全部经认证上下文取 tenant/owner，不信任 body 中的 tenant_id/user_id）：
//   POST   /task-canvas/tasks
//   GET    /task-canvas/tasks/{task_id}
//   DELETE /task-canvas/tasks/{task_id}
//   GET    /task-canvas/tasks/{task_id}/view?expand=summary|detail&node_id=...
//   POST   /task-canvas/tasks/{task_id}/nodes
//   GET    /task-canvas/tasks/{task_id}/nodes/{node_id}
//   PATCH  /task-canvas/tasks/{task_id}/nodes/{node_id}/status
//   POST   /task-canvas/tasks/{task_id}/nodes/{node_id}/refs
//   GET    /task-canvas/tasks/{task_id}/nodes/{node_id}/ref?ref=...&max_bytes=...
//   POST   /task-canvas/cleanup
// ------------------------------------------------------------------

const taskCanvasCodeServiceUnavailable TaskCanvasErrorCode = "service_unavailable"

var activeTaskCanvasService *TaskCanvasService

// RegisterTaskCanvasHandlers 把画布路由注册到给定 mux（测试/嵌入用，显式传入 service）。
func RegisterTaskCanvasHandlers(mux *http.ServeMux, svc *TaskCanvasService) {
	if mux == nil {
		return
	}
	h := &taskCanvasHTTP{svc: svc}
	mux.HandleFunc("POST /task-canvas/tasks", h.createTask)
	mux.HandleFunc("GET /task-canvas/tasks/{task_id}", h.getTask)
	mux.HandleFunc("DELETE /task-canvas/tasks/{task_id}", h.deleteTask)
	mux.HandleFunc("GET /task-canvas/tasks/{task_id}/view", h.getView)
	mux.HandleFunc("POST /task-canvas/tasks/{task_id}/nodes", h.addNode)
	mux.HandleFunc("GET /task-canvas/tasks/{task_id}/nodes/{node_id}", h.getNodeDetail)
	mux.HandleFunc("PATCH /task-canvas/tasks/{task_id}/nodes/{node_id}/status", h.updateStatus)
	mux.HandleFunc("POST /task-canvas/tasks/{task_id}/nodes/{node_id}/refs", h.appendRef)
	mux.HandleFunc("GET /task-canvas/tasks/{task_id}/nodes/{node_id}/ref", h.getRefContent)
	mux.HandleFunc("POST /task-canvas/cleanup", h.cleanup)
}

// RegisterTaskCanvasRoutes 是 RegisterRoutes 接缝实现（读取 EnableTaskCanvas 绑定的 service）。
func RegisterTaskCanvasRoutes(mux *http.ServeMux) {
	RegisterTaskCanvasHandlers(mux, activeTaskCanvasService)
}

// EnableTaskCanvas 显式启用画布 HTTP 路由（默认不调用 ⇒ routeHooks 保持为空）。
func EnableTaskCanvas(svc *TaskCanvasService) {
	if svc == nil {
		return
	}
	activeTaskCanvasService = svc
	RegisterRoutes(RegisterTaskCanvasRoutes)
}

// TaskCanvasActiveService 返回当前绑定的 service（测试/诊断用）。
func TaskCanvasActiveService() *TaskCanvasService { return activeTaskCanvasService }

type taskCanvasHTTP struct {
	svc *TaskCanvasService
}

func taskCanvasHTTPStatus(code TaskCanvasErrorCode) int {
	switch code {
	case TaskCanvasCodeUnauthorized:
		return http.StatusUnauthorized
	case TaskCanvasCodeInvalidRequest, TaskCanvasCodeInvalidTaskID, TaskCanvasCodeInvalidNodeID,
		TaskCanvasCodeInvalidRef, TaskCanvasCodeInvalidStatus, TaskCanvasCodeInvalidExpandMode,
		TaskCanvasCodeDetailNodeRequired, TaskCanvasCodeInvalidVisibility, TaskCanvasCodeCleanupInvalidTime:
		return http.StatusBadRequest
	case TaskCanvasCodeTaskNotFound, TaskCanvasCodeNodeNotFound, TaskCanvasCodeRefNotAttached,
		TaskCanvasCodeRefMissing, TaskCanvasCodeTaskExpired:
		return http.StatusNotFound
	case TaskCanvasCodeForbidden:
		return http.StatusForbidden
	case TaskCanvasCodeTaskExists, TaskCanvasCodeDuplicateNode, TaskCanvasCodeUnknownParent,
		TaskCanvasCodeUnknownDependency, TaskCanvasCodeSelfReference, TaskCanvasCodeCycleDetected,
		TaskCanvasCodeVersionConflict, TaskCanvasCodeDanglingRef, TaskCanvasCodeRefCorrupted:
		return http.StatusConflict
	case TaskCanvasCodeRefStoreUnavailable, TaskCanvasCodeBackendUnsupported, taskCanvasCodeServiceUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func writeTaskCanvasError(w http.ResponseWriter, err error) {
	code := TaskCanvasErrorCodeOf(err)
	if code == "" {
		code = TaskCanvasCodePersistenceFailed
	}
	msg := err.Error()
	writeJSON(w, taskCanvasHTTPStatus(code), map[string]any{
		"code":    string(code),
		"error":   msg,
		"message": msg,
	})
}

func (h *taskCanvasHTTP) actorFor(w http.ResponseWriter, r *http.Request) (CanvasActor, *http.Request, bool) {
	actor, err := CanvasActorFromContext(r.Context())
	if err != nil {
		writeTaskCanvasError(w, err)
		return CanvasActor{}, r, false
	}
	return actor, r, true
}

func (h *taskCanvasHTTP) serviceFor(w http.ResponseWriter) bool {
	if h == nil || h.svc == nil {
		writeTaskCanvasError(w, taskCanvasErr(taskCanvasCodeServiceUnavailable, "task canvas service is not configured"))
		return false
	}
	return true
}

func decodeTaskCanvasBody(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	// 不启用 DisallowUnknownFields：body 中的 tenant_id/user_id 被有意忽略，
	// 真实身份只来自认证上下文。
	if err := dec.Decode(dst); err != nil {
		if allowEmpty && errors.Is(err, io.EOF) {
			return nil
		}
		return taskCanvasErr(TaskCanvasCodeInvalidRequest, "invalid JSON body: %v", err)
	}
	return nil
}

func taskCanvasWithTimeout(r *http.Request, d time.Duration) (*http.Request, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(r.Context(), d)
	return r.WithContext(ctx), cancel
}

func parseTaskCanvasQueryInt(r *http.Request, key string) int {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func (h *taskCanvasHTTP) createTask(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		h.serviceFor(w)
		return
	}
	actor, r, ok := h.actorFor(w, r)
	if !ok {
		return
	}
	r, cancel := taskCanvasWithTimeout(r, 10*time.Second)
	defer cancel()
	var req CreateTaskRequest
	if err := decodeTaskCanvasBody(w, r, &req, false); err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	task, err := h.svc.CreateTask(r.Context(), actor, req)
	if err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"task": task})
}

func (h *taskCanvasHTTP) getTask(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		h.serviceFor(w)
		return
	}
	actor, r, ok := h.actorFor(w, r)
	if !ok {
		return
	}
	task, err := h.svc.GetTask(r.Context(), actor, r.PathValue("task_id"))
	if err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": task})
}

func (h *taskCanvasHTTP) deleteTask(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		h.serviceFor(w)
		return
	}
	actor, r, ok := h.actorFor(w, r)
	if !ok {
		return
	}
	r, cancel := taskCanvasWithTimeout(r, 10*time.Second)
	defer cancel()
	res, err := h.svc.DeleteTask(r.Context(), actor, r.PathValue("task_id"))
	if err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "result": res})
}

func (h *taskCanvasHTTP) getView(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		h.serviceFor(w)
		return
	}
	actor, r, ok := h.actorFor(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	opts := CanvasViewOptions{
		Expand:          CanvasExpandMode(q.Get("expand")),
		NodeID:          q.Get("node_id"),
		MaxNodes:        parseTaskCanvasQueryInt(r, "max_nodes"),
		MaxSummaryChars: parseTaskCanvasQueryInt(r, "max_summary_chars"),
		MaxRefsPerNode:  parseTaskCanvasQueryInt(r, "max_refs_per_node"),
		MaxDetailChars:  parseTaskCanvasQueryInt(r, "max_detail_chars"),
	}
	res, err := h.svc.GetView(r.Context(), actor, r.PathValue("task_id"), opts)
	if err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *taskCanvasHTTP) addNode(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		h.serviceFor(w)
		return
	}
	actor, r, ok := h.actorFor(w, r)
	if !ok {
		return
	}
	r, cancel := taskCanvasWithTimeout(r, 10*time.Second)
	defer cancel()
	var body struct {
		NodeID    string           `json:"node_id"`
		ParentID  string           `json:"parent_id"`
		DependsOn []string         `json:"depends_on"`
		Status    CanvasNodeStatus `json:"status"`
		Summary   string           `json:"summary"`
		Detail    string           `json:"detail"`
		Refs      []string         `json:"refs"`
	}
	if err := decodeTaskCanvasBody(w, r, &body, false); err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	taskID := r.PathValue("task_id")
	node, err := h.svc.AddNode(r.Context(), actor, taskID, CanvasNode{
		NodeID:    body.NodeID,
		ParentID:  body.ParentID,
		DependsOn: body.DependsOn,
		Status:    body.Status,
		Summary:   body.Summary,
		Detail:    body.Detail,
		Refs:      body.Refs,
	})
	if err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"task_id": taskID, "node": node})
}

func (h *taskCanvasHTTP) getNodeDetail(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		h.serviceFor(w)
		return
	}
	actor, r, ok := h.actorFor(w, r)
	if !ok {
		return
	}
	res, err := h.svc.GetNodeDetail(r.Context(), actor, r.PathValue("task_id"), r.PathValue("node_id"))
	if err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *taskCanvasHTTP) updateStatus(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		h.serviceFor(w)
		return
	}
	actor, r, ok := h.actorFor(w, r)
	if !ok {
		return
	}
	r, cancel := taskCanvasWithTimeout(r, 10*time.Second)
	defer cancel()
	var body struct {
		Status          CanvasNodeStatus `json:"status"`
		ExpectedVersion int              `json:"expected_version"`
	}
	if err := decodeTaskCanvasBody(w, r, &body, false); err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	taskID := r.PathValue("task_id")
	nodeID := r.PathValue("node_id")
	node, err := h.svc.UpdateNodeStatus(r.Context(), actor, taskID, nodeID, body.Status, body.ExpectedVersion)
	if err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task_id": taskID, "node": node})
}

func (h *taskCanvasHTTP) appendRef(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		h.serviceFor(w)
		return
	}
	actor, r, ok := h.actorFor(w, r)
	if !ok {
		return
	}
	r, cancel := taskCanvasWithTimeout(r, 10*time.Second)
	defer cancel()
	var body struct {
		Ref string `json:"ref"`
	}
	if err := decodeTaskCanvasBody(w, r, &body, false); err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	taskID := r.PathValue("task_id")
	nodeID := r.PathValue("node_id")
	node, err := h.svc.AppendRef(r.Context(), actor, taskID, nodeID, body.Ref)
	if err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task_id": taskID, "node": node})
}

func (h *taskCanvasHTTP) getRefContent(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		h.serviceFor(w)
		return
	}
	actor, r, ok := h.actorFor(w, r)
	if !ok {
		return
	}
	r, cancel := taskCanvasWithTimeout(r, 15*time.Second)
	defer cancel()
	ref := strings.TrimSpace(r.URL.Query().Get("ref"))
	maxBytes := parseTaskCanvasQueryInt(r, "max_bytes")
	res, err := h.svc.GetRefContent(r.Context(), actor, r.PathValue("task_id"), r.PathValue("node_id"), ref, maxBytes)
	if err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *taskCanvasHTTP) cleanup(w http.ResponseWriter, r *http.Request) {
	if h.svc == nil {
		h.serviceFor(w)
		return
	}
	actor, r, ok := h.actorFor(w, r)
	if !ok {
		return
	}
	r, cancel := taskCanvasWithTimeout(r, 30*time.Second)
	defer cancel()
	var body struct {
		Before *time.Time `json:"before"`
	}
	if err := decodeTaskCanvasBody(w, r, &body, true); err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	var before time.Time
	if body.Before != nil {
		before = body.Before.UTC()
	}
	res, err := h.svc.CleanupExpired(r.Context(), actor, before)
	if err != nil {
		writeTaskCanvasError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
