// Skill 资产目录治理：证据链、可信度、状态机与持久审计（T-1238 / P2-B2）。
//
// 依赖 T-1237 的 SkillStore 与不可变版本模型，不复制模型；生命周期状态仍写回
// skill_asset_states，使普通召回与显式 Skill 召回看到同一份 active 状态。
package kernel

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// 类型与错误
// ---------------------------------------------------------------------------

// AssetTrustLevel 治理可信级别（与权限、可执行性分离）。
type AssetTrustLevel string

const (
	TrustUntrusted   AssetTrustLevel = "untrusted"
	TrustProvisional AssetTrustLevel = "provisional"
	TrustTrusted     AssetTrustLevel = "trusted"
)

// AssetTrust 可信来源与经验验证元数据。
type AssetTrust struct {
	Level             AssetTrustLevel `json:"level"`
	Score             float64         `json:"score,omitempty"`
	VerificationCount int             `json:"verification_count,omitempty"`
	LastVerifiedAt    *time.Time      `json:"last_verified_at,omitempty"`
	VerifiedBy        string          `json:"verified_by,omitempty"`
}

// AssetEvidenceState 证据解析状态。
type AssetEvidenceState string

const (
	EvidenceValid      AssetEvidenceState = "valid"
	EvidenceMissing    AssetEvidenceState = "missing"
	EvidenceStale      AssetEvidenceState = "stale"
	EvidenceDeleted    AssetEvidenceState = "deleted"
	EvidenceUnverified AssetEvidenceState = "unverified"
)

// AssetEvidenceRecord 某一资产版本对应的一条证据（含解析状态）。
type AssetEvidenceRecord struct {
	EvidenceID  string             `json:"evidence_id"`
	Kind        string             `json:"kind"`
	Ref         string             `json:"ref"`
	Title       string             `json:"title,omitempty"`
	Summary     string             `json:"summary,omitempty"`
	Digest      string             `json:"digest,omitempty"`
	State       AssetEvidenceState `json:"state"`
	StateDetail string             `json:"state_detail,omitempty"`
	ResolvedAt  *time.Time         `json:"resolved_at,omitempty"`
	AddedBy     string             `json:"added_by,omitempty"`
	AddedAt     time.Time          `json:"added_at,omitempty"`
}

// AssetGovernanceRecord 资产版本的治理元数据（持久化到 asset_governance）。
type AssetGovernanceRecord struct {
	TenantID     string                `json:"tenant_id"`
	AssetID      string                `json:"asset_id"`
	Version      string                `json:"version"`
	Scope        SkillScope            `json:"scope"`
	Lifecycle    SkillLifecycleStatus  `json:"lifecycle"`
	Trust        AssetTrust            `json:"trust"`
	Evidence     []AssetEvidenceRecord `json:"evidence"`
	CreatedBy    string                `json:"created_by,omitempty"`
	CreatedAt    time.Time             `json:"created_at"`
	UpdatedAt    time.Time             `json:"updated_at"`
	ReviewedBy   string                `json:"reviewed_by,omitempty"`
	ReviewedAt   *time.Time            `json:"reviewed_at,omitempty"`
	ActivatedBy  string                `json:"activated_by,omitempty"`
	ActivatedAt  *time.Time            `json:"activated_at,omitempty"`
	DeprecatedBy string                `json:"deprecated_by,omitempty"`
	DeprecatedAt *time.Time            `json:"deprecated_at,omitempty"`
	ArchivedBy   string                `json:"archived_by,omitempty"`
	ArchivedAt   *time.Time            `json:"archived_at,omitempty"`
	Reason       string                `json:"reason,omitempty"`
}

