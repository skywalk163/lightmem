// T-1234：上下文卸载参考与任务画布（纯策略/视图模型）。
//
// 本文件是 P1-A1 的最小可运行闭环参考：不依赖数据库、HTTP、LLM 或第三方库，
// 不修改既有 Memory/RefStore 语义，不写全局共享可变状态。
//
//   - 工具原文经 OffloadToolOutput 交给 RefStore（默认 LocalRefStore），
//     模型侧只拿到有界摘要 + ref 索引，原文不会进入摘要/预览。
//   - 任务状态由 Canvas 的节点/依赖表达；BuildView(expand=summary) 只返回节点级
//     有界字段，BuildView(expand=detail) 才返回一个选中节点的详情。
//   - 画布节点/工具输出都带 ContextScope 元数据，序列化器只原样输出，不据此
//     默认放行权限；需要调用方（后续卡）按可信上下文自行校验。
package kernel

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// ------------------------------------------------------------------
// 机器可读错误码与截断原因
// ------------------------------------------------------------------

// ContextErrorCode 上下文卸载/画布相关错误码（机器可读，不依赖提示文案判定）。
type ContextErrorCode string

const (
	ContextCodeEmptyOutput        ContextErrorCode = "empty_output"
	ContextCodeStoreMissing       ContextErrorCode = "store_missing"
	ContextCodeRefPutFailed       ContextErrorCode = "ref_put_failed"
	ContextCodeInvalidOutputID    ContextErrorCode = "invalid_output_id"
	ContextCodeInvalidTaskID      ContextErrorCode = "invalid_task_id"
	ContextCodeInvalidNodeID      ContextErrorCode = "invalid_node_id"
	ContextCodeDuplicateNode      ContextErrorCode = "duplicate_node"
	ContextCodeUnknownNode        ContextErrorCode = "unknown_node"
	ContextCodeUnknownParent      ContextErrorCode = "unknown_parent"
	ContextCodeUnknownDependency  ContextErrorCode = "unknown_dependency"
	ContextCodeSelfReference      ContextErrorCode = "self_reference"
	ContextCodeCycleDetected      ContextErrorCode = "cycle_detected"
	ContextCodeInvalidStatus      ContextErrorCode = "invalid_status"
	ContextCodeInvalidExpandMode  ContextErrorCode = "invalid_expand_mode"
	ContextCodeDetailNodeRequired ContextErrorCode = "detail_node_required"
	ContextCodeInvalidRef         ContextErrorCode = "invalid_ref"
)

// 截断/省略原因（机器可读）。
const (
	ContextReasonBudgetExceeded = "budget_exceeded"
	ContextReasonMaxNodesBudget = "max_nodes_budget"
	ContextReasonSummaryBudget  = "summary_budget"
	ContextReasonRefsBudget     = "refs_budget"
	ContextReasonDetailBudget   = "detail_budget"
)

// ContextError 带机器可读 Code 的错误；调用方用 errors.As 取 Code 判定，
// 不依赖 Message 的自然语言内容。
type ContextError struct {
	Code    ContextErrorCode `json:"code"`
	Message string           `json:"message,omitempty"`
}

func (e *ContextError) Error() string {
	if e == nil {
		return "context_pack: <nil>"
	}
	if e.Message == "" {
		return "context_pack: " + string(e.Code)
	}
	return fmt.Sprintf("context_pack: %s: %s", e.Code, e.Message)
}

