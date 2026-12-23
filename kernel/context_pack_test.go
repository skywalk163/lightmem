// T-1234 测试：上下文卸载参考 + 任务画布 DAG/安全摘要/按需展开。
//
// 覆盖要求的主要链路：
//   - 两次长工具输出 → refs 可恢复原文 → 建 DAG → 压缩视图 → 只展开一个节点
//     → 关闭重开后由持久 ref 恢复；
//   - 预算上限、原文不泄漏进摘要/预览、至少一个超预算结果被省略/截断且有原因；
//   - 中文/Unicode 按 rune 安全、空内容/失败/空 store 的机器可读错误码；
//   - 重复节点、未知父/依赖、自环、环路、状态更新与安全重建；
//   - Mermaid 标签转义与确定性输出。
package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

type failingRefStore struct{}

func (failingRefStore) Put(context.Context, string, []byte) (string, string, error) {
	return "", "", errors.New("disk full")
}
func (failingRefStore) Get(context.Context, string) ([]byte, error) {
	return nil, errors.New("not implemented")
}
func (failingRefStore) Stat(context.Context, string) (RefMeta, error) {
	return RefMeta{}, errors.New("not implemented")
}
func (failingRefStore) Delete(context.Context, string) error { return nil }

type countingRefStore struct {
	inner RefStore
	puts  int
}

func (c *countingRefStore) Put(ctx context.Context, key string, data []byte) (string, string, error) {
	c.puts++
	return c.inner.Put(ctx, key, data)
}
func (c *countingRefStore) Get(ctx context.Context, ref string) ([]byte, error) {
	return c.inner.Get(ctx, ref)
}
func (c *countingRefStore) Stat(ctx context.Context, ref string) (RefMeta, error) {
	return c.inner.Stat(ctx, ref)
}
func (c *countingRefStore) Delete(ctx context.Context, ref string) error {
	return c.inner.Delete(ctx, ref)
}

func newTempLocalRefStore(t *testing.T) *LocalRefStore {
	t.Helper()
	store, err := NewLocalRefStore(&ArchiveConfig{Path: t.TempDir(), Backend: "local"})
	if err != nil {
		t.Fatalf("NewLocalRefStore: %v", err)
	}
	return store
}

func mustOffload(t *testing.T, store RefStore, id string, raw string, budget int) OffloadResult {
	t.Helper()
	res, err := OffloadToolOutput(context.Background(), store, id, ContextScope{TenantID: "t-a"}, []byte(raw), budget)
	if err != nil {
		t.Fatalf("OffloadToolOutput(%s): %v", id, err)
	}
	return res
}

func mustContextCode(t *testing.T, err error, want ContextErrorCode) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with code %s, got nil", want)
	}
	var ce *ContextError
	if !errors.As(err, &ce) {
		t.Fatalf("expected *ContextError, got %T: %v", err, err)
	}
	if ce.Code != want {
		t.Fatalf("error code = %s, want %s (err=%v)", ce.Code, want, err)
	}
	if string(ce.Code) == "" {
		t.Fatalf("ContextError.Code must be machine-readable non-empty")
	}
	// 机器码必须是 ASCII 标识符风格，不依赖中文提示。
	for _, r := range string(ce.Code) {
		if !(r >= 'a' && r <= 'z') && r != '_' {
			t.Fatalf("error code %q is not machine-readable snake_case", ce.Code)
		}
	}
}

// ------------------------------------------------------------------
// Offload 与 Preview
// ------------------------------------------------------------------

