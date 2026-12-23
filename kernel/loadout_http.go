// Loadout 配置 HTTP 路由（T-1239 / P2-B3）。
//
// 启用方式：显式调用 EnableLoadoutRoutes(srv, store)（main.go 按开关接线）。
// 未启用时 routeHooks 不变；读写均受租户硬边界约束，写操作只允许管理/治理角色。
package kernel

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

type loadoutHTTPRuntime struct {
	store *LoadoutStore
	err   error
}

var loadoutRuntime atomic.Pointer[loadoutHTTPRuntime]

// EnableLoadoutRoutes 启用 /loadouts* 端点；store 为 nil 时从 srv 的后端惰性创建。
func EnableLoadoutRoutes(s *APIServer, store *LoadoutStore) {
	rt := &loadoutHTTPRuntime{store: store}
	if rt.store == nil {
		if s == nil || s.backend == nil {
			rt.err = ErrLoadoutUnavailable
		} else {
			rt.store, rt.err = NewLoadoutStore(s.backend)
		}
	}
	if rt.store != nil && rt.err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		rt.err = rt.store.EnsureTables(ctx)
		cancel()
	}
	loadoutRuntime.Store(rt)
	RegisterRoutes(RegisterLoadoutRoutes)
}

// RegisterLoadoutRoutes 注册 Loadout 路由（供 routeHooks 调用）。
func RegisterLoadoutRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /loadouts", handleLoadoutPublish)
	mux.HandleFunc("GET /loadouts", handleLoadoutList)
	mux.HandleFunc("GET /loadouts/resolve", handleLoadoutResolve)
	mux.HandleFunc("GET /loadouts/{loadout_id}/versions", handleLoadoutVersions)
	mux.HandleFunc("GET /loadouts/{loadout_id}", handleLoadoutGet)
}

func loadoutRuntimeLoad(w http.ResponseWriter) *loadoutHTTPRuntime {
	rt := loadoutRuntime.Load()
	if rt == nil || rt.err != nil || rt.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "loadout routes not enabled", "code": "loadout_unavailable"})
		return nil
	}
	return rt
}

func loadoutWriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrLoadoutForbidden), errors.Is(err, ErrSkillForbidden), errors.Is(err, ErrGovernanceForbidden):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error(), "code": "loadout_forbidden"})
	case errors.Is(err, ErrLoadoutNotFound), errors.Is(err, ErrSkillNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error(), "code": "loadout_not_found"})
	case errors.Is(err, ErrLoadoutAmbiguous):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "loadout_ambiguous"})
	case errors.Is(err, ErrLoadoutExists):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "loadout_version_exists"})
	case errors.Is(err, ErrLoadoutNotNewer):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "loadout_version_not_newer"})
	case errors.Is(err, ErrLoadoutValidation), errors.Is(err, ErrSkillValidation), errors.Is(err, ErrGovernanceValidation):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error(), "code": "loadout_validation_failed"})
	case errors.Is(err, ErrLoadoutUnavailable), errors.Is(err, ErrSkillStoreUnavailable):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error(), "code": "loadout_unavailable"})
	default:
		skillWriteError(w, err)
	}
}

func loadoutTenantParam(r *http.Request, requested string) string {
	if t := strings.TrimSpace(requested); t != "" {
		return t
	}
	if id, ok := IdentityFromContext(r.Context()); ok {
		return strings.TrimSpace(id.TenantID)
	}
	return ""
}

// resolveLoadoutSelectors 解析可信身份与选择器：
//   - 认证请求：tenant/user/agent 必须与 token 身份一致，role 必须来自 token roles；
//     任何 body/query 伪造越权返回 ErrSkillForbidden/ErrLoadoutForbidden。
//   - 未认证兼容路径：tenant/user 只能做透传选择器；role 选择被忽略，不能凭空获得角色。
func resolveLoadoutSelectors(r *http.Request, tenant, viewer, userID, agentID, role string) (SkillPrincipal, string, string, error) {
	requestedActor := strings.TrimSpace(viewer)
	if requestedActor == "" {
		requestedActor = strings.TrimSpace(userID)
	}
	if requestedActor == "" {
		requestedActor = strings.TrimSpace(agentID)
	}
	p, err := skillPrincipalFromRequest(r, strings.TrimSpace(tenant), requestedActor)
	if err != nil {
		return p, "", "", err
	}
	if p.Authenticated {
		for _, id := range []string{viewer, userID, agentID} {
			id = strings.TrimSpace(id)
			if id != "" && !skillPrincipalHasID(p, id) {
				return p, "", "", ErrLoadoutForbidden
			}
		}
	}
	effRole, err := effectiveLoadoutRole(p, role)
	if err != nil {
		return p, "", "", err
	}
	effAgent, err := effectiveLoadoutAgent(p, agentID)
	if err != nil {
		return p, "", "", err
	}
	return p, effRole, effAgent, nil
}

