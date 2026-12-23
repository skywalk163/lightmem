// Skill 资产持久化（T-1237 / P1-B1）。
//
// 存储原则：
//   - 版本正文表 skill_asset_versions 只插入、不更新/不覆盖；
//   - 生命周期状态放 skill_asset_states（可由治理层更新，不删版本正文）；
//   - 每资产一条 head 指针记录 latest_version / current_version；
//   - 新表通过 CREATE TABLE IF NOT EXISTS 惰性创建，不改旧 migrations。
package kernel

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// ErrSkillAssetExists 资产已存在（CreateVersion 只负责初始版本）。
var ErrSkillAssetExists = errors.New("skill asset already exists")

type skillSQLDialect string

const (
	skillDialectSQLite   skillSQLDialect = "sqlite"
	skillDialectPostgres skillSQLDialect = "postgres"
)

// SkillStore Skill 资产存储适配器（SQLite 已实测；PG 走同一 SQL 与方言占位符重写）。
type SkillStore struct {
	db      *sql.DB
	dialect skillSQLDialect
	mu      sync.Mutex
	rf      *RankFusion // 可选，请求级副本也只读共享
}

type skillHead struct {
	TenantID       string
	AssetID        string
	LatestVersion  string
	CurrentVersion string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// pgBackend 暴露底层 *sql.DB，使 SkillStore 可复用现有 PG 连接（不改 backend_pg.go）。
func (b *pgBackend) DB() *sql.DB { return b.db }

// NewSkillStore 从当前 StorageBackend 构建 SkillStore。
// 后端不暴露 *sql.DB 时返回 ErrSkillStoreUnavailable（不静默降级）。
func NewSkillStore(backend StorageBackend) (*SkillStore, error) {
	if backend == nil {
		return nil, ErrSkillStoreUnavailable
	}
	provider, ok := backend.(DBProvider)
	if !ok || provider.DB() == nil {
		return nil, ErrSkillStoreUnavailable
	}
	dialect := skillDialectSQLite
	if strings.Contains(strings.ToLower(backend.Name()), "pg") {
		dialect = skillDialectPostgres
	}
	return NewSkillStoreWithDB(provider.DB(), string(dialect))
}

// NewSkillStoreWithDB 直接由 *sql.DB 构建（测试与 T-1238 复用）。
func NewSkillStoreWithDB(db *sql.DB, driver string) (*SkillStore, error) {
	if db == nil {
		return nil, ErrSkillStoreUnavailable
	}
	d := skillDialectSQLite
	if strings.Contains(strings.ToLower(driver), "pg") || strings.Contains(strings.ToLower(driver), "postgres") {
		d = skillDialectPostgres
	}
	s := &SkillStore{db: db, dialect: d}
	if err := s.EnsureTables(context.Background()); err != nil {
		return nil, err
	}
	return s, nil
}

// SetRankFusion 注入排序模板（请求时复制，避免并发共享状态）。
func (s *SkillStore) SetRankFusion(rf *RankFusion) { s.rf = rf }

func (s *SkillStore) q(query string) string {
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

// EnsureTables 创建 Skill 新表（幂等；不触旧表）。
func (s *SkillStore) EnsureTables(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS skill_asset_versions (
			tenant_id TEXT NOT NULL,
			asset_id TEXT NOT NULL,
			version TEXT NOT NULL,
			data TEXT NOT NULL,
			created_at TEXT NOT NULL,
			PRIMARY KEY (tenant_id, asset_id, version)
		)`,
		`CREATE TABLE IF NOT EXISTS skill_asset_states (
			tenant_id TEXT NOT NULL,
			asset_id TEXT NOT NULL,
			version TEXT NOT NULL,
			status TEXT NOT NULL,
			reason TEXT NOT NULL DEFAULT '',
			updated_by TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL,
			PRIMARY KEY (tenant_id, asset_id, version)
		)`,
		`CREATE TABLE IF NOT EXISTS skill_asset_heads (
			tenant_id TEXT NOT NULL,
			asset_id TEXT NOT NULL,
			latest_version TEXT NOT NULL,
			current_version TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (tenant_id, asset_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_skill_heads_tenant ON skill_asset_heads (tenant_id)`,
	}
	for _, st := range stmts {
		if _, err := s.db.ExecContext(ctx, st); err != nil {
			return fmt.Errorf("ensure skill tables: %w", err)
		}
	}
	return nil
}

func marshalSkill(a *SkillAsset) (string, error) {
	b, err := json.Marshal(a)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func unmarshalSkill(raw string) (*SkillAsset, error) {
	var a SkillAsset
	if err := json.Unmarshal([]byte(raw), &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// CreateVersion 创建资产的首个版本。资产已存在返回 ErrSkillAssetExists。
func (s *SkillStore) CreateVersion(ctx context.Context, asset *SkillAsset) (*SkillAsset, error) {
	if asset == nil {
		return nil, skillInvalid("asset", "asset is required")
	}
	cp := *asset
	now := time.Now().UTC()
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = now
	}
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = cp.CreatedAt
	}
	if cp.LifecycleStatus == "" {
		cp.LifecycleStatus = SkillStatusDraft
	}
	NormalizeSkillAsset(&cp, SkillPrincipal{TenantID: cp.Scope.TenantID, AgentID: cp.Scope.Owner}, cp.CreatedAt)
	if err := ValidateSkillAsset(&cp); err != nil {
		return nil, err
	}
	data, err := marshalSkill(&cp)
	if err != nil {
		return nil, fmt.Errorf("marshal skill: %w", err)
	}
	created := cp.CreatedAt.Format(time.RFC3339Nano)

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var existing string
	err = tx.QueryRowContext(ctx, s.q(`SELECT latest_version FROM skill_asset_heads WHERE tenant_id = ? AND asset_id = ?`), cp.Scope.TenantID, cp.AssetID).Scan(&existing)
	if err == nil {
		return nil, ErrSkillAssetExists
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var dup string
	err = tx.QueryRowContext(ctx, s.q(`SELECT version FROM skill_asset_versions WHERE tenant_id = ? AND asset_id = ? AND version = ?`), cp.Scope.TenantID, cp.AssetID, cp.Version).Scan(&dup)
	if err == nil {
		return nil, ErrSkillVersionExists
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO skill_asset_versions (tenant_id, asset_id, version, data, created_at) VALUES (?, ?, ?, ?, ?)`),
		cp.Scope.TenantID, cp.AssetID, cp.Version, data, created); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO skill_asset_states (tenant_id, asset_id, version, status, reason, updated_by, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`),
		cp.Scope.TenantID, cp.AssetID, cp.Version, string(cp.LifecycleStatus), "", cp.CreatedBy, created); err != nil {
		return nil, err
	}
	current := ""
	if cp.LifecycleStatus == SkillStatusActive {
		current = cp.Version
	}
	if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO skill_asset_heads (tenant_id, asset_id, latest_version, current_version, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`),
		cp.Scope.TenantID, cp.AssetID, cp.Version, current, created, created); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &cp, nil
}

// PublishVersion 追加新版本：要求资产已存在且版本号严格大于 latest；旧版本正文不改写。
func (s *SkillStore) PublishVersion(ctx context.Context, asset *SkillAsset) (*SkillAsset, error) {
	if asset == nil {
		return nil, skillInvalid("asset", "asset is required")
	}
	cp := *asset
	now := time.Now().UTC()
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = now
	}
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = now
	}
	// 发布默认生效（与创建默认草稿区分）；显式 draft 仍是草稿，不替换 current。
	if cp.LifecycleStatus == "" {
		cp.LifecycleStatus = SkillStatusActive
	}
	NormalizeSkillAsset(&cp, SkillPrincipal{TenantID: cp.Scope.TenantID, AgentID: cp.Scope.Owner}, cp.CreatedAt)
	if err := ValidateSkillAsset(&cp); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var latest, current, createdStr string
	err = tx.QueryRowContext(ctx, s.q(`SELECT latest_version, current_version, created_at FROM skill_asset_heads WHERE tenant_id = ? AND asset_id = ?`), cp.Scope.TenantID, cp.AssetID).Scan(&latest, &current, &createdStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSkillNotFound
	}
	if err != nil {
		return nil, err
	}
	if latest == cp.Version {
		return nil, ErrSkillVersionExists
	}
	var dup string
	err = tx.QueryRowContext(ctx, s.q(`SELECT version FROM skill_asset_versions WHERE tenant_id = ? AND asset_id = ? AND version = ?`), cp.Scope.TenantID, cp.AssetID, cp.Version).Scan(&dup)
	if err == nil {
		return nil, ErrSkillVersionExists
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	cmp, err := compareSkillVersion(cp.Version, latest)
	if err != nil {
		return nil, err
	}
	if cmp <= 0 {
		return nil, ErrSkillVersionNotNewer
	}
	// 旧版作用域不可被新版本悄悄改写（tenant/owner 必须一致）。
	var prevRaw string
	if err := tx.QueryRowContext(ctx, s.q(`SELECT data FROM skill_asset_versions WHERE tenant_id = ? AND asset_id = ? AND version = ?`), cp.Scope.TenantID, cp.AssetID, latest).Scan(&prevRaw); err != nil {
		return nil, err
	}
	prev, err := unmarshalSkill(prevRaw)
	if err != nil {
		return nil, err
	}
	if prev.Scope.TenantID != cp.Scope.TenantID || prev.Scope.Owner != cp.Scope.Owner {
		return nil, skillInvalid("scope", "tenant_id and owner must remain identical across versions")
	}
	data, err := marshalSkill(&cp)
	if err != nil {
		return nil, err
	}
	created := cp.CreatedAt.Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO skill_asset_versions (tenant_id, asset_id, version, data, created_at) VALUES (?, ?, ?, ?, ?)`),
		cp.Scope.TenantID, cp.AssetID, cp.Version, data, created); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO skill_asset_states (tenant_id, asset_id, version, status, reason, updated_by, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`),
		cp.Scope.TenantID, cp.AssetID, cp.Version, string(cp.LifecycleStatus), "", cp.CreatedBy, created); err != nil {
		return nil, err
	}
	newCurrent := current
	if cp.LifecycleStatus == SkillStatusActive {
		newCurrent = cp.Version
	}
	if _, err := tx.ExecContext(ctx, s.q(`UPDATE skill_asset_heads SET latest_version = ?, current_version = ?, updated_at = ? WHERE tenant_id = ? AND asset_id = ?`),
		cp.Version, newCurrent, created, cp.Scope.TenantID, cp.AssetID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &cp, nil
}

