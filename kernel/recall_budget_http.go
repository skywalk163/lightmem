// 新召回预算 HTTP 入口（T-1239 / P2-B3）。
//
// 启用方式：显式调用 EnableRecallBudgetRoutes(srv, svc)（main.go 按开关接线）。
// 端点：POST /tools/memory/recall/budget（新参数、新结果；旧 /tools/memory/recall 与 /search 零改动）。
package kernel

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

type recallBudgetHTTPRuntime struct {
	svc *BudgetRecallService
	err error
}

var recallBudgetRuntime atomic.Pointer[recallBudgetHTTPRuntime]

// EnableRecallBudgetRoutes 启用新预算召回端点；svc 为 nil 时从 srv 后端构建。
func EnableRecallBudgetRoutes(s *APIServer, svc *BudgetRecallService) {
	rt := &recallBudgetHTTPRuntime{svc: svc}
	if rt.svc == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = ctx
		rt.svc, rt.err = NewBudgetRecallService(s, nil, nil)
		cancel()
	}
	recallBudgetRuntime.Store(rt)
	RegisterRoutes(RegisterRecallBudgetRoutes)
}

// RegisterRecallBudgetRoutes 注册新预算召回路由（供 routeHooks 调用）。
func RegisterRecallBudgetRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /tools/memory/recall/budget", handleRecallBudget)
}

func recallBudgetRuntimeLoad(w http.ResponseWriter) *recallBudgetHTTPRuntime {
	rt := recallBudgetRuntime.Load()
	if rt == nil || rt.err != nil || rt.svc == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "recall budget routes not enabled", "code": "recall_budget_unavailable"})
		return nil
	}
	return rt
}

func recallBudgetWriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrRecallBudgetInvalid):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error(), "code": "recall_budget_invalid"})
	case errors.Is(err, ErrTokenCounterUnavailable):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error(), "code": "tokenizer_unavailable"})
	case errors.Is(err, ErrLoadoutNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error(), "code": "loadout_not_found"})
	case errors.Is(err, ErrLoadoutAmbiguous):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "loadout_ambiguous"})
	case errors.Is(err, ErrLoadoutForbidden), errors.Is(err, ErrSkillForbidden), errors.Is(err, ErrGovernanceForbidden):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error(), "code": "recall_budget_forbidden"})
	case errors.Is(err, ErrLoadoutValidation), errors.Is(err, ErrSkillValidation), errors.Is(err, ErrGovernanceValidation):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error(), "code": "recall_budget_validation_failed"})
	case errors.Is(err, ErrLoadoutUnavailable), errors.Is(err, ErrSkillStoreUnavailable):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error(), "code": "recall_budget_unavailable"})
	default:
		skillWriteError(w, err)
	}
}

// BudgetRecallHTTPRequest 新端点请求；预算字段平铺（max_items/max_chars/max_bytes/max_tokens/timeout_ms）。
type BudgetRecallHTTPRequest struct {
	TenantID        string `json:"tenant_id,omitempty"`
	Viewer          string `json:"viewer,omitempty"`
	UserID          string `json:"user_id,omitempty"`
	AgentID         string `json:"agent_id,omitempty"`
	Role            string `json:"role,omitempty"`
	TeamID          string `json:"team_id,omitempty"`
	ProjectID       string `json:"project_id,omitempty"`
	Task            string `json:"task,omitempty"`
	Query           string `json:"query,omitempty"`
	Text            string `json:"text,omitempty"`
	IncludeArchived bool   `json:"include_archived,omitempty"`
	AsOf            string `json:"as_of,omitempty"`
	FetchTopK       int    `json:"fetch_top_k,omitempty"`
	LoadoutID       string `json:"loadout_id,omitempty"`
	LoadoutVersion  string `json:"loadout_version,omitempty"`
	MaxItems        int    `json:"max_items,omitempty"`
	MaxChars        int    `json:"max_chars,omitempty"`
	MaxBytes        int    `json:"max_bytes,omitempty"`
	MaxTokens       int    `json:"max_tokens,omitempty"`
	TimeoutMS       int    `json:"timeout_ms,omitempty"`
}

func handleRecallBudget(w http.ResponseWriter, r *http.Request) {
	rt := recallBudgetRuntimeLoad(w)
	if rt == nil {
		return
	}
	var req BudgetRecallHTTPRequest
	if err := skillDecodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json: " + err.Error(), "code": "bad_request"})
		return
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		query = strings.TrimSpace(req.Text)
	}
	if query == "" {
		recallBudgetWriteError(w, errors.Join(ErrRecallBudgetInvalid, errors.New("query/text is required")))
		return
	}
	tenant := loadoutTenantParam(r, req.TenantID)
	p, effRole, effAgent, err := resolveLoadoutSelectors(r, tenant, req.Viewer, req.UserID, req.AgentID, req.Role)
	if err != nil {
		recallBudgetWriteError(w, err)
		return
	}
	if strings.TrimSpace(p.TenantID) == "" {
		recallBudgetWriteError(w, ErrSkillForbidden)
		return
	}
	svcReq := BudgetRecallRequest{
		Query:           query,
		TeamID:          req.TeamID,
		ProjectID:       req.ProjectID,
		Task:            req.Task,
		Role:            effRole,
		AgentID:         effAgent,
		IncludeArchived: req.IncludeArchived,
		AsOf:            req.AsOf,
		FetchTopK:       req.FetchTopK,
		LoadoutID:       req.LoadoutID,
		LoadoutVersion:  req.LoadoutVersion,
		Budget: RecallBudget{
			MaxItems:  req.MaxItems,
			MaxChars:  req.MaxChars,
			MaxBytes:  req.MaxBytes,
			MaxTokens: req.MaxTokens,
			TimeoutMS: req.TimeoutMS,
		},
	}
	resp, err := rt.svc.RecallWithBudget(r.Context(), p, svcReq)
	if err != nil {
		recallBudgetWriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}