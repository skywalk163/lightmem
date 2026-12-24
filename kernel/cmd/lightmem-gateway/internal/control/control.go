// Package control implements the protected local control plane for the
// blue/green gateway.
//
// Security boundary (B1):
//   - all endpoints require a control token (constant-time compare);
//   - browser-originated requests (Origin header) are rejected (CSRF guard);
//   - mutating POSTs require a well-formed explicit operation id and the
//     current state generation; wrong/stale generation is rejected;
//   - the same-host single-writer flock in state.Store serializes mutations;
//   - arbitrary upstream URLs are never accepted: only the two configured
//     blue/green slots can be named.
//
// B1 deliberately does NOT implement traffic switching: /switch and /takeover
// answer 501, while precheck / dry-run / rollback(no-op in untakeover) are
// available for building and testing the state machine skeleton.
package control

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/check"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/proxy"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/state"
)

const (
	HeaderToken      = "X-Lightmem-Control-Token"
	HeaderOperation  = "X-Lightmem-Operation-Id"
	HeaderGeneration = "X-Lightmem-Generation"

	maxControlBodyBytes = 8 << 10
	defaultProbeTimeout = 2 * time.Second
)

var opIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Server is the protected local control-plane HTTP handler.
type Server struct {
	Store        *state.Store
	Router       *proxy.Router // optional; used for status inflight evidence
	Token        string
	Slots        map[state.Slot]string // validated upstream per slot
	Probe        func(ctx context.Context, upstream string, opts check.Options) check.Result
	ProbeTimeout time.Duration
}

// Handler returns the control-plane routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/control/v1/status", s.handleStatus)
	mux.HandleFunc("/control/v1/precheck", s.handlePrecheck)
	mux.HandleFunc("/control/v1/switch/dry-run", s.handleSwitchDryRun)
	mux.HandleFunc("/control/v1/rollback", s.handleRollback)
	mux.HandleFunc("/control/v1/switch", s.handleSwitchNotImplemented)
	mux.HandleFunc("/control/v1/takeover", s.handleTakeoverNotImplemented)
	return s.requireAuth(mux)
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(r.Header.Get("Origin")) != "" {
			writeErr(w, http.StatusForbidden, "E_ORIGIN_FORBIDDEN", "browser-originated control requests are not allowed")
			return
		}
		tok := bearerToken(r)
		if tok == "" {
			tok = r.Header.Get(HeaderToken)
		}
		if subtle.ConstantTimeCompare([]byte(tok), []byte(s.Token)) != 1 || s.Token == "" {
			writeErr(w, http.StatusUnauthorized, "E_UNAUTHORIZED", "control authentication required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		return strings.TrimSpace(h[len(prefix):])
	}
	return ""
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "E_METHOD", "GET required")
		return
	}
	st, err := s.Store.Load()
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	resp := map[string]any{"state": st}
	if s.Router != nil {
		active, taken := s.Router.Active()
		resp["router"] = map[string]any{
			"active_slot": active,
			"taken_over":  taken,
			"inflight": map[string]int64{
				string(state.SlotBlue):  s.Router.Inflight(state.SlotBlue),
				string(state.SlotGreen): s.Router.Inflight(state.SlotGreen),
			},
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

type slotRequest struct {
	Slot string `json:"slot"`
}

func (s *Server) handlePrecheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "E_METHOD", "POST required")
		return
	}
	opID, gen, ok := s.parseMutationHeaders(w, r)
	if !ok {
		return
	}
	req, ok := decodeSlotRequest(w, r)
	if !ok {
		return
	}
	slot, upstream, ok := s.resolveSlot(w, req.Slot)
	if !ok {
		return
	}
	// Reject stale generation before doing any network probe.
	cur, err := s.Store.Load()
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if cur.Generation != gen {
		writeGenerationMismatch(w, cur.Generation, gen)
		return
	}
	probeFn := s.Probe
	if probeFn == nil {
		probeFn = check.Probe
	}
	timeout := s.ProbeTimeout
	if timeout <= 0 {
		timeout = defaultProbeTimeout
	}
	res := probeFn(r.Context(), upstream, check.Options{Timeout: timeout})

	updated, err := s.Store.Mutate(&gen, opID, func(st *state.State) error {
		rec := st.Slots[slot]
		if rec == nil {
			return fmt.Errorf("slot %s missing from state", slot)
		}
		if rec.Upstream != upstream {
			return &state.OperationError{Code: "E_SLOT_UPSTREAM_MISMATCH", Err: errors.New("state upstream does not match configured allowlist")}
		}
		rec.Health = state.Health{
			CheckedAt:       time.Now().UTC(),
			OK:              res.OK(),
			HealthzStatus:   res.HealthzStatus,
			Livez:           res.LivezOK,
			Readyz:          res.ReadyzOK,
			Version:         res.Version,
			WriteMode:       res.WriteMode,
			BackgroundTasks: res.BackgroundTasks,
			WriterRole:      res.WriterRole,
			WriterLeaseHeld: res.WriterLeaseHeld,
			DataIdentity:    res.DataIdentity,
			Error:           res.Error,
		}
		if res.OK() {
			st.Phase = state.PhasePrechecked
			st.LastError = ""
		} else {
			st.Phase = state.PhaseFailed
			st.LastError = "candidate precheck failed: " + res.Error
		}
		return nil
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     res.OK(),
		"slot":   slot,
		"result": res,
		"state":  updated,
	})
}