func TestOffloadLongOutputRoundTripAndNoSummaryLeak(t *testing.T) {
	ctx := context.Background()
	store := newTempLocalRefStore(t)
	scope := ContextScope{TenantID: "tenant-a", UserID: "user-1", AgentID: "agent-1", Visibility: VisTenant}

	body := strings.Repeat("工具输出正文：中文内容 alpha/beta；第 1 行\n", 220) + "TAIL_SECRET_MARKER_12345"
	raw := []byte(body)
	budget := 120
	res, err := OffloadToolOutput(ctx, store, "tool-out-1", scope, raw, budget)
	if err != nil {
		t.Fatalf("OffloadToolOutput: %v", err)
	}

	if res.ErrorCode != "" {
		t.Fatalf("unexpected error_code %q", res.ErrorCode)
	}
	if !strings.HasPrefix(res.Ref, "lims://local/") {
		t.Fatalf("ref = %q, want lims://local/ prefix", res.Ref)
	}
	if res.Digest == "" {
		t.Fatalf("digest is empty")
	}
	if res.TotalRunes != utf8.RuneCountInString(body) || res.TotalBytes != len(raw) {
		t.Fatalf("lengths = (%d runes, %d bytes), want (%d, %d)",
			res.TotalRunes, res.TotalBytes, utf8.RuneCountInString(body), len(raw))
	}
	if len([]rune(res.Summary)) > budget {
		t.Fatalf("summary runes = %d, exceeds budget %d", len([]rune(res.Summary)), budget)
	}
	if !res.SummaryTruncated {
		t.Fatalf("expected summary truncated for long output")
	}
	if !utf8.ValidString(res.Summary) {
		t.Fatalf("summary is not valid UTF-8")
	}
	if strings.Contains(res.Summary, "TAIL_SECRET_MARKER_12345") {
		t.Fatalf("summary leaked the tail/raw body marker")
	}
	if res.Summary == body {
		t.Fatalf("summary must not equal raw body")
	}
	if strings.Contains(res.Summary, "alpha/beta；第 200 行") {
		t.Fatalf("summary leaked content beyond the budget")
	}

	// 不把画布摘要冒充原文：同一 ref 经 RefStore 必须能取回逐字节原文。
	got, err := store.Get(ctx, res.Ref)
	if err != nil {
		t.Fatalf("store.Get(%s): %v", res.Ref, err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatalf("store.Get returned %d bytes, want %d identical bytes", len(got), len(raw))
	}

	// 序列化结果不能携带原文标记。
	blob, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("json.Marshal(result): %v", err)
	}
	if strings.Contains(string(blob), "TAIL_SECRET_MARKER_12345") {
		t.Fatalf("marshaled OffloadResult leaked raw body")
	}

	// 预览：只由 OffloadResult 构造、有界、带机器可读原因与省略数。
	p := BuildContextPreview(res, 40)
	if len([]rune(p.Summary)) > 40 {
		t.Fatalf("preview runes = %d, exceeds budget 40", len([]rune(p.Summary)))
	}
	if !p.Truncated {
		t.Fatalf("expected preview truncated=true")
	}
	if p.TruncatedReason != ContextReasonBudgetExceeded {
		t.Fatalf("preview truncated_reason = %q, want %q", p.TruncatedReason, ContextReasonBudgetExceeded)
	}
	if p.OmittedRunes <= 0 {
		t.Fatalf("preview omitted_runes = %d, want > 0", p.OmittedRunes)
	}
	if p.Ref != res.Ref {
		t.Fatalf("preview ref = %q, want %q", p.Ref, res.Ref)
	}
	pj, _ := json.Marshal(p)
	if strings.Contains(string(pj), "TAIL_SECRET_MARKER_12345") {
		t.Fatalf("marshaled preview leaked raw body")
	}
	// 方法形式与函数形式一致。
	if p2 := res.Preview(40); !reflect.DeepEqual(p, p2) {
		t.Fatalf("Preview method and BuildContextPreview differ")
	}
	// 短输出不截断摘要。
	small := mustOffload(t, store, "small", "短输出", 50)
	if small.SummaryTruncated || small.Summary != "短输出" {
		t.Fatalf("short output summary=%q truncated=%v, want unchanged", small.Summary, small.SummaryTruncated)
	}
}

func TestOffloadUnicodeRuneSafe(t *testing.T) {
	store := newTempLocalRefStore(t)
	// 混合中文、emoji、带组合/多字节字符的文本；预算落在多字节字符边界上。
	body := strings.Repeat("汉字🙂éΩ—", 40)
	for _, budget := range []int{1, 3, 7, 10, 25} {
		res := mustOffload(t, store, "unicode", body, budget)
		if got := len([]rune(res.Summary)); got > budget {
			t.Fatalf("budget=%d: summary runes=%d > budget", budget, got)
		}
		if !utf8.ValidString(res.Summary) {
			t.Fatalf("budget=%d: summary is not valid UTF-8", budget)
		}
		if !res.SummaryTruncated {
			t.Fatalf("budget=%d: expected truncated", budget)
		}
		if !strings.HasSuffix(res.Summary, "…") {
			t.Fatalf("budget=%d: summary should end with ellipsis, got %q", budget, res.Summary)
		}
	}
	// 恰好等于预算时不截断。
	exact := "中文🙂"
	res := mustOffload(t, store, "exact", exact, utf8.RuneCountInString(exact))
	if res.SummaryTruncated || res.Summary != exact {
		t.Fatalf("exact-fit summary = %q truncated=%v, want unchanged", res.Summary, res.SummaryTruncated)
	}
}

func TestOffloadEmptyFailureAndMissingStore(t *testing.T) {
	ctx := context.Background()
	store := newTempLocalRefStore(t)
	scope := ContextScope{TenantID: "tenant-a"}

	// 空内容：确定失败且不写 ref。
	cs := &countingRefStore{inner: store}
	res, err := OffloadToolOutput(ctx, cs, "empty", scope, nil, 10)
	mustContextCode(t, err, ContextCodeEmptyOutput)
	if res.ErrorCode != ContextCodeEmptyOutput {
		t.Fatalf("empty result error_code = %q, want %q", res.ErrorCode, ContextCodeEmptyOutput)
	}
	if res.Ref != "" || res.Summary != "" || res.TotalBytes != 0 || res.TotalRunes != 0 {
		t.Fatalf("empty result should have empty ref/summary/lengths, got %+v", res)
	}
	if cs.puts != 0 {
		t.Fatalf("empty output must not call RefStore.Put (puts=%d)", cs.puts)
	}

	// 空/不存在的 store：确定失败。
	res, err = OffloadToolOutput(ctx, nil, "o1", scope, []byte("hello"), 10)
	mustContextCode(t, err, ContextCodeStoreMissing)
	if res.ErrorCode != ContextCodeStoreMissing || res.Ref != "" {
		t.Fatalf("nil store result = %+v", res)
	}

	// RefStore 写失败：确定性错误码，不伪造 ref。
	res, err = OffloadToolOutput(ctx, failingRefStore{}, "o2", scope, []byte("hello"), 10)
	mustContextCode(t, err, ContextCodeRefPutFailed)
	if res.ErrorCode != ContextCodeRefPutFailed || res.Ref != "" {
		t.Fatalf("failed put result = %+v", res)
	}

	// 非法 output id。
	res, err = OffloadToolOutput(ctx, store, "  ", scope, []byte("hello"), 10)
	mustContextCode(t, err, ContextCodeInvalidOutputID)
	if res.ErrorCode != ContextCodeInvalidOutputID {
		t.Fatalf("invalid id error_code = %q", res.ErrorCode)
	}

	// 错误码可用 IsContextCode 机器判定。
	if !IsContextCode(err, ContextCodeInvalidOutputID) {
		t.Fatalf("IsContextCode should match invalid_output_id")
	}
	if IsContextCode(err, ContextCodeCycleDetected) {
		t.Fatalf("IsContextCode matched unrelated code")
	}
	// 预览在错误结果上不伪造摘要。
	if p := BuildContextPreview(res, 20); p.Summary != "" || p.ErrorCode != ContextCodeInvalidOutputID {
		t.Fatalf("preview on error result = %+v", p)
	}
}

