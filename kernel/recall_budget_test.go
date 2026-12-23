package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// fixtureTokenCounter 是测试夹具适配器：把每个汉字/其它非 ASCII rune 计 1 token，
// 连续 ASCII 字母数字串计 1 token，标点计 1 token；仅用于验证适配器契约与预算逻辑，
// 不作为生产 tokenizer，也不把字符数冒充生产精确 token。
type fixtureTokenCounter struct {
	mu       sync.Mutex
	failOn   string
	delayOn  string
	delay    time.Duration
	calls    int
	blockCh  <-chan struct{}
}

func (c *fixtureTokenCounter) Name() string    { return "fixture-bpe" }
func (c *fixtureTokenCounter) Version() string { return "v1.0.0-test" }
func (c *fixtureTokenCounter) Count(text string) (int, error) {
	c.mu.Lock()
	c.calls++
	failOn, delayOn, delay, blockCh := c.failOn, c.delayOn, c.delay, c.blockCh
	c.mu.Unlock()
	if failOn != "" && strings.Contains(text, failOn) {
		return 0, errors.New("fixture tokenizer rejected input")
	}
	if delayOn != "" && strings.Contains(text, delayOn) {
		if blockCh != nil {
			select {
			case <-blockCh:
			case <-time.After(delay):
			}
		} else {
			time.Sleep(delay)
		}
	}
	return fixtureCountTokens(text), nil
}

func fixtureCountTokens(s string) int {
	re := regexp.MustCompile(`[\p{Han}]|[A-Za-z0-9]+|[^\s]`)
	return len(re.FindAllString(s, -1))
}

func budgetTestCounter() *fixtureTokenCounter { return &fixtureTokenCounter{} }

func TestRecallBudgetValidationAndEmptyStable(t *testing.T) {
	// 非法/负预算显式拒绝。
	badBudgets := []RecallBudget{
		{MaxItems: -1}, {MaxChars: -1}, {MaxBytes: -1}, {MaxTokens: -1}, {TimeoutMS: -1},
		{TimeoutMS: 100}, // 只有超时没有硬上限
		{},               // 无硬上限
	}
	for i, b := range badBudgets {
		if _, err := AssembleContext(context.Background(), ContextAssemblyRequest{TenantID: "t1", Budget: b}, nil, nil, nil); !errors.Is(err, ErrRecallBudgetInvalid) {
			t.Fatalf("bad budget %d (%+v) err=%v, want ErrRecallBudgetInvalid", i, b, err)
		}
	}
	// 空结果稳定空集（非 nil），重复调用一致。
	req := ContextAssemblyRequest{TenantID: "t1", Budget: RecallBudget{MaxItems: 5, MaxChars: 100, MaxBytes: 300, TimeoutMS: 1000}}
	a, err := AssembleContext(context.Background(), req, nil, nil, nil)
	if err != nil {
		t.Fatalf("assemble empty: %v", err)
	}
	b, err := AssembleContext(context.Background(), req, []RecallCandidate{}, nil, nil)
	if err != nil {
		t.Fatalf("assemble empty slice: %v", err)
	}
	if a.Items == nil || len(a.Items) != 0 || b.Items == nil || len(b.Items) != 0 {
		t.Fatalf("empty items must be non-nil empty: %#v / %#v", a.Items, b.Items)
	}
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("empty result not stable: %+v vs %+v", a, b)
	}
	if a.Usage.RemainingItems != 5 || a.Usage.RemainingChars != 100 || a.Usage.RemainingBytes != 300 || a.Usage.RemainingTokens != -1 || a.Usage.TokensCounted {
		t.Fatalf("empty usage=%+v", a.Usage)
	}

	// token 预算必须注入真实适配器，缺 name/version 也显式拒绝，不退化成字符近似。
	tokReq := ContextAssemblyRequest{TenantID: "t1", Budget: RecallBudget{MaxTokens: 10}}
	cands := []RecallCandidate{{Kind: "memory", ID: "m1", Text: "hello"}}
	if _, err := AssembleContext(context.Background(), tokReq, cands, nil, nil); !errors.Is(err, ErrTokenCounterUnavailable) {
		t.Fatalf("nil counter err=%v, want ErrTokenCounterUnavailable", err)
	}
	if _, err := AssembleContext(context.Background(), tokReq, cands, nil, &fixtureTokenCounterNoVersion{}); !errors.Is(err, ErrTokenCounterUnavailable) {
		t.Fatalf("counter without version err=%v, want ErrTokenCounterUnavailable", err)
	}
	// 无 token 预算但有适配器时记录真实版本/计数；无适配器时明确 TokensCounted=false。
	noTokBudget := ContextAssemblyRequest{TenantID: "t1", Budget: RecallBudget{MaxChars: 100}}
	r1, err := AssembleContext(context.Background(), noTokBudget, cands, nil, nil)
	if err != nil || r1.Usage.TokensCounted || r1.Usage.Tokenizer != "" {
		t.Fatalf("no counter usage=%+v err=%v", r1.Usage, err)
	}
	r2, err := AssembleContext(context.Background(), noTokBudget, cands, nil, budgetTestCounter())
	if err != nil || !r2.Usage.TokensCounted || r2.Usage.TokenizerVersion != "v1.0.0-test" || r2.Usage.Tokens != 1 || r2.Items[0].IncludedTokens != 1 {
		t.Fatalf("counter usage=%+v items=%+v err=%v", r2.Usage, r2.Items, err)
	}
	// 仅按将注入的 Text 计数：Summary/Title/evidence 元数据不扩大 token 预算消耗。
	r3, err := AssembleContext(context.Background(), noTokBudget, []RecallCandidate{{
		Kind: "skill", ID: "s1", Title: "很长的标题很长的标题", Summary: "很长的摘要摘要摘要",
		Text: "hi", EvidenceRefs: []SkillEvidenceRef{{Kind: "memory", Ref: "m1", Summary: "证据证据证据"}},
	}}, nil, budgetTestCounter())
	if err != nil || r3.Usage.Tokens != 1 || r3.Items[0].IncludedTokens != 1 || r3.Items[0].IncludedRunes != 2 || r3.Items[0].IncludedBytes != 2 {
		t.Fatalf("count only Text usage=%+v item=%+v err=%v", r3.Usage, r3.Items, err)
	}
}