func (s *Server) handleSwitchDryRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "E_METHOD", "POST required")
		return
	}
	_, gen, ok := s.parseMutationHeaders(w, r)
	if !ok {
		return
	}
	req, ok := decodeSlotRequest(w, r)
	if !ok {
		return
	}
	slot, _, ok := s.resolveSlot(w, req.Slot)
	if !ok {
		return
	}
	st, err := s.Store.Load()
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if st.Generation != gen {
		writeGenerationMismatch(w, st.Generation, gen)
		return
	}
	reasons := dryRunReasons(st, slot)
	writeJSON(w, http.StatusOK, map[string]any{
		"dry_run":         true,
		"eligible":        len(reasons) == 0,
		"from_slot":       st.ActiveSlot,
		"to_slot":         slot,
		"reasons":         reasons,
		"traffic_changed": false,
		"state":           st,
	})
}

func dryRunReasons(st *state.State, slot state.Slot) []string {
	reasons := []string{}
	if !st.TakenOver {
		reasons = append(reasons, "gateway_not_taken_over")
	}
	if st.ActiveSlot == slot {
		reasons = append(reasons, "slot_already_active")
	}
	rec := st.Slots[slot]
	if rec == nil {
		reasons = append(reasons, "unknown_slot")
		return reasons
	}
	if rec.Health.CheckedAt.IsZero() {
		reasons = append(reasons, "no_precheck_evidence")
	}
	if !rec.Health.OK {
		reasons = append(reasons, "candidate_not_ready")
	}
	// T-1269：候选必须是明确的只读/不启后台模式，且不得持有 writer lease。
	// 缺少字段（旧内核或未启用 writer 模式）同样视为不满足，不允许切流。
	if rec.Health.WriteMode != "read_only" {
		reasons = append(reasons, "candidate_not_read_only")
	}
	if rec.Health.BackgroundTasks != "disabled" {
		reasons = append(reasons, "candidate_background_tasks_enabled")
	}
	if rec.Health.WriterLeaseHeld {
		reasons = append(reasons, "candidate_holds_writer_lease")
	}
	if rec.Health.DataIdentity == "" {
		reasons = append(reasons, "missing_data_identity")
	}
	return reasons
}

func (s *Server) handleRollback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "E_METHOD", "POST required")
		return
	}
	opID, gen, ok := s.parseMutationHeaders(w, r)
	if !ok {
		return
	}
	req, ok := decodeSlotRequestAllowEmpty(w, r)
	if !ok {
		return
	}
	st, err := s.Store.Load()
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if st.Generation != gen {
		writeGenerationMismatch(w, st.Generation, gen)
		return
	}
	target := state.Slot(req.Slot)
	if target == "" && st.Rollback != nil {
		target = st.Rollback.ActiveSlot
	}
	if target == "" {
		target = st.ActiveSlot
	}
	if target != "" {
		if _, _, ok := s.resolveSlot(w, string(target)); !ok {
			return
		}
	}
	if st.TakenOver {
		// Traffic switching is implemented in B3; refuse rather than pretend.
		writeErr(w, http.StatusNotImplemented, "E_SWITCH_NOT_IMPLEMENTED_B1", "rollback of live traffic is not implemented in B1; gateway is taken over")
		return
	}
	updated, err := s.Store.Mutate(&gen, opID, func(st *state.State) error {
		st.Phase = state.PhaseRolledBack
		st.LastError = ""
		st.Rollback = nil
		st.Draining = nil
		return nil
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"rolled_back":     false,
		"traffic_changed": false,
		"reason":          "gateway_not_taken_over",
		"target_slot":     target,
		"state":           updated,
	})
}

func (s *Server) handleSwitchNotImplemented(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "E_METHOD", "POST required")
		return
	}
	if _, _, ok := s.parseMutationHeaders(w, r); !ok {
		return
	}
	writeErr(w, http.StatusNotImplemented, "E_SWITCH_NOT_IMPLEMENTED_B1", "traffic switching is not implemented in B1; this card only provides the gateway/control state skeleton")
}

func (s *Server) handleTakeoverNotImplemented(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "E_METHOD", "POST required")
		return
	}
	if _, _, ok := s.parseMutationHeaders(w, r); !ok {
		return
	}
	writeErr(w, http.StatusNotImplemented, "E_TAKEOVER_NOT_IMPLEMENTED_B1", "first takeover is a controlled maintenance step and is not implemented in B1")
}

