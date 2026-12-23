package kernel

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ------------------------------------------------------------------
// T-1235: 可选、持久、权限受控的任务画布
//
// 本文件是持久任务画布的服务入口（存储契约、权限检查、DAG 校验与 ref 授权）。
// 设计约束（见 docs/task-canvas.md）：
//   - 摘要/依赖/ref 索引是元数据；大工具原文只在 RefStore，不复制进 memories；
//   - tenant/owner/scope 来自认证上下文（IdentityFromContext），不信 body；
//   - 默认关闭：只有 main.go 显式调用 EnableTaskCanvas 才注册 HTTP 路由；
//   - SQLite 使用既有 *sql.DB 上的 additive 新表，不新建 DB 文件；
//   - PostgreSQL 单独在 task_canvas_pg.go 中提供 additive schema 与显式 DB 入口；
//   - Qdrant / 不支持的后端明确返回 backend_unsupported，不做静默空操作。
// ------------------------------------------------------------------

// TaskCanvasErrorCode 是任务画布机器可读错误码。
type TaskCanvasErrorCode string

const (
	TaskCanvasCodeUnauthorized          TaskCanvasErrorCode = "unauthorized"
	TaskCanvasCodeInvalidRequest        TaskCanvasErrorCode = "invalid_request"
	TaskCanvasCodeInvalidTaskID         TaskCanvasErrorCode = "invalid_task_id"
	TaskCanvasCodeInvalidNodeID         TaskCanvasErrorCode = "invalid_node_id"
	TaskCanvasCodeInvalidRef            TaskCanvasErrorCode = "invalid_ref"
	TaskCanvasCodeTaskNotFound          TaskCanvasErrorCode = "task_not_found"
	TaskCanvasCodeTaskExists            TaskCanvasErrorCode = "task_exists"
	TaskCanvasCodeNodeNotFound          TaskCanvasErrorCode = "node_not_found"
	TaskCanvasCodeDuplicateNode         TaskCanvasErrorCode = "duplicate_node"
	TaskCanvasCodeUnknownParent         TaskCanvasErrorCode = "unknown_parent"
	TaskCanvasCodeUnknownDependency     TaskCanvasErrorCode = "unknown_dependency"
	TaskCanvasCodeSelfReference         TaskCanvasErrorCode = "self_reference"
	TaskCanvasCodeCycleDetected         TaskCanvasErrorCode = "cycle_detected"
	TaskCanvasCodeInvalidStatus         TaskCanvasErrorCode = "invalid_status"
	TaskCanvasCodeInvalidExpandMode     TaskCanvasErrorCode = "invalid_expand_mode"
	TaskCanvasCodeDetailNodeRequired    TaskCanvasErrorCode = "detail_node_required"
	TaskCanvasCodeDanglingRef           TaskCanvasErrorCode = "dangling_ref"
	TaskCanvasCodeRefNotAttached        TaskCanvasErrorCode = "ref_not_found"
	TaskCanvasCodeRefMissing            TaskCanvasErrorCode = "ref_missing"
	TaskCanvasCodeRefCorrupted          TaskCanvasErrorCode = "ref_corrupted"
	TaskCanvasCodeRefStoreUnavailable   TaskCanvasErrorCode = "ref_store_unavailable"
	TaskCanvasCodeVersionConflict       TaskCanvasErrorCode = "version_conflict"
	TaskCanvasCodeForbidden             TaskCanvasErrorCode = "forbidden"
	TaskCanvasCodeBackendUnsupported    TaskCanvasErrorCode = "backend_unsupported"
	TaskCanvasCodeInvalidVisibility     TaskCanvasErrorCode = "invalid_visibility"
	TaskCanvasCodePersistenceFailed     TaskCanvasErrorCode = "persistence_failed"
	TaskCanvasCodeTaskExpired           TaskCanvasErrorCode = "task_expired"
	TaskCanvasCodeCleanupInvalidTime    TaskCanvasErrorCode = "invalid_cleanup_time"
	TaskCanvasCodeRefContentEmptyResult TaskCanvasErrorCode = "ref_content_error"
)

// TaskCanvasError 是带机器可读 Code 的画布错误。
type TaskCanvasError struct {
	Code    TaskCanvasErrorCode `json:"code"`
	Message string              `json:"message,omitempty"`
}

func (e *TaskCanvasError) Error() string {
	if e == nil {
		return "task_canvas: <nil>"
	}
	if e.Message == "" {
		return "task_canvas: " + string(e.Code)
	}
	return fmt.Sprintf("task_canvas: %s: %s", e.Code, e.Message)
}

