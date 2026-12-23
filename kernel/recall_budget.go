// 召回硬预算、token 适配器与上下文装配（T-1239 / P2-B3）。
//
// 关键口径：
//   - max_chars 按 UTF-8 rune 计数；max_bytes 按 UTF-8 字节计数并实际执行；
//     max_tokens 只在注入真实 TokenCounter 适配器时启用，绝不把字符数改名成 token。
//   - 预算是硬上限：任何已装字段（Text）的 rune/byte/token 累计都不得超过配置；
//     Title/Summary/EvidenceRefs 等 provenance 元数据不计入注入文本预算，但也不填充正文。
//   - token 计数只统计将注入的字段（selectedText）；如返回 trace 必须单独测量。
//   - 选入顺序为 Loadout 显式 priority 降序，同优先级保持召回原顺序（不改写 RRF 排名）；
//     贪心尝试每个候选，单个超长候选放不下时按规则截断或跳过，不因一个超长候选导致全空。
//   - 超时/取消保留已经完整装好的条目，并标记 timed_out/degraded 与截断原因，不冒充完整成功。
package kernel

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrRecallBudgetInvalid   = errors.New("invalid recall budget")
	ErrTokenCounterUnavailable = errors.New("token counter unavailable")
)

const (
	recallBudgetDefaultTimeoutMS = 10000
	recallTokenizerBasis         = "adapter-reported exact token count of injected Text field; adapter owns tokenizer version and error bound; trace/provenance not counted"
)

// RecallBudget 单次新召回/装配入口的硬预算；字段为 0 表示未指定（可由 Loadout 默认/上限补齐），负数非法。
type RecallBudget struct {
	MaxItems  int `json:"max_items,omitempty"`
	MaxChars  int `json:"max_chars,omitempty"` // UTF-8 rune 数（明确非字节）
	MaxBytes  int `json:"max_bytes,omitempty"` // UTF-8 编码字节数
	MaxTokens int `json:"max_tokens,omitempty"` // 需要真实 TokenCounter，禁用字符近似
	TimeoutMS int `json:"timeout_ms,omitempty"`
}

// HasLimit 是否设置了至少一个硬上限。
func (b RecallBudget) HasLimit() bool {
	return b.MaxItems > 0 || b.MaxChars > 0 || b.MaxBytes > 0 || b.MaxTokens > 0
}

// Validate 校验预算：负值拒绝；至少一个硬上限；timeout_ms 为 0 时使用默认 10s。
func (b RecallBudget) Validate() error {
	for _, f := range []struct {
		name string
		v    int
	}{
		{"max_items", b.MaxItems}, {"max_chars", b.MaxChars},
		{"max_bytes", b.MaxBytes}, {"max_tokens", b.MaxTokens}, {"timeout_ms", b.TimeoutMS},
	} {
		if f.v < 0 {
			return fmt.Errorf("%w: %s must be >= 0", ErrRecallBudgetInvalid, f.name)
		}
	}
	if !b.HasLimit() {
		return fmt.Errorf("%w: at least one of max_items/max_chars/max_bytes/max_tokens must be > 0", ErrRecallBudgetInvalid)
	}
	return nil
}

// TokenCounter 真实 tokenizer 适配器接口。Count 必须返回精确 token 数；
// 无法计数/版本未知时返回错误，禁止用字符数伪装。
type TokenCounter interface {
	Name() string
	Version() string
	Count(text string) (int, error)
}

// TokenCounterFunc 便于注入任意真实 tokenizer 适配器（测试或生产封装）。
type TokenCounterFunc struct {
	CounterName    string
	CounterVersion string
	CountFunc      func(text string) (int, error)
}

func (f *TokenCounterFunc) Name() string    { return f.CounterName }
func (f *TokenCounterFunc) Version() string { return f.CounterVersion }
func (f *TokenCounterFunc) Count(text string) (int, error) {
	if f == nil || f.CountFunc == nil {
		return 0, fmt.Errorf("%w: nil tokenizer function", ErrTokenCounterUnavailable)
	}
	n, err := f.CountFunc(text)
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, fmt.Errorf("tokenizer %s@%s returned negative count %d", f.CounterName, f.CounterVersion, n)
	}
	return n, nil
}

// effectiveRecallBudget 合并请求预算、Loadout 默认预算与硬上限。
// 硬上限对未指定字段也生效（不会因调用方省略就无限）；返回 clamped 标记便于显式降级。
func effectiveRecallBudget(req RecallBudget, cfg *LoadoutConfig) (RecallBudget, bool, error) {
	b := req
	if cfg != nil && cfg.DefaultBudget != nil {
		d := cfg.DefaultBudget
		if b.MaxItems == 0 {
			b.MaxItems = d.MaxItems
		}
		if b.MaxChars == 0 {
			b.MaxChars = d.MaxChars
		}
		if b.MaxBytes == 0 {
			b.MaxBytes = d.MaxBytes
		}
		if b.MaxTokens == 0 {
			b.MaxTokens = d.MaxTokens
		}
		if b.TimeoutMS == 0 {
			b.TimeoutMS = d.TimeoutMS
		}
	}
	clamped := false
	if cfg != nil && cfg.MaxBudget != nil {
		m := cfg.MaxBudget
		capField := func(cur *int, max int) {
			if max <= 0 {
				return
			}
			if *cur == 0 || *cur > max {
				if *cur != max {
					clamped = true
				}
				*cur = max
			}
		}
		capField(&b.MaxItems, m.MaxItems)
		capField(&b.MaxChars, m.MaxChars)
		capField(&b.MaxBytes, m.MaxBytes)
		capField(&b.MaxTokens, m.MaxTokens)
		capField(&b.TimeoutMS, m.TimeoutMS)
	}
	if err := b.Validate(); err != nil {
		return b, clamped, err
	}
	if b.TimeoutMS == 0 {
		b.TimeoutMS = recallBudgetDefaultTimeoutMS
	}
	return b, clamped, nil
}