func handleLoadoutPublish(w http.ResponseWriter, r *http.Request) {
	rt := loadoutRuntimeLoad(w)
	if rt == nil {
		return
	}
	var cfg LoadoutConfig
	if err := skillDecodeJSON(r, &cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json: " + err.Error(), "code": "bad_request"})
		return
	}
	requestedTenant := cfg.Scope.TenantID
	requestedActor := cfg.CreatedBy
	p, err := skillPrincipalFromRequest(r, requestedTenant, requestedActor)
	if err != nil {
		loadoutWriteError(w, err)
		return
	}
	if !p.Authenticated {
		loadoutWriteError(w, ErrLoadoutForbidden)
		return
	}
	out, err := rt.store.PublishLoadout(r.Context(), p, &cfg)
	if err != nil {
		loadoutWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func handleLoadoutList(w http.ResponseWriter, r *http.Request) {
	rt := loadoutRuntimeLoad(w)
	if rt == nil {
		return
	}
	q := r.URL.Query()
	tenant := loadoutTenantParam(r, q.Get("tenant_id"))
	p, _, _, err := resolveLoadoutSelectors(r, tenant, q.Get("viewer"), q.Get("user_id"), "", "")
	if err != nil {
		loadoutWriteError(w, err)
		return
	}
	list, err := rt.store.ListLoadouts(r.Context(), p, tenant)
	if err != nil {
		loadoutWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"loadouts": list})
}

func handleLoadoutGet(w http.ResponseWriter, r *http.Request) {
	rt := loadoutRuntimeLoad(w)
	if rt == nil {
		return
	}
	q := r.URL.Query()
	tenant := loadoutTenantParam(r, q.Get("tenant_id"))
	p, _, _, err := resolveLoadoutSelectors(r, tenant, q.Get("viewer"), q.Get("user_id"), "", "")
	if err != nil {
		loadoutWriteError(w, err)
		return
	}
	id := r.PathValue("loadout_id")
	cfg, err := rt.store.GetLoadout(r.Context(), p, tenant, id, q.Get("version"))
	if err != nil {
		loadoutWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func handleLoadoutVersions(w http.ResponseWriter, r *http.Request) {
	rt := loadoutRuntimeLoad(w)
	if rt == nil {
		return
	}
	q := r.URL.Query()
	tenant := loadoutTenantParam(r, q.Get("tenant_id"))
	p, _, _, err := resolveLoadoutSelectors(r, tenant, q.Get("viewer"), q.Get("user_id"), "", "")
	if err != nil {
		loadoutWriteError(w, err)
		return
	}
	versions, err := rt.store.ListLoadoutVersions(r.Context(), p, tenant, r.PathValue("loadout_id"))
	if err != nil {
		loadoutWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"versions": versions})
}

func handleLoadoutResolve(w http.ResponseWriter, r *http.Request) {
	rt := loadoutRuntimeLoad(w)
	if rt == nil {
		return
	}
	q := r.URL.Query()
	tenant := loadoutTenantParam(r, q.Get("tenant_id"))
	p, effRole, effAgent, err := resolveLoadoutSelectors(r, tenant, q.Get("viewer"), q.Get("user_id"), q.Get("agent_id"), q.Get("role"))
	if err != nil {
		loadoutWriteError(w, err)
		return
	}
	cfg, err := rt.store.ResolveLoadout(r.Context(), LoadoutMatch{
		TenantID:       p.TenantID,
		TeamID:         strings.TrimSpace(q.Get("team_id")),
		ProjectID:      strings.TrimSpace(q.Get("project_id")),
		AgentID:        effAgent,
		Role:           effRole,
		Task:           strings.TrimSpace(q.Get("task")),
		LoadoutID:      strings.TrimSpace(q.Get("loadout_id")),
		LoadoutVersion: strings.TrimSpace(q.Get("loadout_version")),
	})
	if err != nil {
		loadoutWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}