type fixtureTokenCounterNoVersion struct{}

func (fixtureTokenCounterNoVersion) Name() string                 { return "no-version" }
func (fixtureTokenCounterNoVersion) Version() string              { return "" }
func (fixtureTokenCounterNoVersion) Count(string) (int, error)    { return 1, nil }

func TestRecallBudgetHardLimitsUTF8TruncationAndOversizedSkip(t *testing.T) {
	// 恰好等于上限：不截断、不超限。
	exact := []RecallCandidate{{Kind: "memory", ID: "exact", Text: "é中a"}} // 3 runes, 6 bytes
	r, err := AssembleContext(context.Background(), ContextAssemblyRequest{
		TenantID: "t1", Budget: RecallBudget{MaxItems: 1, MaxChars: 3, MaxBytes: 6, MaxTokens: 3},
	}, exact, nil, budgetTestCounter())
	if err != nil {
		t.Fatalf("exact assemble: %v", err)
	}
	if len(r.Items) != 1 || r.Items[0].Truncated || r.Items[0].TruncationReason != "" ||
		r.Usage.Chars != 3 || r.Usage.Bytes != 6 || r.Usage.Tokens != 3 || !r.Usage.TokensCounted ||
		r.Usage.RemainingChars != 0 || r.Usage.RemainingBytes != 0 || r.Usage.RemainingTokens != 0 || r.Usage.RemainingItems != 0 {
		t.Fatalf("exact result=%+v", r)
	}

	// UTF-8 多字节截断：max_bytes 实际执行，按 rune 边界截断，不产生非法 UTF-8。
	multi := []RecallCandidate{{Kind: "memory", ID: "m-multi", Text: "é中a"}}
	r, err = AssembleContext(context.Background(), ContextAssemblyRequest{
		TenantID: "t1", Budget: RecallBudget{MaxChars: 10, MaxBytes: 5},
	}, multi, nil, budgetTestCounter())
	if err != nil {
		t.Fatalf("multibyte assemble: %v", err)
	}
	if len(r.Items) != 1 || r.Items[0].Text != "é中" || !r.Items[0].Truncated || !strings.Contains(r.Items[0].TruncationReason, "max_bytes") ||
		r.Items[0].IncludedRunes != 2 || r.Items[0].IncludedBytes != 5 || r.Usage.Bytes != 5 || !utf8.ValidString(r.Items[0].Text) {
		t.Fatalf("multibyte result=%+v", r)
	}

	// 超长候选不能导致全空：第一个中文候选 6 字节放不进 2 字节预算，跳过它后放入 ASCII 候选。
	skip := []RecallCandidate{
		{Kind: "memory", ID: "too-big", Text: "中文"},
		{Kind: "memory", ID: "fits", Text: "ok"},
		{Kind: "memory", ID: "later", Text: "no"},
	}
	r, err = AssembleContext(context.Background(), ContextAssemblyRequest{
		TenantID: "t1", Budget: RecallBudget{MaxChars: 10, MaxBytes: 2},
	}, skip, nil, nil)
	if err != nil {
		t.Fatalf("skip assemble: %v", err)
	}
	if len(r.Items) != 1 || r.Items[0].ID != "fits" || r.ExcludedCounts["max_bytes"] != 2 || r.Usage.Bytes != 2 {
		t.Fatalf("oversized skip result=%+v", r)
	}

	// 贪心选入：第一项超长但可截断，占满字符预算；后续不再装入，不越界。
	long := []RecallCandidate{
		{Kind: "memory", ID: "long", Text: strings.Repeat("长", 50)},
		{Kind: "memory", ID: "after", Text: "should-not-fit"},
	}
	r, err = AssembleContext(context.Background(), ContextAssemblyRequest{
		TenantID: "t1", Budget: RecallBudget{MaxItems: 2, MaxChars: 7, MaxBytes: 100},
	}, long, nil, nil)
	if err != nil {
		t.Fatalf("long assemble: %v", err)
	}
	if len(r.Items) != 1 || r.Items[0].ID != "long" || r.Items[0].IncludedRunes != 7 || !r.Items[0].Truncated ||
		r.Usage.Chars != 7 || r.Usage.Bytes != 21 || r.ExcludedCounts["max_chars"] != 1 {
		t.Fatalf("long greedy result=%+v", r)
	}

	// 极小预算：max_items=1；max_chars=1；max_bytes=1 只允许单 ASCII。
	tiny := []RecallCandidate{{Kind: "memory", ID: "a", Text: "ab"}, {Kind: "memory", ID: "b", Text: "cd"}}
	r, err = AssembleContext(context.Background(), ContextAssemblyRequest{
		TenantID: "t1", Budget: RecallBudget{MaxItems: 1, MaxChars: 1, MaxBytes: 1},
	}, tiny, nil, nil)
	if err != nil || len(r.Items) != 1 || r.Items[0].Text != "a" || r.Usage.Chars != 1 || r.Usage.Bytes != 1 || r.ExcludedCounts["max_items"] != 1 {
		t.Fatalf("tiny budget result=%+v err=%v", r, err)
	}

	// token 硬预算：按真实适配器计数截断，不按字符近似；超 token 后停止。
	tokCandidates := []RecallCandidate{
		{Kind: "memory", ID: "tok", Text: "one two three four"},
		{Kind: "memory", ID: "tok2", Text: "five"},
	}
	r, err = AssembleContext(context.Background(), ContextAssemblyRequest{
		TenantID: "t1", Budget: RecallBudget{MaxItems: 5, MaxChars: 100, MaxBytes: 100, MaxTokens: 3},
	}, tokCandidates, nil, budgetTestCounter())
	if err != nil {
		t.Fatalf("token budget assemble: %v", err)
	}
	if len(r.Items) != 1 || r.Items[0].ID != "tok" || r.Usage.Tokens > 3 || r.Items[0].IncludedTokens > 3 || !r.Items[0].Truncated ||
		!strings.Contains(r.Items[0].TruncationReason, "max_tokens") || !r.Usage.TokensCounted || r.Usage.TokenizerVersion != "v1.0.0-test" ||
		r.ExcludedCounts["max_tokens"] < 1 {
		t.Fatalf("token budget result=%+v excluded=%+v", r, r.ExcludedCounts)
	}

	// tokenizer 计数失败：token 预算下跳过该候选并显式降级，不装入未计数内容。
	failing := &fixtureTokenCounter{failOn: "BAD"}
	mixed := []RecallCandidate{
		{Kind: "memory", ID: "bad", Text: "BAD content"},
		{Kind: "memory", ID: "good", Text: "hello world"},
	}
	r, err = AssembleContext(context.Background(), ContextAssemblyRequest{
		TenantID: "t1", Budget: RecallBudget{MaxTokens: 5},
	}, mixed, nil, failing)
	if err != nil {
		t.Fatalf("token error assemble: %v", err)
	}
	if len(r.Items) != 1 || r.Items[0].ID != "good" || r.ExcludedCounts["token_count_error"] != 1 || !r.Degraded || len(r.Degradations) == 0 {
		t.Fatalf("token error result=%+v", r)
	}
	// 全部无法计数时明确空集 + 降级，不当完整成功。
	r, err = AssembleContext(context.Background(), ContextAssemblyRequest{
		TenantID: "t1", Budget: RecallBudget{MaxTokens: 5},
	}, []RecallCandidate{{Kind: "memory", ID: "bad", Text: "BAD"}}, nil, &fixtureTokenCounter{failOn: "BAD"})
	if err != nil || len(r.Items) != 0 || !r.Degraded || r.ExcludedCounts["token_count_error"] != 1 {
		t.Fatalf("all token errors result=%+v err=%v", r, err)
	}

	// 无 token 预算但可选测量失败：字符/字节硬限制仍生效，token 数显式标为不可用（不报假 0 为已计数）。
	r, err = AssembleContext(context.Background(), ContextAssemblyRequest{
		TenantID: "t1", Budget: RecallBudget{MaxChars: 20},
	}, []RecallCandidate{{Kind: "memory", ID: "bad", Text: "BAD"}}, nil, &fixtureTokenCounter{failOn: "BAD"})
	if err != nil || len(r.Items) != 1 || r.Usage.TokensCounted || r.Usage.Tokens != 0 || !r.Degraded {
		t.Fatalf("optional measurement error result=%+v err=%v", r, err)
	}
}