// GetVersion 读取指定版本（不做权限判断，由调用方/SkillCanRead 校验）。
func (s *SkillStore) GetVersion(ctx context.Context, tenant, assetID, version string) (*SkillAsset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getVersionLocked(ctx, tenant, assetID, version)
}

func (s *SkillStore) getVersionLocked(ctx context.Context, tenant, assetID, version string) (*SkillAsset, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, s.q(`SELECT data FROM skill_asset_versions WHERE tenant_id = ? AND asset_id = ? AND version = ?`), tenant, assetID, version).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSkillNotFound
	}
	if err != nil {
		return nil, err
	}
	a, err := unmarshalSkill(raw)
	if err != nil {
		return nil, err
	}
	var status, updatedBy, updatedAt string
	err = s.db.QueryRowContext(ctx, s.q(`SELECT status, updated_by, updated_at FROM skill_asset_states WHERE tenant_id = ? AND asset_id = ? AND version = ?`), tenant, assetID, version).Scan(&status, &updatedBy, &updatedAt)
	if err == nil {
		a.LifecycleStatus = SkillLifecycleStatus(status)
		if t, perr := time.Parse(time.RFC3339Nano, updatedAt); perr == nil {
			a.UpdatedAt = t
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return a, nil
}

func (s *SkillStore) getHeadLocked(ctx context.Context, tenant, assetID string) (*skillHead, error) {
	var h skillHead
	var created, updated string
	err := s.db.QueryRowContext(ctx, s.q(`SELECT tenant_id, asset_id, latest_version, current_version, created_at, updated_at FROM skill_asset_heads WHERE tenant_id = ? AND asset_id = ?`), tenant, assetID).
		Scan(&h.TenantID, &h.AssetID, &h.LatestVersion, &h.CurrentVersion, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSkillNotFound
	}
	if err != nil {
		return nil, err
	}
	h.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	h.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
	return &h, nil
}

// GetCurrent 返回 head 指针的当前版本；若 current_version 为空（仅草稿）返回 latest。
func (s *SkillStore) GetCurrent(ctx context.Context, tenant, assetID string) (*SkillAsset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, err := s.getHeadLocked(ctx, tenant, assetID)
	if err != nil {
		return nil, err
	}
	v := h.CurrentVersion
	if v == "" {
		v = h.LatestVersion
	}
	return s.getVersionLocked(ctx, tenant, assetID, v)
}

// ListVersions 列出资产所有版本（按 semver 升序，含历史；含有效状态）。
func (s *SkillStore) ListVersions(ctx context.Context, tenant, assetID string) ([]*SkillAsset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.getHeadLocked(ctx, tenant, assetID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT version, data FROM skill_asset_versions WHERE tenant_id = ? AND asset_id = ?`), tenant, assetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type row struct {
		version string
		raw     string
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.version, &r.raw); err != nil {
			return nil, err
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]*SkillAsset, 0, len(got))
	for _, r := range got {
		a, err := s.getVersionLocked(ctx, tenant, assetID, r.version)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	sort.SliceStable(out, func(i, j int) bool {
		c, _ := compareSkillVersion(out[i].Version, out[j].Version)
		return c < 0
	})
	return out, nil
}

// ListAssets 列出租户下每个资产的当前版本（含草稿，由调用方按权限/状态过滤）。
func (s *SkillStore) ListAssets(ctx context.Context, tenant string) ([]*SkillAsset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listAssetsLocked(ctx, tenant)
}

func (s *SkillStore) listAssetsLocked(ctx context.Context, tenant string) ([]*SkillAsset, error) {
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT asset_id, latest_version, current_version FROM skill_asset_heads WHERE tenant_id = ? ORDER BY asset_id`), tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type ref struct{ id, latest, current string }
	var refs []ref
	for rows.Next() {
		var r ref
		if err := rows.Scan(&r.id, &r.latest, &r.current); err != nil {
			return nil, err
		}
		refs = append(refs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]*SkillAsset, 0, len(refs))
	for _, r := range refs {
		v := r.current
		if v == "" {
			v = r.latest
		}
		a, err := s.getVersionLocked(ctx, tenant, r.id, v)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// listAllCurrent 用于跨租户共享/public 的显式召回（调用方必须再过 SkillCanRead）。
func (s *SkillStore) listAllCurrent(ctx context.Context) ([]*SkillAsset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT tenant_id, asset_id, latest_version, current_version FROM skill_asset_heads ORDER BY tenant_id, asset_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type ref struct{ tenant, id, latest, current string }
	var refs []ref
	for rows.Next() {
		var r ref
		if err := rows.Scan(&r.tenant, &r.id, &r.latest, &r.current); err != nil {
			return nil, err
		}
		refs = append(refs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]*SkillAsset, 0, len(refs))
	for _, r := range refs {
		v := r.current
		if v == "" {
			v = r.latest
		}
		a, err := s.getVersionLocked(ctx, r.tenant, r.id, v)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// SetStatus 更新指定版本有效状态（不改版本正文）。
func (s *SkillStore) SetStatus(ctx context.Context, tenant, assetID, version string, status SkillLifecycleStatus, actor, reason string) error {
	if !validSkillStatus(status) {
		return skillInvalid("lifecycle_status", "invalid status")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.getVersionLocked(ctx, tenant, assetID, version); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := s.db.ExecContext(ctx, s.q(`UPDATE skill_asset_states SET status = ?, reason = ?, updated_by = ?, updated_at = ? WHERE tenant_id = ? AND asset_id = ? AND version = ?`),
		string(status), reason, actor, now, tenant, assetID, version); err != nil {
		return err
	}
	if status == SkillStatusActive {
		if _, err := s.db.ExecContext(ctx, s.q(`UPDATE skill_asset_heads SET current_version = ?, updated_at = ? WHERE tenant_id = ? AND asset_id = ?`),
			version, now, tenant, assetID); err != nil {
			return err
		}
	} else {
		if _, err := s.db.ExecContext(ctx, s.q(`UPDATE skill_asset_heads SET updated_at = ? WHERE tenant_id = ? AND asset_id = ?`),
			now, tenant, assetID); err != nil {
			return err
		}
	}
	return nil
}

// SetCurrentVersion 仅切换 head 当前指针（T-1238 激活新版本用；不改变旧版本状态）。
func (s *SkillStore) SetCurrentVersion(ctx context.Context, tenant, assetID, version string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.getVersionLocked(ctx, tenant, assetID, version); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, s.q(`UPDATE skill_asset_heads SET current_version = ?, updated_at = ? WHERE tenant_id = ? AND asset_id = ?`),
		version, now, tenant, assetID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrSkillNotFound
	}
	return nil
}

// LatestVersion 返回 head.latest_version。
func (s *SkillStore) LatestVersion(ctx context.Context, tenant, assetID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, err := s.getHeadLocked(ctx, tenant, assetID)
	if err != nil {
		return "", err
	}
	return h.LatestVersion, nil
}

// CurrentVersionRef 返回 head.current_version（可能为空=仅有草稿）。
func (s *SkillStore) CurrentVersionRef(ctx context.Context, tenant, assetID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, err := s.getHeadLocked(ctx, tenant, assetID)
	if err != nil {
		return "", err
	}
	return h.CurrentVersion, nil
}

// ListHeads 返回租户下资产头信息（T-1238 目录/治理复用）。
func (s *SkillStore) ListHeads(ctx context.Context, tenant string) ([]SkillAssetHead, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT asset_id, latest_version, current_version, created_at, updated_at FROM skill_asset_heads WHERE tenant_id = ? ORDER BY asset_id`), tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SkillAssetHead
	for rows.Next() {
		var h SkillAssetHead
		var c, u string
		if err := rows.Scan(&h.AssetID, &h.LatestVersion, &h.CurrentVersion, &c, &u); err != nil {
			return nil, err
		}
		h.TenantID = tenant
		h.CreatedAt, _ = time.Parse(time.RFC3339Nano, c)
		h.UpdatedAt, _ = time.Parse(time.RFC3339Nano, u)
		out = append(out, h)
	}
	return out, rows.Err()
}

// SkillAssetHead 资产头指针（供目录/治理列举）。
type SkillAssetHead struct {
	TenantID       string    `json:"tenant_id"`
	AssetID        string    `json:"asset_id"`
	LatestVersion  string    `json:"latest_version"`
	CurrentVersion string    `json:"current_version"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// DeleteAssetData 删除版本正文与状态行；审计记录由 T-1238 治理层单独保留。
func (s *SkillStore) DeleteAssetData(ctx context.Context, tenant, assetID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM skill_asset_states WHERE tenant_id = ? AND asset_id = ?`), tenant, assetID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM skill_asset_versions WHERE tenant_id = ? AND asset_id = ?`), tenant, assetID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM skill_asset_heads WHERE tenant_id = ? AND asset_id = ?`), tenant, assetID); err != nil {
		return err
	}
	return tx.Commit()
}

// Recall 执行显式 Skill 召回：权限/租户/状态/过期过滤在排序前，候选只返回摘要。
func (s *SkillStore) Recall(ctx context.Context, p SkillPrincipal, req SkillRecallRequest) (*SkillRecallResponse, error) {
	if strings.TrimSpace(p.TenantID) == "" {
		return nil, ErrSkillValidation
	}
	if req.TenantID != "" && req.TenantID != p.TenantID {
		return nil, ErrSkillForbidden
	}
	if req.TopK < 0 {
		return nil, skillInvalid("top_k", "must be >= 0")
	}
	now := time.Now().UTC()
	assets, err := s.listAllCurrent(ctx)
	if err != nil {
		return nil, err
	}
	resp := &SkillRecallResponse{
		TenantID:         p.TenantID,
		Query:            req.Query,
		ProjectID:        req.ProjectID,
		Candidates:       []SkillRecallCandidate{},
		RankingPrimitive: "rank_fusion_adapter",
	}
	cands := make([]SkillRecallCandidate, 0)
	for _, a := range assets {
		// 跨租户资产仅在确实可读时参与，且不把不可读资产计入计数（防存在性泄漏）。
		if a.Scope.TenantID != p.TenantID {
			if !SkillCanRead(a, p) {
				continue
			}
		} else if !SkillCanRead(a, p) {
			resp.ExcludedByScope++
			continue
		}
		resp.TotalConsidered++
		if a.ExpiresAt != nil && !now.Before(*a.ExpiresAt) {
			resp.ExcludedByExpiry++
			continue
		}
		if a.LifecycleStatus != SkillStatusActive {
			resp.ExcludedByStatus++
			continue
		}
		matched, ok := skillMatchTriggers(a, req)
		if !ok {
			resp.ExcludedByTrigger++
			continue
		}
		cands = append(cands, SkillRecallCandidate{
			AssetID:              a.AssetID,
			Version:              a.Version,
			Name:                 a.Name,
			Summary:              a.Summary,
			Status:               a.LifecycleStatus,
			Score:                skillTriggerScore(a, req, matched),
			MatchedOn:            matched,
			Triggers:             a.Triggers,
			Boundary:             a.Boundary,
			EvidenceRefs:         append([]SkillEvidenceRef(nil), a.EvidenceRefs...),
			RequiresConfirmation: a.Boundary.RequireConfirmation,
			ExpiresAt:            a.ExpiresAt,
		})
	}
	cands = rankSkillCandidates(ctx, req.Query, cands, now, s.rf)
	topK := req.TopK
	if topK == 0 {
		topK = 10
	}
	if len(cands) > topK {
		cands = cands[:topK]
	}
	resp.Candidates = cands
	return resp, nil
}
