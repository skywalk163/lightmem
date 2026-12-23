// Skill 资产治理 HTTP 路由（T-1238 / P2-B2）。
//
// 启用方式：显式调用 EnableAssetGovernanceRoutes(srv)（T-1239 在 main.go 按开关接线）。
// 未启用时 routeHooks 不变、旧端点零回归；路由挂在 /assets*，不与 T-1237 的 /skills* 冲突。
package kernel

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

type governanceHTTPRuntime struct {
	store   *SkillStore
	gov     *AssetGovernanceService
	catalog *CatalogService
	err     error
}

var governanceRuntime atomic.Pointer[governanceHTTPRuntime]

// EnableAssetGovernanceRoutes 启用 /assets* 治理端点并绑定 APIServer 的存储后端。
func EnableAssetGovernanceRoutes(s *APIServer) {
	if s == nil {
		return
	}
	rt := &governanceHTTPRuntime{}
	if s.backend == nil {
		rt.err = ErrSkillStoreUnavailable
	} else {
		rt.store, rt.err = NewSkillStore(s.backend)
		if rt.err == nil {
			rt.gov = NewAssetGovernanceService(rt.store, s.backend, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			rt.err = rt.gov.EnsureGovernanceTables(ctx)
			cancel()
			if rt.err == nil {
				rt.catalog = NewCatalogService(rt.store, rt.gov)
			}
		}
	}
	governanceRuntime.Store(rt)
	RegisterRoutes(RegisterAssetGovernanceRoutes)
}

// RegisterAssetGovernanceRoutes 注册治理路由（供 routeHooks 调用；自身不碰全局 routeHooks）。
func RegisterAssetGovernanceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /assets", handleAssetGovernedCreate)
	mux.HandleFunc("GET /assets", handleAssetCatalogList)
	mux.HandleFunc("GET /assets/metrics", handleAssetGovernanceMetrics)
	mux.HandleFunc("POST /assets/recall", handleAssetGovernedRecall)
	mux.HandleFunc("GET /assets/{asset_id}", handleAssetGovernanceGet)
	mux.HandleFunc("POST /assets/{asset_id}/versions", handleAssetGovernedPublish)
	mux.HandleFunc("GET /assets/{asset_id}/evidence", handleAssetEvidenceGet)
	mux.HandleFunc("POST /assets/{asset_id}/evidence/refresh", handleAssetEvidenceRefresh)
	mux.HandleFunc("POST /assets/{asset_id}/versions/{version}/transition", handleAssetTransition)
	mux.HandleFunc("POST /assets/{asset_id}/versions/{version}/trust", handleAssetTrustUpdate)
	mux.HandleFunc("GET /assets/{asset_id}/audit", handleAssetAuditList)
	mux.HandleFunc("POST /assets/{asset_id}/cleanup", handleAssetCleanup)
}

func governanceRuntimeLoad(w http.ResponseWriter) *governanceHTTPRuntime {
	rt := governanceRuntime.Load()
	if rt == nil || rt.err != nil || rt.store == nil || rt.gov == nil || rt.catalog == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "asset governance routes not enabled", "code": "asset_governance_unavailable"})
		return nil
	}
	return rt
}

func governanceWriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrGovernanceForbidden):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error(), "code": "governance_forbidden"})
	case errors.Is(err, ErrGovernanceSelfReview):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error(), "code": "self_review_forbidden"})
	case errors.Is(err, ErrGovernanceNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error(), "code": "governance_not_found"})
	case errors.Is(err, ErrGovernanceInvalidTransition):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "invalid_transition"})
	case errors.Is(err, ErrGovernanceEvidenceInvalid):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "evidence_invalid"})
	case errors.Is(err, ErrGovernanceReasonRequired):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error(), "code": "reason_required"})
	case errors.Is(err, ErrGovernanceValidation):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error(), "code": "governance_validation_failed"})
	default:
		skillWriteError(w, err)
	}
}