func taskCanvasErr(code TaskCanvasErrorCode, format string, args ...any) *TaskCanvasError {
	return &TaskCanvasError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// IsTaskCanvasCode 判断 err 是否携带指定机器码。
func IsTaskCanvasCode(err error, code TaskCanvasErrorCode) bool {
	var ce *TaskCanvasError
	return errors.As(err, &ce) && ce.Code == code
}

// TaskCanvasErrorCodeOf 返回错误携带的机器码（无则空）。
func TaskCanvasErrorCodeOf(err error) TaskCanvasErrorCode {
	var ce *TaskCanvasError
	if errors.As(err, &ce) {
		return ce.Code
	}
	return ""
}

// ------------------------------------------------------------------
// 身份、权限与模型
// ------------------------------------------------------------------

// CanvasActor 是仅从可信认证上下文解析出的调用者。绝不从请求 body 构造。
type CanvasActor struct {
	TenantID string `json:"tenant_id"`
	UserID   string `json:"user_id,omitempty"`
	AgentID  string `json:"agent_id,omitempty"`
}

func (a CanvasActor) ownerID() string {
	if a.UserID != "" {
		return a.UserID
	}
	return a.AgentID
}

func (a CanvasActor) valid() bool {
	return strings.TrimSpace(a.TenantID) != "" && strings.TrimSpace(a.ownerID()) != ""
}

// CanvasActorFromContext 从认证中间件注入的 Identity 解析 actor。
// 未认证、缺 tenant 或缺 owner 一律 unauthorized；不会回退读取 body 字段。
func CanvasActorFromContext(ctx context.Context) (CanvasActor, error) {
	id, ok := IdentityFromContext(ctx)
	if !ok {
		return CanvasActor{}, taskCanvasErr(TaskCanvasCodeUnauthorized, "authenticated identity is required")
	}
	actor := CanvasActor{
		TenantID: strings.TrimSpace(id.TenantID),
		UserID:   strings.TrimSpace(id.UserID),
		AgentID:  strings.TrimSpace(id.AgentID),
	}
	if !actor.valid() {
		return CanvasActor{}, taskCanvasErr(TaskCanvasCodeUnauthorized, "identity must carry tenant_id and user_id/agent_id")
	}
	return actor, nil
}

// TaskCanvasTask 是持久化任务元数据。
type TaskCanvasTask struct {
	TaskID     string       `json:"task_id"`
	TenantID   string       `json:"tenant_id"`
	OwnerID    string       `json:"owner_id"`
	Visibility Visibility   `json:"visibility"`
	Scope      ContextScope `json:"scope"`
	Version    int64        `json:"version"`
	CreatedAt  time.Time    `json:"created_at"`
	UpdatedAt  time.Time    `json:"updated_at"`
	ExpiresAt  *time.Time   `json:"expires_at,omitempty"`
}

// TaskCanvasNode 是持久化节点（画布模型 + 任务归属 + 时间戳）。
type TaskCanvasNode struct {
	CanvasNode
	TaskID    string    `json:"task_id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// CreateTaskRequest 是创建任务请求；Tenant/User/Owner 只能取自认证上下文。
type CreateTaskRequest struct {
	TaskID     string     `json:"task_id"`
	Visibility Visibility `json:"visibility,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
}

// TaskCanvasViewResult 是摘要/详情视图连同任务元数据。
type TaskCanvasViewResult struct {
	Task TaskCanvasTask `json:"task"`
	View CanvasView     `json:"view"`
}

// TaskCanvasRefContent 是受权 ref 原文读取结果（有大小上限，可截断）。
type TaskCanvasRefContent struct {
	TaskID     string `json:"task_id"`
	NodeID     string `json:"node_id"`
	Ref        string `json:"ref"`
	Content    string `json:"content"`
	Bytes      int    `json:"bytes"`
	TotalBytes int    `json:"total_bytes"`
	Truncated  bool   `json:"truncated"`
	MaxBytes   int    `json:"max_bytes"`
}

// TaskCanvasDeleteResult 是删除/清理结果。
type TaskCanvasDeleteResult struct {
	TaskID         string `json:"task_id,omitempty"`
	DeletedNodes   int    `json:"deleted_nodes"`
	DeletedRefRows int    `json:"deleted_ref_rows"`
	DeletedRefs    int    `json:"deleted_refs"`
	KeptSharedRefs int    `json:"kept_shared_refs"`
}

// TaskCanvasCleanupResult 是显式过期清理结果。
type TaskCanvasCleanupResult struct {
	DeletedTasks   []string `json:"deleted_tasks"`
	DeletedNodes   int      `json:"deleted_nodes"`
	DeletedRefs    int      `json:"deleted_refs"`
	KeptSharedRefs int      `json:"kept_shared_refs"`
}

// TaskCanvasOptions 配置服务；零值使用安全默认。
type TaskCanvasOptions struct {
	// RefStore 是原文存储；nil 表示只允许纯元数据操作（带 ref 的写入/读取会明确报错）。
	RefStore RefStore
	// DefaultTTL 为 0 表示不自动设置过期时间（显式删除/清理仍可用）。
	DefaultTTL time.Duration
	// MaxRefReadBytes 是单次 ref 原文读取的硬上限；<=0 用 DefaultTaskCanvasMaxRefBytes。
	MaxRefReadBytes int
	// Now 供测试注入时钟；nil 用 time.Now。
	Now func() time.Time
}

const (
	DefaultTaskCanvasMaxRefBytes = 64 * 1024
	HardMaxTaskCanvasRefBytes    = 1024 * 1024
)

var (
	taskCanvasTaskIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	taskCanvasNodeIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	taskCanvasRefPattern    = regexp.MustCompile(`^lims://local/[0-9a-f]{32}$`)
)

// ------------------------------------------------------------------
// SQLite additive schema（既有 *sql.DB 上新增表，不改旧表）
// ------------------------------------------------------------------

var taskCanvasSQLiteSchemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS task_canvas_tasks (
		tenant_id TEXT NOT NULL,
		task_id TEXT NOT NULL,
		owner_id TEXT NOT NULL,
		visibility TEXT NOT NULL,
		scope_json TEXT NOT NULL,
		version INTEGER NOT NULL DEFAULT 1,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		expires_at TEXT,
		PRIMARY KEY (tenant_id, task_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_task_canvas_tasks_tenant_owner ON task_canvas_tasks (tenant_id, owner_id)`,
	`CREATE TABLE IF NOT EXISTS task_canvas_nodes (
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
		version INTEGER NOT NULL DEFAULT 1,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (tenant_id, task_id, node_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_task_canvas_nodes_task ON task_canvas_nodes (tenant_id, task_id)`,
	`CREATE TABLE IF NOT EXISTS task_canvas_refs (
		tenant_id TEXT NOT NULL,
		task_id TEXT NOT NULL,
		node_id TEXT NOT NULL,
		ref TEXT NOT NULL,
		digest TEXT NOT NULL DEFAULT '',
		size_bytes INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL,
		PRIMARY KEY (tenant_id, task_id, node_id, ref)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_task_canvas_refs_ref ON task_canvas_refs (ref)`,
}

// ------------------------------------------------------------------
// TaskCanvasService
// ------------------------------------------------------------------

type TaskCanvasService struct {
	db      *sql.DB
	dialect string // "sqlite" | "pg"
	refs    RefStore
	opts    TaskCanvasOptions
	mu      sync.Mutex
}

// NewTaskCanvasService 在现有可插拔存储后端上装配任务画布。
//   - sqlite：使用后端已有的 *sql.DB（DBProvider），仅创建 additive 新表；
//   - qdrant / 其他：明确返回 backend_unsupported，不做静默空操作；
//   - pgvector：当前 pgBackend 未暴露 *sql.DB，返回明确错误；需要 DB 入口时用
//     NewTaskCanvasPGService（见 task_canvas_pg.go）。
func NewTaskCanvasService(ctx context.Context, backend StorageBackend, refStore RefStore, opts TaskCanvasOptions) (*TaskCanvasService, error) {
	if backend == nil {
		return nil, taskCanvasErr(TaskCanvasCodeBackendUnsupported, "storage backend is nil")
	}
	name := strings.ToLower(strings.TrimSpace(backend.Name()))
	switch {
	case name == "sqlite" || strings.Contains(name, "sqlite"):
		provider, ok := backend.(DBProvider)
		if !ok || provider.DB() == nil {
			return nil, taskCanvasErr(TaskCanvasCodeBackendUnsupported, "sqlite backend %q does not expose DB()", backend.Name())
		}
		svc := newTaskCanvasServiceWithDB(provider.DB(), "sqlite", refStore, opts)
		if err := svc.ensureSchema(ctx); err != nil {
			return nil, err
		}
		return svc, nil
	case strings.Contains(name, "pg"):
		return nil, taskCanvasErr(TaskCanvasCodeBackendUnsupported,
			"task canvas: backend %q does not expose *sql.DB in this build; use NewTaskCanvasPGService(db, ...) with the additive PG schema (not a silent no-op)", backend.Name())
	default:
		return nil, taskCanvasErr(TaskCanvasCodeBackendUnsupported,
			"task canvas: backend %q is not supported (sqlite supported; pgvector via explicit NewTaskCanvasPGService; qdrant unsupported)", backend.Name())
	}
}

func newTaskCanvasServiceWithDB(db *sql.DB, dialect string, refStore RefStore, opts TaskCanvasOptions) *TaskCanvasService {
	if opts.MaxRefReadBytes <= 0 {
		opts.MaxRefReadBytes = DefaultTaskCanvasMaxRefBytes
	}
	if opts.MaxRefReadBytes > HardMaxTaskCanvasRefBytes {
		opts.MaxRefReadBytes = HardMaxTaskCanvasRefBytes
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &TaskCanvasService{db: db, dialect: dialect, refs: refStore, opts: opts}
}

func (s *TaskCanvasService) now() time.Time { return s.opts.Now().UTC() }

func (s *TaskCanvasService) maxRefReadBytes() int {
	if s.opts.MaxRefReadBytes <= 0 {
		return DefaultTaskCanvasMaxRefBytes
	}
	if s.opts.MaxRefReadBytes > HardMaxTaskCanvasRefBytes {
		return HardMaxTaskCanvasRefBytes
	}
	return s.opts.MaxRefReadBytes
}

func (s *TaskCanvasService) ensureSchema(ctx context.Context) error {
	stmts := taskCanvasSQLiteSchemaStatements
	if s.dialect == "pg" {
		stmts = taskCanvasPGSchemaStatements
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return taskCanvasErr(TaskCanvasCodePersistenceFailed, "ensure task canvas schema: %v", err)
		}
	}
	return nil
}

// q rebinds ? placeholders to $n for PostgreSQL.
func (s *TaskCanvasService) q(query string) string {
	return rebindTaskCanvasPlaceholders(s.dialect, query)
}

func rebindTaskCanvasPlaceholders(dialect, query string) string {
	if dialect != "pg" {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 8)
	idx := 1
	for _, r := range query {
		if r == '?' {
			fmt.Fprintf(&b, "$%d", idx)
			idx++
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (s *TaskCanvasService) ensureRefStore() error {
	if s.refs == nil {
		return taskCanvasErr(TaskCanvasCodeRefStoreUnavailable, "RefStore is not configured for task canvas")
	}
	return nil
}

// validateTaskCanvasRef 校验 ref 形状（无路径穿越字符）、在 RefStore 中存在且摘要一致。
func (s *TaskCanvasService) validateTaskCanvasRef(ctx context.Context, ref string) (digest string, size int64, err error) {
	if !taskCanvasRefPattern.MatchString(ref) {
		return "", 0, taskCanvasErr(TaskCanvasCodeInvalidRef, "ref must match lims://local/<32 lowercase hex>")
	}
	if err := s.ensureRefStore(); err != nil {
		return "", 0, err
	}
	meta, statErr := s.refs.Stat(ctx, ref)
	if statErr != nil {
		return "", 0, taskCanvasErr(TaskCanvasCodeDanglingRef, "ref %q does not exist in RefStore", ref)
	}
	if len(meta.Digest) < 32 || !strings.EqualFold(meta.Digest[:32], strings.TrimPrefix(ref, "lims://local/")) {
		return "", 0, taskCanvasErr(TaskCanvasCodeRefCorrupted, "ref %q digest does not match stored content", ref)
	}
	return strings.ToLower(meta.Digest), meta.Size, nil
}

func validateTaskCanvasID(id string) bool { return taskCanvasTaskIDPattern.MatchString(id) }
func validateTaskCanvasNodeID(id string) bool {
	return taskCanvasNodeIDPattern.MatchString(id)
}

func validTaskCanvasVisibility(v Visibility) bool {
	switch v {
	case VisPrivate, VisSharedUser, VisTenant, VisCrossTenant, VisPublic:
		return true
	}
	return false
}

func taskCanvasTaskVisible(task *TaskCanvasTask, actor CanvasActor) bool {
	if task == nil || task.TenantID != actor.TenantID {
		return false
	}
	// 默认最少暴露：private 仅 owner 可见；其余可见性只在同一 tenant 内放宽读。
	// 即便 public/cross_tenant 也绝不跨 tenant 暴露任务。
	if task.Visibility == VisPrivate {
		return task.OwnerID == actor.ownerID()
	}
	return true
}

func taskCanvasTimeText(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseTaskCanvasTime(raw string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func mapContextErrorToTaskCanvas(err error) error {
	if err == nil {
		return nil
	}
	var ce *ContextError
	if !errors.As(err, &ce) {
		return err
	}
	var code TaskCanvasErrorCode
	switch ce.Code {
	case ContextCodeInvalidTaskID:
		code = TaskCanvasCodeInvalidTaskID
	case ContextCodeInvalidNodeID:
		code = TaskCanvasCodeInvalidNodeID
	case ContextCodeDuplicateNode:
		code = TaskCanvasCodeDuplicateNode
	case ContextCodeUnknownNode:
		code = TaskCanvasCodeNodeNotFound
	case ContextCodeUnknownParent:
		code = TaskCanvasCodeUnknownParent
	case ContextCodeUnknownDependency:
		code = TaskCanvasCodeUnknownDependency
	case ContextCodeSelfReference:
		code = TaskCanvasCodeSelfReference
	case ContextCodeCycleDetected:
		code = TaskCanvasCodeCycleDetected
	case ContextCodeInvalidStatus:
		code = TaskCanvasCodeInvalidStatus
	case ContextCodeInvalidExpandMode:
		code = TaskCanvasCodeInvalidExpandMode
	case ContextCodeDetailNodeRequired:
		code = TaskCanvasCodeDetailNodeRequired
	case ContextCodeInvalidRef:
		code = TaskCanvasCodeInvalidRef
	default:
		code = TaskCanvasErrorCode(string(ce.Code))
	}
	return &TaskCanvasError{Code: code, Message: ce.Message}
}

// ------------------------------------------------------------------
// Row scanning helpers
// ------------------------------------------------------------------

type taskCanvasRowScanner interface {
	Scan(dest ...any) error
}

func scanTaskCanvasTask(sc taskCanvasRowScanner) (*TaskCanvasTask, error) {
	var (
		task                             TaskCanvasTask
		visibility, scopeJSON            string
		createdAt, updatedAt, expiresRaw string
		expiresNull                      sql.NullString
	)
	if err := sc.Scan(&task.TaskID, &task.TenantID, &task.OwnerID, &visibility, &scopeJSON,
		&task.Version, &createdAt, &updatedAt, &expiresNull); err != nil {
		return nil, err
	}
	task.Visibility = Visibility(visibility)
	_ = json.Unmarshal([]byte(scopeJSON), &task.Scope)
	if expiresNull.Valid {
		expiresRaw = expiresNull.String
	}
	_ = expiresRaw
	task.CreatedAt = parseTaskCanvasTime(createdAt)
	task.UpdatedAt = parseTaskCanvasTime(updatedAt)
	if expiresNull.Valid && expiresNull.String != "" {
		t := parseTaskCanvasTime(expiresNull.String)
		task.ExpiresAt = &t
	}
	return &task, nil
}

func scanTaskCanvasNode(sc taskCanvasRowScanner) (*TaskCanvasNode, error) {
	var (
		n                                 TaskCanvasNode
		parentID, dependsJSON, status     string
		summary, detail, refsJSON, scopeJ string
		version                           int
		createdAt, updatedAt              string
	)
	if err := sc.Scan(&n.TaskID, &n.NodeID, &parentID, &dependsJSON, &status,
		&summary, &detail, &refsJSON, &scopeJ, &version, &createdAt, &updatedAt); err != nil {
		return nil, err
	}
	n.ParentID = parentID
	n.Status = CanvasNodeStatus(status)
	n.Summary = summary
	n.Detail = detail
	n.Version = version
	_ = json.Unmarshal([]byte(dependsJSON), &n.DependsOn)
	_ = json.Unmarshal([]byte(refsJSON), &n.Refs)
	_ = json.Unmarshal([]byte(scopeJ), &n.Scope)
	n.CreatedAt = parseTaskCanvasTime(createdAt)
	n.UpdatedAt = parseTaskCanvasTime(updatedAt)
	return &n, nil
}

// ------------------------------------------------------------------
// Load helpers (caller holds s.mu)
// ------------------------------------------------------------------

func (s *TaskCanvasService) loadTaskLocked(ctx context.Context, actor CanvasActor, taskID string) (*TaskCanvasTask, error) {
	if !validateTaskCanvasID(taskID) {
		return nil, taskCanvasErr(TaskCanvasCodeInvalidTaskID, "invalid task_id %q", taskID)
	}
	row := s.db.QueryRowContext(ctx, s.q(`SELECT task_id, tenant_id, owner_id, visibility, scope_json, version, created_at, updated_at, expires_at
		FROM task_canvas_tasks WHERE tenant_id = ? AND task_id = ?`), actor.TenantID, taskID)
	task, err := scanTaskCanvasTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		// 跨租户/不存在/private 非 owner 一律同样 404，避免泄漏存在性。
		return nil, taskCanvasErr(TaskCanvasCodeTaskNotFound, "task %q not found", taskID)
	}
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "load task: %v", err)
	}
	if !taskCanvasTaskVisible(task, actor) {
		return nil, taskCanvasErr(TaskCanvasCodeTaskNotFound, "task %q not found", taskID)
	}
	return task, nil
}

func (s *TaskCanvasService) loadTaskForWriteLocked(ctx context.Context, actor CanvasActor, taskID string) (*TaskCanvasTask, error) {
	task, err := s.loadTaskLocked(ctx, actor, taskID)
	if err != nil {
		return nil, err
	}
	if task.OwnerID != actor.ownerID() {
		return nil, taskCanvasErr(TaskCanvasCodeForbidden, "only task owner may mutate task %q", taskID)
	}
	return task, nil
}

const taskCanvasNodeSelectColumns = `node_id, parent_id, depends_on, status, summary, detail, refs, scope_json, version, created_at, updated_at`

func (s *TaskCanvasService) loadNodesLocked(ctx context.Context, tenantID, taskID string) ([]TaskCanvasNode, error) {
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT `+taskCanvasNodeSelectColumns+`
		FROM task_canvas_nodes WHERE tenant_id = ? AND task_id = ? ORDER BY node_id`), tenantID, taskID)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "load nodes: %v", err)
	}
	defer rows.Close()
	out := []TaskCanvasNode{}
	for rows.Next() {
		var n TaskCanvasNode
		n.TaskID = taskID
		var parentID, dependsJSON, status, summary, detail, refsJSON, scopeJ, createdAt, updatedAt string
		var version int
		if err := rows.Scan(&n.NodeID, &parentID, &dependsJSON, &status, &summary, &detail,
			&refsJSON, &scopeJ, &version, &createdAt, &updatedAt); err != nil {
			return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "scan node: %v", err)
		}
		n.ParentID = parentID
		n.Status = CanvasNodeStatus(status)
		n.Summary = summary
		n.Detail = detail
		n.Version = version
		_ = json.Unmarshal([]byte(dependsJSON), &n.DependsOn)
		_ = json.Unmarshal([]byte(refsJSON), &n.Refs)
		_ = json.Unmarshal([]byte(scopeJ), &n.Scope)
		n.CreatedAt = parseTaskCanvasTime(createdAt)
		n.UpdatedAt = parseTaskCanvasTime(updatedAt)
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "iterate nodes: %v", err)
	}
	return out, nil
}