func withRecallBudgetTimeout(ctx context.Context, timeoutMS int) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeoutMS <= 0 {
		return ctx, func() {}
	}
	want := time.Duration(timeoutMS) * time.Millisecond
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= want {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, want)
}

// RecallCandidate 新装配入口的候选；调用方必须已在排序前完成租户/可见性/active/证据校验。
type RecallCandidate struct {
	Kind                 string            `json:"kind"` // memory | skill
	ID                   string            `json:"id"`
	Version              string            `json:"version,omitempty"`
	Title                string            `json:"title,omitempty"`
	Text                 string            `json:"text"` // 唯一计入注入预算的正文字段
	Summary              string            `json:"summary,omitempty"`
	Score                float64           `json:"score"`
	Rank                 int               `json:"rank,omitempty"`
	Layer                string            `json:"layer,omitempty"`
	MemoryKind           MemoryKind        `json:"memory_kind,omitempty"`
	Status               string            `json:"status,omitempty"`
	ProjectID            string            `json:"project_id,omitempty"`
	MatchedOn            []string          `json:"matched_on,omitempty"`
	EvidenceRefs         []SkillEvidenceRef `json:"evidence_refs,omitempty"`
	EvidenceSummary      string            `json:"evidence_summary,omitempty"`
	Trust                *AssetTrust       `json:"trust,omitempty"`
	RequiresConfirmation bool              `json:"requires_confirmation,omitempty"`
}

// ContextAssemblyRequest 装配请求元数据与预算。
type ContextAssemblyRequest struct {
	TenantID       string       `json:"tenant_id"`
	TeamID         string       `json:"team_id,omitempty"`
	ProjectID      string       `json:"project_id,omitempty"`
	Task           string       `json:"task,omitempty"`
	Role           string       `json:"role,omitempty"`
	LoadoutID      string       `json:"loadout_id,omitempty"`
	LoadoutVersion string       `json:"loadout_version,omitempty"`
	Budget         RecallBudget `json:"budget"`
}

// ContextItem 装配后的稳定条目。
type ContextItem struct {
	Kind                 string             `json:"kind"`
	ID                   string             `json:"id"`
	Version              string             `json:"version,omitempty"`
	Category             string             `json:"category,omitempty"`
	Title                string             `json:"title,omitempty"`
	Text                 string             `json:"text"`
	Summary              string             `json:"summary,omitempty"`
	Score                float64            `json:"score"`
	Rank                 int                `json:"rank,omitempty"`
	Priority             int                `json:"priority"`
	Layer                string             `json:"layer,omitempty"`
	MemoryKind           MemoryKind         `json:"memory_kind,omitempty"`
	Status               string             `json:"status,omitempty"`
	ProjectID            string             `json:"project_id,omitempty"`
	MatchedOn            []string           `json:"matched_on,omitempty"`
	EvidenceRefs         []SkillEvidenceRef `json:"evidence_refs,omitempty"`
	EvidenceSummary      string             `json:"evidence_summary,omitempty"`
	Trust                *AssetTrust        `json:"trust,omitempty"`
	RequiresConfirmation bool               `json:"requires_confirmation,omitempty"`
	Truncated            bool               `json:"truncated,omitempty"`
	TruncationReason     string             `json:"truncation_reason,omitempty"`
	IncludedRunes        int                `json:"included_runes"`
	IncludedBytes        int                `json:"included_bytes"`
	IncludedTokens       int                `json:"included_tokens,omitempty"`
}

// BudgetUsage 预算实际用量与剩余；-1 表示该维度未设上限。
type BudgetUsage struct {
	MaxItems          int    `json:"max_items"`
	MaxChars          int    `json:"max_chars"`
	MaxBytes          int    `json:"max_bytes"`
	MaxTokens         int    `json:"max_tokens"`
	TimeoutMS         int    `json:"timeout_ms"`
	Items             int    `json:"items"`
	Chars             int    `json:"chars"`
	Bytes             int    `json:"bytes"`
	Tokens            int    `json:"tokens"`
	RemainingItems    int    `json:"remaining_items"`
	RemainingChars    int    `json:"remaining_chars"`
	RemainingBytes    int    `json:"remaining_bytes"`
	RemainingTokens   int    `json:"remaining_tokens"`
	TokensCounted     bool   `json:"tokens_counted"`
	Tokenizer         string `json:"tokenizer,omitempty"`
	TokenizerVersion  string `json:"tokenizer_version,omitempty"`
	TokenizerBasis    string `json:"tokenizer_basis,omitempty"`
}

// BudgetDegradation 显式降级/截断原因（超时、tokenizer 不可用等）。
type BudgetDegradation struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ContextAssembly 装配结果；Items 始终为非 nil 切片。
type ContextAssembly struct {
	TenantID       string              `json:"tenant_id"`
	TeamID         string              `json:"team_id,omitempty"`
	ProjectID      string              `json:"project_id,omitempty"`
	Task           string              `json:"task,omitempty"`
	Role           string              `json:"role,omitempty"`
	LoadoutID      string              `json:"loadout_id,omitempty"`
	LoadoutVersion string              `json:"loadout_version,omitempty"`
	Items          []ContextItem       `json:"items"`
	Usage          BudgetUsage         `json:"usage"`
	TruncatedItems int                 `json:"truncated_items"`
	ExcludedCounts map[string]int      `json:"excluded_counts,omitempty"`
	Degraded       bool                `json:"degraded"`
	Degradations   []BudgetDegradation `json:"degradations,omitempty"`
	TimedOut       bool                `json:"timed_out,omitempty"`
}

func appendDegradation(as *ContextAssembly, code, msg string) {
	if as == nil {
		return
	}
	for _, d := range as.Degradations {
		if d.Code == code {
			return
		}
	}
	as.Degradations = append(as.Degradations, BudgetDegradation{Code: code, Message: msg})
}

func markBudgetContextStop(as *ContextAssembly, ctx context.Context) {
	if ctx == nil || ctx.Err() == nil {
		return
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		as.TimedOut = true
		appendDegradation(as, "timeout", "request timeout reached; returning only fully assembled authorized items")
		return
	}
	appendDegradation(as, "canceled", "request canceled; returning only fully assembled authorized items")
}

