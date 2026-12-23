// Skill 资产 HTTP 路由（T-1237 / P1-B1）。
//
// 启用方式：显式调用 EnableSkillRoutes(srv)（T-1239 在 main.go 按开关接线）。
// 未启用时 routeHooks 保持不变，旧端点零回归。
package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

type skillHTTPRuntime struct {
	store *SkillStore
	err   error
}

var skillRuntime atomic.Pointer[skillHTTPRuntime]

// EnableSkillRoutes 启用 /skills* 端点并绑定 APIServer 的存储后端。
func EnableSkillRoutes(s *APIServer) {
	if s == nil {
		return
	}
	rt := &skillHTTPRuntime{}
	if s.backend == nil {
		rt.err = ErrSkillStoreUnavailable
	} else {
		rt.store, rt.err = NewSkillStore(s.backend)
	}
	skillRuntime.Store(rt)
	RegisterRoutes(RegisterSkillRoutes)
}

// RegisterSkillRoutes 注册 Skill 路由（供 routeHooks 调用；自身不碰全局 routeHooks）。
func RegisterSkillRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /skills", handleSkillCreate)
	mux.HandleFunc("GET /skills", handleSkillList)
	mux.HandleFunc("POST /skills/recall", handleSkillRecall)
	mux.HandleFunc("GET /skills/{asset_id}", handleSkillGet)
	mux.HandleFunc("GET /skills/{asset_id}/versions", handleSkillVersions)
	mux.HandleFunc("GET /skills/{asset_id}/versions/{version}", handleSkillVersionGet)
	mux.HandleFunc("POST /skills/{asset_id}/versions", handleSkillPublish)
}

func skillStoreFromRuntime(w http.ResponseWriter) *SkillStore {
	rt := skillRuntime.Load()
	if rt == nil || rt.err != nil || rt.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "skill routes not enabled", "code": "skill_store_unavailable"})
		return nil
	}
	return rt.store
}

func skillDecodeJSON(r *http.Request, dst any) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
	if err != nil {
		return err
	}
	if len(raw) > 1<<20 {
		return errors.New("request body too large")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("unexpected trailing JSON data")
	}
	return nil
}

func skillWriteError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	code := "skill_internal_error"
	switch {
	case errors.Is(err, ErrSkillValidation):
		status, code = http.StatusUnprocessableEntity, "skill_validation_failed"
	case errors.Is(err, ErrSkillForbidden):
		status, code = http.StatusForbidden, "skill_forbidden"
	case errors.Is(err, ErrSkillNotFound):
		status, code = http.StatusNotFound, "skill_not_found"
	case errors.Is(err, ErrSkillVersionExists), errors.Is(err, ErrSkillAssetExists), errors.Is(err, ErrSkillVersionNotNewer):
		status, code = http.StatusConflict, "skill_version_conflict"
	case errors.Is(err, ErrSkillStoreUnavailable):
		status, code = http.StatusServiceUnavailable, "skill_store_unavailable"
	}
	writeJSON(w, status, map[string]string{"error": err.Error(), "code": code})
}

func skillPrincipalHasID(p SkillPrincipal, id string) bool {
	if id == "" {
		return true
	}
	for _, x := range p.ids() {
		if x == id {
			return true
		}
	}
	return false
}

// skillPrincipalFromRequest 构造调用主体：
//   - 已认证：tenant 必须以 token 为准，body/query 里的 tenant/owner 不同即 403；
//   - 未认证：回退显式参数（保持旧透传语义），但不凭空获得角色。
func skillPrincipalFromRequest(r *http.Request, requestedTenant, requestedActor string) (SkillPrincipal, error) {
	if id, ok := IdentityFromContext(r.Context()); ok {
		p := skillPrincipalFromIdentity(id)
		if strings.TrimSpace(p.TenantID) == "" {
			return p, ErrSkillForbidden
		}
		if requestedTenant != "" && requestedTenant != p.TenantID {
			return p, ErrSkillForbidden
		}
		if requestedActor != "" && !skillPrincipalHasID(p, requestedActor) {
			return p, ErrSkillForbidden
		}
		return p, nil
	}
	p := SkillPrincipal{TenantID: strings.TrimSpace(requestedTenant), UserID: strings.TrimSpace(requestedActor), Authenticated: false}
	if p.TenantID == "" {
		return p, skillInvalid("tenant_id", "required")
	}
	return p, nil
}