// ------------------------------------------------------------------
// 画布模型：DAG 校验、状态更新、安全重建
// ------------------------------------------------------------------

func TestCanvasModelAddNodeValidation(t *testing.T) {
	scope := ContextScope{TenantID: "tenant-a", UserID: "u1", Visibility: VisTenant}

	if _, err := NewCanvas("  ", scope); !IsContextCode(err, ContextCodeInvalidTaskID) {
		t.Fatalf("empty task id should fail with invalid_task_id, got %v", err)
	}
	c, err := NewCanvas("task-1", scope)
	if err != nil {
		t.Fatalf("NewCanvas: %v", err)
	}

	// 空 node_id / 非法状态。
	if err := c.AddNode(CanvasNode{NodeID: "  "}); !IsContextCode(err, ContextCodeInvalidNodeID) {
		t.Fatalf("empty node id: %v", err)
	}
	if err := c.AddNode(CanvasNode{NodeID: "n1", Status: "weird"}); !IsContextCode(err, ContextCodeInvalidStatus) {
		t.Fatalf("invalid status: %v", err)
	}

	// 未知父 / 未知依赖。
	if err := c.AddNode(CanvasNode{NodeID: "n1", ParentID: "ghost"}); !IsContextCode(err, ContextCodeUnknownParent) {
		t.Fatalf("unknown parent: %v", err)
	}
	if err := c.AddNode(CanvasNode{NodeID: "n1", DependsOn: []string{"ghost"}}); !IsContextCode(err, ContextCodeUnknownDependency) {
		t.Fatalf("unknown dependency: %v", err)
	}
	// 自引用：父 / 依赖。
	if err := c.AddNode(CanvasNode{NodeID: "n1", ParentID: "n1"}); !IsContextCode(err, ContextCodeSelfReference) {
		t.Fatalf("self parent: %v", err)
	}
	if err := c.AddNode(CanvasNode{NodeID: "n1", DependsOn: []string{"n1"}}); !IsContextCode(err, ContextCodeSelfReference) {
		t.Fatalf("self dependency: %v", err)
	}

	// 正常添加 + 重复 node_id 拒绝。
	if err := c.AddNode(CanvasNode{NodeID: "root", Summary: "根节点"}); err != nil {
		t.Fatalf("add root: %v", err)
	}
	if err := c.AddNode(CanvasNode{NodeID: "root"}); !IsContextCode(err, ContextCodeDuplicateNode) {
		t.Fatalf("duplicate node: %v", err)
	}
	// 空状态默认为 pending；空 scope 继承画布 scope（仍是元数据）。
	n, ok := c.Node("root")
	if !ok || n.Status != CanvasStatusPending || n.Scope.TenantID != "tenant-a" || n.Scope.Visibility != VisTenant {
		t.Fatalf("root node = %+v", n)
	}
	if err := c.AddNode(CanvasNode{NodeID: "child", ParentID: "root", DependsOn: []string{"root"}, Status: CanvasStatusRunning}); err != nil {
		t.Fatalf("add child: %v", err)
	}

	// 状态更新：未知节点拒绝；正常更新版本递增。
	if err := c.UpdateNodeStatus("ghost", CanvasStatusDone); !IsContextCode(err, ContextCodeUnknownNode) {
		t.Fatalf("unknown node status update: %v", err)
	}
	if err := c.UpdateNodeStatus("child", "bogus"); !IsContextCode(err, ContextCodeInvalidStatus) {
		t.Fatalf("invalid status update: %v", err)
	}
	before, _ := c.Node("child")
	if err := c.UpdateNodeStatus("child", CanvasStatusDone); err != nil {
		t.Fatalf("update status: %v", err)
	}
	after, _ := c.Node("child")
	if after.Status != CanvasStatusDone || after.Version != before.Version+1 {
		t.Fatalf("status update did not bump version: before=%d after=%d status=%s", before.Version, after.Version, after.Status)
	}

	// refs：未知节点/空 ref 拒绝；重复添加幂等；外部副本不能改内部。
	if err := c.AddRef("ghost", "lims://local/x"); !IsContextCode(err, ContextCodeUnknownNode) {
		t.Fatalf("unknown node AddRef: %v", err)
	}
	if err := c.AddRef("child", " "); !IsContextCode(err, ContextCodeInvalidRef) {
		t.Fatalf("empty ref: %v", err)
	}
	if err := c.AddRef("child", "lims://local/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); err != nil {
		t.Fatalf("AddRef: %v", err)
	}
	if err := c.AddRef("child", "lims://local/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); err != nil {
		t.Fatalf("idempotent AddRef: %v", err)
	}
	got, _ := c.Node("child")
	if len(got.Refs) != 1 {
		t.Fatalf("refs = %v, want 1 unique ref", got.Refs)
	}
	got.Refs[0] = "mutated"
	again, _ := c.Node("child")
	if again.Refs[0] == "mutated" {
		t.Fatalf("mutating Node() copy changed internal canvas state")
	}

	// SetDependsOn：未知依赖/自引用/成环都拒绝；合法更新成功并递增版本。
	if err := c.SetDependsOn("root", []string{"ghost"}); !IsContextCode(err, ContextCodeUnknownDependency) {
		t.Fatalf("SetDependsOn unknown: %v", err)
	}
	if err := c.SetDependsOn("root", []string{"root"}); !IsContextCode(err, ContextCodeSelfReference) {
		t.Fatalf("SetDependsOn self: %v", err)
	}
	if err := c.SetDependsOn("root", []string{"child"}); !IsContextCode(err, ContextCodeCycleDetected) {
		t.Fatalf("SetDependsOn cycle: %v", err)
	}
	if err := c.SetDependsOn("child", []string{"root", "root"}); err != nil {
		t.Fatalf("SetDependsOn legal: %v", err)
	}
	child, _ := c.Node("child")
	if len(child.DependsOn) != 1 {
		t.Fatalf("SetDependsOn should dedupe dependencies, got %v", child.DependsOn)
	}
}