type tokenCountResult struct {
	n   int
	err error
}

func countTokensWithContext(ctx context.Context, counter TokenCounter, text string) (int, error, bool) {
	if counter == nil {
		return 0, fmt.Errorf("%w: nil counter", ErrTokenCounterUnavailable), false
	}
	ch := make(chan tokenCountResult, 1)
	go func() {
		n, err := counter.Count(text)
		ch <- tokenCountResult{n: n, err: err}
	}()
	select {
	case <-ctx.Done():
		return 0, ctx.Err(), true
	case r := <-ch:
		if r.err != nil {
			return 0, r.err, false
		}
		if r.n < 0 {
			return 0, fmt.Errorf("tokenizer returned negative count %d", r.n), false
		}
		return r.n, nil, false
	}
}

type preparedCandidate struct {
	cand     RecallCandidate
	cat      LoadoutCategory
	order    int
}

type loadoutCategoryUsage struct {
	items int
	chars int
	bytes int
}

// AssembleContext 执行确定性贪心预算装配。
// loadout 为 nil 时仅做预算装配（不附加类别允许列表；授权过滤仍由调用方前置保证）；
// 非 nil 时应用类别允许列表/优先级/每类配额，并合并默认预算与硬上限。
func AssembleContext(ctx context.Context, req ContextAssemblyRequest, candidates []RecallCandidate, loadout *LoadoutConfig, counter TokenCounter) (*ContextAssembly, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	effective, clamped, err := effectiveRecallBudget(req.Budget, loadout)
	if err != nil {
		return nil, err
	}
	counterUsable := counter != nil && strings.TrimSpace(counter.Name()) != "" && strings.TrimSpace(counter.Version()) != ""
	if effective.MaxTokens > 0 && !counterUsable {
		return nil, fmt.Errorf("%w: max_tokens requires an injected TokenCounter with name and version", ErrTokenCounterUnavailable)
	}
	as := &ContextAssembly{
		TenantID:       req.TenantID,
		TeamID:         req.TeamID,
		ProjectID:      req.ProjectID,
		Task:           req.Task,
		Role:           req.Role,
		LoadoutID:      req.LoadoutID,
		LoadoutVersion: req.LoadoutVersion,
		Items:          []ContextItem{},
		ExcludedCounts: map[string]int{},
		Degradations:   []BudgetDegradation{},
	}
	if loadout != nil {
		as.LoadoutID = loadout.LoadoutID
		as.LoadoutVersion = loadout.Version
	}
	as.Usage = BudgetUsage{
		MaxItems:        effective.MaxItems,
		MaxChars:        effective.MaxChars,
		MaxBytes:        effective.MaxBytes,
		MaxTokens:       effective.MaxTokens,
		TimeoutMS:       effective.TimeoutMS,
		RemainingItems:  -1,
		RemainingChars:  -1,
		RemainingBytes:  -1,
		RemainingTokens: -1,
	}
	if clamped {
		appendDegradation(as, "loadout_max_budget_clamped", "requested budget exceeded Loadout MaxBudget; clamped to configured hard cap")
	}
	if counter != nil && !counterUsable {
		appendDegradation(as, "token_counter_invalid", "injected TokenCounter missing name/version; token counts disabled")
	}
	if counterUsable {
		as.Usage.Tokenizer = strings.TrimSpace(counter.Name())
		as.Usage.TokenizerVersion = strings.TrimSpace(counter.Version())
		as.Usage.TokenizerBasis = recallTokenizerBasis
	}

	// 准备候选：类别允许列表（策略）先过滤；不做任何静默放开。
	prepared := make([]preparedCandidate, 0, len(candidates))
	for _, raw := range candidates {
		c := raw
		c.Kind = strings.ToLower(strings.TrimSpace(c.Kind))
		if c.Kind != "memory" && c.Kind != "skill" {
			as.ExcludedCounts["unsupported_kind"]++
			continue
		}
		var cat LoadoutCategory
		var ok bool
		if loadout != nil {
			cat, ok = FindLoadoutCategory(loadout, c)
			if !ok {
				as.ExcludedCounts["not_in_loadout"]++
				continue
			}
		} else {
			cat = LoadoutCategory{Name: "default", AssetKind: c.Kind, Priority: 0}
		}
		prepared = append(prepared, preparedCandidate{cand: c, cat: cat, order: len(prepared)})
	}
	sort.SliceStable(prepared, func(i, j int) bool {
		if prepared[i].cat.Priority != prepared[j].cat.Priority {
			return prepared[i].cat.Priority > prepared[j].cat.Priority
		}
		return prepared[i].order < prepared[j].order
	})

	ctx, cancel := withRecallBudgetTimeout(ctx, effective.TimeoutMS)
	defer cancel()

	if ctx.Err() != nil {
		markBudgetContextStop(as, ctx)
		for range prepared {
			reason := "timeout"
			if errors.Is(ctx.Err(), context.Canceled) {
				reason = "canceled"
			}
			as.ExcludedCounts[reason]++
		}
		finalizeBudgetAssembly(as, effective, counterUsable, true)
		return as, nil
	}

	tokenMetricOK := counterUsable
	tokenMetricErrAdded := false
	tokenizerErrAdded := false
	catUsed := map[string]*loadoutCategoryUsage{}

	excludeRest := func(from int, reason string) {
		for i := from; i < len(prepared); i++ {
			as.ExcludedCounts[reason]++
		}
	}
	reasonForCtx := func() string {
		if errors.Is(ctx.Err(), context.Canceled) {
			return "canceled"
		}
		return "timeout"
	}
	appendReason := func(list *[]string, r string) {
		for _, x := range *list {
			if x == r {
				return
			}
		}
		*list = append(*list, r)
	}
	minLimit := func(a, b int) int { // -1 表示无限制
		if a < 0 {
			return b
		}
		if b < 0 {
			return a
		}
		if a < b {
			return a
		}
		return b
	}

candidateLoop:
	for idx := 0; idx < len(prepared); idx++ {
		p := prepared[idx]
		c := p.cand
		cat := p.cat
		if ctx.Err() != nil {
			markBudgetContextStop(as, ctx)
			excludeRest(idx, reasonForCtx())
			break candidateLoop
		}
		if effective.MaxItems > 0 && as.Usage.Items >= effective.MaxItems {
			excludeRest(idx, "max_items")
			break candidateLoop
		}
		cu := catUsed[cat.Name]
		if cu == nil {
			cu = &loadoutCategoryUsage{}
			catUsed[cat.Name] = cu
		}
		if cat.MaxItems > 0 && cu.items >= cat.MaxItems {
			as.ExcludedCounts["quota_max_items"]++
			continue
		}
		text := c.Text
		if text == "" {
			as.ExcludedCounts["empty_text"]++
			continue
		}
		runes := []rune(text)
		fullRunes := len(runes)
		fullBytes := len(text)

		if effective.MaxChars > 0 && as.Usage.Chars >= effective.MaxChars {
			excludeRest(idx, "max_chars")
			break candidateLoop
		}
		if effective.MaxBytes > 0 && as.Usage.Bytes >= effective.MaxBytes {
			excludeRest(idx, "max_bytes")
			break candidateLoop
		}
		if effective.MaxTokens > 0 && as.Usage.Tokens >= effective.MaxTokens {
			excludeRest(idx, "max_tokens")
			break candidateLoop
		}
		if cat.MaxChars > 0 && cu.chars >= cat.MaxChars {
			as.ExcludedCounts["quota_max_chars"]++
			continue
		}
		if cat.MaxBytes > 0 && cu.bytes >= cat.MaxBytes {
			as.ExcludedCounts["quota_max_bytes"]++
			continue
		}

		// 完整文本的真实 token 计数（token 硬预算与可观测测量共用）。
		fullTokens := 0
		fullTokensKnown := false
		if counterUsable {
			n, countErr, stopped := countTokensWithContext(ctx, counter, text)
			if stopped {
				markBudgetContextStop(as, ctx)
				excludeRest(idx, reasonForCtx())
				break candidateLoop
			}
			if countErr != nil {
				if effective.MaxTokens > 0 {
					as.ExcludedCounts["token_count_error"]++
					if !tokenizerErrAdded {
						appendDegradation(as, "token_count_error", "tokenizer failed for one or more candidates; those candidates were not included under token budget")
						tokenizerErrAdded = true
					}
					continue
				}
				if !tokenMetricErrAdded {
					appendDegradation(as, "token_count_error", "tokenizer failed during optional token measurement; token counts marked unavailable")
					tokenMetricErrAdded = true
				}
				tokenMetricOK = false
			} else {
				fullTokens = n
				fullTokensKnown = true
			}
		}

		globalRemChars := -1
		if effective.MaxChars > 0 {
			globalRemChars = effective.MaxChars - as.Usage.Chars
			if globalRemChars < 0 {
				globalRemChars = 0
			}
		}
		globalRemBytes := -1
		if effective.MaxBytes > 0 {
			globalRemBytes = effective.MaxBytes - as.Usage.Bytes
			if globalRemBytes < 0 {
				globalRemBytes = 0
			}
		}
		catRemChars := -1
		if cat.MaxChars > 0 {
			catRemChars = cat.MaxChars - cu.chars
			if catRemChars < 0 {
				catRemChars = 0
			}
		}
		catRemBytes := -1
		if cat.MaxBytes > 0 {
			catRemBytes = cat.MaxBytes - cu.bytes
			if catRemBytes < 0 {
				catRemBytes = 0
			}
		}
		allowChars := minLimit(globalRemChars, catRemChars)
		allowBytes := minLimit(globalRemBytes, catRemBytes)

		take := fullRunes
		if allowChars >= 0 && take > allowChars {
			take = allowChars
		}
		if take <= 0 {
			reason := "max_chars"
			if globalRemChars != 0 && catRemChars == 0 {
				reason = "quota_max_chars"
			}
			as.ExcludedCounts[reason]++
			continue
		}
		// 按 UTF-8 字节上限扫描 rune 前缀。
		takenBytes := 0
		byteCount := 0
		for i := 0; i < take; i++ {
			rb := utf8.RuneLen(runes[i])
			if rb < 0 {
				rb = len(string(runes[i]))
			}
			if allowBytes >= 0 && byteCount+rb > allowBytes {
				break
			}
			byteCount += rb
			takenBytes++
		}
		if takenBytes <= 0 {
			reason := "max_bytes"
			if globalRemBytes != 0 && catRemBytes == 0 {
				reason = "quota_max_bytes"
			}
			as.ExcludedCounts[reason]++
			continue
		}
		take = takenBytes

		selectedText := text
		selectedTokens := 0
		reasons := []string{}
		if globalRemChars >= 0 && fullRunes > globalRemChars {
			appendReason(&reasons, "max_chars")
		}
		if catRemChars >= 0 && fullRunes > catRemChars {
			appendReason(&reasons, "quota_max_chars")
		}
		if globalRemBytes >= 0 && fullBytes > globalRemBytes {
			appendReason(&reasons, "max_bytes")
		}
		if catRemBytes >= 0 && fullBytes > catRemBytes {
			appendReason(&reasons, "quota_max_bytes")
		}
		if take < fullRunes {
			selectedText = string(runes[:take])
			selectedTokens = -1
		}

		// token 硬预算：在 char/byte 前缀内二分找到最大可用 token 前缀。
		if effective.MaxTokens > 0 {
			remTokens := effective.MaxTokens - as.Usage.Tokens
			if remTokens <= 0 {
				excludeRest(idx, "max_tokens")
				break candidateLoop
			}
			if take == fullRunes && fullTokensKnown && fullTokens <= remTokens {
				selectedTokens = fullTokens
			} else {
				takeBeforeToken := take
				low, high := 1, take
				best, bestTokens := 0, 0
				tokenCountFailed := false
				for low <= high {
					mid := (low + high) / 2
					prefix := string(runes[:mid])
					n, countErr, stopped := countTokensWithContext(ctx, counter, prefix)
					if stopped {
						markBudgetContextStop(as, ctx)
						excludeRest(idx, reasonForCtx())
						break candidateLoop
					}
					if countErr != nil {
						as.ExcludedCounts["token_count_error"]++
						if !tokenizerErrAdded {
							appendDegradation(as, "token_count_error", "tokenizer failed for one or more candidates; those candidates were not included under token budget")
							tokenizerErrAdded = true
						}
						tokenCountFailed = true
						break
					}
					if n <= remTokens {
						best, bestTokens = mid, n
						low = mid + 1
					} else {
						high = mid - 1
					}
				}
				if tokenCountFailed {
					continue
				}
				if best <= 0 {
					as.ExcludedCounts["max_tokens"]++
					continue
				}
				if best < takeBeforeToken {
					appendReason(&reasons, "max_tokens")
				}
				take = best
				selectedText = string(runes[:take])
				selectedTokens = bestTokens
			}
		} else if tokenMetricOK && counterUsable {
			if take == fullRunes && fullTokensKnown {
				selectedTokens = fullTokens
			} else if take > 0 {
				n, countErr, stopped := countTokensWithContext(ctx, counter, selectedText)
				if stopped {
					markBudgetContextStop(as, ctx)
					excludeRest(idx, reasonForCtx())
					break candidateLoop
				}
				if countErr != nil {
					tokenMetricOK = false
					if !tokenMetricErrAdded {
						appendDegradation(as, "token_count_error", "tokenizer failed during optional token measurement; token counts marked unavailable")
						tokenMetricErrAdded = true
					}
					selectedTokens = 0
				} else {
					selectedTokens = n
				}
			}
		}

		// 防御性硬校验：任何维度都不能越界（含 UTF-8 字节与 rune）。
		selectedBytes := len(selectedText)
		selectedRunes := utf8.RuneCountInString(selectedText)
		if effective.MaxItems > 0 && as.Usage.Items+1 > effective.MaxItems {
			excludeRest(idx, "max_items")
			break candidateLoop
		}
		if effective.MaxChars > 0 && as.Usage.Chars+selectedRunes > effective.MaxChars {
			as.ExcludedCounts["max_chars"]++
			continue
		}
		if effective.MaxBytes > 0 && as.Usage.Bytes+selectedBytes > effective.MaxBytes {
			as.ExcludedCounts["max_bytes"]++
			continue
		}
		if effective.MaxTokens > 0 && as.Usage.Tokens+selectedTokens > effective.MaxTokens {
			as.ExcludedCounts["max_tokens"]++
			continue
		}
		if cat.MaxItems > 0 && cu.items+1 > cat.MaxItems {
			as.ExcludedCounts["quota_max_items"]++
			continue
		}
		if cat.MaxChars > 0 && cu.chars+selectedRunes > cat.MaxChars {
			as.ExcludedCounts["quota_max_chars"]++
			continue
		}
		if cat.MaxBytes > 0 && cu.bytes+selectedBytes > cat.MaxBytes {
			as.ExcludedCounts["quota_max_bytes"]++
			continue
		}

		truncated := take < fullRunes
		reasonStr := ""
		if truncated {
			if len(reasons) == 0 {
				appendReason(&reasons, "budget")
			}
			reasonStr = strings.Join(reasons, "+")
			as.TruncatedItems++
		}
		item := ContextItem{
			Kind:                 c.Kind,
			ID:                   c.ID,
			Version:              c.Version,
			Category:             cat.Name,
			Title:                c.Title,
			Text:                 selectedText,
			Summary:              c.Summary,
			Score:                c.Score,
			Rank:                 c.Rank,
			Priority:             cat.Priority,
			Layer:                c.Layer,
			MemoryKind:           c.MemoryKind,
			Status:               c.Status,
			ProjectID:            c.ProjectID,
			MatchedOn:            append([]string(nil), c.MatchedOn...),
			EvidenceRefs:         append([]SkillEvidenceRef(nil), c.EvidenceRefs...),
			EvidenceSummary:      c.EvidenceSummary,
			RequiresConfirmation: c.RequiresConfirmation,
			Truncated:            truncated,
			TruncationReason:     reasonStr,
			IncludedRunes:        selectedRunes,
			IncludedBytes:        selectedBytes,
			IncludedTokens:       selectedTokens,
		}
		if c.Trust != nil {
			t := *c.Trust
			item.Trust = &t
		}
		as.Items = append(as.Items, item)
		as.Usage.Items++
		as.Usage.Chars += selectedRunes
		as.Usage.Bytes += selectedBytes
		if counterUsable && tokenMetricOK && selectedTokens >= 0 {
			as.Usage.Tokens += selectedTokens
		}
		cu.items++
		cu.chars += selectedRunes
		cu.bytes += selectedBytes
	}
	finalizeBudgetAssembly(as, effective, counterUsable && tokenMetricOK, true)
	return as, nil
}

