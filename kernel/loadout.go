// Loadout 配置与召回装配策略（T-1239 / P2-B3）。
//
// 设计口径：
//   - Loadout 只做“允许哪些资产类别、各维度优先级与配额、总预算上限”的显式策略，
//     不是权限来源；所有租户/可见性/生命周期/证据校验仍在召回层和治理层先完成。
//   - 配置按 tenant_id + loadout_id + version 不可变存储（新表惰性创建，不改旧迁移），
//     head 指针只指向当前版本；版本号严格递增 semver。
//   - 匹配按 tenant/team/agent/role/task/project 维度；同一最高特定度出现多个匹配
//     返回 ErrLoadoutAmbiguous，未匹配返回 ErrLoadoutNotFound，绝不静默放开全量。
//   - 仅显式标记 is_default=true 的配置可作为回退；多个回退同样视为歧义。
package kernel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	ErrLoadoutValidation = errors.New("loadout validation failed")
	ErrLoadoutNotFound   = errors.New("loadout not found")
	ErrLoadoutAmbiguous  = errors.New("loadout match is ambiguous")
	ErrLoadoutExists     = errors.New("loadout version already exists")
	ErrLoadoutNotNewer   = errors.New("loadout version must be newer than current")
	ErrLoadoutForbidden  = errors.New("loadout permission denied")
	ErrLoadoutUnavailable = errors.New("loadout store unavailable")
)

// LoadoutValidationError 字段级校验错误（errors.Is(err, ErrLoadoutValidation)）。
type LoadoutValidationError struct {
	Field   string
	Message string
}

func (e *LoadoutValidationError) Error() string {
	if e.Field == "" {
		return "loadout validation failed: " + e.Message
	}
	return "loadout validation failed: " + e.Field + ": " + e.Message
}

func (e *LoadoutValidationError) Unwrap() error { return ErrLoadoutValidation }

func loadoutInvalid(field, msg string) error {
	return &LoadoutValidationError{Field: field, Message: msg}
}

var loadoutIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

// LoadoutScope 配置作用域；TenantID 必填，其余字段为空表示不限制该维度。
// 匹配特定度 = 非空匹配字段数量；Role 比较不区分大小写。
type LoadoutScope struct {
	TenantID  string `json:"tenant_id"`
	TeamID    string `json:"team_id,omitempty"`
	AgentID   string `json:"agent_id,omitempty"`
	Role      string `json:"role,omitempty"`
	Task      string `json:"task,omitempty"`
	ProjectID string `json:"project_id,omitempty"`
}

// LoadoutCategory 一类允许装配的资产类别，带显式优先级与可选配额。
// Priority 越大越优先；配额只在同一类别内生效，0 表示不限制。
type LoadoutCategory struct {
	Name        string       `json:"name"`
	AssetKind   string       `json:"asset_kind"` // memory | skill
	MemoryKinds []MemoryKind `json:"memory_kinds,omitempty"`
	Priority    int          `json:"priority"`
	MaxItems    int          `json:"max_items,omitempty"`
	MaxChars    int          `json:"max_chars,omitempty"`
	MaxBytes    int          `json:"max_bytes,omitempty"`
}

// LoadoutConfig 不可变、版本化配置。
type LoadoutConfig struct {
	LoadoutID    string            `json:"loadout_id"`
	Version      string            `json:"version"`
	Description  string            `json:"description,omitempty"`
	Scope        LoadoutScope      `json:"scope"`
	IsDefault    bool              `json:"is_default,omitempty"`
	Categories   []LoadoutCategory `json:"categories"`
	DefaultBudget *RecallBudget    `json:"default_budget,omitempty"`
	MaxBudget    *RecallBudget     `json:"max_budget,omitempty"`
	CreatedBy    string            `json:"created_by,omitempty"`
	CreatedAt    string            `json:"created_at,omitempty"`
}

// LoadoutMatch 解析请求。LoadoutID/Version 显式指定时按 ID 取版本（仍需同租户）。
type LoadoutMatch struct {
	TenantID       string
	TeamID         string
	ProjectID      string
	AgentID        string
	Role           string
	Task           string
	LoadoutID      string
	LoadoutVersion string
}