func (s *Server) parseMutationHeaders(w http.ResponseWriter, r *http.Request) (string, uint64, bool) {
	ct := r.Header.Get("Content-Type")
	if ct != "" && !strings.HasPrefix(strings.ToLower(ct), "application/json") {
		writeErr(w, http.StatusUnsupportedMediaType, "E_CONTENT_TYPE", "application/json required")
		return "", 0, false
	}
	opID := strings.TrimSpace(r.Header.Get(HeaderOperation))
	if opID == "" {
		writeErr(w, http.StatusBadRequest, "E_OPERATION_ID_REQUIRED", HeaderOperation+" header is required")
		return "", 0, false
	}
	if !opIDPattern.MatchString(opID) {
		writeErr(w, http.StatusBadRequest, "E_OPERATION_ID_INVALID", "operation id must match [A-Za-z0-9][A-Za-z0-9._-]{0,63}")
		return "", 0, false
	}
	rawGen := strings.TrimSpace(r.Header.Get(HeaderGeneration))
	if rawGen == "" {
		writeErr(w, http.StatusBadRequest, "E_GENERATION_REQUIRED", HeaderGeneration+" header is required")
		return "", 0, false
	}
	gen, err := strconv.ParseUint(rawGen, 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "E_GENERATION_INVALID", "generation must be an unsigned integer")
		return "", 0, false
	}
	return opID, gen, true
}

func (s *Server) resolveSlot(w http.ResponseWriter, raw string) (state.Slot, string, bool) {
	slot := state.Slot(strings.TrimSpace(raw))
	if !slot.Valid() {
		writeErr(w, http.StatusBadRequest, "E_SLOT_INVALID", "slot must be blue or green")
		return "", "", false
	}
	upstream, ok := s.Slots[slot]
	if !ok || upstream == "" {
		writeErr(w, http.StatusInternalServerError, "E_SLOT_CONFIG", "slot is not configured")
		return "", "", false
	}
	return slot, upstream, true
}

func decodeSlotRequest(w http.ResponseWriter, r *http.Request) (slotRequest, bool) {
	var req slotRequest
	if !decodeStrictJSON(w, r, &req) {
		return req, false
	}
	if strings.TrimSpace(req.Slot) == "" {
		writeErr(w, http.StatusBadRequest, "E_SLOT_REQUIRED", "slot is required (blue|green)")
		return req, false
	}
	return req, true
}

func decodeSlotRequestAllowEmpty(w http.ResponseWriter, r *http.Request) (slotRequest, bool) {
	var req slotRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, maxControlBodyBytes+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "E_BODY", "failed to read request body")
		return req, false
	}
	if len(body) > maxControlBodyBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "E_BODY_TOO_LARGE", "control request body too large")
		return req, false
	}
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" || trimmed == "{}" {
		return req, true
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "E_BODY_INVALID", "invalid JSON body")
		return req, false
	}
	if dec.More() {
		writeErr(w, http.StatusBadRequest, "E_BODY_INVALID", "trailing JSON data")
		return req, false
	}
	return req, true
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxControlBodyBytes+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "E_BODY", "failed to read request body")
		return false
	}
	if len(body) > maxControlBodyBytes {
		writeErr(w, http.StatusRequestEntityTooLarge, "E_BODY_TOO_LARGE", "control request body too large")
		return false
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeErr(w, http.StatusBadRequest, "E_BODY_INVALID", "invalid JSON body")
		return false
	}
	if dec.More() {
		writeErr(w, http.StatusBadRequest, "E_BODY_INVALID", "trailing JSON data")
		return false
	}
	return true
}

func (s *Server) writeStoreError(w http.ResponseWriter, err error) {
	var opErr *state.OperationError
	if errors.As(err, &opErr) {
		switch opErr.Code {
		case "E_GENERATION_MISMATCH", "E_DUPLICATE_OPERATION", "E_BUSY", "E_SLOT_UPSTREAM_MISMATCH":
			writeErr(w, http.StatusConflict, opErr.Code, opErr.Error())
			return
		}
	}
	if errors.Is(err, state.ErrGenerationMismatch) || errors.Is(err, state.ErrDuplicateOperation) || errors.Is(err, state.ErrBusy) {
		writeErr(w, http.StatusConflict, "E_CONFLICT", err.Error())
		return
	}
	writeErr(w, http.StatusInternalServerError, "E_STATE", "gateway state operation failed")
}

func writeGenerationMismatch(w http.ResponseWriter, current, got uint64) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error":              fmt.Sprintf("generation mismatch: got %d, current %d", got, current),
		"code":               "E_GENERATION_MISMATCH",
		"current_generation": current,
	})
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg, "code": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