func (s *TaskCanvasService) loadNodeLocked(ctx context.Context, tenantID, taskID, nodeID string) (*TaskCanvasNode, error) {
	if !validateTaskCanvasNodeID(nodeID) {
		return nil, taskCanvasErr(TaskCanvasCodeInvalidNodeID, "invalid node_id %q", nodeID)
	}
	row := s.db.QueryRowContext(ctx, s.q(`SELECT `+taskCanvasNodeSelectColumns+`
		FROM task_canvas_nodes WHERE tenant_id = ? AND task_id = ? AND node_id = ?`), tenantID, taskID, nodeID)
	var n TaskCanvasNode
	n.TaskID = taskID
	var parentID, dependsJSON, status, summary, detail, refsJSON, scopeJ, createdAt, updatedAt string
	var version int
	err := row.Scan(&n.NodeID, &parentID, &dependsJSON, &status, &summary, &detail,
		&refsJSON, &scopeJ, &version, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, taskCanvasErr(TaskCanvasCodeNodeNotFound, "node %q not found in task %q", nodeID, taskID)
	}
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "load node: %v", err)
	}
	n.ParentID = parentID
	n.Status = CanvasNodeStatus(status)
	n.Summary = summary
	n.Detail = detail
	n.Version = version
	_ = json.Unmarshal([]byte(dependsJSON), &n.DependsOn)
	_ = json.Unmarshal([]byte(refsJSON), &n.Refs)
	_ = json.Unmarshal([]byte(scopeJ), &n.Scope)
	n.CreatedAt = parseTaskCanvasTime(createdAt)
	n.UpdatedAt = parseTaskCanvasTime(updatedAt)
	return &n, nil
}