func TestCanvasModelOpenAndRebuildValidation(t *testing.T) {
	scope := ContextScope{TenantID: "tenant-a"}

	// 节点顺序任意（子在前、父在后）也可以安全重建。
	reopened, err := OpenCanvas("task-reopen", scope, []CanvasNode{
		{NodeID: "child", ParentID: "parent", DependsOn: []string{"parent"}, Status: CanvasStatusRunning},
		{NodeID: "parent", Status: CanvasStatusDone, Summary: "父节点"},
	})
	if err != nil {
		t.Fatalf("OpenCanvas out-of-order: %v", err)
	}
	snap := reopened.Snapshot()
	if len(snap) != 2 || snap[0].NodeID != "parent" || snap[1].NodeID != "child" {
		t.Fatalf("snapshot order = %+v, want parent then child", snap)
	}
	if snap[1].Scope.TenantID != "tenant-a" {
		t.Fatalf("scope should inherit canvas scope on open, got %+v", snap[1].Scope)
	}

	// 重复 node_id。
	if _, err := OpenCanvas("task-dup", scope, []CanvasNode{
		{NodeID: "a"}, {NodeID: "a"},
	}); !IsContextCode(err, ContextCodeDuplicateNode) {
		t.Fatalf("duplicate snapshot node: %v", err)
	}
	// 未知父 / 未知依赖。
	if _, err := OpenCanvas("task-parent", scope, []CanvasNode{{NodeID: "a", ParentID: "ghost"}}); !IsContextCode(err, ContextCodeUnknownParent) {
		t.Fatalf("snapshot unknown parent: %v", err)
	}
	if _, err := OpenCanvas("task-dep", scope, []CanvasNode{{NodeID: "a", DependsOn: []string{"ghost"}}}); !IsContextCode(err, ContextCodeUnknownDependency) {
		t.Fatalf("snapshot unknown dependency: %v", err)
	}
	// 自环（依赖 / 父）。
	if _, err := OpenCanvas("task-self", scope, []CanvasNode{{NodeID: "a", DependsOn: []string{"a"}}}); !IsContextCode(err, ContextCodeSelfReference) {
		t.Fatalf("snapshot self dependency: %v", err)
	}
	if _, err := OpenCanvas("task-self-parent", scope, []CanvasNode{{NodeID: "a", ParentID: "a"}}); !IsContextCode(err, ContextCodeSelfReference) {
		t.Fatalf("snapshot self parent: %v", err)
	}
	// 环路：a 依赖 b、b 依赖 a；以及父子环。
	if _, err := OpenCanvas("task-cycle", scope, []CanvasNode{
		{NodeID: "a", DependsOn: []string{"b"}},
		{NodeID: "b", DependsOn: []string{"a"}},
	}); !IsContextCode(err, ContextCodeCycleDetected) {
		t.Fatalf("snapshot dependency cycle: %v", err)
	}
	if _, err := OpenCanvas("task-parent-cycle", scope, []CanvasNode{
		{NodeID: "a", ParentID: "b"},
		{NodeID: "b", ParentID: "a"},
	}); !IsContextCode(err, ContextCodeCycleDetected) {
		t.Fatalf("snapshot parent cycle: %v", err)
	}
	// 非法状态。
	if _, err := OpenCanvas("task-bad-status", scope, []CanvasNode{{NodeID: "a", Status: "bad"}}); !IsContextCode(err, ContextCodeInvalidStatus) {
		t.Fatalf("snapshot invalid status: %v", err)
	}
	// 空 task id。
	if _, err := OpenCanvas("", scope, nil); !IsContextCode(err, ContextCodeInvalidTaskID) {
		t.Fatalf("OpenCanvas empty task id: %v", err)
	}
}