// AssetAuditEntry 持久审计记录（只存最小必要信息，正文永不进 detail）。
type AssetAuditEntry struct {
	AuditID    string    `json:"audit_id"`
	TenantID   string    `json:"tenant_id"`
	AssetID    string    `json:"asset_id"`
	Version    string    `json:"version,omitempty"`
	Actor      string    `json:"actor"`
	Action     string    `json:"action"`
	FromStatus string    `json:"from_status,omitempty"`
	ToStatus   string    `json:"to_status,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	Detail     string    `json:"detail,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// CleanupResult 资产清理结果。
type CleanupResult struct {
	TenantID        string `json:"tenant_id"`
	AssetID         string `json:"asset_id"`
	DeletedVersions int    `json:"deleted_versions"`
	DeletedEvidence int    `json:"deleted_evidence"`
	AuditRetained   bool   `json:"audit_retained"`
}

var (
	ErrGovernanceNotFound          = errors.New("asset governance record not found")
	ErrGovernanceInvalidTransition = errors.New("invalid asset lifecycle transition")
	ErrGovernanceForbidden         = errors.New("asset governance permission denied")
	ErrGovernanceReasonRequired    = errors.New("asset governance reason required")
	ErrGovernanceSelfReview        = errors.New("asset reviewer must differ from author")
	ErrGovernanceEvidenceInvalid   = errors.New("asset evidence invalid")
	ErrGovernanceValidation        = errors.New("asset governance validation failed")
)

// allowedAssetTransitions 合法状态转移表：
// draft→reviewed→active→deprecated→archived；允许 reviewed/deprecated/archived→draft 重审；
// 禁止 draft→active、deprecated→active、archived→active 绕过审核。
var allowedAssetTransitions = map[SkillLifecycleStatus][]SkillLifecycleStatus{
	SkillStatusDraft:      {SkillStatusReviewed, SkillStatusArchived},
	SkillStatusReviewed:   {SkillStatusActive, SkillStatusDraft, SkillStatusArchived},
	SkillStatusActive:     {SkillStatusDeprecated},
	SkillStatusDeprecated: {SkillStatusArchived, SkillStatusDraft},
	SkillStatusArchived:   {SkillStatusDraft},
}

// AssetTransitionAllowed 供文档/测试核对状态机。
func AssetTransitionAllowed(from, to SkillLifecycleStatus) bool {
	for _, n := range allowedAssetTransitions[from] {
		if n == to {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 证据解析
// ---------------------------------------------------------------------------

// EvidenceResolver 证据解析器：返回明确状态，不可伪造来源。
type EvidenceResolver interface {
	Describe() string
	Resolve(ctx context.Context, tenant, viewer string, ev AssetEvidenceRecord, previous AssetEvidenceState) (AssetEvidenceState, string)
}

// BackendEvidenceResolver 默认解析器：memory 类型查存储后端（受租户/visibility 约束）；
// 其他 kind 无外部验证器时诚实标记 unverified，不伪造 valid。
type BackendEvidenceResolver struct {
	backend StorageBackend
}

func (r *BackendEvidenceResolver) Describe() string { return "backend-memory-v1" }

func (r *BackendEvidenceResolver) Resolve(ctx context.Context, tenant, viewer string, ev AssetEvidenceRecord, previous AssetEvidenceState) (AssetEvidenceState, string) {
	kind := strings.ToLower(strings.TrimSpace(ev.Kind))
	if kind != "memory" {
		return EvidenceUnverified, "no verifier configured for kind " + kind
	}
	if r == nil || r.backend == nil {
		return EvidenceUnverified, "backend unavailable"
	}
	if viewer == "" {
		return EvidenceMissing, "viewer required to resolve memory evidence"
	}
	m, err := r.backend.Get(ctx, ev.Ref, viewer, tenant)
	if err != nil || m == nil {
		if previous == EvidenceValid {
			return EvidenceDeleted, "source missing or deleted"
		}
		return EvidenceMissing, "source not found or inaccessible"
	}
	return EvidenceValid, "memory source reachable"
}

// governanceServerTime 可注入时钟（测试用）。
var governanceNow = func() time.Time { return time.Now().UTC() }

// ---------------------------------------------------------------------------
// 服务与表
// ---------------------------------------------------------------------------

// AssetGovernanceService 治理服务（同一 *SkillStore 的 DB 上新表）。
type AssetGovernanceService struct {
	store    *SkillStore
	resolver EvidenceResolver
}

// NewAssetGovernanceService 构建治理服务；resolver 为 nil 时使用默认后端解析器。
func NewAssetGovernanceService(store *SkillStore, backend StorageBackend, resolver EvidenceResolver) *AssetGovernanceService {
	if resolver == nil {
		resolver = &BackendEvidenceResolver{backend: backend}
	}
	return &AssetGovernanceService{store: store, resolver: resolver}
}

// EnsureGovernanceTables 创建治理与审计新表（幂等；不触旧表/旧迁移）。
func (g *AssetGovernanceService) EnsureGovernanceTables(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS asset_governance (
			tenant_id TEXT NOT NULL,
			asset_id TEXT NOT NULL,
			version TEXT NOT NULL,
			data TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (tenant_id, asset_id, version)
		)`,
		`CREATE TABLE IF NOT EXISTS asset_audit (
			audit_id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			asset_id TEXT NOT NULL,
			version TEXT NOT NULL DEFAULT '',
			actor TEXT NOT NULL,
			action TEXT NOT NULL,
			from_status TEXT NOT NULL DEFAULT '',
			to_status TEXT NOT NULL DEFAULT '',
			reason TEXT NOT NULL DEFAULT '',
			detail TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_asset_audit_tenant_created ON asset_audit (tenant_id, created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_asset_audit_asset ON asset_audit (tenant_id, asset_id, created_at)`,
	}
	for _, st := range stmts {
		if _, err := g.store.db.ExecContext(ctx, st); err != nil {
			return fmt.Errorf("ensure asset governance tables: %w", err)
		}
	}
	return nil
}

func newAuditID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "aud-" + hex.EncodeToString(b), nil
}

var (
	auditEmailRe  = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	auditPhoneRe  = regexp.MustCompile(`\b1[3-9][0-9]{9}\b`)
	auditSecretRe = regexp.MustCompile(`(?i)(token|secret|password|passwd|api[_-]?key|密码)\s*[:=]\s*\S+`)
)

// redactGovernanceText 审计最小必要信息：去邮箱/手机号/疑似密钥并限长，不保留大段正文。
func redactGovernanceText(s string, maxRunes int) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = auditSecretRe.ReplaceAllString(s, `$1=[redacted]`)
	s = auditEmailRe.ReplaceAllString(s, "[redacted-email]")
	s = auditPhoneRe.ReplaceAllString(s, "[redacted-phone]")
	r := []rune(strings.TrimSpace(s))
	if maxRunes > 0 && len(r) > maxRunes {
		r = append(r[:maxRunes], []rune("…")...)
	}
	return string(r)
}

func (g *AssetGovernanceService) insertAuditTx(ctx context.Context, tx *sql.Tx, e AssetAuditEntry) error {
	if e.CreatedAt.IsZero() {
		e.CreatedAt = governanceNow()
	}
	if e.AuditID == "" {
		id, err := newAuditID()
		if err != nil {
			return err
		}
		e.AuditID = id
	}
	e.Reason = redactGovernanceText(e.Reason, 200)
	e.Detail = redactGovernanceText(e.Detail, 300)
	_, err := tx.ExecContext(ctx, g.store.q(`INSERT INTO asset_audit
		(audit_id, tenant_id, asset_id, version, actor, action, from_status, to_status, reason, detail, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		e.AuditID, e.TenantID, e.AssetID, e.Version, e.Actor, e.Action,
		e.FromStatus, e.ToStatus, e.Reason, e.Detail, e.CreatedAt.Format(time.RFC3339Nano))
	return err
}

func (g *AssetGovernanceService) saveRecordTx(ctx context.Context, tx *sql.Tx, rec *AssetGovernanceRecord) error {
	if rec == nil {
		return ErrGovernanceValidation
	}
	rec.UpdatedAt = governanceNow()
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	query := `INSERT INTO asset_governance (tenant_id, asset_id, version, data, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(tenant_id, asset_id, version) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at`
	_, err = tx.ExecContext(ctx, g.store.q(query), rec.TenantID, rec.AssetID, rec.Version, string(raw), rec.UpdatedAt.Format(time.RFC3339Nano))
	return err
}

func (g *AssetGovernanceService) loadRecord(ctx context.Context, tenant, assetID, version string) (*AssetGovernanceRecord, error) {
	var raw string
	err := g.store.db.QueryRowContext(ctx, g.store.q(`SELECT data FROM asset_governance WHERE tenant_id = ? AND asset_id = ? AND version = ?`),
		tenant, assetID, version).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrGovernanceNotFound
	}
	if err != nil {
		return nil, err
	}
	var rec AssetGovernanceRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func evidenceRecordsFromAsset(a *SkillAsset, actor string, now time.Time) []AssetEvidenceRecord {
	out := make([]AssetEvidenceRecord, 0, len(a.EvidenceRefs))
	for i, ev := range a.EvidenceRefs {
		id := ev.EvidenceID
		if id == "" {
			id = fmt.Sprintf("ev-%d", i+1)
		}
		out = append(out, AssetEvidenceRecord{
			EvidenceID: id,
			Kind:       strings.ToLower(strings.TrimSpace(ev.Kind)),
			Ref:        ev.Ref,
			Title:      ev.Title,
			Summary:    ev.Summary,
			Digest:     ev.Digest,
			State:      EvidenceUnverified,
			AddedBy:    actor,
			AddedAt:    now,
		})
	}
	return out
}

// resolveEvidenceRecords 解析证据状态；viewer 使用资产 owner（按 source 权限读取，不跨租户）。
func (g *AssetGovernanceService) resolveEvidenceRecords(ctx context.Context, asset *SkillAsset, records []AssetEvidenceRecord, actor string) []AssetEvidenceRecord {
	now := governanceNow()
	viewer := asset.Scope.Owner
	if viewer == "" {
		viewer = actor
	}
	if len(records) == 0 {
		records = evidenceRecordsFromAsset(asset, actor, now)
	}
	out := make([]AssetEvidenceRecord, 0, len(records))
	for _, ev := range records {
		if ev.AddedAt.IsZero() {
			ev.AddedAt = now
		}
		if ev.AddedBy == "" {
			ev.AddedBy = actor
		}
		prev := ev.State
		state, detail := g.resolver.Resolve(ctx, asset.Scope.TenantID, viewer, ev, prev)
		ev.State = state
		ev.StateDetail = detail
		t := now
		ev.ResolvedAt = &t
		out = append(out, ev)
	}
	return out
}

func hasValidEvidence(records []AssetEvidenceRecord) bool {
	for _, ev := range records {
		if ev.State == EvidenceValid {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 创建草稿 / 新版本
// ---------------------------------------------------------------------------

// CreateGovernedDraft 创建治理资产草稿（强制初始 draft，禁止创建即 active）。
func (g *AssetGovernanceService) CreateGovernedDraft(ctx context.Context, p SkillPrincipal, a *SkillAsset) (*AssetGovernanceRecord, error) {
	if a == nil {
		return nil, ErrGovernanceValidation
	}
	if strings.TrimSpace(p.TenantID) == "" {
		return nil, ErrGovernanceForbidden
	}
	if a.Scope.TenantID != "" && a.Scope.TenantID != p.TenantID {
		return nil, ErrGovernanceForbidden
	}
	a.Scope.TenantID = p.TenantID
	if p.Authenticated {
		if a.Scope.Owner != "" && !skillPrincipalHasID(p, a.Scope.Owner) {
			return nil, ErrGovernanceForbidden
		}
		if a.Scope.Permission.Owner != "" && !skillPrincipalHasID(p, a.Scope.Permission.Owner) {
			return nil, ErrGovernanceForbidden
		}
		if a.Scope.Owner == "" {
			a.Scope.Owner = p.ActorID()
		}
	}
	if a.LifecycleStatus != "" && a.LifecycleStatus != SkillStatusDraft {
		return nil, fmt.Errorf("%w: governed create must start in draft", ErrGovernanceInvalidTransition)
	}
	a.LifecycleStatus = SkillStatusDraft
	a.CreatedBy = p.ActorID()
	if a.AssetID == "" {
		id, err := newSkillAssetID()
		if err != nil {
			return nil, err
		}
		a.AssetID = id
	}
	saved, err := g.store.CreateVersion(ctx, a)
	if err != nil {
		return nil, err
	}
	now := governanceNow()
	rec := &AssetGovernanceRecord{
		TenantID:  saved.Scope.TenantID,
		AssetID:   saved.AssetID,
		Version:   saved.Version,
		Scope:     saved.Scope,
		Lifecycle: SkillStatusDraft,
		Trust:     AssetTrust{Level: TrustProvisional},
		CreatedBy: saved.CreatedBy,
		CreatedAt: now,
		UpdatedAt: now,
	}
	rec.Evidence = g.resolveEvidenceRecords(ctx, saved, nil, p.skillActorForAudit())
	g.store.mu.Lock()
	defer g.store.mu.Unlock()
	tx, err := g.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := g.saveRecordTx(ctx, tx, rec); err != nil {
		return nil, err
	}
	if err := g.insertAuditTx(ctx, tx, AssetAuditEntry{
		TenantID: saved.Scope.TenantID, AssetID: saved.AssetID, Version: saved.Version,
		Actor: p.skillActorForAudit(), Action: "register", ToStatus: string(SkillStatusDraft),
		Detail: fmt.Sprintf("evidence_valid=%d;evidence_total=%d", countEvidenceState(rec.Evidence, EvidenceValid), len(rec.Evidence)),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	RecordGovernanceEvent("assets_registered_total")
	return rec, nil
}

func countEvidenceState(list []AssetEvidenceRecord, state AssetEvidenceState) int {
	n := 0
	for _, ev := range list {
		if ev.State == state {
			n++
		}
	}
	return n
}

// PublishGovernedDraft 追加治理草稿版本（不切 active；需 writer 权限）。
func (g *AssetGovernanceService) PublishGovernedDraft(ctx context.Context, p SkillPrincipal, assetID string, a *SkillAsset) (*AssetGovernanceRecord, error) {
	if a == nil || strings.TrimSpace(p.TenantID) == "" {
		return nil, ErrGovernanceForbidden
	}
	if a.Scope.TenantID != "" && a.Scope.TenantID != p.TenantID {
		return nil, ErrGovernanceForbidden
	}
	a.AssetID = assetID
	a.Scope.TenantID = p.TenantID
	if a.LifecycleStatus != "" && a.LifecycleStatus != SkillStatusDraft {
		return nil, fmt.Errorf("%w: governed version must start in draft", ErrGovernanceInvalidTransition)
	}
	a.LifecycleStatus = SkillStatusDraft
	prev, err := g.store.GetCurrent(ctx, p.TenantID, assetID)
	if err != nil {
		return nil, err
	}
	if !SkillCanWrite(prev, p) {
		return nil, ErrGovernanceForbidden
	}
	if a.Scope.Owner == "" {
		a.Scope.Owner = prev.Scope.Owner
	}
	if a.Scope.Owner != prev.Scope.Owner {
		return nil, ErrGovernanceForbidden
	}
	if a.Scope.Permission.Owner == "" {
		a.Scope.Permission.Owner = prev.Scope.Permission.Owner
	}
	if a.CreatedBy == "" {
		a.CreatedBy = p.ActorID()
	}
	saved, err := g.store.PublishVersion(ctx, a)
	if err != nil {
		return nil, err
	}
	now := governanceNow()
	rec := &AssetGovernanceRecord{
		TenantID: saved.Scope.TenantID, AssetID: saved.AssetID, Version: saved.Version,
		Scope: saved.Scope, Lifecycle: SkillStatusDraft,
		Trust:     AssetTrust{Level: TrustProvisional},
		CreatedBy: saved.CreatedBy, CreatedAt: now, UpdatedAt: now,
	}
	rec.Evidence = g.resolveEvidenceRecords(ctx, saved, nil, p.skillActorForAudit())
	g.store.mu.Lock()
	defer g.store.mu.Unlock()
	tx, err := g.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := g.saveRecordTx(ctx, tx, rec); err != nil {
		return nil, err
	}
	if err := g.insertAuditTx(ctx, tx, AssetAuditEntry{
		TenantID: rec.TenantID, AssetID: rec.AssetID, Version: rec.Version,
		Actor: p.skillActorForAudit(), Action: "register_version", ToStatus: string(SkillStatusDraft),
		Detail: fmt.Sprintf("evidence_valid=%d;evidence_total=%d", countEvidenceState(rec.Evidence, EvidenceValid), len(rec.Evidence)),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	RecordGovernanceEvent("assets_registered_total")
	return rec, nil
}

// ---------------------------------------------------------------------------
// 状态机转换
// ---------------------------------------------------------------------------

func (g *AssetGovernanceService) GetGovernance(ctx context.Context, p SkillPrincipal, tenant, assetID, version string) (*AssetGovernanceRecord, error) {
	if p.TenantID == "" || (tenant != "" && tenant != p.TenantID) {
		return nil, ErrGovernanceForbidden
	}
	a, err := g.store.GetVersion(ctx, p.TenantID, assetID, version)
	if err != nil {
		if errors.Is(err, ErrSkillNotFound) {
			return nil, ErrGovernanceNotFound
		}
		return nil, err
	}
	if !SkillCanRead(a, p) {
		return nil, ErrGovernanceForbidden
	}
	return g.loadRecord(ctx, p.TenantID, assetID, version)
}

// Transition 执行合法状态转移并写持久审计。
func (g *AssetGovernanceService) Transition(ctx context.Context, p SkillPrincipal, tenant, assetID, version string, to SkillLifecycleStatus, reason string) (*AssetGovernanceRecord, error) {
	if strings.TrimSpace(p.TenantID) == "" || (tenant != "" && tenant != p.TenantID) {
		return nil, ErrGovernanceForbidden
	}
	if !validSkillStatus(to) {
		return nil, fmt.Errorf("%w: unknown target status %q", ErrGovernanceInvalidTransition, to)
	}
	if strings.TrimSpace(reason) == "" {
		return nil, ErrGovernanceReasonRequired
	}
	asset, err := g.store.GetVersion(ctx, p.TenantID, assetID, version)
	if err != nil {
		if errors.Is(err, ErrSkillNotFound) {
			return nil, ErrGovernanceNotFound
		}
		return nil, err
	}
	if asset.Scope.TenantID != p.TenantID {
		return nil, ErrGovernanceForbidden
	}
	// 治理角色（reviewer/admin/governance）可对私有资产做审核，但普通读者仍受可见性限制。
	if !SkillCanRead(asset, p) && !SkillCanGovern(asset, p) {
		return nil, ErrGovernanceForbidden
	}
	rec, err := g.loadRecord(ctx, p.TenantID, assetID, version)
	if err != nil {
		return nil, err
	}
	from := asset.LifecycleStatus
	if !AssetTransitionAllowed(from, to) {
		return nil, fmt.Errorf("%w: %s -> %s not allowed", ErrGovernanceInvalidTransition, from, to)
	}
	approval := to == SkillStatusReviewed || to == SkillStatusActive
	if approval {
		if !p.hasAnyRole("admin", "reviewer", "governance") {
			return nil, fmt.Errorf("%w: review/activate requires reviewer/admin/governance role", ErrGovernanceForbidden)
		}
		if asset.CreatedBy != "" && p.ActorID() == asset.CreatedBy {
			return nil, ErrGovernanceSelfReview
		}
	} else {
		if !SkillCanWrite(asset, p) && !p.hasAnyRole("admin", "reviewer", "governance") {
			return nil, ErrGovernanceForbidden
		}
	}
	// 审核/激活必须刷新证据并至少有一条 valid；缺证据/已删来源不得进入 active。
	if approval {
		rec.Evidence = g.resolveEvidenceRecords(ctx, asset, rec.Evidence, p.skillActorForAudit())
		if !hasValidEvidence(rec.Evidence) {
			return nil, fmt.Errorf("%w: need at least one valid evidence ref", ErrGovernanceEvidenceInvalid)
		}
	} else if len(rec.Evidence) > 0 {
		// 其他状态转移只刷新已存在证据，不降低门槛（仍保留真实状态）。
		rec.Evidence = g.resolveEvidenceRecords(ctx, asset, rec.Evidence, p.skillActorForAudit())
	}
	now := governanceNow()
	rec.Lifecycle = to
	rec.Reason = redactGovernanceText(reason, 200)
	rec.UpdatedAt = now
	switch to {
	case SkillStatusReviewed:
		rec.ReviewedBy = p.ActorID()
		rec.ReviewedAt = &now
	case SkillStatusActive:
		rec.ActivatedBy = p.ActorID()
		rec.ActivatedAt = &now
	case SkillStatusDeprecated:
		rec.DeprecatedBy = p.ActorID()
		rec.DeprecatedAt = &now
	case SkillStatusArchived:
		rec.ArchivedBy = p.ActorID()
		rec.ArchivedAt = &now
	}

	g.store.mu.Lock()
	defer g.store.mu.Unlock()
	// 锁内复核当前状态，避免并发非法跳过。
	cur, err := g.store.getVersionLocked(ctx, p.TenantID, assetID, version)
	if err != nil {
		return nil, err
	}
	if cur.LifecycleStatus != from || !AssetTransitionAllowed(cur.LifecycleStatus, to) {
		return nil, fmt.Errorf("%w: state changed concurrently (%s -> %s)", ErrGovernanceInvalidTransition, cur.LifecycleStatus, to)
	}
	tx, err := g.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	ts := now.Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, g.store.q(`UPDATE skill_asset_states SET status = ?, reason = ?, updated_by = ?, updated_at = ? WHERE tenant_id = ? AND asset_id = ? AND version = ?`),
		string(to), rec.Reason, p.skillActorForAudit(), ts, p.TenantID, assetID, version); err != nil {
		return nil, err
	}
	if to == SkillStatusActive {
		// 同资产其他 active 版本降为 deprecated（保留版本正文与审计）。
		rows, err := tx.QueryContext(ctx, g.store.q(`SELECT version FROM skill_asset_states WHERE tenant_id = ? AND asset_id = ? AND status = ? AND version <> ?`),
			p.TenantID, assetID, string(SkillStatusActive), version)
		if err != nil {
			return nil, err
		}
		var oldVersions []string
		for rows.Next() {
			var v string
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				return nil, err
			}
			oldVersions = append(oldVersions, v)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		for _, old := range oldVersions {
			supersedeReason := "superseded by " + version
			if _, err := tx.ExecContext(ctx, g.store.q(`UPDATE skill_asset_states SET status = ?, reason = ?, updated_by = ?, updated_at = ? WHERE tenant_id = ? AND asset_id = ? AND version = ?`),
				string(SkillStatusDeprecated), supersedeReason, p.skillActorForAudit(), ts, p.TenantID, assetID, old); err != nil {
				return nil, err
			}
			if err := g.insertAuditTx(ctx, tx, AssetAuditEntry{
				TenantID: p.TenantID, AssetID: assetID, Version: old,
				Actor: p.skillActorForAudit(), Action: "superseded",
				FromStatus: string(SkillStatusActive), ToStatus: string(SkillStatusDeprecated),
				Reason: supersedeReason, Detail: "superseded_by=" + version,
			}); err != nil {
				return nil, err
			}
		}
		if _, err := tx.ExecContext(ctx, g.store.q(`UPDATE skill_asset_heads SET current_version = ?, updated_at = ? WHERE tenant_id = ? AND asset_id = ?`),
			version, ts, p.TenantID, assetID); err != nil {
			return nil, err
		}
	} else {
		if _, err := tx.ExecContext(ctx, g.store.q(`UPDATE skill_asset_heads SET updated_at = ? WHERE tenant_id = ? AND asset_id = ?`),
			ts, p.TenantID, assetID); err != nil {
			return nil, err
		}
	}
	if err := g.saveRecordTx(ctx, tx, rec); err != nil {
		return nil, err
	}
	if err := g.insertAuditTx(ctx, tx, AssetAuditEntry{
		TenantID: p.TenantID, AssetID: assetID, Version: version,
		Actor: p.skillActorForAudit(), Action: "transition",
		FromStatus: string(from), ToStatus: string(to), Reason: rec.Reason,
		Detail: fmt.Sprintf("evidence_valid=%d;evidence_total=%d", countEvidenceState(rec.Evidence, EvidenceValid), len(rec.Evidence)),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	RecordGovernanceEvent("transitions_total")
	RecordGovernanceEvent("transition_to_" + string(to))
	return rec, nil
}

// ---------------------------------------------------------------------------
// 可信度、证据刷新、审计、清理
// ---------------------------------------------------------------------------

// UpdateTrust 更新可信度（治理/admin 角色；不改权限、不自动激活）。
func (g *AssetGovernanceService) UpdateTrust(ctx context.Context, p SkillPrincipal, tenant, assetID, version string, trust AssetTrust, reason string) (*AssetGovernanceRecord, error) {
	if p.TenantID == "" || tenant != p.TenantID || !p.hasAnyRole("admin", "governance", "reviewer") {
		return nil, ErrGovernanceForbidden
	}
	if strings.TrimSpace(reason) == "" {
		return nil, ErrGovernanceReasonRequired
	}
	switch trust.Level {
	case TrustUntrusted, TrustProvisional, TrustTrusted:
	default:
		return nil, fmt.Errorf("%w: invalid trust level %q", ErrGovernanceValidation, trust.Level)
	}
	if trust.Score < 0 || trust.Score > 1 {
		return nil, fmt.Errorf("%w: trust score must be within [0,1]", ErrGovernanceValidation)
	}
	if _, err := g.store.GetVersion(ctx, p.TenantID, assetID, version); err != nil {
		if errors.Is(err, ErrSkillNotFound) {
			return nil, ErrGovernanceNotFound
		}
		return nil, err
	}
	g.store.mu.Lock()
	defer g.store.mu.Unlock()
	rec, err := g.loadRecord(ctx, p.TenantID, assetID, version)
	if err != nil {
		return nil, err
	}
	now := governanceNow()
	trust.VerifiedBy = p.ActorID()
	if trust.Level == TrustTrusted {
		trust.LastVerifiedAt = &now
	}
	rec.Trust = trust
	rec.Reason = redactGovernanceText(reason, 200)
	tx, err := g.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := g.saveRecordTx(ctx, tx, rec); err != nil {
		return nil, err
	}
	if err := g.insertAuditTx(ctx, tx, AssetAuditEntry{
		TenantID: p.TenantID, AssetID: assetID, Version: version,
		Actor: p.skillActorForAudit(), Action: "trust_update", Reason: reason,
		Detail: fmt.Sprintf("level=%s;score=%.2f", trust.Level, trust.Score),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	RecordGovernanceEvent("trust_updates_total")
	return rec, nil
}

// RefreshEvidence 刷新某版本证据状态并写审计（不删/不伪造证据）。
func (g *AssetGovernanceService) RefreshEvidence(ctx context.Context, p SkillPrincipal, tenant, assetID, version, reason string) (*AssetGovernanceRecord, error) {
	if p.TenantID == "" || (tenant != "" && tenant != p.TenantID) {
		return nil, ErrGovernanceForbidden
	}
	asset, err := g.store.GetVersion(ctx, p.TenantID, assetID, version)
	if err != nil {
		if errors.Is(err, ErrSkillNotFound) {
			return nil, ErrGovernanceNotFound
		}
		return nil, err
	}
	if !SkillCanWrite(asset, p) && !p.hasAnyRole("admin", "reviewer", "governance", "auditor") {
		return nil, ErrGovernanceForbidden
	}
	g.store.mu.Lock()
	defer g.store.mu.Unlock()
	rec, err := g.loadRecord(ctx, p.TenantID, assetID, version)
	if err != nil {
		return nil, err
	}
	rec.Evidence = g.resolveEvidenceRecords(ctx, asset, rec.Evidence, p.skillActorForAudit())
	if strings.TrimSpace(reason) == "" {
		reason = "evidence refresh"
	}
	tx, err := g.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := g.saveRecordTx(ctx, tx, rec); err != nil {
		return nil, err
	}
	if err := g.insertAuditTx(ctx, tx, AssetAuditEntry{
		TenantID: p.TenantID, AssetID: assetID, Version: version,
		Actor: p.skillActorForAudit(), Action: "refresh_evidence", Reason: reason,
		Detail: fmt.Sprintf("valid=%d;missing=%d;stale=%d;deleted=%d;unverified=%d",
			countEvidenceState(rec.Evidence, EvidenceValid), countEvidenceState(rec.Evidence, EvidenceMissing),
			countEvidenceState(rec.Evidence, EvidenceStale), countEvidenceState(rec.Evidence, EvidenceDeleted),
			countEvidenceState(rec.Evidence, EvidenceUnverified)),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	RecordGovernanceEvent("evidence_refresh_total")
	return rec, nil
}

// ListAudit 持久审计查询（租户过滤 + 角色/owner 权限）。
func (g *AssetGovernanceService) ListAudit(ctx context.Context, p SkillPrincipal, tenant, assetID string, limit int) ([]AssetAuditEntry, error) {
	if p.TenantID == "" || (tenant != "" && tenant != p.TenantID) {
		return nil, ErrGovernanceForbidden
	}
	if strings.TrimSpace(p.TenantID) == "" {
		return nil, ErrGovernanceForbidden
	}
	allowed := p.hasAnyRole("admin", "auditor", "reviewer", "governance")
	if !allowed && assetID != "" {
		if a, err := g.store.GetCurrent(ctx, p.TenantID, assetID); err == nil && SkillCanWrite(a, p) {
			allowed = true
		}
	}
	if !allowed {
		return nil, fmt.Errorf("%w: audit query requires auditor/governance role or asset owner", ErrGovernanceForbidden)
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	var (
		rows *sql.Rows
		err  error
	)
	if assetID != "" {
		rows, err = g.store.db.QueryContext(ctx, g.store.q(`SELECT audit_id, tenant_id, asset_id, version, actor, action, from_status, to_status, reason, detail, created_at
			FROM asset_audit WHERE tenant_id = ? AND asset_id = ? ORDER BY created_at DESC, audit_id DESC LIMIT ?`),
			p.TenantID, assetID, limit)
	} else {
		rows, err = g.store.db.QueryContext(ctx, g.store.q(`SELECT audit_id, tenant_id, asset_id, version, actor, action, from_status, to_status, reason, detail, created_at
			FROM asset_audit WHERE tenant_id = ? ORDER BY created_at DESC, audit_id DESC LIMIT ?`),
			p.TenantID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AssetAuditEntry, 0)
	for rows.Next() {
		var e AssetAuditEntry
		var created string
		if err := rows.Scan(&e.AuditID, &e.TenantID, &e.AssetID, &e.Version, &e.Actor, &e.Action,
			&e.FromStatus, &e.ToStatus, &e.Reason, &e.Detail, &created); err != nil {
			return nil, err
		}
		e.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		out = append(out, e)
	}
	return out, rows.Err()
}

// CleanupAsset 删除资产版本正文与治理记录，保留脱敏后的审计墓碑（GDPR 边界）。
func (g *AssetGovernanceService) CleanupAsset(ctx context.Context, p SkillPrincipal, tenant, assetID, reason string) (*CleanupResult, error) {
	if p.TenantID == "" || (tenant != "" && tenant != p.TenantID) {
		return nil, ErrGovernanceForbidden
	}
	cur, err := g.store.GetCurrent(ctx, p.TenantID, assetID)
	if err != nil {
		if errors.Is(err, ErrSkillNotFound) {
			return nil, ErrGovernanceNotFound
		}
		return nil, err
	}
	if !SkillCanWrite(cur, p) && !p.hasAnyRole("admin", "governance") {
		return nil, ErrGovernanceForbidden
	}
	if strings.TrimSpace(reason) == "" {
		reason = "gdpr_cleanup"
	}
	g.store.mu.Lock()
	defer g.store.mu.Unlock()
	tx, err := g.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var versions, evidences int
	if err := tx.QueryRowContext(ctx, g.store.q(`SELECT COUNT(*) FROM skill_asset_versions WHERE tenant_id = ? AND asset_id = ?`), p.TenantID, assetID).Scan(&versions); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, g.store.q(`SELECT data FROM asset_governance WHERE tenant_id = ? AND asset_id = ?`), p.TenantID, assetID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return nil, err
		}
		var rec AssetGovernanceRecord
		if json.Unmarshal([]byte(raw), &rec) == nil {
			evidences += len(rec.Evidence)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for _, stmt := range []string{
		`DELETE FROM asset_governance WHERE tenant_id = ? AND asset_id = ?`,
		`DELETE FROM skill_asset_states WHERE tenant_id = ? AND asset_id = ?`,
		`DELETE FROM skill_asset_versions WHERE tenant_id = ? AND asset_id = ?`,
		`DELETE FROM skill_asset_heads WHERE tenant_id = ? AND asset_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, g.store.q(stmt), p.TenantID, assetID); err != nil {
			return nil, err
		}
	}
	detail := fmt.Sprintf("versions=%d;evidences=%d", versions, evidences)
	if err := g.insertAuditTx(ctx, tx, AssetAuditEntry{
		TenantID: p.TenantID, AssetID: assetID,
		Actor: p.skillActorForAudit(), Action: "cleanup", Reason: reason, Detail: detail,
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &CleanupResult{TenantID: p.TenantID, AssetID: assetID, DeletedVersions: versions, DeletedEvidence: evidences, AuditRetained: true}, nil
}