func handleSkillCreate(w http.ResponseWriter, r *http.Request) {
	store := skillStoreFromRuntime(w)
	if store == nil {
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
	p, err := skillPrincipalFromRequest(r, a.Scope.TenantID, requestedActor)
	if err != nil {
		skillWriteError(w, err)
		return
	}
	if p.Authenticated {
		if a.Scope.TenantID == "" {
			a.Scope.TenantID = p.TenantID
		}
		if a.Scope.Owner == "" {
			a.Scope.Owner = p.ActorID()
		}
		if a.Scope.Permission.Owner != "" && !skillPrincipalHasID(p, a.Scope.Permission.Owner) {
			skillWriteError(w, ErrSkillForbidden)
			return
		}
	} else if a.Scope.Owner == "" {
		skillWriteError(w, skillInvalid("scope.owner", "required"))
		return
	}
	if a.AssetID == "" {
		id, err := newSkillAssetID()
		if err != nil {
			skillWriteError(w, err)
			return
		}
		a.AssetID = id
	}
	if a.CreatedBy == "" {
		a.CreatedBy = p.skillActorForAudit()
	}
	ctx, cancel := contextWithSkillTimeout(r, 10*time.Second)
	defer cancel()
	saved, err := store.CreateVersion(ctx, &a)
	if err != nil {
		skillWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, saved)
}

func handleSkillList(w http.ResponseWriter, r *http.Request) {
	store := skillStoreFromRuntime(w)
	if store == nil {
		return
	}
	q := r.URL.Query()
	p, err := skillPrincipalFromRequest(r, q.Get("tenant_id"), q.Get("viewer"))
	if err != nil {
		skillWriteError(w, err)
		return
	}
	statusFilter := SkillLifecycleStatus(strings.TrimSpace(q.Get("status")))
	if statusFilter != "" && !validSkillStatus(statusFilter) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status filter", "code": "bad_request"})
		return
	}
	project := strings.TrimSpace(q.Get("project_id"))
	assets, err := store.ListAssets(r.Context(), p.TenantID)
	if err != nil {
		skillWriteError(w, err)
		return
	}
	out := make([]*SkillAsset, 0, len(assets))
	for _, a := range assets {
		if !SkillCanRead(a, p) {
			continue
		}
		if project != "" && a.Scope.ProjectID != project {
			continue
		}
		if statusFilter != "" && a.LifecycleStatus != statusFilter {
			continue
		}
		out = append(out, a)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].AssetID < out[j].AssetID })
	writeJSON(w, http.StatusOK, map[string]any{"skills": out, "count": len(out)})
}