func canvasNodesFromRecords(records []TaskCanvasNode) []CanvasNode {
	out := make([]CanvasNode, 0, len(records))
	for _, rec := range records {
		n := cloneCanvasNode(rec.CanvasNode)
		out = append(out, n)
	}
	return out
}

func (s *TaskCanvasService) buildCanvasLocked(ctx context.Context, task *TaskCanvasTask) (*Canvas, []TaskCanvasNode, error) {
	records, err := s.loadNodesLocked(ctx, task.TenantID, task.TaskID)
	if err != nil {
		return nil, nil, err
	}
	c, err := OpenCanvas(task.TaskID, task.Scope, canvasNodesFromRecords(records))
	if err != nil {
		return nil, nil, mapContextErrorToTaskCanvas(err)
	}
	return c, records, nil
}

func taskCanvasNodeRecordFromCanvas(task *TaskCanvasTask, c *Canvas, nodeID string, createdAt, updatedAt time.Time) (*TaskCanvasNode, error) {
	cn, ok := c.Node(nodeID)
	if !ok {
		return nil, taskCanvasErr(TaskCanvasCodeNodeNotFound, "node %q not found in task %q", nodeID, task.TaskID)
	}
	return &TaskCanvasNode{CanvasNode: cn, TaskID: task.TaskID, CreatedAt: createdAt, UpdatedAt: updatedAt}, nil
}

func marshalTaskCanvasJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ------------------------------------------------------------------
// Public service API
// ------------------------------------------------------------------

// CreateTask 创建任务；task_id 在 tenant 内唯一。返回新建任务元数据。
func (s *TaskCanvasService) CreateTask(ctx context.Context, actor CanvasActor, req CreateTaskRequest) (*TaskCanvasTask, error) {
	if !actor.valid() {
		return nil, taskCanvasErr(TaskCanvasCodeUnauthorized, "invalid actor")
	}
	if !validateTaskCanvasID(req.TaskID) {
		return nil, taskCanvasErr(TaskCanvasCodeInvalidTaskID, "invalid task_id %q", req.TaskID)
	}
	vis := req.Visibility
	if vis == "" {
		vis = VisPrivate
	}
	if !validTaskCanvasVisibility(vis) {
		return nil, taskCanvasErr(TaskCanvasCodeInvalidVisibility, "invalid visibility %q", vis)
	}
	now := s.now()
	var expiresAt *time.Time
	if req.ExpiresAt != nil {
		t := req.ExpiresAt.UTC()
		expiresAt = &t
	} else if s.opts.DefaultTTL > 0 {
		t := now.Add(s.opts.DefaultTTL)
		expiresAt = &t
	}
	scope := ContextScope{
		TenantID:   actor.TenantID,
		UserID:     actor.ownerID(),
		AgentID:    actor.AgentID,
		Visibility: vis,
	}
	scopeJSON, err := marshalTaskCanvasJSON(scope)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "marshal scope: %v", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var exists int
	err = s.db.QueryRowContext(ctx, s.q(`SELECT COUNT(1) FROM task_canvas_tasks WHERE tenant_id = ? AND task_id = ?`),
		actor.TenantID, req.TaskID).Scan(&exists)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "check task existence: %v", err)
	}
	if exists > 0 {
		return nil, taskCanvasErr(TaskCanvasCodeTaskExists, "task %q already exists", req.TaskID)
	}
	var expiresText any
	if expiresAt != nil {
		expiresText = taskCanvasTimeText(*expiresAt)
	}
	_, err = s.db.ExecContext(ctx, s.q(`INSERT INTO task_canvas_tasks
		(tenant_id, task_id, owner_id, visibility, scope_json, version, created_at, updated_at, expires_at)
		VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?)`),
		actor.TenantID, req.TaskID, actor.ownerID(), string(vis), scopeJSON,
		taskCanvasTimeText(now), taskCanvasTimeText(now), expiresText)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "insert task: %v", err)
	}
	task := &TaskCanvasTask{
		TaskID:     req.TaskID,
		TenantID:   actor.TenantID,
		OwnerID:    actor.ownerID(),
		Visibility: vis,
		Scope:      scope,
		Version:    1,
		CreatedAt:  now,
		UpdatedAt:  now,
		ExpiresAt:  expiresAt,
	}
	return task, nil
}