func governanceActorFromBody(r *http.Request, bodyActor string) string {
	if bodyActor != "" {
		return bodyActor
	}
	return r.URL.Query().Get("viewer")
}

func governanceTenantFrom(r *http.Request, bodyTenant string) string {
	if strings.TrimSpace(bodyTenant) != "" {
		return bodyTenant
	}
	return r.URL.Query().Get("tenant_id")
}

func handleAssetGovernedCreate(w http.ResponseWriter, r *http.Request) {
	rt := governanceRuntimeLoad(w)
	if rt == nil {
		return
	}
	var a SkillAsset
	if err := skillDecodeJSON(r, &a); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json: " + err.Error(), "code": "bad_request"})
		return
	}
	requestedActor := a.Scope.Owner
	if requestedActor == "" {
		requestedActor = a.Scope.Permission.Owner
	}
	requestedActor = governanceActorFromBody(r, requestedActor)
	p, err := skillPrincipalFromRequest(r, governanceTenantFrom(r, a.Scope.TenantID), requestedActor)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	ctx, cancel := contextWithSkillTimeout(r, 10*time.Second)
	defer cancel()
	rec, err := rt.gov.CreateGovernedDraft(ctx, p, &a)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, rec)
}

func handleAssetGovernedPublish(w http.ResponseWriter, r *http.Request) {
	rt := governanceRuntimeLoad(w)
	if rt == nil {
		return
	}
	var a SkillAsset
	if err := skillDecodeJSON(r, &a); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json: " + err.Error(), "code": "bad_request"})
		return
	}
	assetID := r.PathValue("asset_id")
	if a.AssetID != "" && a.AssetID != assetID {
		governanceWriteError(w, skillInvalid("asset_id", "body asset_id must match path"))
		return
	}
	requestedActor := a.Scope.Owner
	if requestedActor == "" {
		requestedActor = a.Scope.Permission.Owner
	}
	p, err := skillPrincipalFromRequest(r, governanceTenantFrom(r, a.Scope.TenantID), governanceActorFromBody(r, requestedActor))
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	ctx, cancel := contextWithSkillTimeout(r, 10*time.Second)
	defer cancel()
	rec, err := rt.gov.PublishGovernedDraft(ctx, p, assetID, &a)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, rec)
}

func handleAssetCatalogList(w http.ResponseWriter, r *http.Request) {
	rt := governanceRuntimeLoad(w)
	if rt == nil {
		return
	}
	q := r.URL.Query()
	p, err := skillPrincipalFromRequest(r, q.Get("tenant_id"), q.Get("viewer"))
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	filter := AssetCatalogFilter{
		ProjectID:         strings.TrimSpace(q.Get("project_id")),
		Status:            SkillLifecycleStatus(strings.TrimSpace(q.Get("status"))),
		IncludeHistorical: q.Get("include_history") == "1" || strings.EqualFold(q.Get("include_history"), "true"),
	}
	ctx, cancel := contextWithSkillTimeout(r, 10*time.Second)
	defer cancel()
	entries, err := rt.catalog.ListCatalog(ctx, p, filter)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "count": len(entries), "include_history": filter.IncludeHistorical})
}

func handleAssetGovernanceGet(w http.ResponseWriter, r *http.Request) {
	rt := governanceRuntimeLoad(w)
	if rt == nil {
		return
	}
	q := r.URL.Query()
	tenant := governanceTenantFrom(r, q.Get("tenant_id"))
	requestedActor := q.Get("viewer")
	if requestedActor == "" {
		requestedActor = q.Get("actor")
	}
	assetID := r.PathValue("asset_id")
	ctx, cancel := contextWithSkillTimeout(r, 10*time.Second)
	defer cancel()
	p, err := skillPrincipalFromRequest(r, tenant, requestedActor)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	version := strings.TrimSpace(q.Get("version"))
	var asset *SkillAsset
	if assetID == "" {
		governanceWriteError(w, ErrGovernanceNotFound)
		return
	}
	if version == "" {
		a, err := rt.store.GetCurrent(ctx, p.TenantID, assetID)
		if err != nil {
			governanceWriteError(w, err)
			return
		}
		asset = a
		version = a.Version
	} else {
		a, err := rt.store.GetVersion(ctx, p.TenantID, assetID, version)
		if err != nil {
			governanceWriteError(w, err)
			return
		}
		asset = a
	}
	if !SkillCanRead(asset, p) {
		governanceWriteError(w, ErrGovernanceForbidden)
		return
	}
	rec, err := rt.gov.loadRecord(ctx, p.TenantID, assetID, version)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"asset": asset, "governance": rec, "evidence": rec.Evidence,
		"evidence_summary": evidenceSummary(rec.Evidence), "trust": rec.Trust,
	})
}