func TestRecallBudgetTimeoutPreservesPartialAndMarksDegraded(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	counter := &fixtureTokenCounter{blockCh: block}
	counter.delayOn = "SECOND"
	counter.delay = 2 * time.Second
	cands := []RecallCandidate{
		{Kind: "memory", ID: "first", Text: "FIRST completed"},
		{Kind: "memory", ID: "second", Text: "SECOND blocked"},
		{Kind: "memory", ID: "third", Text: "third never reached"},
	}
	start := time.Now()
	r, err := AssembleContext(context.Background(), ContextAssemblyRequest{
		TenantID: "t1", Budget: RecallBudget{MaxItems: 5, MaxChars: 200, MaxBytes: 400, MaxTokens: 20, TimeoutMS: 25},
	}, cands, nil, counter)
	if err != nil {
		t.Fatalf("timeout assemble: %v", err)
	}
	if time.Since(start) > 1*time.Second {
		t.Fatalf("timeout not enforced promptly: %s", time.Since(start))
	}
	if len(r.Items) != 1 || r.Items[0].ID != "first" || !r.TimedOut || !r.Degraded || r.ExcludedCounts["timeout"] != 2 {
		t.Fatalf("timeout result=%+v", r)
	}
	foundTimeout := false
	for _, d := range r.Degradations {
		if d.Code == "timeout" {
			foundTimeout = true
		}
	}
	if !foundTimeout {
		t.Fatalf("missing timeout degradation: %+v", r.Degradations)
	}
	// 已取消上下文：显式标 degraded/canceled，不装任何条目。
	canceledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	rc, err := AssembleContext(canceledCtx, ContextAssemblyRequest{
		TenantID: "t1", Budget: RecallBudget{MaxChars: 100, TimeoutMS: 1000},
	}, cands, nil, nil)
	if err != nil || len(rc.Items) != 0 || !rc.Degraded || rc.TimedOut || rc.ExcludedCounts["canceled"] != len(cands) {
		t.Fatalf("canceled context result=%+v err=%v", rc, err)
	}

	// 预算合并：Loadout 默认预算 + MaxBudget 硬上限生效并显式标 clamped。
	cfg := &LoadoutConfig{
		LoadoutID: "lo", Version: "1.0.0", Scope: LoadoutScope{TenantID: "t1"},
		Categories: []LoadoutCategory{{Name: "fact", AssetKind: "memory", MemoryKinds: []MemoryKind{KindFact}, Priority: 10}},
		DefaultBudget: &RecallBudget{MaxChars: 100, MaxBytes: 300, TimeoutMS: 500},
		MaxBudget:     &RecallBudget{MaxItems: 2, MaxChars: 50, MaxBytes: 150},
	}
	r, err = AssembleContext(context.Background(), ContextAssemblyRequest{TenantID: "t1"}, []RecallCandidate{
		{Kind: "memory", ID: "m1", MemoryKind: KindFact, Text: strings.Repeat("x", 40)},
		{Kind: "memory", ID: "m2", MemoryKind: KindFact, Text: strings.Repeat("y", 40)},
		{Kind: "memory", ID: "m3", MemoryKind: KindFact, Text: "zzz"},
	}, cfg, nil)
	if err != nil {
		t.Fatalf("loadout budget merge: %v", err)
	}
	if r.Usage.MaxItems != 2 || r.Usage.MaxChars != 50 || r.Usage.MaxBytes != 150 || r.Usage.TimeoutMS != 500 ||
		!r.Degraded || len(r.Items) != 2 || r.Usage.Chars > 50 || r.Usage.Bytes > 150 {
		t.Fatalf("loadout budget result usage=%+v items=%d degraded=%v", r.Usage, len(r.Items), r.Degraded)
	}
	// 第二项 40 chars 超过剩余 10 chars → 截断；不得越界。
	if !r.Items[1].Truncated || r.Items[1].TruncationReason == "" || r.Items[1].IncludedRunes > 10 {
		t.Fatalf("second item not truncated within remaining budget: %+v", r.Items[1])
	}
	// 请求预算超过 MaxBudget 时 clamped。
	r, err = AssembleContext(context.Background(), ContextAssemblyRequest{
		TenantID: "t1", Budget: RecallBudget{MaxItems: 10, MaxChars: 999, MaxBytes: 999, TimeoutMS: 9000},
	}, []RecallCandidate{{Kind: "memory", ID: "m1", MemoryKind: KindFact, Text: "ok"}}, cfg, nil)
	if err != nil || r.Usage.MaxItems != 2 || r.Usage.MaxChars != 50 || r.Usage.MaxBytes != 150 {
		t.Fatalf("clamped budget=%+v err=%v", r.Usage, err)
	}
	foundClamp := false
	for _, d := range r.Degradations {
		if d.Code == "loadout_max_budget_clamped" {
			foundClamp = true
		}
	}
	if !foundClamp {
		t.Fatalf("missing clamp degradation: %+v", r.Degradations)
	}
}

