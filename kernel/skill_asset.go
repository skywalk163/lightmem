// Skill 资产模型、校验、范围与权限判断（T-1237 / P1-B1）。
//
// 设计边界：
//   - 只新增 Skill 资产语义，不改变既有 MemoryKind（event/fact/preference/procedure/goal）
//     及 PkgSkill 应用包类型。
//   - Skill 版本独立于 Memory.Version 与温度/生命周期状态，不互相覆盖。
//   - 版本正文不可变；生命周期状态放在独立状态表（见 skill_store.go）。
package kernel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// SkillLifecycleStatus Skill 资产生命周期状态。
// T-1237 允许创建 draft/active，并显式标记 deprecated/archived；完整状态机见 T-1238。
type SkillLifecycleStatus string

const (
	SkillStatusDraft      SkillLifecycleStatus = "draft"
	SkillStatusReviewed   SkillLifecycleStatus = "reviewed"
	SkillStatusActive     SkillLifecycleStatus = "active"
	SkillStatusDeprecated SkillLifecycleStatus = "deprecated"
	SkillStatusArchived   SkillLifecycleStatus = "archived"
)

// 错误哨兵（调用方用 errors.Is 判断，HTTP 层据此映射状态码）。
var (
	ErrSkillValidation        = errors.New("skill validation failed")
	ErrSkillVersionExists     = errors.New("skill version already exists")
	ErrSkillVersionNotNewer   = errors.New("skill version must be newer than latest")
	ErrSkillNotFound          = errors.New("skill not found")
	ErrSkillForbidden         = errors.New("skill permission denied")
	ErrSkillStoreUnavailable  = errors.New("skill store unavailable")
	ErrSkillAssetIDExhausted  = errors.New("skill asset id generation exhausted")
	ErrSkillVersionInvalidCmp = errors.New("skill version not comparable")
)

// SkillValidationError 带字段定位的校验错误（可诊断，不泄漏正文）。
type SkillValidationError struct {
	Field   string
	Message string
}

func (e *SkillValidationError) Error() string {
	return fmt.Sprintf("skill validation failed at %s: %s", e.Field, e.Message)
}

func (e *SkillValidationError) Unwrap() error { return ErrSkillValidation }

func skillInvalid(field, msg string) error {
	return &SkillValidationError{Field: field, Message: msg}
}

// SkillScope 资产作用域与权限。
type SkillScope struct {
	TenantID          string     `json:"tenant_id"`
	Owner             string     `json:"owner"`
	ProjectID         string     `json:"project_id,omitempty"`
	Roles             []string   `json:"roles,omitempty"`
	Visibility        Visibility `json:"visibility"`
	Permission        Permission `json:"permission"`
	SharedWithTenants []string   `json:"shared_with_tenants,omitempty"`
}

// SkillTrigger 确定性触发条件（声明式、可测试，不依赖在线 LLM）。
type SkillTrigger struct {
	Keywords []string `json:"keywords,omitempty"`
	Projects []string `json:"projects,omitempty"`
	Tasks    []string `json:"tasks,omitempty"`
	Tags     []string `json:"tags,omitempty"`
}

// SkillBoundary 触发边界（命中排除项则绝不召回）。
type SkillBoundary struct {
	ExcludeKeywords     []string `json:"exclude_keywords,omitempty"`
	ExcludeProjects     []string `json:"exclude_projects,omitempty"`
	RequireConfirmation bool     `json:"require_confirmation,omitempty"`
	Notes               string   `json:"notes,omitempty"`
}

// SkillStep 做法步骤（仅候选摘要返回，不自动执行）。
type SkillStep struct {
	Order       int    `json:"order"`
	Title       string `json:"title"`
	Instruction string `json:"instruction"`
	Tool        string `json:"tool,omitempty"`
}