func handleAssetEvidenceGet(w http.ResponseWriter, r *http.Request) {
	rt := governanceRuntimeLoad(w)
	if rt == nil {
		return
	}
	q := r.URL.Query()
	tenant := governanceTenantFrom(r, q.Get("tenant_id"))
	requestedActor := q.Get("viewer")
	p, err := skillPrincipalFromRequest(r, tenant, requestedActor)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	assetID := r.PathValue("asset_id")
	version := strings.TrimSpace(q.Get("version"))
	ctx, cancel := contextWithSkillTimeout(r, 10*time.Second)
	defer cancel()
	if version == "" {
		a, err := rt.store.GetCurrent(ctx, p.TenantID, assetID)
		if err != nil {
			governanceWriteError(w, err)
			return
		}
		version = a.Version
	}
	view, err := rt.catalog.GetEvidenceChain(ctx, p, p.TenantID, assetID, version)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func handleAssetEvidenceRefresh(w http.ResponseWriter, r *http.Request) {
	rt := governanceRuntimeLoad(w)
	if rt == nil {
		return
	}
	var body struct {
		TenantID string `json:"tenant_id"`
		Version  string `json:"version"`
		Reason   string `json:"reason"`
	}
	if err := skillDecodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json: " + err.Error(), "code": "bad_request"})
		return
	}
	p, err := skillPrincipalFromRequest(r, governanceTenantFrom(r, body.TenantID), r.URL.Query().Get("viewer"))
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	ctx, cancel := contextWithSkillTimeout(r, 10*time.Second)
	defer cancel()
	assetID := r.PathValue("asset_id")
	version := strings.TrimSpace(body.Version)
	if version == "" {
		a, err := rt.store.GetCurrent(ctx, p.TenantID, assetID)
		if err != nil {
			governanceWriteError(w, err)
			return
		}
		version = a.Version
	}
	rec, err := rt.gov.RefreshEvidence(ctx, p, p.TenantID, assetID, version, body.Reason)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func handleAssetTransition(w http.ResponseWriter, r *http.Request) {
	rt := governanceRuntimeLoad(w)
	if rt == nil {
		return
	}
	var body struct {
		TenantID string               `json:"tenant_id"`
		ToStatus SkillLifecycleStatus `json:"to_status"`
		Reason   string               `json:"reason"`
	}
	if err := skillDecodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json: " + err.Error(), "code": "bad_request"})
		return
	}
	p, err := skillPrincipalFromRequest(r, governanceTenantFrom(r, body.TenantID), r.URL.Query().Get("viewer"))
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	ctx, cancel := contextWithSkillTimeout(r, 10*time.Second)
	defer cancel()
	rec, err := rt.gov.Transition(ctx, p, p.TenantID, r.PathValue("asset_id"), r.PathValue("version"), body.ToStatus, body.Reason)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func handleAssetTrustUpdate(w http.ResponseWriter, r *http.Request) {
	rt := governanceRuntimeLoad(w)
	if rt == nil {
		return
	}
	var body struct {
		TenantID        string          `json:"tenant_id"`
		Level           AssetTrustLevel `json:"level"`
		Score           float64         `json:"score"`
		VerificationCnt int             `json:"verification_count"`
		Reason          string          `json:"reason"`
	}
	if err := skillDecodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json: " + err.Error(), "code": "bad_request"})
		return
	}
	p, err := skillPrincipalFromRequest(r, governanceTenantFrom(r, body.TenantID), r.URL.Query().Get("viewer"))
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	trust := AssetTrust{Level: body.Level, Score: body.Score, VerificationCount: body.VerificationCnt}
	ctx, cancel := contextWithSkillTimeout(r, 10*time.Second)
	defer cancel()
	rec, err := rt.gov.UpdateTrust(ctx, p, p.TenantID, r.PathValue("asset_id"), r.PathValue("version"), trust, body.Reason)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func handleAssetAuditList(w http.ResponseWriter, r *http.Request) {
	rt := governanceRuntimeLoad(w)
	if rt == nil {
		return
	}
	q := r.URL.Query()
	requestedActor := q.Get("viewer")
	if requestedActor == "" {
		requestedActor = q.Get("actor")
	}
	p, err := skillPrincipalFromRequest(r, q.Get("tenant_id"), requestedActor)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	limit := 0
	if ls := strings.TrimSpace(q.Get("limit")); ls != "" {
		for _, c := range ls {
			if c < '0' || c > '9' {
				governanceWriteError(w, skillInvalid("limit", "must be a non-negative integer"))
				return
			}
			limit = limit*10 + int(c-'0')
			if limit > 100000 {
				limit = 100000
				break
			}
		}
	}
	ctx, cancel := contextWithSkillTimeout(r, 10*time.Second)
	defer cancel()
	entries, err := rt.gov.ListAudit(ctx, p, p.TenantID, r.PathValue("asset_id"), limit)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "count": len(entries)})
}