func TestRecallBudgetStablePriorityQuotasAndKindFiltering(t *testing.T) {
	cfg := &LoadoutConfig{
		LoadoutID: "team-loadout", Version: "1.0.0", Scope: LoadoutScope{TenantID: "t1"},
		Categories: []LoadoutCategory{
			{Name: "skills", AssetKind: "skill", Priority: 100, MaxItems: 1, MaxChars: 120},
			{Name: "facts", AssetKind: "memory", MemoryKinds: []MemoryKind{KindFact}, Priority: 50, MaxItems: 2},
			{Name: "procedures", AssetKind: "memory", MemoryKinds: []MemoryKind{KindProcedure}, Priority: 40},
		},
	}
	cands := []RecallCandidate{
		{Kind: "memory", ID: "fact-1", Version: "2", MemoryKind: KindFact, Text: "fact one", Score: 0.9, Rank: 1},
		{Kind: "skill", ID: "skill-1", Version: "1.2.0", Text: "skill summary one", Summary: "skill summary one", Score: 0.4, Rank: 1,
			EvidenceRefs: []SkillEvidenceRef{{Kind: "memory", Ref: "m-evidence", Summary: "evidence"}}},
		{Kind: "skill", ID: "skill-2", Version: "1.0.0", Text: "skill two", Summary: "skill two", Score: 0.99, Rank: 2},
		{Kind: "memory", ID: "proc-1", MemoryKind: KindProcedure, Text: "procedure text", Score: 0.8, Rank: 2},
		{Kind: "memory", ID: "fact-2", MemoryKind: KindFact, Text: "fact two", Score: 0.7, Rank: 2},
		{Kind: "memory", ID: "goal-1", MemoryKind: KindGoal, Text: "goal not allowed", Score: 1.0, Rank: 1},
		{Kind: "weird", ID: "bad-kind", Text: "unsupported"},
	}
	req := ContextAssemblyRequest{TenantID: "t1", TeamID: "team", ProjectID: "proj", Task: "release", Role: "coder", Budget: RecallBudget{MaxItems: 10, MaxChars: 1000, MaxBytes: 3000}}
	r1, err := AssembleContext(context.Background(), req, cands, cfg, budgetTestCounter())
	if err != nil {
		t.Fatalf("assemble1: %v", err)
	}
	r2, err := AssembleContext(context.Background(), req, cands, cfg, budgetTestCounter())
	if err != nil {
		t.Fatalf("assemble2: %v", err)
	}
	if !reflect.DeepEqual(r1, r2) {
		t.Fatalf("same input/config not stable:\n%+v\n%+v", r1, r2)
	}
	if r1.LoadoutID != cfg.LoadoutID || r1.LoadoutVersion != cfg.Version || r1.Role != "coder" {
		t.Fatalf("loadout metadata=%+v", r1)
	}
	// 优先级：skill(100) > fact(50) > procedure(40)；同优先级保持原召回顺序（fact-1 先于 fact-2）。
	gotIDs := make([]string, 0, len(r1.Items))
	for _, it := range r1.Items {
		gotIDs = append(gotIDs, it.ID)
	}
	wantIDs := []string{"skill-1", "fact-1", "fact-2", "proc-1"}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("priority order=%v, want %v (excluded=%+v)", gotIDs, wantIDs, r1.ExcludedCounts)
	}
	if r1.ExcludedCounts["quota_max_items"] != 1 || r1.ExcludedCounts["not_in_loadout"] != 1 || r1.ExcludedCounts["unsupported_kind"] != 1 {
		t.Fatalf("excluded counts=%+v", r1.ExcludedCounts)
	}
	// skill 证据引用/provenance 保留。
	if len(r1.Items[0].EvidenceRefs) != 1 || r1.Items[0].EvidenceRefs[0].Ref != "m-evidence" || r1.Items[0].Category != "skills" || r1.Items[0].Priority != 100 {
		t.Fatalf("skill provenance=%+v", r1.Items[0])
	}
	// 原始记忆相对 RRF 顺序不变（fact-1 在 fact-2 前）。
	if r1.Items[1].ID != "fact-1" || r1.Items[2].ID != "fact-2" {
		t.Fatalf("fact order changed: %v", gotIDs)
	}

	// 每类配额：skills 类别 max_chars 被超长 skill 截断；后续超配额由 max_items 限制。
	cfgQuota := *cfg
	cfgQuota.Categories = append([]LoadoutCategory(nil), cfg.Categories...)
	cfgQuota.Categories[0].MaxItems = 5
	cfgQuota.Categories[0].MaxChars = 5
	cfgQuota.Categories[1].MaxChars = 6
	rq, err := AssembleContext(context.Background(), ContextAssemblyRequest{
		TenantID: "t1", Budget: RecallBudget{MaxItems: 10, MaxChars: 1000, MaxBytes: 3000},
	}, []RecallCandidate{
		{Kind: "skill", ID: "long-skill", Text: strings.Repeat("技", 20)},
		{Kind: "skill", ID: "skill-quota-out", Text: "再见"},
		{Kind: "memory", ID: "fact-long", MemoryKind: KindFact, Text: "fact longer than six"},
	}, &cfgQuota, nil)
	if err != nil {
		t.Fatalf("quota assemble: %v", err)
	}
	if len(rq.Items) != 2 || rq.Items[0].ID != "long-skill" || rq.Items[0].IncludedRunes != 5 || rq.ExcludedCounts["quota_max_chars"] < 1 ||
		rq.Items[1].ID != "fact-long" || rq.Items[1].IncludedRunes != 6 || !rq.Items[1].Truncated {
		t.Fatalf("quota result items=%+v excluded=%+v", rq.Items, rq.ExcludedCounts)
	}
}