func finalizeBudgetAssembly(as *ContextAssembly, effective RecallBudget, tokensCounted bool, _ bool) {
	if as == nil {
		return
	}
	as.Usage.TokensCounted = tokensCounted && effective.MaxTokens >= 0
	if !tokensCounted {
		as.Usage.Tokens = 0
	}
	as.Usage.RemainingItems = -1
	if effective.MaxItems > 0 {
		as.Usage.RemainingItems = effective.MaxItems - as.Usage.Items
		if as.Usage.RemainingItems < 0 {
			as.Usage.RemainingItems = 0
		}
	}
	as.Usage.RemainingChars = -1
	if effective.MaxChars > 0 {
		as.Usage.RemainingChars = effective.MaxChars - as.Usage.Chars
		if as.Usage.RemainingChars < 0 {
			as.Usage.RemainingChars = 0
		}
	}
	as.Usage.RemainingBytes = -1
	if effective.MaxBytes > 0 {
		as.Usage.RemainingBytes = effective.MaxBytes - as.Usage.Bytes
		if as.Usage.RemainingBytes < 0 {
			as.Usage.RemainingBytes = 0
		}
	}
	as.Usage.RemainingTokens = -1
	if effective.MaxTokens > 0 {
		if tokensCounted {
			as.Usage.RemainingTokens = effective.MaxTokens - as.Usage.Tokens
			if as.Usage.RemainingTokens < 0 {
				as.Usage.RemainingTokens = 0
			}
		}
	}
	if as.ExcludedCounts == nil {
		as.ExcludedCounts = map[string]int{}
	}
	for k, v := range as.ExcludedCounts {
		if v <= 0 {
			delete(as.ExcludedCounts, k)
		}
	}
	if as.Items == nil {
		as.Items = []ContextItem{}
	}
	as.Degraded = len(as.Degradations) > 0 || as.TimedOut
}