func handleAssetCleanup(w http.ResponseWriter, r *http.Request) {
	rt := governanceRuntimeLoad(w)
	if rt == nil {
		return
	}
	var body struct {
		TenantID string `json:"tenant_id"`
		Reason   string `json:"reason"`
	}
	if err := skillDecodeJSON(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json: " + err.Error(), "code": "bad_request"})
		return
	}
	p, err := skillPrincipalFromRequest(r, governanceTenantFrom(r, body.TenantID), r.URL.Query().Get("viewer"))
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	ctx, cancel := contextWithSkillTimeout(r, 10*time.Second)
	defer cancel()
	res, err := rt.gov.CleanupAsset(ctx, p, p.TenantID, r.PathValue("asset_id"), body.Reason)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func handleAssetGovernedRecall(w http.ResponseWriter, r *http.Request) {
	rt := governanceRuntimeLoad(w)
	if rt == nil {
		return
	}
	var req SkillRecallRequest
	if err := skillDecodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json: " + err.Error(), "code": "bad_request"})
		return
	}
	requestedActor := req.Viewer
	if requestedActor == "" {
		requestedActor = req.AgentID
	}
	p, err := skillPrincipalFromRequest(r, governanceTenantFrom(r, req.TenantID), governanceActorFromBody(r, requestedActor))
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	if !p.Authenticated {
		p.AgentID = req.AgentID
	}
	req.TenantID = p.TenantID
	ctx, cancel := contextWithSkillTimeout(r, 10*time.Second)
	defer cancel()
	resp, err := rt.catalog.RecallGovernedActive(ctx, p, req)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func handleAssetGovernanceMetrics(w http.ResponseWriter, r *http.Request) {
	rt := governanceRuntimeLoad(w)
	if rt == nil {
		return
	}
	q := r.URL.Query()
	requestedActor := q.Get("viewer")
	if requestedActor == "" {
		requestedActor = q.Get("actor")
	}
	p, err := skillPrincipalFromRequest(r, q.Get("tenant_id"), requestedActor)
	if err != nil {
		governanceWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tenant_id":        p.TenantID,
		"metrics_scope":    "process_global_governance_counters",
		"counters":         GovernanceMetricsSnapshot(),
		"legacy_untouched": true,
	})
}