// GetTask 读取任务元数据（权限检查；不返回节点内容）。
func (s *TaskCanvasService) GetTask(ctx context.Context, actor CanvasActor, taskID string) (*TaskCanvasTask, error) {
	if !actor.valid() {
		return nil, taskCanvasErr(TaskCanvasCodeUnauthorized, "invalid actor")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadTaskLocked(ctx, actor, taskID)
}

// AddNode 校验并持久化一个新节点（含 ref 存在性检查与 DAG 校验）。
func (s *TaskCanvasService) AddNode(ctx context.Context, actor CanvasActor, taskID string, input CanvasNode) (*TaskCanvasNode, error) {
	if !actor.valid() {
		return nil, taskCanvasErr(TaskCanvasCodeUnauthorized, "invalid actor")
	}
	if !validateTaskCanvasNodeID(input.NodeID) {
		return nil, taskCanvasErr(TaskCanvasCodeInvalidNodeID, "invalid node_id %q", input.NodeID)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.loadTaskForWriteLocked(ctx, actor, taskID)
	if err != nil {
		return nil, err
	}
	if input.Status == "" {
		input.Status = CanvasStatusPending
	}
	if !validCanvasStatus(input.Status) {
		return nil, taskCanvasErr(TaskCanvasCodeInvalidStatus, "invalid status %q", input.Status)
	}
	// 节点 Scope 一律由服务端从任务派生，忽略 body 中的 tenant/user/visibility。
	input.Scope = task.Scope
	input.Version = 1
	// refs：形状、存在性与摘要校验；悬空 ref 结构化拒绝，避免孤儿索引。
	refs := dedupeStrings(input.Refs)
	for _, ref := range refs {
		if ref == "" {
			return nil, taskCanvasErr(TaskCanvasCodeInvalidRef, "ref is required")
		}
		if _, _, err := s.validateTaskCanvasRef(ctx, ref); err != nil {
			return nil, err
		}
	}
	input.Refs = refs

	c, _, err := s.buildCanvasLocked(ctx, task)
	if err != nil {
		return nil, err
	}
	if err := c.AddNode(input); err != nil {
		return nil, mapContextErrorToTaskCanvas(err)
	}
	added, ok := c.Node(input.NodeID)
	if !ok {
		return nil, taskCanvasErr(TaskCanvasCodeNodeNotFound, "node %q not found after validation", input.NodeID)
	}

	now := s.now()
	dependsJSON, err := marshalTaskCanvasJSON(added.DependsOn)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "marshal depends_on: %v", err)
	}
	refsJSON, err := marshalTaskCanvasJSON(added.Refs)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "marshal refs: %v", err)
	}
	scopeJSON, err := marshalTaskCanvasJSON(added.Scope)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "marshal node scope: %v", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.ExecContext(ctx, s.q(`INSERT INTO task_canvas_nodes
		(tenant_id, task_id, node_id, parent_id, depends_on, status, summary, detail, refs, scope_json, version, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		task.TenantID, task.TaskID, added.NodeID, added.ParentID, dependsJSON, string(added.Status),
		added.Summary, added.Detail, refsJSON, scopeJSON, added.Version,
		taskCanvasTimeText(now), taskCanvasTimeText(now))
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "insert node: %v", err)
	}
	for _, ref := range added.Refs {
		digest, size, statErr := s.validateTaskCanvasRef(ctx, ref)
		if statErr != nil {
			return nil, statErr
		}
		if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO task_canvas_refs
			(tenant_id, task_id, node_id, ref, digest, size_bytes, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`),
			task.TenantID, task.TaskID, added.NodeID, ref, digest, size, taskCanvasTimeText(now)); err != nil {
			return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "insert ref authorization: %v", err)
		}
	}
	if _, err := tx.ExecContext(ctx, s.q(`UPDATE task_canvas_tasks SET version = version + 1, updated_at = ? WHERE tenant_id = ? AND task_id = ?`),
		taskCanvasTimeText(now), task.TenantID, task.TaskID); err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "update task metadata: %v", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "commit add node: %v", err)
	}
	return &TaskCanvasNode{CanvasNode: added, TaskID: task.TaskID, CreatedAt: now, UpdatedAt: now}, nil
}

// UpdateNodeStatus 推进节点状态；expectedVersion>0 时执行乐观并发校验（防止丢更新）。
func (s *TaskCanvasService) UpdateNodeStatus(ctx context.Context, actor CanvasActor, taskID, nodeID string, status CanvasNodeStatus, expectedVersion int) (*TaskCanvasNode, error) {
	if !actor.valid() {
		return nil, taskCanvasErr(TaskCanvasCodeUnauthorized, "invalid actor")
	}
	if !validateTaskCanvasNodeID(nodeID) {
		return nil, taskCanvasErr(TaskCanvasCodeInvalidNodeID, "invalid node_id %q", nodeID)
	}
	if !validCanvasStatus(status) {
		return nil, taskCanvasErr(TaskCanvasCodeInvalidStatus, "invalid status %q", status)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.loadTaskForWriteLocked(ctx, actor, taskID)
	if err != nil {
		return nil, err
	}
	c, records, err := s.buildCanvasLocked(ctx, task)
	if err != nil {
		return nil, err
	}
	before, ok := c.Node(nodeID)
	if !ok {
		return nil, taskCanvasErr(TaskCanvasCodeNodeNotFound, "node %q not found in task %q", nodeID, taskID)
	}
	if expectedVersion > 0 && before.Version != expectedVersion {
		return nil, taskCanvasErr(TaskCanvasCodeVersionConflict, "node %q version is %d, expected %d", nodeID, before.Version, expectedVersion)
	}
	if err := c.UpdateNodeStatus(nodeID, status); err != nil {
		return nil, mapContextErrorToTaskCanvas(err)
	}
	after, _ := c.Node(nodeID)
	var origCreated time.Time
	for _, rec := range records {
		if rec.NodeID == nodeID {
			origCreated = rec.CreatedAt
			break
		}
	}
	if origCreated.IsZero() {
		origCreated = s.now()
	}
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, s.q(`UPDATE task_canvas_nodes SET status = ?, version = ?, updated_at = ?
		WHERE tenant_id = ? AND task_id = ? AND node_id = ?`),
		string(after.Status), after.Version, taskCanvasTimeText(now), task.TenantID, task.TaskID, nodeID)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "update node status: %v", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, taskCanvasErr(TaskCanvasCodeNodeNotFound, "node %q not found in task %q", nodeID, taskID)
	}
	if _, err := tx.ExecContext(ctx, s.q(`UPDATE task_canvas_tasks SET version = version + 1, updated_at = ? WHERE tenant_id = ? AND task_id = ?`),
		taskCanvasTimeText(now), task.TenantID, task.TaskID); err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "update task metadata: %v", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "commit status update: %v", err)
	}
	return &TaskCanvasNode{CanvasNode: after, TaskID: task.TaskID, CreatedAt: origCreated, UpdatedAt: now}, nil
}