// ---------------------------------------------------------------------------
// 服务：把现有记忆 RRF 召回 + T-1238 治理 Skill 召回适配到新预算装配
// ---------------------------------------------------------------------------

type BudgetRecallRequest struct {
	Query           string       `json:"query"`
	TeamID          string       `json:"team_id,omitempty"`
	ProjectID       string       `json:"project_id,omitempty"`
	Task            string       `json:"task,omitempty"`
	Role            string       `json:"role,omitempty"`
	AgentID         string       `json:"agent_id,omitempty"`
	IncludeArchived bool         `json:"include_archived,omitempty"`
	AsOf            string       `json:"as_of,omitempty"`
	FetchTopK       int          `json:"fetch_top_k,omitempty"`
	LoadoutID       string       `json:"loadout_id,omitempty"`
	LoadoutVersion  string       `json:"loadout_version,omitempty"`
	Budget          RecallBudget `json:"budget"`
}

type BudgetRecallResponse struct {
	ContextAssembly
	Query                     string `json:"query"`
	MemoryCandidateCount      int    `json:"memory_candidate_count"`
	SkillCandidateCount       int    `json:"skill_candidate_count"`
	SkillExcludedByEvidence   int    `json:"skill_excluded_by_evidence"`
	SkillExcludedByGovernance int    `json:"skill_excluded_by_governance"`
	RankingPrimitive          string `json:"ranking_primitive"`
}