// ------------------------------------------------------------------
// 紧凑视图（summary/detail）与预算
// ------------------------------------------------------------------

func TestCanvasModelSummaryDetailViewsAndBudgets(t *testing.T) {
	scope := ContextScope{TenantID: "tenant-a", UserID: "u1", Visibility: VisTenant}
	c, err := NewCanvas("task-view", scope)
	if err != nil {
		t.Fatalf("NewCanvas: %v", err)
	}
	longSummary := strings.Repeat("节点摘要中文", 60) // > 默认 160 runes
	if err := c.AddNode(CanvasNode{
		NodeID:  "root",
		Summary: longSummary,
		Refs:    []string{"lims://local/r1", "lims://local/r2", "lims://local/r3"},
	}); err != nil {
		t.Fatalf("add root: %v", err)
	}
	if err := c.AddNode(CanvasNode{
		NodeID:   "step-1",
		ParentID: "root",
		DependsOn: []string{
			"root",
		},
		Status:  CanvasStatusRunning,
		Summary: "第一步摘要",
		Detail:  "DETAIL-ONLY-FOR-STEP-1 " + strings.Repeat("细节内容", 80),
		Refs:    []string{"lims://local/step1-ref"},
	}); err != nil {
		t.Fatalf("add step-1: %v", err)
	}
	if err := c.AddNode(CanvasNode{
		NodeID:   "step-2",
		ParentID: "root",
		DependsOn: []string{
			"root",
		},
		Status:  CanvasStatusPending,
		Summary: "第二步摘要",
		Detail:  "DETAIL-ONLY-FOR-STEP-2",
		Refs:    []string{"lims://local/step2-ref"},
	}); err != nil {
		t.Fatalf("add step-2: %v", err)
	}

	// summary 视图：只有节点级短字段，无 Detail；有界；确定性。
	v1, err := c.BuildView(CanvasViewOptions{Expand: CanvasExpandSummary, MaxSummaryChars: 40, MaxRefsPerNode: 2})
	if err != nil {
		t.Fatalf("BuildView summary: %v", err)
	}
	if v1.Detail != nil {
		t.Fatalf("summary view must not include detail")
	}
	if v1.TotalNodes != 3 || len(v1.Nodes) != 3 {
		t.Fatalf("summary view nodes = %d total=%d, want 3", len(v1.Nodes), v1.TotalNodes)
	}
	blob, _ := json.Marshal(v1)
	if strings.Contains(string(blob), "DETAIL-ONLY-FOR-STEP-1") || strings.Contains(string(blob), "DETAIL-ONLY-FOR-STEP-2") {
		t.Fatalf("summary view JSON leaked node detail: %s", string(blob))
	}
	if strings.Contains(string(blob), `"detail"`) {
		t.Fatalf("summary view JSON must not contain detail field: %s", string(blob))
	}
	if !v1.Truncated {
		t.Fatalf("expected summary view truncated (long summary/refs budget)")
	}
	hasSummaryReason, hasRefsReason := false, false
	for _, r := range v1.TruncationReasons {
		if r == ContextReasonSummaryBudget {
			hasSummaryReason = true
		}
		if r == ContextReasonRefsBudget {
			hasRefsReason = true
		}
	}
	if !hasSummaryReason || !hasRefsReason {
		t.Fatalf("truncation reasons = %v, want summary_budget & refs_budget", v1.TruncationReasons)
	}
	for _, n := range v1.Nodes {
		if len([]rune(n.Summary)) > 40 {
			t.Fatalf("node %s summary runes=%d > 40", n.NodeID, len([]rune(n.Summary)))
		}
		if n.Scope.TenantID != "tenant-a" {
			t.Fatalf("node %s missing scope metadata: %+v", n.NodeID, n.Scope)
		}
		if n.NodeID == "root" {
			if n.RefCount != 3 || len(n.Refs) != 2 || !n.RefsTruncated {
				t.Fatalf("root refs bounded fields wrong: %+v", n)
			}
			if !n.SummaryTruncated {
				t.Fatalf("root summary should be truncated")
			}
		}
	}
	// 确定性：同参数两次结果逐字节一致。
	v2, _ := c.BuildView(CanvasViewOptions{Expand: CanvasExpandSummary, MaxSummaryChars: 40, MaxRefsPerNode: 2})
	b2, _ := json.Marshal(v2)
	if !bytes.Equal(blob, b2) {
		t.Fatalf("summary view output is not deterministic")
	}

	// detail 视图：只能选一个节点，只返回该节点详情，不泄漏兄弟节点详情。
	dv, err := c.BuildView(CanvasViewOptions{Expand: CanvasExpandDetail, NodeID: "step-1", MaxDetailChars: 120})
	if err != nil {
		t.Fatalf("BuildView detail: %v", err)
	}
	if dv.Detail == nil {
		t.Fatalf("detail view missing detail")
	}
	if !strings.HasPrefix(dv.Detail.Detail, "DETAIL-ONLY-FOR-STEP-1") {
		t.Fatalf("selected detail = %q", dv.Detail.Detail)
	}
	if !dv.Detail.DetailTruncated || len([]rune(dv.Detail.Detail)) > 120 {
		t.Fatalf("detail should be bounded to 120 runes, got %d truncated=%v", len([]rune(dv.Detail.Detail)), dv.Detail.DetailTruncated)
	}
	dblob, _ := json.Marshal(dv)
	if strings.Contains(string(dblob), "DETAIL-ONLY-FOR-STEP-2") {
		t.Fatalf("detail view leaked sibling detail: %s", string(dblob))
	}
	foundDetailReason := false
	for _, r := range dv.TruncationReasons {
		if r == ContextReasonDetailBudget {
			foundDetailReason = true
		}
	}
	if !foundDetailReason {
		t.Fatalf("detail truncation reasons = %v, want detail_budget", dv.TruncationReasons)
	}
	// 其他节点仍只有摘要（无 detail 字段）。
	for _, n := range dv.Nodes {
		if n.NodeID == "step-1" {
			continue
		}
		nb, _ := json.Marshal(n)
		if strings.Contains(string(nb), "DETAIL-ONLY") {
			t.Fatalf("node %s summary leaked detail: %s", n.NodeID, string(nb))
		}
	}

	// detail 必须且只能指定一个节点。
	if _, err := c.BuildView(CanvasViewOptions{Expand: CanvasExpandDetail}); !IsContextCode(err, ContextCodeDetailNodeRequired) {
		t.Fatalf("detail without node id: %v", err)
	}
	if _, err := c.BuildView(CanvasViewOptions{Expand: CanvasExpandDetail, NodeID: "ghost"}); !IsContextCode(err, ContextCodeUnknownNode) {
		t.Fatalf("detail unknown node: %v", err)
	}
	if _, err := c.BuildView(CanvasViewOptions{Expand: "full"}); !IsContextCode(err, ContextCodeInvalidExpandMode) {
		t.Fatalf("invalid expand mode: %v", err)
	}

	// 节点数预算：超出 MaxNodes 的节点被省略且有原因。
	small, _ := c.BuildView(CanvasViewOptions{Expand: CanvasExpandSummary, MaxNodes: 2})
	if len(small.Nodes) != 2 || small.OmittedNodes != 1 || !small.Truncated {
		t.Fatalf("MaxNodes view = nodes:%d omitted:%d truncated:%v", len(small.Nodes), small.OmittedNodes, small.Truncated)
	}
	hasMaxNodesReason := false
	for _, r := range small.TruncationReasons {
		if r == ContextReasonMaxNodesBudget {
			hasMaxNodesReason = true
		}
	}
	if !hasMaxNodesReason {
		t.Fatalf("MaxNodes truncation reasons = %v, want max_nodes_budget", small.TruncationReasons)
	}
	// detail 仍能打开被 MaxNodes 省略的节点（选中节点详情不让位给列表预算）。
	omin, err := c.BuildView(CanvasViewOptions{Expand: CanvasExpandDetail, NodeID: "step-2", MaxNodes: 1})
	if err != nil {
		t.Fatalf("detail on omitted node: %v", err)
	}
	if omin.Detail == nil || omin.Detail.NodeID != "step-2" || !strings.HasPrefix(omin.Detail.Detail, "DETAIL-ONLY-FOR-STEP-2") {
		t.Fatalf("detail for omitted node = %+v", omin.Detail)
	}
}

