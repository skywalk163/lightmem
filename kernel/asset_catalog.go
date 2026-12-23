// Skill 资产目录与召回可见性（T-1238 / P2-B2）。
//
// 目录只展示治理记录存在、且通过 active/范围/权限/证据校验的资产版本；
// 普通调用方默认只看到当前 active 且证据有效的资产；历史/非 active 仅具治理/
// 审计角色或资产写权限者可显式查询，且不会被当成当前可用做法。
package kernel

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// AssetCatalogEntry 目录条目（含治理与证据摘要）。
type AssetCatalogEntry struct {
	Asset           *SkillAsset            `json:"asset"`
	Governance      *AssetGovernanceRecord `json:"governance,omitempty"`
	Current         bool                   `json:"current"`
	Evidence        []AssetEvidenceRecord  `json:"evidence"`
	EvidenceSummary string                 `json:"evidence_summary,omitempty"`
	Trust           AssetTrust             `json:"trust"`
}

// AssetCatalogFilter 目录查询过滤。
type AssetCatalogFilter struct {
	ProjectID         string
	Status            SkillLifecycleStatus
	IncludeHistorical bool
}

// EvidenceChainView 证据链视图。
type EvidenceChainView struct {
	TenantID  string                `json:"tenant_id"`
	AssetID   string                `json:"asset_id"`
	Version   string                `json:"version"`
	Lifecycle SkillLifecycleStatus  `json:"lifecycle"`
	Evidence  []AssetEvidenceRecord `json:"evidence"`
	Summary   string                `json:"summary,omitempty"`
	Resolver  string                `json:"resolver"`
}

// GovernedAssetCandidate 经治理过滤的 active 资产候选（供 T-1239 Loadout）。
type GovernedAssetCandidate struct {
	AssetID              string                `json:"asset_id"`
	Version              string                `json:"version"`
	Name                 string                `json:"name"`
	Summary              string                `json:"summary"`
	Status               SkillLifecycleStatus  `json:"status"`
	Score                float64               `json:"score"`
	MatchedOn            []string              `json:"matched_on"`
	Triggers             SkillTrigger          `json:"triggers"`
	Boundary             SkillBoundary         `json:"boundary"`
	Scope                SkillScope            `json:"scope"`
	Trust                AssetTrust            `json:"trust"`
	Evidence             []AssetEvidenceRecord `json:"evidence"`
	EvidenceRefs         []SkillEvidenceRef    `json:"evidence_refs"`
	EvidenceSummary      string                `json:"evidence_summary,omitempty"`
	RequiresConfirmation bool                  `json:"requires_confirmation,omitempty"`
	ExpiresAt            *time.Time            `json:"expires_at,omitempty"`
}

// GovernedRecallResponse 治理目录召回结果。
type GovernedRecallResponse struct {
	TenantID             string                   `json:"tenant_id"`
	Query                string                   `json:"query,omitempty"`
	ProjectID            string                   `json:"project_id,omitempty"`
	Candidates           []GovernedAssetCandidate `json:"candidates"`
	ExcludedByEvidence   int                      `json:"excluded_by_evidence"`
	ExcludedByGovernance int                      `json:"excluded_by_governance"`
	RankingPrimitive     string                   `json:"ranking_primitive"`
}

// CatalogService 治理目录服务。
type CatalogService struct {
	store *SkillStore
	gov   *AssetGovernanceService
}

func NewCatalogService(store *SkillStore, gov *AssetGovernanceService) *CatalogService {
	return &CatalogService{store: store, gov: gov}
}

// ---------------------------------------------------------------------------
// 可观测计数（不改变既有 MetricsCollector / Prometheus 指标语义）
// ---------------------------------------------------------------------------

var (
	governanceMetricsMu sync.Mutex
	governanceCounters  = map[string]int64{}
)

// RecordGovernanceEvent 记录一个治理/召回可观测计数。
func RecordGovernanceEvent(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	governanceMetricsMu.Lock()
	governanceCounters[name]++
	governanceMetricsMu.Unlock()
}

// GovernanceMetricsSnapshot 返回新增计数快照（与旧 /metrics 输出隔离）。
func GovernanceMetricsSnapshot() map[string]int64 {
	governanceMetricsMu.Lock()
	defer governanceMetricsMu.Unlock()
	out := make(map[string]int64, len(governanceCounters))
	for k, v := range governanceCounters {
		out[k] = v
	}
	return out
}

func governanceHistoryAllowed(p SkillPrincipal) bool {
	return p.hasAnyRole("admin", "auditor", "reviewer", "governance")
}