func TestRecallBudgetABMeasurementAndRRFOrderUnchanged(t *testing.T) {
	cfg := &LoadoutConfig{
		LoadoutID: "ab-loadout", Version: "1.0.0", Scope: LoadoutScope{TenantID: "t1", Role: "coder"},
		Categories: []LoadoutCategory{
			{Name: "skills", AssetKind: "skill", Priority: 100},
			{Name: "goals", AssetKind: "memory", MemoryKinds: []MemoryKind{KindGoal}, Priority: 70},
			{Name: "facts", AssetKind: "memory", MemoryKinds: []MemoryKind{KindFact}, Priority: 50},
			{Name: "procedures", AssetKind: "memory", MemoryKinds: []MemoryKind{KindProcedure}, Priority: 40},
		},
	}
	// 模拟同一 RRF 排序输出（memory）与高阶 active Skill 候选；不按温度写死优先级，均由 Loadout 显式配置。
	cands := []RecallCandidate{
		{Kind: "skill", ID: "skill-release", Version: "1.1.0", Title: "发布前核对", Text: "发布前核对变更、运行目标测试并记录证据。", Summary: "发布前核对变更、运行目标测试并记录证据。", Score: 0.72, Rank: 1,
			Status: "active", EvidenceRefs: []SkillEvidenceRef{{Kind: "memory", Ref: "mem-ev", Summary: "发布记录"}}},
		{Kind: "memory", ID: "mem-1", Version: "1", MemoryKind: KindFact, Text: "项目使用 SQLite 持久层并保持旧迁移不变。", Score: 0.93, Rank: 1},
		{Kind: "memory", ID: "mem-2", Version: "2", MemoryKind: KindGoal, Text: "当前任务状态：完成后需跑 FreeBSD 0.88 全量回归并推送四远端。", Score: 0.88, Rank: 2},
		{Kind: "memory", ID: "mem-3", Version: "1", MemoryKind: KindProcedure, Text: "做法：提交前先 verify，再 land --apply，再同步其他远端。", Score: 0.81, Rank: 3},
		{Kind: "memory", ID: "mem-4", Version: "4", MemoryKind: KindFact, Text: "历史事实：旧版字符预算不能改名成精确 token；若没有真实 tokenizer 必须显式报错。", Score: 0.77, Rank: 4},
	}
	counter := budgetTestCounter()
	baselineReq := ContextAssemblyRequest{
		TenantID: "t1", Role: "coder", LoadoutID: cfg.LoadoutID, LoadoutVersion: cfg.Version,
		Budget: RecallBudget{MaxItems: 100, MaxChars: 100000, MaxBytes: 300000, MaxTokens: 100000, TimeoutMS: 5000},
	}
	baseline, err := AssembleContext(context.Background(), baselineReq, cands, cfg, counter)
	if err != nil {
		t.Fatalf("baseline assemble: %v", err)
	}
	tightReq := baselineReq
	tightReq.Budget = RecallBudget{MaxItems: 3, MaxChars: 48, MaxBytes: 144, MaxTokens: 36, TimeoutMS: 5000}
	budgeted, err := AssembleContext(context.Background(), tightReq, cands, cfg, counter)
	if err != nil {
		t.Fatalf("budgeted assemble: %v", err)
	}
	if budgeted.Usage.Chars > 48 || budgeted.Usage.Bytes > 144 || budgeted.Usage.Tokens > 36 || budgeted.Usage.Items > 3 {
		t.Fatalf("budgeted usage exceeds limits: %+v", budgeted.Usage)
	}
	if !baseline.Usage.TokensCounted || !budgeted.Usage.TokensCounted || baseline.Usage.TokenizerVersion != "v1.0.0-test" || budgeted.Usage.TokenizerVersion != "v1.0.0-test" {
		t.Fatalf("tokenizer metadata baseline=%+v budgeted=%+v", baseline.Usage, budgeted.Usage)
	}
	// 高优先级任务状态/做法在紧预算下仍先保留（goal priority 70, procedure 40）。
	retained := map[string]bool{}
	for _, it := range budgeted.Items {
		retained[it.ID] = true
	}
	if !retained["skill-release"] || !retained["mem-2"] {
		t.Fatalf("high priority skill/task goal not retained under tight budget: %+v", budgeted.Items)
	}
	// RRF 记忆相对排名不变（mem-1 早于 mem-2；被截断/省略项不改变已选顺序）。
	orderIdx := map[string]int{}
	for i, it := range baseline.Items {
		orderIdx[it.ID] = i
	}
	last := -1
	for _, it := range budgeted.Items {
		if it.Kind != "memory" {
			continue
		}
		if idx, ok := orderIdx[it.ID]; !ok || idx <= last {
			t.Fatalf("memory RRF relative order changed: item=%s idx=%d last=%d", it.ID, idx, last)
		} else {
			last = idx
		}
	}

	ab := CompareAB(baseline, budgeted)
	if ab.BaselineItems != 5 || ab.BudgetItems < 2 || ab.BaselineTokens <= ab.BudgetTokens || ab.OmittedChars <= 0 || ab.OmittedBytes <= 0 {
		t.Fatalf("AB metrics invalid: %+v", ab)
	}
	if !ab.TokensCounted || ab.Tokenizer != "fixture-bpe" || ab.TokenizerVersion != "v1.0.0-test" {
		t.Fatalf("AB tokenizer metadata=%+v", ab)
	}
	if len(ab.OmittedItems) == 0 || ab.CharReductionRatio <= 0 || ab.OmittedItemRatio <= 0 {
		t.Fatalf("AB must report omitted useful info/ratios, not only savings: %+v", ab)
	}
	// 被省略的候选确有有用信息（用于报告端到端成本需另行测量）。
	if len(ab.OmittedItems) == 0 || !strings.Contains(strings.Join(ab.OmittedItems, ","), "mem-") {
		t.Fatalf("AB omitted items=%v, want omitted memory candidates", ab.OmittedItems)
	}
	raw, _ := json.Marshal(ab)
	t.Logf("A/B raw measurement (baseline vs budgeted, same ordering/config): %s", string(raw))
	t.Logf("A/B retained IDs=%v; omitted IDs=%v; baseline recall hits=%d/%d; budgeted recall hits=%d/%d; end-to-end execution success rate: not measured by unit fixture (requires downstream task run)",
		ab.RetainedItems, ab.OmittedItems, ab.BaselineItems, len(cands), ab.BudgetItems, len(cands))
	if ab.BudgetDegraded || ab.BudgetTimedOut {
		t.Fatalf("unexpected degraded/timeout in deterministic AB: %+v", ab)
	}
}