func TestCanvasModelMermaidEscaping(t *testing.T) {
	c, _ := NewCanvas("task-mermaid", ContextScope{TenantID: "tenant-a"})
	if err := c.AddNode(CanvasNode{
		NodeID:  `root"quoted`,
		Summary: "第一行\n第二行 \"引号\" [方括号] --> 伪边",
	}); err != nil {
		t.Fatalf("add root: %v", err)
	}
	if err := c.AddNode(CanvasNode{
		NodeID:    "child",
		ParentID:  `root"quoted`,
		DependsOn: []string{`root"quoted`},
		Summary:   "子节点摘要",
	}); err != nil {
		t.Fatalf("add child: %v", err)
	}
	out := c.Mermaid()
	if !strings.HasPrefix(out, "flowchart LR\n") {
		t.Fatalf("mermaid must start with flowchart LR, got:\n%s", out)
	}
	if !strings.Contains(out, "#quot;") {
		t.Fatalf("mermaid did not escape quote in label:\n%s", out)
	}
	if strings.Contains(out, `"引号"`) {
		t.Fatalf("mermaid leaked unescaped quote:\n%s", out)
	}
	// 每一行节点标签必须是单行且只有包裹标签的两个引号（没有未转义引号/换行）。
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.Contains(line, "```") {
			t.Fatalf("unexpected fence in %q", line)
		}
		if strings.Contains(line, "[\"") {
			if strings.Count(line, `"`) != 2 {
				t.Fatalf("node label line has unescaped quotes (%d): %q", strings.Count(line, `"`), line)
			}
			if strings.Contains(line, "\\n") || strings.Count(line, "\n") > 0 {
				t.Fatalf("node label line contains newline: %q", line)
			}
		}
	}
	if !strings.Contains(out, "n0 --> n1") {
		t.Fatalf("mermaid missing dependency edge:\n%s", out)
	}
	// 确定性：重复调用输出一致。
	if out2 := c.Mermaid(); out2 != out {
		t.Fatalf("mermaid output is not deterministic")
	}
	// 空画布也返回合法 flowchart。
	empty, _ := NewCanvas("task-empty", ContextScope{TenantID: "tenant-a"})
	if got := empty.Mermaid(); got != "flowchart LR\n" {
		t.Fatalf("empty mermaid = %q", got)
	}
}