// BudgetRecallService 新装配入口：先授权/治理召回，再预算装配；不改旧 /tools/memory/recall 与 /search。
type BudgetRecallService struct {
	srv      *APIServer
	store    *SkillStore
	gov      *AssetGovernanceService
	catalog  *CatalogService
	loadouts LoadoutProvider
	counter  TokenCounter
}

func NewBudgetRecallService(srv *APIServer, loadouts LoadoutProvider, counter TokenCounter) (*BudgetRecallService, error) {
	if srv == nil || srv.backend == nil {
		return nil, errors.New("budget recall service requires APIServer with storage backend")
	}
	store, err := NewSkillStore(srv.backend)
	if err != nil {
		return nil, err
	}
	gov := NewAssetGovernanceService(store, srv.backend, nil)
	if err := gov.EnsureGovernanceTables(context.Background()); err != nil {
		return nil, err
	}
	if loadouts == nil {
		ls, lerr := NewLoadoutStore(srv.backend)
		if lerr != nil {
			return nil, lerr
		}
		loadouts = ls
	}
	return &BudgetRecallService{
		srv:      srv,
		store:    store,
		gov:      gov,
		catalog:  NewCatalogService(store, gov),
		loadouts: loadouts,
		counter:  counter,
	}, nil
}

// SetTokenCounter 注入/替换真实 tokenizer 适配器。
func (s *BudgetRecallService) SetTokenCounter(c TokenCounter) { s.counter = c }

func effectiveLoadoutRole(p SkillPrincipal, requested string) (string, error) {
	requested = strings.ToLower(strings.TrimSpace(requested))
	if !p.Authenticated {
		// 未认证兼容路径不得凭空获得角色：role 选择被忽略。
		return "", nil
	}
	if requested != "" {
		if !p.hasRole(requested) {
			return "", ErrLoadoutForbidden
		}
		return requested, nil
	}
	if len(p.Roles) > 0 {
		return strings.ToLower(strings.TrimSpace(p.Roles[0])), nil
	}
	return "", nil
}

func effectiveLoadoutAgent(p SkillPrincipal, requested string) (string, error) {
	requested = strings.TrimSpace(requested)
	if !p.Authenticated {
		return requested, nil
	}
	if requested != "" && !skillPrincipalHasID(p, requested) && requested != strings.TrimSpace(p.AgentID) {
		return "", ErrLoadoutForbidden
	}
	if strings.TrimSpace(p.AgentID) != "" {
		return strings.TrimSpace(p.AgentID), nil
	}
	return requested, nil
}