// LoadoutProvider 可插拔解析接口；LoadoutStore 默认实现。
type LoadoutProvider interface {
	ResolveLoadout(ctx context.Context, req LoadoutMatch) (*LoadoutConfig, error)
}

// LoadoutStore 使用已有 SQL 连接持久化不可变 Loadout 配置。
type LoadoutStore struct {
	db      *sql.DB
	dialect skillSQLDialect
	mu      sync.Mutex
}

// NewLoadoutStore 从 StorageBackend 构建 LoadoutStore（要求后端实现 DBProvider）。
func NewLoadoutStore(backend StorageBackend) (*LoadoutStore, error) {
	if backend == nil {
		return nil, ErrLoadoutUnavailable
	}
	provider, ok := backend.(DBProvider)
	if !ok || provider.DB() == nil {
		return nil, ErrLoadoutUnavailable
	}
	return NewLoadoutStoreWithDB(provider.DB(), backend.Name())
}

// NewLoadoutStoreWithDB 直接由 *sql.DB 构建并建表。
func NewLoadoutStoreWithDB(db *sql.DB, driver string) (*LoadoutStore, error) {
	if db == nil {
		return nil, ErrLoadoutUnavailable
	}
	d := skillDialectSQLite
	if strings.Contains(strings.ToLower(driver), "pg") || strings.Contains(strings.ToLower(driver), "postgres") {
		d = skillDialectPostgres
	}
	s := &LoadoutStore{db: db, dialect: d}
	if err := s.EnsureTables(context.Background()); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *LoadoutStore) q(query string) string {
	if s.dialect != skillDialectPostgres {
		return query
	}
	var b strings.Builder
	n := 1
	for _, r := range query {
		if r == '?' {
			fmt.Fprintf(&b, "$%d", n)
			n++
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// EnsureTables 幂等创建 Loadout 新表（不改旧迁移）。
func (s *LoadoutStore) EnsureTables(ctx context.Context) error {
	if s == nil || s.db == nil {
		return ErrLoadoutUnavailable
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS loadout_configs (
			tenant_id TEXT NOT NULL,
			loadout_id TEXT NOT NULL,
			version TEXT NOT NULL,
			data TEXT NOT NULL,
			created_at TEXT NOT NULL,
			created_by TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (tenant_id, loadout_id, version)
		)`,
		`CREATE TABLE IF NOT EXISTS loadout_heads (
			tenant_id TEXT NOT NULL,
			loadout_id TEXT NOT NULL,
			current_version TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (tenant_id, loadout_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_loadout_heads_tenant ON loadout_heads (tenant_id)`,
	}
	for _, st := range stmts {
		if _, err := s.db.ExecContext(ctx, st); err != nil {
			return fmt.Errorf("ensure loadout tables: %w", err)
		}
	}
	return nil
}

// ValidateLoadoutConfig 校验配置结构；不触碰存储。
func ValidateLoadoutConfig(cfg *LoadoutConfig) error {
	if cfg == nil {
		return loadoutInvalid("config", "must not be nil")
	}
	if !loadoutIDRe.MatchString(strings.TrimSpace(cfg.LoadoutID)) {
		return loadoutInvalid("loadout_id", "must match [a-zA-Z0-9][a-zA-Z0-9._-]{0,63}")
	}
	if _, err := ParseSkillVersion(cfg.Version); err != nil {
		return loadoutInvalid("version", "must be semver MAJOR.MINOR.PATCH")
	}
	if strings.TrimSpace(cfg.Scope.TenantID) == "" {
		return loadoutInvalid("scope.tenant_id", "is required")
	}
	if len(cfg.Categories) == 0 {
		return loadoutInvalid("categories", "at least one category is required")
	}
	names := map[string]bool{}
	memSeen := map[MemoryKind]string{}
	skillSeen := false
	for i, c := range cfg.Categories {
		prefix := fmt.Sprintf("categories[%d]", i)
		name := strings.TrimSpace(c.Name)
		if name == "" || len(name) > 64 {
			return loadoutInvalid(prefix+".name", "must be 1..64 chars")
		}
		if names[name] {
			return loadoutInvalid(prefix+".name", "duplicate category name")
		}
		names[name] = true
		if c.Priority < 0 {
			return loadoutInvalid(prefix+".priority", "must be >= 0")
		}
		if c.MaxItems < 0 || c.MaxChars < 0 || c.MaxBytes < 0 {
			return loadoutInvalid(prefix, "quota limits must be >= 0 (0 means unlimited)")
		}
		switch c.AssetKind {
		case "memory":
			if len(c.MemoryKinds) == 0 {
				return loadoutInvalid(prefix+".memory_kinds", "memory category requires memory_kinds")
			}
			for _, k := range c.MemoryKinds {
				if !validMemoryKind(k) {
					return loadoutInvalid(prefix+".memory_kinds", "unknown memory kind "+string(k))
				}
				if prev, ok := memSeen[k]; ok {
					return loadoutInvalid(prefix+".memory_kinds", fmt.Sprintf("kind %s already covered by category %s", k, prev))
				}
				memSeen[k] = name
			}
		case "skill":
			if len(c.MemoryKinds) != 0 {
				return loadoutInvalid(prefix+".memory_kinds", "skill category must not set memory_kinds")
			}
			if skillSeen {
				return loadoutInvalid(prefix, "at most one skill category is allowed")
			}
			skillSeen = true
		default:
			return loadoutInvalid(prefix+".asset_kind", "must be memory or skill")
		}
	}
	if cfg.DefaultBudget != nil {
		if err := cfg.DefaultBudget.Validate(); err != nil {
			return loadoutInvalid("default_budget", err.Error())
		}
	}
	if cfg.MaxBudget != nil {
		if err := cfg.MaxBudget.Validate(); err != nil {
			return loadoutInvalid("max_budget", err.Error())
		}
	}
	return nil
}

func validMemoryKind(k MemoryKind) bool {
	switch k {
	case KindEvent, KindFact, KindPreference, KindProcedure, KindGoal:
		return true
	default:
		return false
	}
}

func normalizeLoadoutCfg(cfg *LoadoutConfig) {
	cfg.LoadoutID = strings.TrimSpace(cfg.LoadoutID)
	cfg.Version = strings.TrimSpace(cfg.Version)
	cfg.Scope.TenantID = strings.TrimSpace(cfg.Scope.TenantID)
	cfg.Scope.TeamID = strings.TrimSpace(cfg.Scope.TeamID)
	cfg.Scope.AgentID = strings.TrimSpace(cfg.Scope.AgentID)
	cfg.Scope.Role = strings.TrimSpace(cfg.Scope.Role)
	cfg.Scope.Task = strings.TrimSpace(cfg.Scope.Task)
	cfg.Scope.ProjectID = strings.TrimSpace(cfg.Scope.ProjectID)
	for i := range cfg.Categories {
		cfg.Categories[i].Name = strings.TrimSpace(cfg.Categories[i].Name)
		cfg.Categories[i].AssetKind = strings.ToLower(strings.TrimSpace(cfg.Categories[i].AssetKind))
	}
}

func (s *LoadoutStore) loadoutCanWrite(p SkillPrincipal) bool {
	return p.Authenticated && strings.TrimSpace(p.TenantID) != "" &&
		p.hasAnyRole("admin", "governance", "loadout_admin")
}

// PublishLoadout 追加一个不可变版本并把 head 指向它；仅同租户管理角色可写。
func (s *LoadoutStore) PublishLoadout(ctx context.Context, p SkillPrincipal, cfg *LoadoutConfig) (*LoadoutConfig, error) {
	if s == nil || s.db == nil {
		return nil, ErrLoadoutUnavailable
	}
	if !s.loadoutCanWrite(p) {
		return nil, ErrLoadoutForbidden
	}
	if cfg == nil {
		return nil, loadoutInvalid("config", "must not be nil")
	}
	out := *cfg
	normalizeLoadoutCfg(&out)
	if strings.TrimSpace(out.Scope.TenantID) == "" {
		out.Scope.TenantID = strings.TrimSpace(p.TenantID)
	}
	if out.Scope.TenantID != strings.TrimSpace(p.TenantID) {
		return nil, ErrLoadoutForbidden
	}
	if strings.TrimSpace(out.CreatedBy) != "" && strings.TrimSpace(out.CreatedBy) != p.ActorID() {
		return nil, ErrLoadoutForbidden
	}
	if err := ValidateLoadoutConfig(&out); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	out.CreatedBy = p.ActorID()
	out.CreatedAt = now.Format(time.RFC3339Nano)

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var current string
	err = tx.QueryRowContext(ctx, s.q(`SELECT current_version FROM loadout_heads WHERE tenant_id = ? AND loadout_id = ?`),
		out.Scope.TenantID, out.LoadoutID).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil {
		cmp, cmpErr := compareSkillVersion(out.Version, current)
		if cmpErr != nil {
			return nil, loadoutInvalid("version", "current head version is invalid: "+cmpErr.Error())
		}
		if cmp == 0 {
			return nil, ErrLoadoutExists
		}
		if cmp < 0 {
			return nil, ErrLoadoutNotNewer
		}
	}
	var exists int
	if err := tx.QueryRowContext(ctx, s.q(`SELECT COUNT(1) FROM loadout_configs WHERE tenant_id = ? AND loadout_id = ? AND version = ?`),
		out.Scope.TenantID, out.LoadoutID, out.Version).Scan(&exists); err != nil {
		return nil, err
	}
	if exists > 0 {
		return nil, ErrLoadoutExists
	}
	raw, err := json.Marshal(&out)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO loadout_configs (tenant_id, loadout_id, version, data, created_at, created_by) VALUES (?, ?, ?, ?, ?, ?)`),
		out.Scope.TenantID, out.LoadoutID, out.Version, string(raw), out.CreatedAt, out.CreatedBy); err != nil {
		if isUniqueConstraintErr(err) {
			return nil, ErrLoadoutExists
		}
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO loadout_heads (tenant_id, loadout_id, current_version, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (tenant_id, loadout_id) DO UPDATE SET current_version = excluded.current_version, updated_at = excluded.updated_at`),
		out.Scope.TenantID, out.LoadoutID, out.Version, out.CreatedAt); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return cloneLoadout(&out), nil
}

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique") || strings.Contains(msg, "duplicate key")
}

// GetLoadout 读取指定版本（version 为空时取 head 当前版本）；跨租户一律拒绝。
func (s *LoadoutStore) GetLoadout(ctx context.Context, p SkillPrincipal, tenantID, loadoutID, version string) (*LoadoutConfig, error) {
	if s == nil || s.db == nil {
		return nil, ErrLoadoutUnavailable
	}
	tenantID = strings.TrimSpace(tenantID)
	loadoutID = strings.TrimSpace(loadoutID)
	version = strings.TrimSpace(version)
	if tenantID == "" || loadoutID == "" {
		return nil, loadoutInvalid("tenant_id/loadout_id", "is required")
	}
	if strings.TrimSpace(p.TenantID) != "" && tenantID != strings.TrimSpace(p.TenantID) {
		return nil, ErrLoadoutForbidden
	}
	if p.Authenticated && strings.TrimSpace(p.TenantID) == "" {
		return nil, ErrLoadoutForbidden
	}
	if version == "" {
		err := s.db.QueryRowContext(ctx, s.q(`SELECT current_version FROM loadout_heads WHERE tenant_id = ? AND loadout_id = ?`), tenantID, loadoutID).Scan(&version)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrLoadoutNotFound
		}
		if err != nil {
			return nil, err
		}
	}
	var raw string
	err := s.db.QueryRowContext(ctx, s.q(`SELECT data FROM loadout_configs WHERE tenant_id = ? AND loadout_id = ? AND version = ?`), tenantID, loadoutID, version).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrLoadoutNotFound
	}
	if err != nil {
		return nil, err
	}
	var cfg LoadoutConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, err
	}
	if cfg.Scope.TenantID != tenantID {
		return nil, ErrLoadoutForbidden
	}
	return cloneLoadout(&cfg), nil
}

// ListLoadouts 返回某租户所有 head 当前版本，按 loadout_id 排序。
func (s *LoadoutStore) ListLoadouts(ctx context.Context, p SkillPrincipal, tenantID string) ([]LoadoutConfig, error) {
	if s == nil || s.db == nil {
		return nil, ErrLoadoutUnavailable
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return nil, loadoutInvalid("tenant_id", "is required")
	}
	if strings.TrimSpace(p.TenantID) != "" && tenantID != strings.TrimSpace(p.TenantID) {
		return nil, ErrLoadoutForbidden
	}
	if p.Authenticated && strings.TrimSpace(p.TenantID) == "" {
		return nil, ErrLoadoutForbidden
	}
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT c.data FROM loadout_configs c
		JOIN loadout_heads h ON h.tenant_id = c.tenant_id AND h.loadout_id = c.loadout_id
		WHERE c.tenant_id = ? AND c.version = h.current_version ORDER BY c.loadout_id`), tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LoadoutConfig{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var cfg LoadoutConfig
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return nil, err
		}
		out = append(out, *cloneLoadout(&cfg))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListLoadoutVersions 返回某 loadout 的全部不可变版本（版本升序）。
func (s *LoadoutStore) ListLoadoutVersions(ctx context.Context, p SkillPrincipal, tenantID, loadoutID string) ([]LoadoutConfig, error) {
	if s == nil || s.db == nil {
		return nil, ErrLoadoutUnavailable
	}
	tenantID = strings.TrimSpace(tenantID)
	loadoutID = strings.TrimSpace(loadoutID)
	if tenantID == "" || loadoutID == "" {
		return nil, loadoutInvalid("tenant_id/loadout_id", "is required")
	}
	if strings.TrimSpace(p.TenantID) != "" && tenantID != strings.TrimSpace(p.TenantID) {
		return nil, ErrLoadoutForbidden
	}
	if p.Authenticated && strings.TrimSpace(p.TenantID) == "" {
		return nil, ErrLoadoutForbidden
	}
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT data FROM loadout_configs WHERE tenant_id = ? AND loadout_id = ? ORDER BY created_at, version`), tenantID, loadoutID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LoadoutConfig{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var cfg LoadoutConfig
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return nil, err
		}
		out = append(out, *cloneLoadout(&cfg))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		cmp, err := compareSkillVersion(out[i].Version, out[j].Version)
		if err == nil && cmp != 0 {
			return cmp < 0
		}
		return out[i].Version < out[j].Version
	})
	if len(out) == 0 {
		// 区分“loadout 不存在”与“存在但空”（后者不可能）：返回 not found。
		return nil, ErrLoadoutNotFound
	}
	return out, nil
}

func loadoutScopeSpecificity(s LoadoutScope) int {
	n := 0
	for _, v := range []string{s.TeamID, s.AgentID, s.Role, s.Task, s.ProjectID} {
		if strings.TrimSpace(v) != "" {
			n++
		}
	}
	return n
}

func loadoutScopeMatches(s LoadoutScope, m LoadoutMatch) bool {
	if strings.TrimSpace(s.TenantID) == "" || strings.TrimSpace(s.TenantID) != strings.TrimSpace(m.TenantID) {
		return false
	}
	if v := strings.TrimSpace(s.TeamID); v != "" && v != strings.TrimSpace(m.TeamID) {
		return false
	}
	if v := strings.TrimSpace(s.AgentID); v != "" && v != strings.TrimSpace(m.AgentID) {
		return false
	}
	if v := strings.TrimSpace(s.Role); v != "" && !strings.EqualFold(v, strings.TrimSpace(m.Role)) {
		return false
	}
	if v := strings.TrimSpace(s.Task); v != "" && v != strings.TrimSpace(m.Task) {
		return false
	}
	if v := strings.TrimSpace(s.ProjectID); v != "" && v != strings.TrimSpace(m.ProjectID) {
		return false
	}
	return true
}

// ResolveLoadout 实现 LoadoutProvider：显式 ID 优先；否则按特定度匹配 head，
// 冲突/缺失/无匹配均显式报错；仅当无普通匹配时才考虑 is_default 回退。
func (s *LoadoutStore) ResolveLoadout(ctx context.Context, req LoadoutMatch) (*LoadoutConfig, error) {
	if s == nil || s.db == nil {
		return nil, ErrLoadoutUnavailable
	}
	req.TenantID = strings.TrimSpace(req.TenantID)
	if req.TenantID == "" {
		return nil, loadoutInvalid("tenant_id", "is required")
	}
	if strings.TrimSpace(req.LoadoutID) != "" {
		cfg, err := s.GetLoadout(ctx, SkillPrincipal{TenantID: req.TenantID}, req.TenantID, req.LoadoutID, req.LoadoutVersion)
		if err != nil {
			return nil, err
		}
		return cfg, nil
	}
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT c.data FROM loadout_configs c
		JOIN loadout_heads h ON h.tenant_id = c.tenant_id AND h.loadout_id = c.loadout_id
		WHERE c.tenant_id = ? AND c.version = h.current_version ORDER BY c.loadout_id`), req.TenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type candidate struct {
		cfg  LoadoutConfig
		spec int
	}
	var best []candidate
	var defaults []candidate
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var cfg LoadoutConfig
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return nil, err
		}
		if cfg.Scope.TenantID != req.TenantID || !loadoutScopeMatches(cfg.Scope, req) {
			continue
		}
		c := candidate{cfg: cfg, spec: loadoutScopeSpecificity(cfg.Scope)}
		if cfg.IsDefault {
			defaults = append(defaults, c)
			continue
		}
		if len(best) == 0 || c.spec > best[0].spec {
			best = []candidate{c}
		} else if c.spec == best[0].spec {
			best = append(best, c)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	pick := func(list []candidate, label string) (*LoadoutConfig, error) {
		if len(list) == 0 {
			return nil, nil
		}
		top := list[0].spec
		for _, c := range list[1:] {
			if c.spec > top {
				top = c.spec
			}
		}
		var winners []candidate
		for _, c := range list {
			if c.spec == top {
				winners = append(winners, c)
			}
		}
		if len(winners) > 1 {
			ids := make([]string, 0, len(winners))
			for _, w := range winners {
				ids = append(ids, w.cfg.LoadoutID+"@"+w.cfg.Version)
			}
			sort.Strings(ids)
			return nil, fmt.Errorf("%w: %s matches %v", ErrLoadoutAmbiguous, label, ids)
		}
		return cloneLoadout(&winners[0].cfg), nil
	}
	if cfg, err := pick(best, "loadout"); err != nil || cfg != nil {
		return cfg, err
	}
	if cfg, err := pick(defaults, "default loadout"); err != nil || cfg != nil {
		return cfg, err
	}
	return nil, ErrLoadoutNotFound
}

func cloneLoadout(cfg *LoadoutConfig) *LoadoutConfig {
	if cfg == nil {
		return nil
	}
	out := *cfg
	out.Categories = append([]LoadoutCategory(nil), cfg.Categories...)
	for i := range out.Categories {
		out.Categories[i].MemoryKinds = append([]MemoryKind(nil), cfg.Categories[i].MemoryKinds...)
	}
	if cfg.DefaultBudget != nil {
		b := *cfg.DefaultBudget
		out.DefaultBudget = &b
	}
	if cfg.MaxBudget != nil {
		b := *cfg.MaxBudget
		out.MaxBudget = &b
	}
	return &out
}

// FindLoadoutCategory 返回候选命中的类别；ok=false 表示该候选不在 Loadout 允许范围内。
// memory 候选按 MemoryKind 匹配；skill 候选只允许在 skill 类别下（active/证据等已由调用方前置保证）。
func FindLoadoutCategory(cfg *LoadoutConfig, c RecallCandidate) (LoadoutCategory, bool) {
	if cfg == nil {
		return LoadoutCategory{Name: "default", AssetKind: c.Kind, Priority: 0}, true
	}
	for _, cat := range cfg.Categories {
		switch cat.AssetKind {
		case "skill":
			if c.Kind == "skill" {
				return cat, true
			}
		case "memory":
			if c.Kind != "memory" {
				continue
			}
			for _, k := range cat.MemoryKinds {
				if k == c.MemoryKind {
					return cat, true
				}
			}
		}
	}
	return LoadoutCategory{}, false
}