// ------------------------------------------------------------------
// 端到端闭环：两次长输出 → 画布 → 压缩视图 → 单节点展开 → 关闭重开恢复
// ------------------------------------------------------------------

func TestContextPackEndToEndOffloadCanvasAndRecovery(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store1, err := NewLocalRefStore(&ArchiveConfig{Path: dir, Backend: "local"})
	if err != nil {
		t.Fatalf("NewLocalRefStore: %v", err)
	}
	scope := ContextScope{TenantID: "tenant-a", UserID: "u1", AgentID: "agent-1", Visibility: VisTenant}

	raw1 := strings.Repeat("工具输出一：中文内容 batch-alpha ", 260) + "END-OUTPUT-1-SECRET"
	raw2 := strings.Repeat("tool output two: english payload beta ", 240) + "END-OUTPUT-2-SECRET"
	r1 := mustOffload(t, store1, "out-1", raw1, 160)
	r2 := mustOffload(t, store1, "out-2", raw2, 160)
	if r1.Ref == "" || r2.Ref == "" || r1.Ref == r2.Ref {
		t.Fatalf("refs should be distinct non-empty: %q %q", r1.Ref, r2.Ref)
	}

	// 建 DAG：一个收集节点带两份 ref，一个分析节点依赖它。
	c, err := NewCanvas("task-e2e", scope)
	if err != nil {
		t.Fatalf("NewCanvas: %v", err)
	}
	if err := c.AddNode(CanvasNode{
		NodeID:  "collect",
		Summary: "收集两次长工具输出",
		Refs:    []string{r1.Ref, r2.Ref},
	}); err != nil {
		t.Fatalf("add collect: %v", err)
	}
	if err := c.AddNode(CanvasNode{
		NodeID:    "analyze",
		ParentID:  "collect",
		DependsOn: []string{"collect"},
		Status:    CanvasStatusRunning,
		Summary:   "分析两个输出",
		Detail:    "分析节点详情：对比输出一与输出二的差异（仅此节点展开可见）",
	}); err != nil {
		t.Fatalf("add analyze: %v", err)
	}
	if err := c.UpdateNodeStatus("collect", CanvasStatusDone); err != nil {
		t.Fatalf("update collect: %v", err)
	}

	// 压缩视图：只包含摘要/索引，不包含原文尾部标记，也不包含任何节点详情。
	summaryView, err := c.BuildView(CanvasViewOptions{Expand: CanvasExpandSummary})
	if err != nil {
		t.Fatalf("summary view: %v", err)
	}
	sb, _ := json.Marshal(summaryView)
	if strings.Contains(string(sb), "END-OUTPUT-1-SECRET") || strings.Contains(string(sb), "END-OUTPUT-2-SECRET") {
		t.Fatalf("summary payload leaked raw tool output: %s", string(sb))
	}
	if strings.Contains(string(sb), "仅此节点展开可见") {
		t.Fatalf("summary payload leaked node detail: %s", string(sb))
	}
	// 视图通过 ref 索引可定位、且摘要字段有界。
	foundCollect := false
	for _, n := range summaryView.Nodes {
		if n.NodeID == "collect" {
			foundCollect = true
			if n.RefCount != 2 || len(n.Refs) != 2 {
				t.Fatalf("collect refs index = %+v", n)
			}
			if n.Status != CanvasStatusDone {
				t.Fatalf("collect status = %s, want done", n.Status)
			}
		}
	}
	if !foundCollect {
		t.Fatalf("summary view missing collect node")
	}

	// 只展开一个节点。
	detailView, err := c.BuildView(CanvasViewOptions{Expand: CanvasExpandDetail, NodeID: "analyze"})
	if err != nil {
		t.Fatalf("detail view: %v", err)
	}
	if detailView.Detail == nil || detailView.Detail.NodeID != "analyze" {
		t.Fatalf("detail view selected = %+v", detailView.Detail)
	}
	if !strings.Contains(detailView.Detail.Detail, "仅此节点展开可见") {
		t.Fatalf("detail view missing selected detail: %q", detailView.Detail.Detail)
	}

	// 模拟"关闭重开"：节点快照 JSON 落盘→重新反序列化，新 LocalRefStore 指向同一持久目录。
	persisted, err := json.Marshal(c.Snapshot())
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	var persistedNodes []CanvasNode
	if err := json.Unmarshal(persisted, &persistedNodes); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	store2, err := NewLocalRefStore(&ArchiveConfig{Path: dir, Backend: "local"})
	if err != nil {
		t.Fatalf("reopen LocalRefStore: %v", err)
	}
	reopened, err := OpenCanvas("task-e2e", scope, persistedNodes)
	if err != nil {
		t.Fatalf("OpenCanvas after restart: %v", err)
	}
	// 重启后：摘要/详情视图仍成立，持久 ref 取回逐字节原文。
	reopenView, err := reopened.BuildView(CanvasViewOptions{Expand: CanvasExpandDetail, NodeID: "analyze"})
	if err != nil {
		t.Fatalf("reopened detail view: %v", err)
	}
	if reopenView.Detail == nil || !strings.Contains(reopenView.Detail.Detail, "仅此节点展开可见") {
		t.Fatalf("reopened detail view lost detail: %+v", reopenView.Detail)
	}
	reopenedCollect, ok := reopened.Node("collect")
	if !ok || reopenedCollect.Status != CanvasStatusDone || len(reopenedCollect.Refs) != 2 {
		t.Fatalf("reopened collect = %+v ok=%v", reopenedCollect, ok)
	}
	got1, err := store2.Get(ctx, reopenedCollect.Refs[0])
	if err != nil {
		t.Fatalf("reopen get ref1: %v", err)
	}
	got2, err := store2.Get(ctx, reopenedCollect.Refs[1])
	if err != nil {
		t.Fatalf("reopen get ref2: %v", err)
	}
	if !bytes.Equal(got1, []byte(raw1)) || !bytes.Equal(got2, []byte(raw2)) {
		t.Fatalf("reopened refs did not recover identical raw outputs")
	}
	// 节点状态/版本来自持久快照，未丢失。
	if reopenedCollect.Version < 2 {
		t.Fatalf("reopened collect version = %d, want >=2 after status update", reopenedCollect.Version)
	}
	// 序列化视图不携带 scope 之外的默认放行（空 scope 不是 public）。
	emptyScopeCanvas, _ := NewCanvas("task-scope", ContextScope{})
	_ = emptyScopeCanvas.AddNode(CanvasNode{NodeID: "n"})
	scopeView, _ := emptyScopeCanvas.BuildView(CanvasViewOptions{Expand: CanvasExpandSummary})
	sj, _ := json.Marshal(scopeView)
	if strings.Contains(string(sj), `"visibility":"public"`) {
		t.Fatalf("empty scope must not be serialized as public: %s", string(sj))
	}
	if strings.Contains(string(sj), "自动放行") {
		t.Fatalf("unexpected permission grant marker in output")
	}
}