func contextErr(code ContextErrorCode, format string, args ...any) *ContextError {
	return &ContextError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// IsContextCode 判断 err 是否为指定机器码的 ContextError。
func IsContextCode(err error, code ContextErrorCode) bool {
	var ce *ContextError
	return errors.As(err, &ce) && ce.Code == code
}

// ------------------------------------------------------------------
// 作用域元数据
// ------------------------------------------------------------------

// ContextScope 是画布/工具输出的作用域元数据，必须来自调用方的可信上下文。
// 序列化器只原样输出，不推断权限、不把空作用域解释成 public/放行。
type ContextScope struct {
	TenantID   string     `json:"tenant_id"`
	UserID     string     `json:"user_id,omitempty"`
	AgentID    string     `json:"agent_id,omitempty"`
	ProjectID  string     `json:"project_id,omitempty"`
	Visibility Visibility `json:"visibility,omitempty"`
}

func (s ContextScope) isZero() bool {
	return s.TenantID == "" && s.UserID == "" && s.AgentID == "" &&
		s.ProjectID == "" && s.Visibility == ""
}

// ------------------------------------------------------------------
// 工具输出卸载（Offload）
// ------------------------------------------------------------------

const (
	// DefaultContextSummaryRunes 卸载摘要的默认上限（rune 数，按 UTF-8 安全截断）。
	DefaultContextSummaryRunes = 200
	// DefaultPreviewBudgetRunes 模型侧预览的默认上限（rune 数）。
	DefaultPreviewBudgetRunes = 120
)

// OffloadResult 是工具输出卸载后的紧凑结果：短摘要 + ref 索引 + 真实长度。
// 不携带原文全文；原文只能通过 RefStore 按 Ref 取回。
type OffloadResult struct {
	OutputID         string           `json:"output_id"`
	Ref              string           `json:"ref,omitempty"`
	Digest           string           `json:"digest,omitempty"`
	Summary          string           `json:"summary"`
	SummaryTruncated bool             `json:"summary_truncated"`
	TotalRunes       int              `json:"total_runes"`
	TotalBytes       int              `json:"total_bytes"`
	Scope            ContextScope     `json:"scope"`
	ErrorCode        ContextErrorCode `json:"error_code,omitempty"`
}

// boundedSummary 按 rune 安全截断到 budget 个字符（含省略号），不会切碎 UTF-8。
func boundedSummary(s string, budget int) (string, bool) {
	if budget <= 0 {
		budget = DefaultContextSummaryRunes
	}
	if utf8.RuneCountInString(s) <= budget {
		return s, false
	}
	if budget == 1 {
		return "…", true
	}
	rs := []rune(s)
	return string(rs[:budget-1]) + "…", true
}

// OffloadToolOutput 是工具输出写入参考：
//   - 完整原文交给 RefStore.Put（同一 ref 可由 RefStore.Get 取回原始字节）；
//   - 返回按 rune 安全截断的短摘要、ref、digest 与真实总长度（rune/byte）；
//   - 空内容/空 store/写失败都返回确定的机器可读 ErrorCode + error，不写 ref。
//
// 本函数不调用 LLM，也不修改全局状态；调用方每次传入自己的 store。
func OffloadToolOutput(
	ctx context.Context,
	store RefStore,
	outputID string,
	scope ContextScope,
	raw []byte,
	summaryBudget int,
) (OffloadResult, error) {
	res := OffloadResult{
		OutputID:   outputID,
		Scope:      scope,
		TotalRunes: utf8.RuneCount(raw),
		TotalBytes: len(raw),
	}
	if strings.TrimSpace(outputID) == "" {
		res.ErrorCode = ContextCodeInvalidOutputID
		return res, contextErr(ContextCodeInvalidOutputID, "output_id is required")
	}
	if len(raw) == 0 {
		res.ErrorCode = ContextCodeEmptyOutput
		return res, contextErr(ContextCodeEmptyOutput, "tool output is empty; nothing to offload")
	}
	if store == nil {
		res.ErrorCode = ContextCodeStoreMissing
		return res, contextErr(ContextCodeStoreMissing, "ref store is nil")
	}
	ref, digest, err := store.Put(ctx, outputID, raw)
	if err != nil {
		res.ErrorCode = ContextCodeRefPutFailed
		return res, contextErr(ContextCodeRefPutFailed, "ref store put failed: %v", err)
	}
	summary, truncated := boundedSummary(string(raw), summaryBudget)
	res.Ref = ref
	res.Digest = digest
	res.Summary = summary
	res.SummaryTruncated = truncated
	return res, nil
}

// ContextPreview 是模型侧可见的有界预览：只由 OffloadResult 的摘要/索引构造，
// 不接收原始工具输出，因此原始正文不会进入预览。
type ContextPreview struct {
	OutputID        string           `json:"output_id"`
	Ref             string           `json:"ref,omitempty"`
	Summary         string           `json:"summary"`
	Truncated       bool             `json:"truncated"`
	TruncatedReason string           `json:"truncated_reason,omitempty"`
	TotalRunes      int              `json:"total_runes"`
	TotalBytes      int              `json:"total_bytes"`
	OmittedRunes    int              `json:"omitted_runes,omitempty"`
	Scope           ContextScope     `json:"scope"`
	ErrorCode       ContextErrorCode `json:"error_code,omitempty"`
}

// BuildContextPreview 把卸载结果压成有界预览（budgetRunes 个 rune 以内）。
// 该入口只接收 OffloadResult，原始全文不在参数里。
func BuildContextPreview(res OffloadResult, budgetRunes int) ContextPreview {
	p := ContextPreview{
		OutputID:   res.OutputID,
		Ref:        res.Ref,
		TotalRunes: res.TotalRunes,
		TotalBytes: res.TotalBytes,
		Scope:      res.Scope,
		ErrorCode:  res.ErrorCode,
	}
	if res.ErrorCode != "" {
		return p
	}
	if budgetRunes <= 0 {
		budgetRunes = DefaultPreviewBudgetRunes
	}
	summary, truncated := boundedSummary(res.Summary, budgetRunes)
	p.Summary = summary
	if truncated || res.SummaryTruncated {
		p.Truncated = true
		p.TruncatedReason = ContextReasonBudgetExceeded
		visible := utf8.RuneCountInString(summary)
		if visible < res.TotalRunes {
			p.OmittedRunes = res.TotalRunes - visible
		}
	}
	return p
}

// Preview 是 BuildContextPreview 的方法形式，便于调用方在 result 上直接取预览。
func (r OffloadResult) Preview(budgetRunes int) ContextPreview {
	return BuildContextPreview(r, budgetRunes)
}

// ------------------------------------------------------------------
// 任务画布（DAG 节点/依赖/安全摘要/按需展开）
// ------------------------------------------------------------------

// CanvasNodeStatus 节点状态（工作上下文状态，不是 Memory 的温度层 L0–L3）。
type CanvasNodeStatus string

const (
	CanvasStatusPending   CanvasNodeStatus = "pending"
	CanvasStatusRunning   CanvasNodeStatus = "running"
	CanvasStatusBlocked   CanvasNodeStatus = "blocked"
	CanvasStatusDone      CanvasNodeStatus = "done"
	CanvasStatusFailed    CanvasNodeStatus = "failed"
	CanvasStatusCancelled CanvasNodeStatus = "cancelled"
)

func validCanvasStatus(s CanvasNodeStatus) bool {
	switch s {
	case CanvasStatusPending, CanvasStatusRunning, CanvasStatusBlocked,
		CanvasStatusDone, CanvasStatusFailed, CanvasStatusCancelled:
		return true
	default:
		return false
	}
}

// CanvasNode 是画布上的一个任务节点。
//   - NodeID 稳定；ParentID / DependsOn 表达层级与依赖（依赖必须先存在，不能成环）；
//   - Summary 是短摘要，Detail 只在 expand=detail 时返回选中节点的详情；
//   - Refs 是工具原文的 ref 索引（不是原文全文）；
//   - Scope 是作用域元数据，调用方据可信上下文检查，不由本模型放行权限。
type CanvasNode struct {
	NodeID    string           `json:"node_id"`
	ParentID  string           `json:"parent_id,omitempty"`
	DependsOn []string         `json:"depends_on,omitempty"`
	Status    CanvasNodeStatus `json:"status"`
	Summary   string           `json:"summary"`
	Detail    string           `json:"detail,omitempty"`
	Refs      []string         `json:"refs,omitempty"`
	Scope     ContextScope     `json:"scope"`
	Version   int              `json:"version,omitempty"`
}

func cloneCanvasNode(n CanvasNode) CanvasNode {
	out := n
	if n.DependsOn != nil {
		out.DependsOn = append([]string(nil), n.DependsOn...)
	}
	if n.Refs != nil {
		out.Refs = append([]string(nil), n.Refs...)
	}
	return out
}

// Canvas 是纯内存任务画布模型（按 TaskID 打开）。
// 持久化、权限与 HTTP/MCP 接线由后续卡实现；本模型不写数据库、不碰全局变量。
type Canvas struct {
	TaskID  string                `json:"task_id"`
	Scope   ContextScope          `json:"scope"`
	nodes   map[string]CanvasNode `json:"-"`
	updated int                   `json:"-"`
}

// NewCanvas 新建空画布；TaskID 必填（按任务打开）。
func NewCanvas(taskID string, scope ContextScope) (*Canvas, error) {
	if strings.TrimSpace(taskID) == "" {
		return nil, contextErr(ContextCodeInvalidTaskID, "task_id is required")
	}
	return &Canvas{TaskID: taskID, Scope: scope, nodes: map[string]CanvasNode{}}, nil
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// AddNode 校验并加入节点：拒绝重复 node_id、未知父节点/依赖、自引用与成环。
// 新节点 Status 为空时默认为 pending；Scope 为空时继承画布 Scope（仍是元数据，
// 不代表权限放行）。版本从 1 开始。
func (c *Canvas) AddNode(node CanvasNode) error {
	if c == nil {
		return contextErr(ContextCodeInvalidTaskID, "canvas is nil")
	}
	if strings.TrimSpace(node.NodeID) == "" {
		return contextErr(ContextCodeInvalidNodeID, "node_id is required")
	}
	if _, exists := c.nodes[node.NodeID]; exists {
		return contextErr(ContextCodeDuplicateNode, "node %q already exists", node.NodeID)
	}
	if node.Status == "" {
		node.Status = CanvasStatusPending
	}
	if !validCanvasStatus(node.Status) {
		return contextErr(ContextCodeInvalidStatus, "invalid status %q", node.Status)
	}
	if node.Scope.isZero() {
		node.Scope = c.Scope
	}
	node = cloneCanvasNode(node)
	node.DependsOn = dedupeStrings(node.DependsOn)
	node.Refs = dedupeStrings(node.Refs)

	if node.ParentID != "" {
		if node.ParentID == node.NodeID {
			return contextErr(ContextCodeSelfReference, "node %q cannot be its own parent", node.NodeID)
		}
		if _, ok := c.nodes[node.ParentID]; !ok {
			return contextErr(ContextCodeUnknownParent, "parent %q of node %q is unknown", node.ParentID, node.NodeID)
		}
	}
	for _, dep := range node.DependsOn {
		if dep == node.NodeID {
			return contextErr(ContextCodeSelfReference, "node %q cannot depend on itself", node.NodeID)
		}
		if _, ok := c.nodes[dep]; !ok {
			return contextErr(ContextCodeUnknownDependency, "dependency %q of node %q is unknown", dep, node.NodeID)
		}
	}
	if node.Version <= 0 {
		node.Version = 1
	}

	// 检查加入后是否成环（防御性：未知依赖已被拒绝，正常新增不会成环）。
	candidate := make(map[string]CanvasNode, len(c.nodes)+1)
	for id, n := range c.nodes {
		candidate[id] = n
	}
	candidate[node.NodeID] = node
	if cyc := canvasCycle(candidate); cyc != "" {
		return contextErr(ContextCodeCycleDetected, "adding node %q creates a cycle involving %q", node.NodeID, cyc)
	}

	c.nodes[node.NodeID] = node
	c.updated++
	return nil
}

// OpenCanvas 从持久化/导出的节点快照安全重建画布（按任务打开）。
// 节点顺序任意；先校验重复/非法状态，再校验未知父/依赖、自引用与环，
// 任一失败都返回机器可读 ContextError（不会带病重建视图）。
func OpenCanvas(taskID string, scope ContextScope, nodes []CanvasNode) (*Canvas, error) {
	c, err := NewCanvas(taskID, scope)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]CanvasNode, len(nodes))
	for _, raw := range nodes {
		n := cloneCanvasNode(raw)
		if strings.TrimSpace(n.NodeID) == "" {
			return nil, contextErr(ContextCodeInvalidNodeID, "node_id is required")
		}
		if _, dup := byID[n.NodeID]; dup {
			return nil, contextErr(ContextCodeDuplicateNode, "duplicate node %q in snapshot", n.NodeID)
		}
		if n.Status == "" {
			n.Status = CanvasStatusPending
		}
		if !validCanvasStatus(n.Status) {
			return nil, contextErr(ContextCodeInvalidStatus, "invalid status %q for node %q", n.Status, n.NodeID)
		}
		if n.Scope.isZero() {
			n.Scope = scope
		}
		if n.Version <= 0 {
			n.Version = 1
		}
		n.DependsOn = dedupeStrings(n.DependsOn)
		n.Refs = dedupeStrings(n.Refs)
		byID[n.NodeID] = n
	}

	ids := sortedNodeIDs(byID)
	for _, id := range ids {
		n := byID[id]
		if n.ParentID != "" {
			if n.ParentID == id {
				return nil, contextErr(ContextCodeSelfReference, "node %q cannot be its own parent", id)
			}
			if _, ok := byID[n.ParentID]; !ok {
				return nil, contextErr(ContextCodeUnknownParent, "parent %q of node %q is unknown", n.ParentID, id)
			}
		}
		for _, dep := range n.DependsOn {
			if dep == id {
				return nil, contextErr(ContextCodeSelfReference, "node %q cannot depend on itself", id)
			}
			if _, ok := byID[dep]; !ok {
				return nil, contextErr(ContextCodeUnknownDependency, "dependency %q of node %q is unknown", dep, id)
			}
		}
	}
	if cyc := canvasCycle(byID); cyc != "" {
		return nil, contextErr(ContextCodeCycleDetected, "snapshot contains a cycle involving %q", cyc)
	}
	c.nodes = byID
	return c, nil
}