// AppendRef 给节点追加一个受权 ref（幂等；ref 不存在时拒绝）。
func (s *TaskCanvasService) AppendRef(ctx context.Context, actor CanvasActor, taskID, nodeID, ref string) (*TaskCanvasNode, error) {
	if !actor.valid() {
		return nil, taskCanvasErr(TaskCanvasCodeUnauthorized, "invalid actor")
	}
	if !validateTaskCanvasNodeID(nodeID) {
		return nil, taskCanvasErr(TaskCanvasCodeInvalidNodeID, "invalid node_id %q", nodeID)
	}
	if !taskCanvasRefPattern.MatchString(ref) {
		return nil, taskCanvasErr(TaskCanvasCodeInvalidRef, "ref must match lims://local/<32 lowercase hex>")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.loadTaskForWriteLocked(ctx, actor, taskID)
	if err != nil {
		return nil, err
	}
	c, records, err := s.buildCanvasLocked(ctx, task)
	if err != nil {
		return nil, err
	}
	before, ok := c.Node(nodeID)
	if !ok {
		return nil, taskCanvasErr(TaskCanvasCodeNodeNotFound, "node %q not found in task %q", nodeID, taskID)
	}
	for _, existing := range before.Refs {
		if existing == ref {
			for _, rec := range records {
				if rec.NodeID == nodeID {
					return &rec, nil
				}
			}
		}
	}
	digest, size, err := s.validateTaskCanvasRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	if err := c.AddRef(nodeID, ref); err != nil {
		return nil, mapContextErrorToTaskCanvas(err)
	}
	after, _ := c.Node(nodeID)
	refsJSON, err := marshalTaskCanvasJSON(after.Refs)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "marshal refs: %v", err)
	}
	var origCreated time.Time
	for _, rec := range records {
		if rec.NodeID == nodeID {
			origCreated = rec.CreatedAt
			break
		}
	}
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, s.q(`UPDATE task_canvas_nodes SET refs = ?, version = ?, updated_at = ?
		WHERE tenant_id = ? AND task_id = ? AND node_id = ?`),
		refsJSON, after.Version, taskCanvasTimeText(now), task.TenantID, task.TaskID, nodeID); err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "update node refs: %v", err)
	}
	if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO task_canvas_refs
		(tenant_id, task_id, node_id, ref, digest, size_bytes, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`),
		task.TenantID, task.TaskID, nodeID, ref, digest, size, taskCanvasTimeText(now)); err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "insert ref authorization: %v", err)
	}
	if _, err := tx.ExecContext(ctx, s.q(`UPDATE task_canvas_tasks SET version = version + 1, updated_at = ? WHERE tenant_id = ? AND task_id = ?`),
		taskCanvasTimeText(now), task.TenantID, task.TaskID); err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "update task metadata: %v", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "commit append ref: %v", err)
	}
	return &TaskCanvasNode{CanvasNode: after, TaskID: task.TaskID, CreatedAt: origCreated, UpdatedAt: now}, nil
}

// GetView 返回有界摘要视图或指定单节点详情视图（不返回 ref 原文全文）。
func (s *TaskCanvasService) GetView(ctx context.Context, actor CanvasActor, taskID string, opts CanvasViewOptions) (*TaskCanvasViewResult, error) {
	if !actor.valid() {
		return nil, taskCanvasErr(TaskCanvasCodeUnauthorized, "invalid actor")
	}
	if opts.Expand == "" {
		opts.Expand = CanvasExpandSummary
	}
	if opts.Expand != CanvasExpandSummary && opts.Expand != CanvasExpandDetail {
		return nil, taskCanvasErr(TaskCanvasCodeInvalidExpandMode, "invalid expand mode %q", opts.Expand)
	}
	if opts.Expand == CanvasExpandDetail && strings.TrimSpace(opts.NodeID) == "" {
		return nil, taskCanvasErr(TaskCanvasCodeDetailNodeRequired, "node_id is required when expand=detail")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	task, err := s.loadTaskLocked(ctx, actor, taskID)
	if err != nil {
		return nil, err
	}
	c, _, err := s.buildCanvasLocked(ctx, task)
	if err != nil {
		return nil, err
	}
	if opts.Expand == CanvasExpandDetail {
		if _, ok := c.Node(opts.NodeID); !ok {
			return nil, taskCanvasErr(TaskCanvasCodeNodeNotFound, "node %q not found in task %q", opts.NodeID, taskID)
		}
	}
	view, err := c.BuildView(opts)
	if err != nil {
		return nil, mapContextErrorToTaskCanvas(err)
	}
	return &TaskCanvasViewResult{Task: *task, View: view}, nil
}

// GetNodeDetail 返回单个节点详情视图（一次只展开一个节点）。
func (s *TaskCanvasService) GetNodeDetail(ctx context.Context, actor CanvasActor, taskID, nodeID string) (*TaskCanvasViewResult, error) {
	if !validateTaskCanvasNodeID(nodeID) {
		return nil, taskCanvasErr(TaskCanvasCodeInvalidNodeID, "invalid node_id %q", nodeID)
	}
	return s.GetView(ctx, actor, taskID, CanvasViewOptions{
		Expand: CanvasExpandDetail,
		NodeID: nodeID,
	})
}

// GetRefContent 读取节点受权 ref 的原文（有大小上限；损坏/缺失返回明确错误，不返回空串冒充）。
func (s *TaskCanvasService) GetRefContent(ctx context.Context, actor CanvasActor, taskID, nodeID, ref string, maxBytes int) (*TaskCanvasRefContent, error) {
	if !actor.valid() {
		return nil, taskCanvasErr(TaskCanvasCodeUnauthorized, "invalid actor")
	}
	if !validateTaskCanvasNodeID(nodeID) {
		return nil, taskCanvasErr(TaskCanvasCodeInvalidNodeID, "invalid node_id %q", nodeID)
	}
	if !taskCanvasRefPattern.MatchString(ref) {
		return nil, taskCanvasErr(TaskCanvasCodeInvalidRef, "ref must match lims://local/<32 lowercase hex>")
	}
	limit := s.maxRefReadBytes()
	if maxBytes > 0 && maxBytes < limit {
		limit = maxBytes
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.loadTaskLocked(ctx, actor, taskID)
	if err != nil {
		return nil, err
	}
	node, err := s.loadNodeLocked(ctx, task.TenantID, task.TaskID, nodeID)
	if err != nil {
		return nil, err
	}
	attached := false
	for _, r := range node.Refs {
		if r == ref {
			attached = true
			break
		}
	}
	if !attached {
		// 猜 ref（或跨节点/跨任务 ref）一律按不存在拒绝，不泄漏共享池中是否存在。
		return nil, taskCanvasErr(TaskCanvasCodeRefNotAttached, "ref is not authorized for node %q", nodeID)
	}
	var digest string
	var sizeBytes int64
	err = s.db.QueryRowContext(ctx, s.q(`SELECT digest, size_bytes FROM task_canvas_refs
		WHERE tenant_id = ? AND task_id = ? AND node_id = ? AND ref = ?`),
		task.TenantID, task.TaskID, nodeID, ref).Scan(&digest, &sizeBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, taskCanvasErr(TaskCanvasCodeRefNotAttached, "ref is not authorized for node %q", nodeID)
	}
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "load ref authorization: %v", err)
	}
	if err := s.ensureRefStore(); err != nil {
		return nil, err
	}
	data, getErr := s.refs.Get(ctx, ref)
	if getErr != nil {
		return nil, taskCanvasErr(TaskCanvasCodeRefMissing, "ref content is missing or unreadable: %v", getErr)
	}
	if len(data) == 0 && sizeBytes > 0 {
		return nil, taskCanvasErr(TaskCanvasCodeRefCorrupted, "ref content is empty but expected %d bytes", sizeBytes)
	}
	sum := sha256.Sum256(data)
	actualDigest := hex.EncodeToString(sum[:])
	refHex := strings.TrimPrefix(ref, "lims://local/")
	if digest != "" && !strings.EqualFold(actualDigest, digest) {
		return nil, taskCanvasErr(TaskCanvasCodeRefCorrupted, "ref content digest mismatch")
	}
	if !strings.EqualFold(actualDigest[:32], refHex) {
		return nil, taskCanvasErr(TaskCanvasCodeRefCorrupted, "ref content does not match ref address")
	}
	if sizeBytes > 0 && int64(len(data)) != sizeBytes {
		return nil, taskCanvasErr(TaskCanvasCodeRefCorrupted, "ref content length %d does not match recorded %d", len(data), sizeBytes)
	}
	total := len(data)
	truncated := false
	if total > limit {
		data = data[:limit]
		truncated = true
	}
	return &TaskCanvasRefContent{
		TaskID:     task.TaskID,
		NodeID:     nodeID,
		Ref:        ref,
		Content:    string(data),
		Bytes:      len(data),
		TotalBytes: total,
		Truncated:  truncated,
		MaxBytes:   limit,
	}, nil
}

// DeleteTask 删除任务及其全部节点/ref 授权；仅当 ref 不再被任何任务引用时删除 RefStore 对象。
func (s *TaskCanvasService) DeleteTask(ctx context.Context, actor CanvasActor, taskID string) (*TaskCanvasDeleteResult, error) {
	if !actor.valid() {
		return nil, taskCanvasErr(TaskCanvasCodeUnauthorized, "invalid actor")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	task, err := s.loadTaskForWriteLocked(ctx, actor, taskID)
	if err != nil {
		return nil, err
	}
	return s.deleteTaskLocked(ctx, task)
}

func (s *TaskCanvasService) deleteTaskLocked(ctx context.Context, task *TaskCanvasTask) (*TaskCanvasDeleteResult, error) {
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT DISTINCT ref FROM task_canvas_refs WHERE tenant_id = ? AND task_id = ?`),
		task.TenantID, task.TaskID)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "list task refs: %v", err)
	}
	refs := []string{}
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			rows.Close()
			return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "scan task ref: %v", err)
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "iterate task refs: %v", err)
	}
	rows.Close()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	refRes, err := tx.ExecContext(ctx, s.q(`DELETE FROM task_canvas_refs WHERE tenant_id = ? AND task_id = ?`), task.TenantID, task.TaskID)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "delete task refs: %v", err)
	}
	nodeRes, err := tx.ExecContext(ctx, s.q(`DELETE FROM task_canvas_nodes WHERE tenant_id = ? AND task_id = ?`), task.TenantID, task.TaskID)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "delete task nodes: %v", err)
	}
	if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM task_canvas_tasks WHERE tenant_id = ? AND task_id = ?`), task.TenantID, task.TaskID); err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "delete task: %v", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "commit delete task: %v", err)
	}
	refRows, _ := refRes.RowsAffected()
	nodeRows, _ := nodeRes.RowsAffected()
	out := &TaskCanvasDeleteResult{
		TaskID:         task.TaskID,
		DeletedNodes:   int(nodeRows),
		DeletedRefRows: int(refRows),
	}
	for _, ref := range refs {
		var remaining int
		if err := s.db.QueryRowContext(ctx, s.q(`SELECT COUNT(1) FROM task_canvas_refs WHERE ref = ?`), ref).Scan(&remaining); err != nil {
			return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "count ref references: %v", err)
		}
		if remaining > 0 {
			out.KeptSharedRefs++
			continue
		}
		if s.refs != nil {
			if err := s.refs.Delete(ctx, ref); err != nil {
				return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "delete orphaned ref %q: %v", ref, err)
			}
		}
		out.DeletedRefs++
	}
	return out, nil
}

// CleanupExpired 是显式过期清理路径：只清理 actor 自己 tenant+owner 下已到期任务。
// now 为零值时使用服务时钟；过期判断使用 expires_at <= now。
func (s *TaskCanvasService) CleanupExpired(ctx context.Context, actor CanvasActor, now time.Time) (*TaskCanvasCleanupResult, error) {
	if !actor.valid() {
		return nil, taskCanvasErr(TaskCanvasCodeUnauthorized, "invalid actor")
	}
	if now.IsZero() {
		now = s.now()
	}
	nowText := taskCanvasTimeText(now)
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT task_id, tenant_id, owner_id, visibility, scope_json, version, created_at, updated_at, expires_at
		FROM task_canvas_tasks WHERE tenant_id = ? AND owner_id = ? AND expires_at IS NOT NULL AND expires_at != '' AND expires_at <= ?
		ORDER BY task_id`), actor.TenantID, actor.ownerID(), nowText)
	if err != nil {
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "list expired tasks: %v", err)
	}
	expired := []TaskCanvasTask{}
	for rows.Next() {
		task, scanErr := scanTaskCanvasTask(rows)
		if scanErr != nil {
			rows.Close()
			return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "scan expired task: %v", scanErr)
		}
		expired = append(expired, *task)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, taskCanvasErr(TaskCanvasCodePersistenceFailed, "iterate expired tasks: %v", err)
	}
	rows.Close()
	out := &TaskCanvasCleanupResult{DeletedTasks: []string{}}
	for i := range expired {
		res, delErr := s.deleteTaskLocked(ctx, &expired[i])
		if delErr != nil {
			return nil, delErr
		}
		out.DeletedTasks = append(out.DeletedTasks, expired[i].TaskID)
		out.DeletedNodes += res.DeletedNodes
		out.DeletedRefs += res.DeletedRefs
		out.KeptSharedRefs += res.KeptSharedRefs
	}
	return out, nil
}