// TestContextPackPayloadMeasurement 记录实现级 payload 字符/字节与耗时，
// 供 .hive/summary.md 引用可复现的离线数据（不是端到端 Token 节省或成功率证据）。
func TestContextPackPayloadMeasurement(t *testing.T) {
	store := newTempLocalRefStore(t)
	scope := ContextScope{TenantID: "tenant-a", UserID: "u1", Visibility: VisTenant}
	raw1 := strings.Repeat("工具输出一：中文内容 batch-alpha，包含多行日志与路径 /var/log/x.log\n", 120) + "END-1"
	raw2 := strings.Repeat("tool-output-two english payload beta, repeated line for long tool result\n", 120) + "END-2"

	start := time.Now()
	r1 := mustOffload(t, store, "m-out-1", raw1, DefaultContextSummaryRunes)
	r2 := mustOffload(t, store, "m-out-2", raw2, DefaultContextSummaryRunes)
	c, _ := NewCanvas("task-measure", scope)
	_ = c.AddNode(CanvasNode{NodeID: "collect", Summary: "收集两次长输出", Refs: []string{r1.Ref, r2.Ref}})
	_ = c.AddNode(CanvasNode{NodeID: "analyze", ParentID: "collect", DependsOn: []string{"collect"}, Summary: "分析输出", Detail: strings.Repeat("选中节点详情 ", 60)})
	summaryView, _ := c.BuildView(CanvasViewOptions{Expand: CanvasExpandSummary})
	detailView, _ := c.BuildView(CanvasViewOptions{Expand: CanvasExpandDetail, NodeID: "analyze"})
	elapsed := time.Since(start)

	orig := raw1 + raw2
	origRunes := utf8.RuneCountInString(orig)
	origBytes := len(orig)
	summaryJSON, _ := json.Marshal(summaryView)
	detailJSON, _ := json.Marshal(detailView)
	t.Logf("MEASURE go=%s orig_runes=%d orig_bytes=%d summary_runes=%d summary_bytes=%d detail_runes=%d detail_bytes=%d elapsed_ms=%.3f",
		"go1.25.14",
		origRunes, origBytes,
		utf8.RuneCount(summaryJSON), len(summaryJSON),
		utf8.RuneCount(detailJSON), len(detailJSON),
		float64(elapsed.Microseconds())/1000.0)
	if len(summaryJSON) >= origBytes {
		t.Fatalf("summary payload (%d bytes) should be smaller than raw original (%d bytes)", len(summaryJSON), origBytes)
	}
}