func handleSkillGet(w http.ResponseWriter, r *http.Request) {
	store := skillStoreFromRuntime(w)
	if store == nil {
		return
	}
	q := r.URL.Query()
	p, err := skillPrincipalFromRequest(r, q.Get("tenant_id"), q.Get("viewer"))
	if err != nil {
		skillWriteError(w, err)
		return
	}
	assetID := r.PathValue("asset_id")
	var a *SkillAsset
	if v := strings.TrimSpace(q.Get("version")); v != "" {
		a, err = store.GetVersion(r.Context(), p.TenantID, assetID, v)
	} else {
		a, err = store.GetCurrent(r.Context(), p.TenantID, assetID)
	}
	if err != nil {
		skillWriteError(w, err)
		return
	}
	if !SkillCanRead(a, p) {
		skillWriteError(w, ErrSkillForbidden)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func handleSkillVersions(w http.ResponseWriter, r *http.Request) {
	store := skillStoreFromRuntime(w)
	if store == nil {
		return
	}
	q := r.URL.Query()
	p, err := skillPrincipalFromRequest(r, q.Get("tenant_id"), q.Get("viewer"))
	if err != nil {
		skillWriteError(w, err)
		return
	}
	assetID := r.PathValue("asset_id")
	versions, err := store.ListVersions(r.Context(), p.TenantID, assetID)
	if err != nil {
		skillWriteError(w, err)
		return
	}
	readable := make([]*SkillAsset, 0, len(versions))
	anyReadable := false
	for _, a := range versions {
		if SkillCanRead(a, p) {
			anyReadable = true
			readable = append(readable, a)
		}
	}
	if len(readable) == 0 && len(versions) > 0 && !anyReadable {
		skillWriteError(w, ErrSkillForbidden)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"asset_id": assetID, "versions": readable, "count": len(readable)})
}

func handleSkillVersionGet(w http.ResponseWriter, r *http.Request) {
	store := skillStoreFromRuntime(w)
	if store == nil {
		return
	}
	q := r.URL.Query()
	p, err := skillPrincipalFromRequest(r, q.Get("tenant_id"), q.Get("viewer"))
	if err != nil {
		skillWriteError(w, err)
		return
	}
	a, err := store.GetVersion(r.Context(), p.TenantID, r.PathValue("asset_id"), r.PathValue("version"))
	if err != nil {
		skillWriteError(w, err)
		return
	}
	if !SkillCanRead(a, p) {
		skillWriteError(w, ErrSkillForbidden)
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func handleSkillPublish(w http.ResponseWriter, r *http.Request) {
	store := skillStoreFromRuntime(w)
	if store == nil {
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
	p, err := skillPrincipalFromRequest(r, a.Scope.TenantID, requestedActor)
	if err != nil {
		skillWriteError(w, err)
		return
	}
	assetID := r.PathValue("asset_id")
	if a.AssetID != "" && a.AssetID != assetID {
		skillWriteError(w, skillInvalid("asset_id", "body asset_id must match path"))
		return
	}
	a.AssetID = assetID
	ctx, cancel := contextWithSkillTimeout(r, 10*time.Second)
	defer cancel()
	prev, err := store.GetCurrent(ctx, p.TenantID, assetID)
	if err != nil {
		skillWriteError(w, err)
		return
	}
	if !SkillCanWrite(prev, p) {
		skillWriteError(w, ErrSkillForbidden)
		return
	}
	// 作用域跨版本不可被新版本悄悄改写。
	if a.Scope.TenantID != "" && a.Scope.TenantID != prev.Scope.TenantID {
		skillWriteError(w, ErrSkillForbidden)
		return
	}
	if a.Scope.Owner != "" && a.Scope.Owner != prev.Scope.Owner {
		skillWriteError(w, ErrSkillForbidden)
		return
	}
	a.Scope.TenantID = prev.Scope.TenantID
	a.Scope.Owner = prev.Scope.Owner
	if a.Scope.Permission.Owner == "" {
		a.Scope.Permission.Owner = prev.Scope.Permission.Owner
	}
	if a.CreatedBy == "" {
		a.CreatedBy = p.skillActorForAudit()
	}
	if a.LifecycleStatus == "" {
		a.LifecycleStatus = SkillStatusActive
	}
	if a.LifecycleStatus != SkillStatusActive && a.LifecycleStatus != SkillStatusDraft {
		skillWriteError(w, skillInvalid("lifecycle_status", "publish accepts active or draft; use governance routes for review/deprecate/archive"))
		return
	}
	saved, err := store.PublishVersion(ctx, &a)
	if err != nil {
		skillWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, saved)
}

func handleSkillRecall(w http.ResponseWriter, r *http.Request) {
	store := skillStoreFromRuntime(w)
	if store == nil {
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
	p, err := skillPrincipalFromRequest(r, req.TenantID, requestedActor)
	if err != nil {
		skillWriteError(w, err)
		return
	}
	if !p.Authenticated {
		p.AgentID = req.AgentID
	}
	req.TenantID = p.TenantID
	ctx, cancel := contextWithSkillTimeout(r, 10*time.Second)
	defer cancel()
	resp, err := store.Recall(ctx, p, req)
	if err != nil {
		skillWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// contextWithSkillTimeout 用请求 context 派生超时（不改变请求本身）。
func contextWithSkillTimeout(r *http.Request, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), d)
}