func sortedNodeIDs(nodes map[string]CanvasNode) []string {
	ids := make([]string, 0, len(nodes))
	for id := range nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// canvasCycle 在给定节点集合上做确定性环检测（依赖边与 ParentID 边都算）。
// 返回环上某个 node_id；无环返回 ""。
func canvasCycle(nodes map[string]CanvasNode) string {
	state := make(map[string]uint8, len(nodes)) // 0 unvisited, 1 visiting, 2 done
	var visit func(id string) (string, bool)
	visit = func(id string) (string, bool) {
		state[id] = 1
		n := nodes[id]
		deps := make([]string, 0, len(n.DependsOn)+1)
		deps = append(deps, n.DependsOn...)
		if n.ParentID != "" {
			deps = append(deps, n.ParentID)
		}
		for _, d := range deps {
			switch state[d] {
			case 0:
				if cyc, ok := visit(d); ok {
					return cyc, true
				}
			case 1:
				return d, true
			}
		}
		state[id] = 2
		return "", false
	}
	for _, id := range sortedNodeIDs(nodes) {
		if state[id] == 0 {
			if cyc, ok := visit(id); ok {
				return cyc
			}
		}
	}
	return ""
}

// UpdateNodeStatus 更新节点状态并递增节点版本（防丢状态）。
func (c *Canvas) UpdateNodeStatus(nodeID string, status CanvasNodeStatus) error {
	if c == nil {
		return contextErr(ContextCodeInvalidTaskID, "canvas is nil")
	}
	n, ok := c.nodes[nodeID]
	if !ok {
		return contextErr(ContextCodeUnknownNode, "node %q is unknown", nodeID)
	}
	if !validCanvasStatus(status) {
		return contextErr(ContextCodeInvalidStatus, "invalid status %q", status)
	}
	n.Status = status
	n.Version++
	c.nodes[nodeID] = n
	c.updated++
	return nil
}

// AddRef 给节点追加一个 ref 索引（去重、幂等），不取回/不保存原文全文。
func (c *Canvas) AddRef(nodeID, ref string) error {
	if c == nil {
		return contextErr(ContextCodeInvalidTaskID, "canvas is nil")
	}
	n, ok := c.nodes[nodeID]
	if !ok {
		return contextErr(ContextCodeUnknownNode, "node %q is unknown", nodeID)
	}
	if strings.TrimSpace(ref) == "" {
		return contextErr(ContextCodeInvalidRef, "ref is required")
	}
	for _, existing := range n.Refs {
		if existing == ref {
			return nil
		}
	}
	n.Refs = append(append([]string(nil), n.Refs...), ref)
	n.Version++
	c.nodes[nodeID] = n
	c.updated++
	return nil
}

// SetDependsOn 更新节点依赖（供状态推进/重建时使用）；校验未知依赖、自引用与环。
func (c *Canvas) SetDependsOn(nodeID string, deps []string) error {
	if c == nil {
		return contextErr(ContextCodeInvalidTaskID, "canvas is nil")
	}
	n, ok := c.nodes[nodeID]
	if !ok {
		return contextErr(ContextCodeUnknownNode, "node %q is unknown", nodeID)
	}
	deps = dedupeStrings(deps)
	for _, dep := range deps {
		if dep == nodeID {
			return contextErr(ContextCodeSelfReference, "node %q cannot depend on itself", nodeID)
		}
		if _, ok := c.nodes[dep]; !ok {
			return contextErr(ContextCodeUnknownDependency, "dependency %q of node %q is unknown", dep, nodeID)
		}
	}
	candidate := make(map[string]CanvasNode, len(c.nodes))
	for id, nd := range c.nodes {
		candidate[id] = nd
	}
	updated := n
	updated.DependsOn = deps
	candidate[nodeID] = updated
	if cyc := canvasCycle(candidate); cyc != "" {
		return contextErr(ContextCodeCycleDetected, "setting dependencies for %q creates a cycle involving %q", nodeID, cyc)
	}
	updated.Version = n.Version + 1
	c.nodes[nodeID] = updated
	c.updated++
	return nil
}

// Node 返回节点副本（防止外部改动画布内部状态）。
func (c *Canvas) Node(nodeID string) (CanvasNode, bool) {
	if c == nil {
		return CanvasNode{}, false
	}
	n, ok := c.nodes[nodeID]
	if !ok {
		return CanvasNode{}, false
	}
	return cloneCanvasNode(n), true
}

// Snapshot 返回按拓扑序（依赖在前；同层按 node_id 字典序）的节点副本，
// 顺序确定，可直接 JSON 持久化后交给 OpenCanvas 重建。
func (c *Canvas) Snapshot() []CanvasNode {
	if c == nil {
		return nil
	}
	return c.orderedNodes()
}

// orderedNodes 返回拓扑稳定的节点副本序列。
func (c *Canvas) orderedNodes() []CanvasNode {
	if len(c.nodes) == 0 {
		return nil
	}
	// 边方向：依赖 -> 依赖者；ParentID 也视为依赖边（父 -> 子）。
	indegree := make(map[string]int, len(c.nodes))
	children := make(map[string][]string, len(c.nodes))
	for id := range c.nodes {
		indegree[id] = 0
	}
	for id, n := range c.nodes {
		deps := make([]string, 0, len(n.DependsOn)+1)
		deps = append(deps, n.DependsOn...)
		if n.ParentID != "" {
			deps = append(deps, n.ParentID)
		}
		for _, dep := range dedupeStrings(deps) {
			children[dep] = append(children[dep], id)
			indegree[id]++
		}
	}
	ready := make([]string, 0, len(c.nodes))
	for id, deg := range indegree {
		if deg == 0 {
			ready = append(ready, id)
		}
	}
	sort.Strings(ready)
	out := make([]CanvasNode, 0, len(c.nodes))
	for len(ready) > 0 {
		id := ready[0]
		ready = ready[1:]
		out = append(out, cloneCanvasNode(c.nodes[id]))
		kids := append([]string(nil), children[id]...)
		sort.Strings(kids)
		for _, kid := range kids {
			indegree[kid]--
			if indegree[kid] == 0 {
				ready = append(ready, kid)
			}
		}
		sort.Strings(ready)
	}
	// 正常情况下没有环；若残留（防御），按 node_id 追加，确保不丢节点。
	if len(out) < len(c.nodes) {
		seen := make(map[string]bool, len(out))
		for _, n := range out {
			seen[n.NodeID] = true
		}
		for _, id := range sortedNodeIDs(c.nodes) {
			if !seen[id] {
				out = append(out, cloneCanvasNode(c.nodes[id]))
			}
		}
	}
	return out
}

// ------------------------------------------------------------------
// 画布紧凑视图（summary / detail）
// ------------------------------------------------------------------

// CanvasExpandMode 画布展开模式。
type CanvasExpandMode string

const (
	CanvasExpandSummary CanvasExpandMode = "summary"
	CanvasExpandDetail  CanvasExpandMode = "detail"
)

const (
	DefaultCanvasSummaryChars = 160
	DefaultCanvasMaxNodes     = 50
	DefaultCanvasMaxRefs      = 8
	DefaultCanvasDetailChars  = 800
)

// CanvasViewOptions 视图有界预算参数；0 值使用默认上限。
type CanvasViewOptions struct {
	Expand          CanvasExpandMode `json:"expand"`
	NodeID          string           `json:"node_id,omitempty"` // 仅 detail 必填，一次只能选一个节点
	MaxNodes        int              `json:"max_nodes,omitempty"`
	MaxSummaryChars int              `json:"max_summary_chars,omitempty"` // rune 数
	MaxRefsPerNode  int              `json:"max_refs_per_node,omitempty"`
	MaxDetailChars  int              `json:"max_detail_chars,omitempty"` // rune 数
}

// CanvasNodeSummary 摘要视图中的节点有界字段（不含 Detail）。
type CanvasNodeSummary struct {
	NodeID           string           `json:"node_id"`
	Status           CanvasNodeStatus `json:"status"`
	Summary          string           `json:"summary"`
	SummaryTruncated bool             `json:"summary_truncated,omitempty"`
	ParentID         string           `json:"parent_id,omitempty"`
	DependsOn        []string         `json:"depends_on,omitempty"`
	RefCount         int              `json:"ref_count,omitempty"`
	Refs             []string         `json:"refs,omitempty"`
	RefsTruncated    bool             `json:"refs_truncated,omitempty"`
	Version          int              `json:"version,omitempty"`
	Scope            ContextScope     `json:"scope"`
}

// CanvasNodeDetail 是 detail 视图中唯一选中节点的详情。
type CanvasNodeDetail struct {
	CanvasNodeSummary
	Detail          string `json:"detail,omitempty"`
	DetailTruncated bool   `json:"detail_truncated,omitempty"`
}

// CanvasView 是有界的画布视图；TruncationReasons 是机器可读的截断/省略原因。
type CanvasView struct {
	TaskID            string              `json:"task_id"`
	Expand            CanvasExpandMode    `json:"expand"`
	Scope             ContextScope        `json:"scope"`
	Nodes             []CanvasNodeSummary `json:"nodes"`
	Detail            *CanvasNodeDetail   `json:"detail,omitempty"`
	TotalNodes        int                 `json:"total_nodes"`
	OmittedNodes      int                 `json:"omitted_nodes,omitempty"`
	Truncated         bool                `json:"truncated,omitempty"`
	TruncationReasons []string            `json:"truncation_reasons,omitempty"`
}

func addReason(reasons []string, reason string) []string {
	for _, r := range reasons {
		if r == reason {
			return reasons
		}
	}
	return append(reasons, reason)
}

func summaryFromNode(n CanvasNode, maxSummaryChars, maxRefs int) (CanvasNodeSummary, []string) {
	reasons := []string{}
	summary, trunc := boundedSummary(n.Summary, maxSummaryChars)
	if trunc {
		reasons = addReason(reasons, ContextReasonSummaryBudget)
	}
	refs := append([]string(nil), n.Refs...)
	refsTruncated := false
	if maxRefs > 0 && len(refs) > maxRefs {
		refs = refs[:maxRefs]
		refsTruncated = true
		reasons = addReason(reasons, ContextReasonRefsBudget)
	}
	return CanvasNodeSummary{
		NodeID:           n.NodeID,
		Status:           n.Status,
		Summary:          summary,
		SummaryTruncated: trunc,
		ParentID:         n.ParentID,
		DependsOn:        append([]string(nil), n.DependsOn...),
		RefCount:         len(n.Refs),
		Refs:             refs,
		RefsTruncated:    refsTruncated,
		Version:          n.Version,
		Scope:            n.Scope,
	}, reasons
}

// BuildView 生成紧凑画布视图：
//   - expand=summary（默认）：只返回节点 id/摘要/状态/依赖/refs 索引等有界字段，
//     不返回任何 Detail；
//   - expand=detail：必须且只能指定一个 NodeID，只返回该节点的 Detail；
//     其他节点仍只有摘要，不得一次下钻全部兄弟节点。
//
// MaxNodes/MaxSummaryChars/MaxRefsPerNode/MaxDetailChars 控制硬上限；
// 超限或省略时 Truncated=true 且 TruncationReasons 给出机器可读原因。
func (c *Canvas) BuildView(opts CanvasViewOptions) (CanvasView, error) {
	view := CanvasView{}
	if c == nil {
		return view, contextErr(ContextCodeInvalidTaskID, "canvas is nil")
	}
	if opts.Expand == "" {
		opts.Expand = CanvasExpandSummary
	}
	if opts.Expand != CanvasExpandSummary && opts.Expand != CanvasExpandDetail {
		return view, contextErr(ContextCodeInvalidExpandMode, "invalid expand mode %q", opts.Expand)
	}
	if opts.MaxNodes <= 0 {
		opts.MaxNodes = DefaultCanvasMaxNodes
	}
	if opts.MaxSummaryChars <= 0 {
		opts.MaxSummaryChars = DefaultCanvasSummaryChars
	}
	if opts.MaxRefsPerNode <= 0 {
		opts.MaxRefsPerNode = DefaultCanvasMaxRefs
	}
	if opts.MaxDetailChars <= 0 {
		opts.MaxDetailChars = DefaultCanvasDetailChars
	}

	ordered := c.orderedNodes()
	view = CanvasView{
		TaskID:     c.TaskID,
		Expand:     opts.Expand,
		Scope:      c.Scope,
		TotalNodes: len(ordered),
	}
	reasons := []string{}

	if opts.Expand == CanvasExpandDetail {
		if strings.TrimSpace(opts.NodeID) == "" {
			return CanvasView{}, contextErr(ContextCodeDetailNodeRequired, "expand=detail requires exactly one node_id")
		}
		if _, ok := c.nodes[opts.NodeID]; !ok {
			return CanvasView{}, contextErr(ContextCodeUnknownNode, "node %q is unknown", opts.NodeID)
		}
	}

	kept := ordered
	if len(kept) > opts.MaxNodes {
		kept = kept[:opts.MaxNodes]
		view.OmittedNodes = len(ordered) - opts.MaxNodes
		reasons = addReason(reasons, ContextReasonMaxNodesBudget)
	}

	view.Nodes = make([]CanvasNodeSummary, 0, len(kept))
	for _, n := range kept {
		s, rs := summaryFromNode(n, opts.MaxSummaryChars, opts.MaxRefsPerNode)
		view.Nodes = append(view.Nodes, s)
		for _, r := range rs {
			reasons = addReason(reasons, r)
		}
	}

	if opts.Expand == CanvasExpandDetail {
		n := c.nodes[opts.NodeID]
		s, rs := summaryFromNode(n, opts.MaxSummaryChars, opts.MaxRefsPerNode)
		for _, r := range rs {
			reasons = addReason(reasons, r)
		}
		detail, dtrunc := boundedSummary(n.Detail, opts.MaxDetailChars)
		if dtrunc {
			reasons = addReason(reasons, ContextReasonDetailBudget)
		}
		view.Detail = &CanvasNodeDetail{
			CanvasNodeSummary: s,
			Detail:            detail,
			DetailTruncated:   dtrunc,
		}
	}

	view.TruncationReasons = reasons
	view.Truncated = len(reasons) > 0
	return view, nil
}

// ------------------------------------------------------------------
// 可读 Mermaid flowchart 生成（确定性、转义安全）
// ------------------------------------------------------------------

// mermaidEscape 把不可信标签文本转成单行、不会破坏 Mermaid 语法的标签。
// 引号替换为 Mermaid 实体 #quot;，换行/制表符替换为空格。
func mermaidEscape(s string) string {
	r := strings.NewReplacer(
		"\r\n", " ",
		"\n", " ",
		"\r", " ",
		"\t", " ",
		`"`, "#quot;",
	)
	s = r.Replace(s)
	s = strings.Join(strings.Fields(s), " ")
	return s
}

// Mermaid 生成确定性的 `flowchart LR` 文本：
// 节点按拓扑序映射为 n0/n1/… 安全别名，标签为 node_id[: 摘要]（经转义）；
// 边为 ParentID/DependsOn 的去重排序结果。输出不含未转义引号或换行伪语法。
func (c *Canvas) Mermaid() string {
	if c == nil {
		return "flowchart LR\n"
	}
	nodes := c.orderedNodes()
	var b strings.Builder
	b.WriteString("flowchart LR\n")
	if len(nodes) == 0 {
		return b.String()
	}
	alias := make(map[string]string, len(nodes))
	for i, n := range nodes {
		alias[n.NodeID] = fmt.Sprintf("n%d", i)
	}
	for _, n := range nodes {
		label := n.NodeID
		if strings.TrimSpace(n.Summary) != "" {
			s, _ := boundedSummary(mermaidEscape(n.Summary), 80)
			label = label + ": " + s
		}
		fmt.Fprintf(&b, "  %s[\"%s\"]\n", alias[n.NodeID], mermaidEscape(label))
	}
	edges := make(map[string]bool)
	for _, n := range nodes {
		for _, dep := range n.DependsOn {
			if a, ok := alias[dep]; ok {
				edges[a+" --> "+alias[n.NodeID]] = true
			}
		}
		if n.ParentID != "" {
			if a, ok := alias[n.ParentID]; ok {
				edges[a+" --> "+alias[n.NodeID]] = true
			}
		}
	}
	keys := make([]string, 0, len(edges))
	for k := range edges {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "  %s\n", k)
	}
	return b.String()
}