func skillAssetMatchesProject(a *SkillAsset, project string) bool {
	if project == "" {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(a.Scope.ProjectID), strings.TrimSpace(project)) {
		return true
	}
	for _, p := range a.Triggers.Projects {
		if strings.EqualFold(strings.TrimSpace(p), strings.TrimSpace(project)) {
			return true
		}
	}
	return false
}

func evidenceSummary(records []AssetEvidenceRecord) string {
	for _, ev := range records {
		if ev.State != EvidenceValid {
			continue
		}
		if s := strings.TrimSpace(ev.Summary); s != "" {
			r := []rune(s)
			if len(r) > 160 {
				r = r[:160]
			}
			return string(r)
		}
		if s := strings.TrimSpace(ev.Title); s != "" {
			return s
		}
		return ev.Kind + ":" + ev.Ref
	}
	return ""
}

func evidenceRefsFromRecords(records []AssetEvidenceRecord) []SkillEvidenceRef {
	out := make([]SkillEvidenceRef, 0, len(records))
	for _, ev := range records {
		out = append(out, SkillEvidenceRef{
			EvidenceID: ev.EvidenceID, Kind: ev.Kind, Ref: ev.Ref,
			Title: ev.Title, Summary: ev.Summary, Digest: ev.Digest,
		})
	}
	return out
}

func copyEvidence(records []AssetEvidenceRecord) []AssetEvidenceRecord {
	out := make([]AssetEvidenceRecord, len(records))
	copy(out, records)
	return out
}

// ListCatalog 列出治理目录（默认仅当前 active 且有有效证据；历史需治理/审计/owner 权限）。
func (c *CatalogService) ListCatalog(ctx context.Context, p SkillPrincipal, filter AssetCatalogFilter) ([]AssetCatalogEntry, error) {
	if c == nil || c.store == nil || c.gov == nil {
		return nil, ErrSkillStoreUnavailable
	}
	if strings.TrimSpace(p.TenantID) == "" {
		return nil, ErrGovernanceForbidden
	}
	privileged := governanceHistoryAllowed(p)
	if filter.IncludeHistorical && !privileged {
		return nil, ErrGovernanceForbidden
	}
	if filter.Status != "" && !validSkillStatus(filter.Status) {
		return nil, ErrGovernanceValidation
	}
	heads, err := c.store.ListHeads(ctx, p.TenantID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	out := make([]AssetCatalogEntry, 0)
	appendAsset := func(a *SkillAsset, current bool) {
		if a == nil || !SkillCanRead(a, p) || !skillAssetMatchesProject(a, filter.ProjectID) {
			return
		}
		rec, err := c.gov.loadRecord(ctx, p.TenantID, a.AssetID, a.Version)
		if err != nil || rec == nil {
			// 目录只展示治理记录存在的资产；旧 T-1237 直建资产不混入治理目录。
			return
		}
		// 用有效状态与记录状态对齐（以 store 状态为准，防止绕过状态机）。
		rec.Lifecycle = a.LifecycleStatus
		ev := copyEvidence(rec.Evidence)
		if filter.IncludeHistorical {
			if filter.Status != "" && a.LifecycleStatus != filter.Status {
				return
			}
			out = append(out, AssetCatalogEntry{
				Asset: a, Governance: rec, Current: current, Evidence: ev,
				EvidenceSummary: evidenceSummary(ev), Trust: rec.Trust,
			})
			return
		}
		// 普通目录：仅当前 active、未过期、至少一条有效证据，且状态过滤只能为空或 active。
		if filter.Status != "" && filter.Status != SkillStatusActive {
			return
		}
		if a.LifecycleStatus != SkillStatusActive {
			return
		}
		if a.ExpiresAt != nil && !now.Before(*a.ExpiresAt) {
			return
		}
		if !hasValidEvidence(ev) {
			return
		}
		out = append(out, AssetCatalogEntry{
			Asset: a, Governance: rec, Current: current, Evidence: ev,
			EvidenceSummary: evidenceSummary(ev), Trust: rec.Trust,
		})
	}
	for _, h := range heads {
		if filter.IncludeHistorical {
			versions, err := c.store.ListVersions(ctx, p.TenantID, h.AssetID)
			if err != nil {
				continue
			}
			curRef := h.CurrentVersion // 仅有草稿时为空 = 无 current，不把草稿误标为当前可用
			for _, a := range versions {
				appendAsset(a, curRef != "" && a.Version == curRef)
			}
			continue
		}
		a, err := c.store.GetCurrent(ctx, p.TenantID, h.AssetID)
		if err != nil {
			continue
		}
		appendAsset(a, true)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Asset.AssetID != out[j].Asset.AssetID {
			return out[i].Asset.AssetID < out[j].Asset.AssetID
		}
		iv, _ := ParseSkillVersion(out[i].Asset.Version)
		jv, _ := ParseSkillVersion(out[j].Asset.Version)
		if iv != jv {
			for k := 0; k < 3; k++ {
				if iv[k] != jv[k] {
					return iv[k] < jv[k]
				}
			}
		}
		return out[i].Asset.Version < out[j].Asset.Version
	})
	return out, nil
}