func loadoutMemoryKinds(cfg *LoadoutConfig) ([]MemoryKind, bool) {
	out := []MemoryKind{}
	seen := map[MemoryKind]bool{}
	if cfg == nil {
		return out, true
	}
	hasSkill := false
	for _, cat := range cfg.Categories {
		if cat.AssetKind == "skill" {
			hasSkill = true
			continue
		}
		for _, k := range cat.MemoryKinds {
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out, hasSkill
}

func budgetFetchTopK(reqTop, maxItems int) int {
	if reqTop > 0 {
		if reqTop > 500 {
			return 500
		}
		return reqTop
	}
	if maxItems > 0 {
		k := maxItems * 4
		if k < 20 {
			k = 20
		}
		if k > 200 {
			k = 200
		}
		return k
	}
	return 50
}

// RecallWithBudget 执行新装配入口：Loadout 解析 → 预算合并/硬上限 → 记忆 RRF 召回 + 治理 Skill 召回
// → 预算装配。所有权限/状态过滤都在排序与预算之前完成；预算不足时不会用未授权内容补齐。
func (s *BudgetRecallService) RecallWithBudget(ctx context.Context, p SkillPrincipal, req BudgetRecallRequest) (*BudgetRecallResponse, error) {
	if s == nil {
		return nil, errors.New("budget recall service is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(p.TenantID) == "" {
		return nil, ErrSkillValidation
	}
	if strings.TrimSpace(req.Query) == "" {
		return nil, fmt.Errorf("%w: query is required", ErrRecallBudgetInvalid)
	}
	role, err := effectiveLoadoutRole(p, req.Role)
	if err != nil {
		return nil, err
	}
	agent, err := effectiveLoadoutAgent(p, req.AgentID)
	if err != nil {
		return nil, err
	}
	match := LoadoutMatch{
		TenantID:       p.TenantID,
		TeamID:         strings.TrimSpace(req.TeamID),
		ProjectID:      strings.TrimSpace(req.ProjectID),
		AgentID:        agent,
		Role:           role,
		Task:           strings.TrimSpace(req.Task),
		LoadoutID:      strings.TrimSpace(req.LoadoutID),
		LoadoutVersion: strings.TrimSpace(req.LoadoutVersion),
	}
	cfg, err := s.loadouts.ResolveLoadout(ctx, match)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, ErrLoadoutNotFound
	}
	if cfg.Scope.TenantID != p.TenantID {
		return nil, ErrLoadoutForbidden
	}
	effective, clamped, err := effectiveRecallBudget(req.Budget, cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := withRecallBudgetTimeout(ctx, effective.TimeoutMS)
	defer cancel()

	memKinds, skillAllowed := loadoutMemoryKinds(cfg)
	fetchK := budgetFetchTopK(req.FetchTopK, effective.MaxItems)
	candidates := make([]RecallCandidate, 0)
	retrievalDegradations := []BudgetDegradation{}
	skillExcludedEvidence, skillExcludedGovernance := 0, 0

	// 1) 常规 fact/记忆仍走既有融合排序（权限/项目/时间/kind 硬过滤在 Route/RecallAndFuse 内先做）。
	if len(memKinds) > 0 {
		rc := RouterContext{
			Text:            req.Query,
			TenantID:        p.TenantID,
			UserID:          p.ActorID(),
			AgentID:         agent,
			ProjectID:       req.ProjectID,
			Task:            req.Task,
			IncludeArchived: req.IncludeArchived,
			TopK:            fetchK,
			MemoryKinds:     memKinds,
		}
		if strings.TrimSpace(req.AsOf) != "" {
			asof := strings.TrimSpace(req.AsOf)
			rc.AsOf = &asof
		}
		res, rerr := s.srv.RecallAndFuse(ctx, rc)
		if rerr != nil {
			if ctx.Err() != nil {
				retrievalDegradations = append(retrievalDegradations, BudgetDegradation{Code: "memory_recall_" + ctxReasonCode(ctx), Message: "memory recall interrupted by request timeout/cancel; using only completed results"})
			} else {
				return nil, rerr
			}
		} else {
			for i, f := range res.Fused {
				mc := RecallCandidate{
					Kind:                 "memory",
					ID:                   f.MemoryID,
					Title:                "",
					Text:                 f.Fact,
					Score:                f.Score,
					Rank:                 i + 1,
					Layer:                string(f.Layer),
					RequiresConfirmation: f.RequiresConfirmation,
				}
				if f.Memory != nil {
					mc.Version = strconv.Itoa(f.Memory.Version)
					mc.MemoryKind = f.Memory.MemoryKind
					mc.ProjectID = f.Memory.ProjectID
				}
				candidates = append(candidates, mc)
			}
		}
	}

	memoryCandidates := len(candidates)

	// 2) Skill 只从 T-1238 治理目录召回：active + 证据有效 + 权限/租户/项目/触发匹配全部先过滤。
	if skillAllowed && ctx.Err() == nil {
		sreq := SkillRecallRequest{
			TenantID:  p.TenantID,
			Query:     req.Query,
			ProjectID: req.ProjectID,
			Task:      req.Task,
			TopK:      fetchK,
		}
		gres, gerr := s.catalog.RecallGovernedActive(ctx, p, sreq)
		if gerr != nil {
			if ctx.Err() != nil {
				retrievalDegradations = append(retrievalDegradations, BudgetDegradation{Code: "skill_recall_" + ctxReasonCode(ctx), Message: "skill recall interrupted by request timeout/cancel; using only completed results"})
			} else {
				return nil, gerr
			}
		} else if gres != nil {
			skillExcludedEvidence = gres.ExcludedByEvidence
			skillExcludedGovernance = gres.ExcludedByGovernance
			for i, sc := range gres.Candidates {
				refs := append([]SkillEvidenceRef(nil), sc.EvidenceRefs...)
				trust := sc.Trust
				candidates = append(candidates, RecallCandidate{
					Kind:                 "skill",
					ID:                   sc.AssetID,
					Version:              sc.Version,
					Title:                sc.Name,
					Text:                 sc.Summary,
					Summary:              sc.Summary,
					Score:                sc.Score,
					Rank:                 i + 1,
					Status:               string(sc.Status),
					ProjectID:            sc.Scope.ProjectID,
					MatchedOn:            append([]string(nil), sc.MatchedOn...),
					EvidenceRefs:         refs,
					EvidenceSummary:      sc.EvidenceSummary,
					Trust:                &trust,
					RequiresConfirmation: sc.RequiresConfirmation,
				})
			}
		}
	}

	assemblyCtx := ctx
	var assemblyCancel context.CancelFunc = func() {}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// 召回阶段已完成的部分候选（如记忆）是已授权结果：给装配阶段一个同预算窗口，
		// 保留已完成部分并显式标 timed_out/degraded；不把未完成检索当完整成功。
		assemblyCtx, assemblyCancel = context.WithTimeout(context.Background(), time.Duration(effective.TimeoutMS)*time.Millisecond)
	}
	defer assemblyCancel()

	assemReq := ContextAssemblyRequest{
		TenantID:       p.TenantID,
		TeamID:         strings.TrimSpace(req.TeamID),
		ProjectID:      strings.TrimSpace(req.ProjectID),
		Task:           strings.TrimSpace(req.Task),
		Role:           role,
		LoadoutID:      cfg.LoadoutID,
		LoadoutVersion: cfg.Version,
		Budget:         effective,
	}
	as, err := AssembleContext(assemblyCtx, assemReq, candidates, cfg, s.counter)
	if err != nil {
		return nil, err
	}
	if clamped {
		appendDegradation(as, "loadout_max_budget_clamped", "requested budget exceeded Loadout MaxBudget; clamped to configured hard cap")
	}
	for _, d := range retrievalDegradations {
		appendDegradation(as, d.Code, d.Message)
		if strings.Contains(d.Code, "timeout") {
			as.TimedOut = true
		}
	}
	if len(as.Degradations) > 0 || as.TimedOut {
		as.Degraded = true
	}
	resp := &BudgetRecallResponse{
		ContextAssembly:           *as,
		Query:                     req.Query,
		MemoryCandidateCount:      memoryCandidates,
		SkillCandidateCount:       len(candidates) - memoryCandidates,
		SkillExcludedByEvidence:   skillExcludedEvidence,
		SkillExcludedByGovernance: skillExcludedGovernance,
		RankingPrimitive:          "memory:rrf_rank_fusion;skill:governed_rank_fusion_adapter",
	}
	return resp, nil
}

func ctxReasonCode(ctx context.Context) string {
	if ctx != nil && errors.Is(ctx.Err(), context.Canceled) {
		return "canceled"
	}
	return "timeout"
}

// ---------------------------------------------------------------------------
// 可重复 A/B 度量辅助
// ---------------------------------------------------------------------------

// ABComparison 同排序/同配置下，无预算全量 vs 预算截断的原始度量。
// 明确同时记录被省略条目与截断比例，不只报节省。
type ABComparison struct {
	BaselineItems      int      `json:"baseline_items"`
	BudgetItems        int      `json:"budget_items"`
	BaselineChars      int      `json:"baseline_chars"`
	BudgetChars        int      `json:"budget_chars"`
	BaselineBytes      int      `json:"baseline_bytes"`
	BudgetBytes        int      `json:"budget_bytes"`
	BaselineTokens     int      `json:"baseline_tokens"`
	BudgetTokens       int      `json:"budget_tokens"`
	TokensCounted      bool     `json:"tokens_counted"`
	Tokenizer          string   `json:"tokenizer,omitempty"`
	TokenizerVersion   string   `json:"tokenizer_version,omitempty"`
	TruncatedItems     int      `json:"truncated_items"`
	OmittedItems       []string `json:"omitted_items"`
	RetainedItems      []string `json:"retained_items"`
	OmittedChars       int      `json:"omitted_chars"`
	OmittedBytes       int      `json:"omitted_bytes"`
	OmittedItemRatio   float64  `json:"omitted_item_ratio"`
	CharReductionRatio float64  `json:"char_reduction_ratio"`
	ByteReductionRatio float64  `json:"byte_reduction_ratio"`
	BudgetDegraded     bool     `json:"budget_degraded"`
	BudgetTimedOut     bool     `json:"budget_timed_out"`
	Note               string   `json:"note,omitempty"`
}

// CompareAB 对比两份装配结果（基线通常设为足够大的预算但保留同一负载/排序）。
func CompareAB(baseline, budgeted *ContextAssembly) ABComparison {
	out := ABComparison{Note: "local context assembly measurement; downstream task execution success rate must be measured end-to-end separately"}
	if baseline == nil {
		baseline = &ContextAssembly{Items: []ContextItem{}, Usage: BudgetUsage{}}
	}
	if budgeted == nil {
		budgeted = &ContextAssembly{Items: []ContextItem{}, Usage: BudgetUsage{}}
	}
	out.BaselineItems = baseline.Usage.Items
	if out.BaselineItems == 0 {
		out.BaselineItems = len(baseline.Items)
	}
	out.BudgetItems = budgeted.Usage.Items
	if out.BudgetItems == 0 {
		out.BudgetItems = len(budgeted.Items)
	}
	out.BaselineChars = baseline.Usage.Chars
	out.BudgetChars = budgeted.Usage.Chars
	out.BaselineBytes = baseline.Usage.Bytes
	out.BudgetBytes = budgeted.Usage.Bytes
	out.BaselineTokens = baseline.Usage.Tokens
	out.BudgetTokens = budgeted.Usage.Tokens
	out.TokensCounted = baseline.Usage.TokensCounted && budgeted.Usage.TokensCounted
	out.Tokenizer = budgeted.Usage.Tokenizer
	out.TokenizerVersion = budgeted.Usage.TokenizerVersion
	out.TruncatedItems = budgeted.TruncatedItems
	out.BudgetDegraded = budgeted.Degraded
	out.BudgetTimedOut = budgeted.TimedOut
	out.OmittedChars = out.BaselineChars - out.BudgetChars
	if out.OmittedChars < 0 {
		out.OmittedChars = 0
	}
	out.OmittedBytes = out.BaselineBytes - out.BudgetBytes
	if out.OmittedBytes < 0 {
		out.OmittedBytes = 0
	}
	if out.BaselineChars > 0 {
		out.CharReductionRatio = float64(out.OmittedChars) / float64(out.BaselineChars)
	}
	if out.BaselineBytes > 0 {
		out.ByteReductionRatio = float64(out.OmittedBytes) / float64(out.BaselineBytes)
	}
	kept := map[string]bool{}
	out.RetainedItems = make([]string, 0, len(budgeted.Items))
	for _, it := range budgeted.Items {
		key := it.Kind + ":" + it.ID
		if it.Version != "" {
			key += "@" + it.Version
		}
		kept[key] = true
		out.RetainedItems = append(out.RetainedItems, key)
	}
	out.OmittedItems = []string{}
	for _, it := range baseline.Items {
		key := it.Kind + ":" + it.ID
		if it.Version != "" {
			key += "@" + it.Version
		}
		if !kept[key] {
			out.OmittedItems = append(out.OmittedItems, key)
		}
	}
	if out.BaselineItems > 0 {
		out.OmittedItemRatio = float64(len(out.OmittedItems)) / float64(out.BaselineItems)
	}
	return out
}