// SkillValidationRule 验证规则（确定性校验描述）。
type SkillValidationRule struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	Kind        string `json:"kind"` // contains | equals | regex | manual
	Pattern     string `json:"pattern,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// SkillEvidenceRef 来源证据引用。
type SkillEvidenceRef struct {
	EvidenceID string `json:"evidence_id,omitempty"`
	Kind       string `json:"kind"` // memory | task | doc | url | verification | audit
	Ref        string `json:"ref"`
	Title      string `json:"title,omitempty"`
	Summary    string `json:"summary,omitempty"`
	Digest     string `json:"digest,omitempty"`
}

// SkillAsset 可序列化、向前兼容的 Skill 资产版本。
type SkillAsset struct {
	AssetID         string                `json:"asset_id"`
	Version         string                `json:"version"`
	Name            string                `json:"name"`
	Summary         string                `json:"summary"`
	Scope           SkillScope            `json:"scope"`
	Triggers        SkillTrigger          `json:"triggers"`
	Boundary        SkillBoundary         `json:"boundary"`
	Steps           []SkillStep           `json:"steps"`
	ValidationRules []SkillValidationRule `json:"validation_rules"`
	EvidenceRefs    []SkillEvidenceRef    `json:"evidence_refs"`
	LifecycleStatus SkillLifecycleStatus  `json:"lifecycle_status"`
	Confidence      float64               `json:"confidence,omitempty"`
	CreatedBy       string                `json:"created_by,omitempty"`
	CreatedAt       time.Time             `json:"created_at"`
	UpdatedAt       time.Time             `json:"updated_at"`
	PublishedAt     *time.Time            `json:"published_at,omitempty"`
	ExpiresAt       *time.Time            `json:"expires_at,omitempty"`
}

// SkillPrincipal 调用主体（来自 token Identity 或未认证透传路径）。
type SkillPrincipal struct {
	TenantID      string   `json:"tenant_id"`
	UserID        string   `json:"user_id,omitempty"`
	AgentID       string   `json:"agent_id,omitempty"`
	Roles         []string `json:"roles,omitempty"`
	Authenticated bool     `json:"authenticated,omitempty"`
}

// SkillActorID 返回主体稳定标识（优先 UserID，其次 AgentID）。
func (p SkillPrincipal) ActorID() string {
	if p.UserID != "" {
		return p.UserID
	}
	return p.AgentID
}

func (p SkillPrincipal) ids() []string {
	out := make([]string, 0, 2)
	if p.UserID != "" {
		out = append(out, p.UserID)
	}
	if p.AgentID != "" && p.AgentID != p.UserID {
		out = append(out, p.AgentID)
	}
	return out
}

func (p SkillPrincipal) hasRole(role string) bool {
	role = strings.ToLower(strings.TrimSpace(role))
	for _, r := range p.Roles {
		if strings.ToLower(strings.TrimSpace(r)) == role {
			return true
		}
	}
	return false
}

func (p SkillPrincipal) hasAnyRole(roles ...string) bool {
	for _, r := range roles {
		if p.hasRole(r) {
			return true
		}
	}
	return false
}

// IsAdmin 管理角色可覆盖常规写/审计权限，但不会绕过租户边界。
func (p SkillPrincipal) IsAdmin() bool { return p.hasRole("admin") }

// skillPrincipalFromIdentity 由认证身份构造主体（roles 仅来自 token）。
func skillPrincipalFromIdentity(id Identity) SkillPrincipal {
	return SkillPrincipal{
		TenantID:      id.TenantID,
		UserID:        id.UserID,
		AgentID:       id.AgentID,
		Roles:         append([]string(nil), id.Roles...),
		Authenticated: true,
	}
}

// skillActorForAudit 返回可写入审计的操作者标识。
func (p SkillPrincipal) skillActorForAudit() string {
	if id := p.ActorID(); id != "" {
		return id
	}
	return "anonymous"
}

var skillVersionRe = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// ParseSkillVersion 解析 MAJOR.MINOR.PATCH 版本。
func ParseSkillVersion(v string) ([3]int, error) {
	var out [3]int
	m := skillVersionRe.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return out, skillInvalid("version", "must be semver MAJOR.MINOR.PATCH (e.g. 1.0.0)")
	}
	for i := 0; i < 3; i++ {
		n := 0
		for _, ch := range m[i+1] {
			n = n*10 + int(ch-'0')
		}
		out[i] = n
	}
	return out, nil
}

func compareSkillVersion(a, b string) (int, error) {
	av, err := ParseSkillVersion(a)
	if err != nil {
		return 0, err
	}
	bv, err := ParseSkillVersion(b)
	if err != nil {
		return 0, err
	}
	for i := 0; i < 3; i++ {
		if av[i] < bv[i] {
			return -1, nil
		}
		if av[i] > bv[i] {
			return 1, nil
		}
	}
	return 0, nil
}

// ValidateSkillAsset 校验 Skill 资产（不做存储/权限访问）。
// 校验错误带字段定位且 errors.Is(err, ErrSkillValidation)。
func ValidateSkillAsset(a *SkillAsset) error {
	if a == nil {
		return skillInvalid("asset", "asset is required")
	}
	// 必填/长度上限（防止恶意超大 payload 与空壳资产）。
	if strings.TrimSpace(a.AssetID) == "" {
		return skillInvalid("asset_id", "required")
	}
	if len(a.AssetID) > 128 {
		return skillInvalid("asset_id", "too long (max 128)")
	}
	if _, err := ParseSkillVersion(a.Version); err != nil {
		return err
	}
	if strings.TrimSpace(a.Name) == "" {
		return skillInvalid("name", "required")
	}
	if len([]rune(a.Name)) > 128 {
		return skillInvalid("name", "too long (max 128 runes)")
	}
	if strings.TrimSpace(a.Summary) == "" {
		return skillInvalid("summary", "required")
	}
	if len([]rune(a.Summary)) > 1000 {
		return skillInvalid("summary", "too long (max 1000 runes)")
	}
	if strings.TrimSpace(a.Scope.TenantID) == "" {
		return skillInvalid("scope.tenant_id", "required")
	}
	if strings.TrimSpace(a.Scope.Owner) == "" {
		return skillInvalid("scope.owner", "required")
	}
	if !validSkillVisibility(a.Scope.Visibility) {
		return skillInvalid("scope.visibility", "must be private|shared_user|tenant|cross_tenant|public")
	}
	if a.Scope.Visibility == VisCrossTenant && len(trimNonEmpty(a.Scope.SharedWithTenants)) == 0 {
		return skillInvalid("scope.shared_with_tenants", "required for cross_tenant visibility")
	}
	if a.Scope.Permission.Owner != "" && a.Scope.Permission.Owner != a.Scope.Owner {
		return skillInvalid("scope.permission.owner", "must match scope.owner")
	}
	if err := validateSkillTriggers(a.Triggers); err != nil {
		return err
	}
	if err := validateSkillBoundary(a.Boundary); err != nil {
		return err
	}
	if len(a.Steps) == 0 {
		return skillInvalid("steps", "at least one step required")
	}
	if len(a.Steps) > 50 {
		return skillInvalid("steps", "too many steps (max 50)")
	}
	seenOrders := map[int]bool{}
	for i, st := range a.Steps {
		if st.Order <= 0 {
			return skillInvalid(fmt.Sprintf("steps[%d].order", i), "must be > 0")
		}
		if seenOrders[st.Order] {
			return skillInvalid(fmt.Sprintf("steps[%d].order", i), "duplicate order")
		}
		seenOrders[st.Order] = true
		if strings.TrimSpace(st.Title) == "" {
			return skillInvalid(fmt.Sprintf("steps[%d].title", i), "required")
		}
		if strings.TrimSpace(st.Instruction) == "" {
			return skillInvalid(fmt.Sprintf("steps[%d].instruction", i), "required")
		}
		if len([]rune(st.Instruction)) > 8000 {
			return skillInvalid(fmt.Sprintf("steps[%d].instruction", i), "too long (max 8000 runes)")
		}
	}
	if len(a.ValidationRules) == 0 {
		return skillInvalid("validation_rules", "at least one validation rule required")
	}
	if len(a.ValidationRules) > 50 {
		return skillInvalid("validation_rules", "too many rules (max 50)")
	}
	seenRuleIDs := map[string]bool{}
	for i, r := range a.ValidationRules {
		id := strings.TrimSpace(r.ID)
		if id == "" {
			return skillInvalid(fmt.Sprintf("validation_rules[%d].id", i), "required")
		}
		if seenRuleIDs[id] {
			return skillInvalid(fmt.Sprintf("validation_rules[%d].id", i), "duplicate id")
		}
		seenRuleIDs[id] = true
		if strings.TrimSpace(r.Description) == "" {
			return skillInvalid(fmt.Sprintf("validation_rules[%d].description", i), "required")
		}
		switch strings.ToLower(strings.TrimSpace(r.Kind)) {
		case "contains", "equals", "regex", "manual":
		default:
			return skillInvalid(fmt.Sprintf("validation_rules[%d].kind", i), "must be contains|equals|regex|manual")
		}
	}
	if len(a.EvidenceRefs) == 0 {
		return skillInvalid("evidence_refs", "at least one evidence reference required")
	}
	if len(a.EvidenceRefs) > 20 {
		return skillInvalid("evidence_refs", "too many evidence references (max 20)")
	}
	for i, ev := range a.EvidenceRefs {
		if strings.TrimSpace(ev.Ref) == "" {
			return skillInvalid(fmt.Sprintf("evidence_refs[%d].ref", i), "required")
		}
		if !validSkillEvidenceKind(ev.Kind) {
			return skillInvalid(fmt.Sprintf("evidence_refs[%d].kind", i), "must be memory|task|doc|url|verification|audit")
		}
		if strings.ContainsAny(ev.Ref, "\r\n") {
			return skillInvalid(fmt.Sprintf("evidence_refs[%d].ref", i), "must not contain newlines")
		}
	}
	if !validSkillStatus(a.LifecycleStatus) {
		return skillInvalid("lifecycle_status", "must be draft|reviewed|active|deprecated|archived")
	}
	if a.Confidence < 0 || a.Confidence > 1 {
		return skillInvalid("confidence", "must be within [0,1]")
	}
	if a.ExpiresAt != nil && !a.CreatedAt.IsZero() && !a.ExpiresAt.After(a.CreatedAt) {
		return skillInvalid("expires_at", "must be after created_at")
	}
	return nil
}

func validateSkillTriggers(t SkillTrigger) error {
	total := 0
	for name, vals := range map[string][]string{
		"triggers.keywords": t.Keywords,
		"triggers.projects": t.Projects,
		"triggers.tasks":    t.Tasks,
		"triggers.tags":     t.Tags,
	} {
		clean := trimNonEmpty(vals)
		total += len(clean)
		if len(vals) > 50 {
			return skillInvalid(name, "too many entries (max 50)")
		}
		for i, v := range vals {
			if strings.TrimSpace(v) == "" {
				return skillInvalid(fmt.Sprintf("%s[%d]", name, i), "must not be empty")
			}
		}
	}
	if total == 0 {
		return skillInvalid("triggers", "at least one keyword/project/task/tag required")
	}
	return nil
}

func validateSkillBoundary(b SkillBoundary) error {
	if len([]rune(b.Notes)) > 500 {
		return skillInvalid("boundary.notes", "too long (max 500 runes)")
	}
	for name, vals := range map[string][]string{
		"boundary.exclude_keywords": b.ExcludeKeywords,
		"boundary.exclude_projects": b.ExcludeProjects,
	} {
		if len(vals) > 50 {
			return skillInvalid(name, "too many entries (max 50)")
		}
		for i, v := range vals {
			if strings.TrimSpace(v) == "" {
				return skillInvalid(fmt.Sprintf("%s[%d]", name, i), "must not be empty")
			}
		}
	}
	return nil
}

func validSkillVisibility(v Visibility) bool {
	switch v {
	case VisPrivate, VisSharedUser, VisTenant, VisCrossTenant, VisPublic:
		return true
	}
	return false
}

func validSkillStatus(s SkillLifecycleStatus) bool {
	switch s {
	case SkillStatusDraft, SkillStatusReviewed, SkillStatusActive, SkillStatusDeprecated, SkillStatusArchived:
		return true
	}
	return false
}

func validSkillEvidenceKind(k string) bool {
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "memory", "task", "doc", "url", "verification", "audit":
		return true
	}
	return false
}

func trimNonEmpty(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, v := range in {
		t := strings.TrimSpace(v)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

// NormalizeSkillAsset 在保持调用方语义的前提下补全默认字段与规范化集合字段。
// 不改变显式传入的非法值（交由 ValidateSkillAsset 拒绝）。
func NormalizeSkillAsset(a *SkillAsset, principal SkillPrincipal, now time.Time) {
	if a == nil {
		return
	}
	now = now.UTC()
	if a.Scope.TenantID == "" {
		a.Scope.TenantID = principal.TenantID
	}
	if a.Scope.Owner == "" {
		a.Scope.Owner = principal.ActorID()
	}
	if a.Scope.Permission.Owner == "" {
		a.Scope.Permission.Owner = a.Scope.Owner
	}
	if a.LifecycleStatus == "" {
		a.LifecycleStatus = SkillStatusDraft
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	}
	if a.UpdatedAt.IsZero() {
		a.UpdatedAt = a.CreatedAt
	}
	a.Triggers.Keywords = trimNonEmpty(a.Triggers.Keywords)
	a.Triggers.Projects = trimNonEmpty(a.Triggers.Projects)
	a.Triggers.Tasks = trimNonEmpty(a.Triggers.Tasks)
	a.Triggers.Tags = trimNonEmpty(a.Triggers.Tags)
	a.Boundary.ExcludeKeywords = trimNonEmpty(a.Boundary.ExcludeKeywords)
	a.Boundary.ExcludeProjects = trimNonEmpty(a.Boundary.ExcludeProjects)
	a.Scope.Roles = trimNonEmpty(a.Scope.Roles)
	a.Scope.SharedWithTenants = trimNonEmpty(a.Scope.SharedWithTenants)
	a.Scope.Permission.Writers = trimNonEmpty(a.Scope.Permission.Writers)
	a.Scope.Permission.Readers = trimNonEmpty(a.Scope.Permission.Readers)
	for i := range a.EvidenceRefs {
		a.EvidenceRefs[i].Kind = strings.ToLower(strings.TrimSpace(a.EvidenceRefs[i].Kind))
		if a.EvidenceRefs[i].EvidenceID == "" {
			a.EvidenceRefs[i].EvidenceID = fmt.Sprintf("ev-%d", i+1)
		}
	}
	for i := range a.ValidationRules {
		a.ValidationRules[i].Kind = strings.ToLower(strings.TrimSpace(a.ValidationRules[i].Kind))
	}
	sort.SliceStable(a.Steps, func(i, j int) bool { return a.Steps[i].Order < a.Steps[j].Order })
}

// newSkillAssetID 生成稳定但不暴露时序的随机稳定标识。
func newSkillAssetID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", ErrSkillAssetIDExhausted
	}
	return "skill-" + hex.EncodeToString(b), nil
}

// ---------------------------------------------------------------------------
// 权限判断（沿用 tenant/visibility/permission/role 模型，不自造宽松默认）
// ---------------------------------------------------------------------------

func skillScopeHasRole(scope SkillScope, p SkillPrincipal) bool {
	if len(scope.Roles) == 0 {
		return true
	}
	for _, want := range scope.Roles {
		for _, have := range p.Roles {
			if strings.EqualFold(strings.TrimSpace(want), strings.TrimSpace(have)) {
				return true
			}
		}
	}
	return false
}

func skillIsOwner(scope SkillScope, p SkillPrincipal) bool {
	if scope.TenantID != p.TenantID {
		return false
	}
	owner := scope.Owner
	if owner == "" {
		owner = scope.Permission.Owner
	}
	if owner == "" {
		return false
	}
	for _, id := range p.ids() {
		if id == owner || id == scope.Permission.Owner {
			return true
		}
	}
	return false
}

func skillInList(list []string, id string) bool {
	if id == "" {
		return false
	}
	for _, v := range list {
		if v == id {
			return true
		}
	}
	return false
}

// SkillCanRead 判断主体能否读取资产版本。
// tenant 是最硬边界：非 public/cross_tenant 授权时跨租户一律不可读。
func SkillCanRead(a *SkillAsset, p SkillPrincipal) bool {
	if a == nil || strings.TrimSpace(p.TenantID) == "" {
		return false
	}
	if !skillScopeHasRole(a.Scope, p) {
		return false
	}
	switch a.Scope.Visibility {
	case VisPrivate:
		return skillIsOwner(a.Scope, p)
	case VisSharedUser:
		if a.Scope.TenantID != p.TenantID {
			return false
		}
		if skillIsOwner(a.Scope, p) {
			return true
		}
		for _, id := range p.ids() {
			if skillInList(a.Scope.Permission.Readers, id) || skillInList(a.Scope.Permission.Writers, id) {
				return true
			}
		}
		return false
	case VisTenant:
		return a.Scope.TenantID == p.TenantID
	case VisCrossTenant:
		if a.Scope.TenantID == p.TenantID {
			return true
		}
		return skillInList(a.Scope.SharedWithTenants, p.TenantID) && p.ActorID() != ""
	case VisPublic:
		return p.ActorID() != ""
	default:
		return false
	}
}

// SkillCanWrite 判断主体能否创建新版本/变更状态。
func SkillCanWrite(a *SkillAsset, p SkillPrincipal) bool {
	if a == nil || strings.TrimSpace(p.TenantID) == "" || a.Scope.TenantID != p.TenantID {
		return false
	}
	if p.IsAdmin() {
		return true
	}
	if skillIsOwner(a.Scope, p) {
		return true
	}
	for _, id := range p.ids() {
		if skillInList(a.Scope.Permission.Writers, id) {
			return true
		}
	}
	return false
}

// SkillCanGovern 判断主体能否做审核/激活/弃用/归档（写权限不等于审核权限）。
func SkillCanGovern(a *SkillAsset, p SkillPrincipal) bool {
	if a == nil || strings.TrimSpace(p.TenantID) == "" || a.Scope.TenantID != p.TenantID {
		return false
	}
	if p.hasAnyRole("admin", "reviewer", "governance", "auditor") {
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// 召回前最小集成（确定性触发匹配 + RankFusion 适配）
// ---------------------------------------------------------------------------

// SkillRecallRequest 显式 Skill 召回请求。
type SkillRecallRequest struct {
	TenantID  string   `json:"tenant_id"`
	Query     string   `json:"query,omitempty"`
	ProjectID string   `json:"project_id,omitempty"`
	Task      string   `json:"task,omitempty"`
	Tags      []string `json:"tags,omitempty"`
	TopK      int      `json:"top_k,omitempty"`
	Viewer    string   `json:"viewer,omitempty"`   // 仅未认证透传路径使用
	AgentID   string   `json:"agent_id,omitempty"` // 仅未认证透传路径使用
}

// SkillRecallCandidate 返回给调用方的候选做法摘要（不自动执行步骤）。
type SkillRecallCandidate struct {
	AssetID              string               `json:"asset_id"`
	Version              string               `json:"version"`
	Name                 string               `json:"name"`
	Summary              string               `json:"summary"`
	Status               SkillLifecycleStatus `json:"status"`
	Score                float64              `json:"score"`
	MatchedOn            []string             `json:"matched_on"`
	Triggers             SkillTrigger         `json:"triggers"`
	Boundary             SkillBoundary        `json:"boundary"`
	EvidenceRefs         []SkillEvidenceRef   `json:"evidence_refs"`
	RequiresConfirmation bool                 `json:"requires_confirmation,omitempty"`
	ExpiresAt            *time.Time           `json:"expires_at,omitempty"`
}

// SkillRecallResponse 召回结果与显式过滤计数（不泄漏跨租户存在性）。
type SkillRecallResponse struct {
	TenantID          string                 `json:"tenant_id"`
	Query             string                 `json:"query,omitempty"`
	ProjectID         string                 `json:"project_id,omitempty"`
	Candidates        []SkillRecallCandidate `json:"candidates"`
	TotalConsidered   int                    `json:"total_considered"`
	ExcludedByScope   int                    `json:"excluded_by_scope"`
	ExcludedByStatus  int                    `json:"excluded_by_status"`
	ExcludedByTrigger int                    `json:"excluded_by_trigger"`
	ExcludedByExpiry  int                    `json:"excluded_by_expiry"`
	RankingPrimitive  string                 `json:"ranking_primitive"`
}

func skillMatchTriggers(a *SkillAsset, req SkillRecallRequest) ([]string, bool) {
	query := strings.ToLower(strings.TrimSpace(req.Query))
	for _, ex := range a.Boundary.ExcludeKeywords {
		if ex != "" && strings.Contains(query, strings.ToLower(strings.TrimSpace(ex))) {
			return nil, false
		}
	}
	if req.ProjectID != "" {
		for _, ex := range a.Boundary.ExcludeProjects {
			if strings.EqualFold(strings.TrimSpace(ex), strings.TrimSpace(req.ProjectID)) {
				return nil, false
			}
		}
	}
	matched := make([]string, 0, 4)
	// 每个非空触发维度都必须满足：避免跨项目/跨任务误召回。
	if len(a.Triggers.Projects) > 0 {
		if req.ProjectID == "" || !skillContainsFold(a.Triggers.Projects, req.ProjectID) {
			return nil, false
		}
		matched = append(matched, "project:"+req.ProjectID)
	}
	if len(a.Triggers.Tasks) > 0 {
		if req.Task == "" || !skillContainsFold(a.Triggers.Tasks, req.Task) {
			return nil, false
		}
		matched = append(matched, "task:"+req.Task)
	}
	if len(a.Triggers.Tags) > 0 {
		hit := ""
		for _, want := range a.Triggers.Tags {
			for _, have := range req.Tags {
				if strings.EqualFold(strings.TrimSpace(want), strings.TrimSpace(have)) {
					hit = strings.TrimSpace(have)
					break
				}
			}
			if hit != "" {
				break
			}
		}
		if hit == "" {
			return nil, false
		}
		matched = append(matched, "tag:"+hit)
	}
	if len(a.Triggers.Keywords) > 0 {
		if query == "" {
			return nil, false
		}
		hit := ""
		for _, kw := range a.Triggers.Keywords {
			if kw != "" && strings.Contains(query, strings.ToLower(strings.TrimSpace(kw))) {
				hit = kw
				break
			}
		}
		if hit == "" {
			return nil, false
		}
		matched = append(matched, "keyword:"+hit)
	}
	if len(matched) == 0 {
		return nil, false
	}
	return matched, true
}

func skillContainsFold(list []string, v string) bool {
	for _, x := range list {
		if strings.EqualFold(strings.TrimSpace(x), strings.TrimSpace(v)) {
			return true
		}
	}
	return false
}

// rankSkillCandidates 用请求级 RankFusion 适配器排序（不复制 RankFusion，不改共享状态）。
func rankSkillCandidates(ctx context.Context, query string, cands []SkillRecallCandidate, now time.Time, rfTemplate *RankFusion) []SkillRecallCandidate {
	if len(cands) == 0 {
		return cands
	}
	base := rfTemplate
	if base == nil {
		base = DefaultRankFusion()
	}
	rf := base.ForRequest(now, nil, &ReferenceFrame{})
	recalled := make([]RecalledCandidate, 0, len(cands))
	byID := make(map[string]*SkillRecallCandidate, len(cands))
	scoreByID := make(map[string]float64, len(cands))
	for i := range cands {
		c := &cands[i]
		syntheticID := c.AssetID + "@" + c.Version
		// Score 字段先存触发匹配分（供 value/semantic 近似信号使用），最终以融合序重算。
		raw := c.Score
		m := &Memory{
			MemoryID:   syntheticID,
			TenantID:   "",
			UserID:     "",
			Visibility: VisTenant,
			MemoryKind: KindProcedure,
			Layer:      LayerL2,
			Fact:       c.Name + " " + c.Summary,
			Confidence: raw,
			RecordedAt: now.UTC(),
			Source:     "skill_asset",
			Permission: Permission{},
		}
		byID[syntheticID] = c
		scoreByID[syntheticID] = raw
		recalled = append(recalled, RecalledCandidate{Memory: m, Layer: LayerL2, RecallScore: raw})
	}
	fused := rf.Fuse(ctx, query, recalled)
	out := make([]SkillRecallCandidate, 0, len(cands))
	seen := map[string]bool{}
	for i, fr := range fused {
		c, ok := byID[fr.MemoryID]
		if !ok || seen[fr.MemoryID] {
			continue
		}
		seen[fr.MemoryID] = true
		cp := *c
		cp.Score = fr.Score
		if cp.Score <= 0 {
			// 融合分只用于稳定排序；同时保留可比较的正分避免全部 0。
			cp.Score = 1.0 / float64(rf.RRFK+1+i)
		}
		out = append(out, cp)
	}
	// 防御性补回 Fuse 未返回的候选（按稳定 ID 排序），保持确定性。
	rest := make([]SkillRecallCandidate, 0)
	for id, c := range byID {
		if seen[id] {
			continue
		}
		cp := *c
		cp.Score = 0
		rest = append(rest, cp)
	}
	sort.SliceStable(rest, func(i, j int) bool {
		if rest[i].AssetID != rest[j].AssetID {
			return rest[i].AssetID < rest[j].AssetID
		}
		return rest[i].Version < rest[j].Version
	})
	out = append(out, rest...)
	return out
}

func skillTriggerScore(a *SkillAsset, req SkillRecallRequest, matched []string) float64 {
	score := 0.1
	for _, m := range matched {
		switch {
		case strings.HasPrefix(m, "keyword:"):
			score += 0.4
		case strings.HasPrefix(m, "project:"):
			score += 0.2
		case strings.HasPrefix(m, "task:"):
			score += 0.2
		case strings.HasPrefix(m, "tag:"):
			score += 0.1
		}
	}
	if a.Confidence > 0 {
		score += 0.1 * a.Confidence
	}
	if score > 1 {
		score = 1
	}
	return score
}