// GetEvidenceChain 返回某版本证据链（受读权限约束）。
func (c *CatalogService) GetEvidenceChain(ctx context.Context, p SkillPrincipal, tenant, assetID, version string) (*EvidenceChainView, error) {
	if c == nil || c.store == nil || c.gov == nil {
		return nil, ErrSkillStoreUnavailable
	}
	if strings.TrimSpace(p.TenantID) == "" || (tenant != "" && tenant != p.TenantID) {
		return nil, ErrGovernanceForbidden
	}
	a, err := c.store.GetVersion(ctx, p.TenantID, assetID, version)
	if err != nil {
		if errors.Is(err, ErrSkillNotFound) {
			return nil, ErrGovernanceNotFound
		}
		return nil, err
	}
	if !SkillCanRead(a, p) {
		return nil, ErrGovernanceForbidden
	}
	// 非 active 版本属于显式历史读取，需要治理/审计角色或资产写权限。
	if a.LifecycleStatus != SkillStatusActive && !governanceHistoryAllowed(p) && !SkillCanWrite(a, p) {
		return nil, fmt.Errorf("%w: historical evidence requires governance/auditor role or write permission", ErrGovernanceForbidden)
	}
	rec, err := c.gov.loadRecord(ctx, p.TenantID, assetID, version)
	if err != nil {
		return nil, err
	}
	ev := copyEvidence(rec.Evidence)
	return &EvidenceChainView{
		TenantID: p.TenantID, AssetID: assetID, Version: version,
		Lifecycle: a.LifecycleStatus, Evidence: ev,
		Summary: evidenceSummary(ev), Resolver: c.gov.resolver.Describe(),
	}, nil
}

// RecallGovernedActive 返回当前 active、有权限、触发匹配且证据有效的资产候选（供 Loadout）。
func (c *CatalogService) RecallGovernedActive(ctx context.Context, p SkillPrincipal, req SkillRecallRequest) (*GovernedRecallResponse, error) {
	if c == nil || c.store == nil || c.gov == nil {
		return nil, ErrSkillStoreUnavailable
	}
	if strings.TrimSpace(p.TenantID) == "" {
		return nil, ErrGovernanceForbidden
	}
	if req.TenantID != "" && req.TenantID != p.TenantID {
		return nil, ErrGovernanceForbidden
	}
	topK := req.TopK
	if topK < 0 {
		return nil, skillInvalid("top_k", "must be >= 0")
	}
	if topK == 0 {
		topK = 10
	}
	// 先取全量候选再按证据过滤，保证 valid 资产不会被前面无效项挤出 topK。
	storeReq := req
	storeReq.TenantID = p.TenantID
	storeReq.TopK = 100000
	resp, err := c.store.Recall(ctx, p, storeReq)
	if err != nil {
		return nil, err
	}
	out := &GovernedRecallResponse{
		TenantID: p.TenantID, Query: req.Query, ProjectID: req.ProjectID,
		Candidates: []GovernedAssetCandidate{}, RankingPrimitive: resp.RankingPrimitive,
	}
	for _, cand := range resp.Candidates {
		a, err := c.store.GetVersion(ctx, p.TenantID, cand.AssetID, cand.Version)
		if err != nil {
			out.ExcludedByGovernance++
			continue
		}
		rec, err := c.gov.loadRecord(ctx, p.TenantID, cand.AssetID, cand.Version)
		if err != nil || rec == nil {
			out.ExcludedByGovernance++
			continue
		}
		ev := copyEvidence(rec.Evidence)
		if !hasValidEvidence(ev) {
			out.ExcludedByEvidence++
			RecordGovernanceEvent("recall_excluded_evidence_total")
			continue
		}
		out.Candidates = append(out.Candidates, GovernedAssetCandidate{
			AssetID: a.AssetID, Version: a.Version, Name: a.Name, Summary: a.Summary,
			Status: a.LifecycleStatus, Score: cand.Score, MatchedOn: cand.MatchedOn,
			Triggers: a.Triggers, Boundary: a.Boundary, Scope: a.Scope,
			Trust: rec.Trust, Evidence: ev, EvidenceRefs: evidenceRefsFromRecords(ev),
			EvidenceSummary:      evidenceSummary(ev),
			RequiresConfirmation: a.Boundary.RequireConfirmation, ExpiresAt: a.ExpiresAt,
		})
		if len(out.Candidates) >= topK {
			break
		}
	}
	RecordGovernanceEvent("recall_returned_total")
	return out, nil
}
