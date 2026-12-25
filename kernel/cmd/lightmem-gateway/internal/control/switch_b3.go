package control

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/proxy"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/state"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/switchover"
)

const (
	defaultDrainTimeout   = 30 * time.Second
	defaultHandoffTimeout = 15 * time.Second
	defaultStopTimeout    = 10 * time.Second
	defaultPollInterval   = 20 * time.Millisecond
)

type switchRequest struct {
	Slot             string `json:"slot"`
	ExpectedVersion  string `json:"expected_version,omitempty"`
	DrainTimeoutMS   int    `json:"drain_timeout_ms,omitempty"`
	HandoffTimeoutMS int    `json:"handoff_timeout_ms,omitempty"`
	StopTimeoutMS    int    `json:"stop_timeout_ms,omitempty"`
}

type takeoverRequest struct {
	Slot                     string `json:"slot"`
	ExpectedVersion          string `json:"expected_version,omitempty"`
	ConfirmMaintenanceWindow bool   `json:"confirm_maintenance_window"`
}

func (s *Server) drainTimeout(ms int) time.Duration {
	if ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	if s.DrainTimeout > 0 {
		return s.DrainTimeout
	}
	return defaultDrainTimeout
}

func (s *Server) handoffTimeout(ms int) time.Duration {
	if ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	if s.HandoffTimeout > 0 {
		return s.HandoffTimeout
	}
	return defaultHandoffTimeout
}

func (s *Server) stopTimeout(ms int) time.Duration {
	if ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	if s.StopTimeout > 0 {
		return s.StopTimeout
	}
	return defaultStopTimeout
}

func (s *Server) pollInterval() time.Duration {
	if s.PollInterval > 0 {
		return s.PollInterval
	}
	return defaultPollInterval
}

func (s *Server) expectedVersion(requested string) string {
	if strings.TrimSpace(requested) != "" {
		return strings.TrimSpace(requested)
	}
	return strings.TrimSpace(s.ExpectedVersion)
}

func toStateChecks(checks []switchover.Check) []state.SwitchCheck {
	out := make([]state.SwitchCheck, 0, len(checks))
	for _, c := range checks {
		out = append(out, state.SwitchCheck{Name: c.Name, OK: c.OK, Detail: c.Detail})
	}
	return out
}

func applyEvidenceHealth(rec *state.SlotRecord, ev switchover.Evidence, now time.Time) {
	if rec == nil {
		return
	}
	h := state.Health{
		CheckedAt:       now,
		OK:              ev.OK,
		Version:         ev.Version,
		WriteMode:       ev.WriteMode,
		BackgroundTasks: ev.BackgroundTasks,
		WriterRole:      ev.WriterRole,
		WriterLeaseHeld: ev.WriterLeaseHeld,
		DataIdentity:    ev.DataIdentity,
	}
	if ev.OK {
		h.HealthzStatus = "ok"
		h.Livez = true
		h.Readyz = true
	} else {
		h.Error = ev.FirstError()
	}
	rec.Health = h
}

func (s *Server) waitPostHandoff(ctx context.Context, oldUp, newUp, expected string, slot state.Slot, timeout time.Duration) (switchover.Evidence, error) {
	deadline := time.Now().Add(timeout)
	var last switchover.Evidence
	var lastErr error
	for {
		ev := s.Validator.ValidatePostHandoff(ctx, oldUp, newUp, expected, slot)
		last = ev
		if ev.OK {
			return ev, nil
		}
		lastErr = errors.New(ev.FirstError())
		if !time.Now().Before(deadline) {
			return last, fmt.Errorf("handoff not verified within %s: %w", timeout, lastErr)
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(s.pollInterval()):
		}
	}
}

func (s *Server) handleSwitch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "E_METHOD", "POST required")
		return
	}
	opID, gen, ok := s.parseMutationHeaders(w, r)
	if !ok {
		return
	}
	var req switchRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}
	slot, newUp, ok := s.resolveSlot(w, req.Slot)
	if !ok {
		return
	}
	expected := s.expectedVersion(req.ExpectedVersion)
	if expected == "" {
		writeErr(w, http.StatusBadRequest, "E_EXPECTED_VERSION_REQUIRED", "expected_version is required (body or gateway --expected-version)")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	st, err := s.Store.Load()
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if st.Generation != gen {
		writeGenerationMismatch(w, st.Generation, gen)
		return
	}
	if !st.TakenOver || !st.ActiveSlot.Valid() {
		writeErr(w, http.StatusConflict, "E_NOT_TAKEN_OVER", "gateway has not taken over traffic; use the explicit maintenance-window takeover first")
		return
	}
	if st.ActiveSlot == slot {
		writeErr(w, http.StatusConflict, "E_SLOT_ALREADY_ACTIVE", "target slot is already active")
		return
	}
	oldSlot := st.ActiveSlot
	oldUp := s.Slots[oldSlot]
	if oldUp == "" {
		writeErr(w, http.StatusInternalServerError, "E_SLOT_CONFIG", "active slot is not configured")
		return
	}
	if s.Router == nil || s.Validator == nil {
		writeErr(w, http.StatusServiceUnavailable, "E_SWITCH_NOT_CONFIGURED", "switch validator/router is not configured")
		return
	}

	started := time.Now().UTC()
	pre := s.Validator.ValidatePre(r.Context(), oldUp, newUp, expected, slot)
	if !pre.OK {
		msg := "switch precheck failed: " + pre.FirstError()
		updated, merr := s.Store.Mutate(&gen, opID, func(st *state.State) error {
			now := time.Now().UTC()
			st.Phase = state.PhaseFailed
			st.LastError = msg
			applyEvidenceHealth(st.Slots[slot], pre, now)
			ev := &state.SwitchEvidence{
				Kind: "switch", OperationID: opID, FromSlot: oldSlot, ToSlot: slot,
				ExpectedVersion: expected, Version: pre.Version, DataIdentity: pre.DataIdentity,
				StartedAt: started, FinishedAt: now, DurationMS: now.Sub(started).Milliseconds(),
				Checks: toStateChecks(pre.Checks), Error: msg,
			}
			st.LastSwitch = ev
			return nil
		})
		if merr != nil {
			s.writeStoreError(w, merr)
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"switched": false, "traffic_changed": false, "code": "E_PRECHECK_FAILED",
			"error": msg, "evidence": pre, "state": updated,
		})
		return
	}

	switching, err := s.Store.Mutate(&gen, opID, func(st *state.State) error {
		st.Phase = state.PhaseSwitching
		st.LastError = ""
		now := time.Now().UTC()
		applyEvidenceHealth(st.Slots[slot], pre, now)
		if rec := st.Slots[slot]; rec != nil {
			rec.Role = "candidate"
		}
		st.LastSwitch = &state.SwitchEvidence{
			Kind: "switch", OperationID: opID, FromSlot: oldSlot, ToSlot: slot,
			ExpectedVersion: expected, Version: pre.Version, DataIdentity: pre.DataIdentity,
			StartedAt: started, Checks: toStateChecks(pre.Checks),
		}
		return nil
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	curGen := switching.Generation

	handoffTimeout := s.handoffTimeout(req.HandoffTimeoutMS)
	drainTimeout := s.drainTimeout(req.DrainTimeoutMS)
	stopTimeout := s.stopTimeout(req.StopTimeoutMS)
	// B5: the write-drain wait and the post-handoff validation wait are each
	// bounded by handoffTimeout, so the overall deadline allows both.
	execCtx, cancel := context.WithTimeout(context.Background(), 2*handoffTimeout+drainTimeout+stopTimeout+5*time.Second)
	defer cancel()
	warnings := []string{}

	// B5 write-handoff coordination: close the gateway write gate BEFORE the
	// old writer is quiesced. While the gate is closed new write requests are
	// held in a bounded queue at the gateway (never sent to the read-only old
	// slot, never replayed); reads and read-only POSTs keep flowing. The gate
	// is reopened after traffic is switched to the new writer, or on any
	// failure path (deferred) so held requests are dispatched exactly once to
	// whichever slot is then active.
	s.Router.CloseWriteGate()
	writeGateHeld := true
	releaseWriteGate := func() {
		if writeGateHeld {
			s.Router.OpenWriteGate()
			writeGateHeld = false
		}
	}
	defer releaseWriteGate()
	writeDrainStarted := time.Now()
	wdCtx, wdCancel := context.WithTimeout(execCtx, handoffTimeout)
	writeDrainErr := s.Router.WaitWriteInflight(wdCtx, oldSlot)
	wdCancel()
	writeDrainMS := time.Since(writeDrainStarted).Milliseconds()
	if writeDrainErr != nil {
		// Abort BEFORE quiescing: the old slot keeps its writer ownership and
		// stays writable, and the gate reopens so held writes are accepted.
		msg := "switch aborted before quiesce: in-flight writes on old slot did not finish within " + handoffTimeout.String() + ": " + writeDrainErr.Error()
		warnings = append(warnings, "old slot was not quiesced; it remains active and writable")
		now := time.Now().UTC()
		updated, merr := s.Store.Mutate(nil, "", func(st *state.State) error {
			st.Phase = state.PhaseFailed
			st.ActiveSlot = oldSlot
			st.LastError = msg
			if st.LastSwitch != nil {
				st.LastSwitch.FinishedAt = now
				st.LastSwitch.DurationMS = now.Sub(started).Milliseconds()
				st.LastSwitch.WriteDrainMS = writeDrainMS
				st.LastSwitch.WriteHeldPeak = s.Router.PeakHeldWrites()
				st.LastSwitch.Warnings = append(st.LastSwitch.Warnings, warnings...)
				st.LastSwitch.Error = msg
			}
			return nil
		})
		if merr != nil {
			warnings = append(warnings, "persist failure: "+merr.Error())
			updated = switching
		}
		writeJSON(w, http.StatusGatewayTimeout, map[string]any{
			"switched": false, "traffic_changed": false, "code": "E_WRITE_DRAIN_TIMEOUT",
			"error": msg, "to_slot": slot, "from_slot": oldSlot,
			"write_drain_ms": writeDrainMS, "evidence": updated.LastSwitch, "state": updated,
		})
		return
	}

	oldQuiesced := false
	var post switchover.Evidence
	var handoffErr error
	if s.Quiesce != nil {
		if err := s.Quiesce(execCtx, oldSlot); err != nil {
			handoffErr = fmt.Errorf("quiesce old slot %s: %w", oldSlot, err)
		} else {
			oldQuiesced = true
		}
	}
	if handoffErr == nil {
		post, handoffErr = s.waitPostHandoff(execCtx, oldUp, newUp, expected, slot, handoffTimeout)
	}
	if handoffErr != nil {
		if oldQuiesced {
			warnings = append(warnings, "old slot was already quiesced; writer recovery may be required")
		}
		if s.Quiesce != nil {
			if qerr := s.Quiesce(execCtx, slot); qerr != nil {
				warnings = append(warnings, "best-effort candidate quiesce: "+qerr.Error())
			}
		}
		msg := "switch handoff failed: " + handoffErr.Error()
		now := time.Now().UTC()
		updated, merr := s.Store.Mutate(nil, "", func(st *state.State) error {
			st.Phase = state.PhaseFailed
			st.ActiveSlot = oldSlot
			st.LastError = msg
			if st.LastSwitch != nil {
				st.LastSwitch.FinishedAt = now
				st.LastSwitch.DurationMS = now.Sub(started).Milliseconds()
				st.LastSwitch.PostChecks = toStateChecks(post.Checks)
				st.LastSwitch.WriteDrainMS = writeDrainMS
				st.LastSwitch.WriteHeldPeak = s.Router.PeakHeldWrites()
				st.LastSwitch.Warnings = append(st.LastSwitch.Warnings, warnings...)
				st.LastSwitch.Error = msg
			}
			return nil
		})
		if merr != nil {
			// Persisting failure evidence must not hide the handoff error.
			warnings = append(warnings, "persist failure: "+merr.Error())
			updated = switching
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"switched": false, "traffic_changed": false, "code": "E_SWITCH_HANDOFF_FAILED",
			"error": msg, "to_slot": slot, "from_slot": oldSlot,
			"post_evidence": post, "evidence": updated.LastSwitch, "state": updated,
		})
		return
	}

	if err := s.Router.SetActive(true, slot); err != nil {
		updated, _ := s.Store.Mutate(nil, "", func(st *state.State) error {
			st.Phase = state.PhaseFailed
			st.ActiveSlot = oldSlot
			st.LastError = "router switch failed: " + err.Error()
			return nil
		})
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"switched": false, "traffic_changed": false, "code": "E_ROUTER_SWITCH_FAILED",
			"error": err.Error(), "state": updated,
		})
		return
	}
	releaseWriteGate()
	switchedAt := time.Now().UTC()
	inflightAtSwitch := s.Router.Inflight(oldSlot)
	drainingState, err := s.Store.Mutate(nil, "", func(st *state.State) error {
		st.ActiveSlot = slot
		st.Phase = state.PhaseDraining
		st.LastError = ""
		st.Rollback = &state.RollbackPoint{
			Generation: curGen, ActiveSlot: oldSlot, OperationID: opID,
			Reason: "blue/green switch", CreatedAt: switchedAt,
		}
		st.Draining = &state.DrainState{
			Slot: oldSlot, StartedAt: switchedAt, Deadline: switchedAt.Add(drainTimeout),
			Inflight: inflightAtSwitch, InflightAtStart: inflightAtSwitch,
		}
		if rec := st.Slots[slot]; rec != nil {
			rec.Role = "active"
			applyEvidenceHealth(rec, post, switchedAt)
		}
		if rec := st.Slots[oldSlot]; rec != nil {
			rec.Role = "draining"
			rec.Draining = true
		}
		if st.LastSwitch != nil {
			st.LastSwitch.PostChecks = toStateChecks(post.Checks)
		}
		return nil
	})
	if err != nil {
		_ = s.Router.SetActive(true, oldSlot)
		s.writeStoreError(w, err)
		return
	}
	_ = drainingState

	drainErr := s.Router.DrainSlot(execCtx, oldSlot, drainTimeout)
	drainFinished := time.Now().UTC()
	drainMS := drainFinished.Sub(switchedAt).Milliseconds()
	if drainErr != nil {
		_ = s.Router.SetActive(true, oldSlot)
		if s.Quiesce != nil {
			if qerr := s.Quiesce(execCtx, slot); qerr != nil {
				warnings = append(warnings, "rollback candidate quiesce: "+qerr.Error())
			}
		}
		warnings = append(warnings, "traffic returned to old slot; old writer ownership requires external restoration after handoff")
		msg := "switch drain failed, traffic returned to old slot: " + drainErr.Error()
		updated, merr := s.Store.Mutate(nil, "", func(st *state.State) error {
			st.ActiveSlot = oldSlot
			st.Phase = state.PhaseRolledBack
			st.LastError = msg
			st.Draining = &state.DrainState{
				Slot: oldSlot, StartedAt: switchedAt, Deadline: switchedAt.Add(drainTimeout),
				Inflight: inflightAtSwitch, InflightAtStart: inflightAtSwitch,
				DurationMS: drainMS, Completed: false, Error: drainErr.Error(),
			}
			if rec := st.Slots[oldSlot]; rec != nil {
				rec.Role = "active"
				rec.Draining = false
			}
			if rec := st.Slots[slot]; rec != nil {
				rec.Role = "standby"
				rec.Draining = false
			}
			if st.LastSwitch != nil {
				st.LastSwitch.FinishedAt = drainFinished
				st.LastSwitch.DurationMS = drainFinished.Sub(started).Milliseconds()
				st.LastSwitch.WriteDrainMS = writeDrainMS
				st.LastSwitch.WriteHeldPeak = s.Router.PeakHeldWrites()
				st.LastSwitch.DrainMS = drainMS
				st.LastSwitch.DrainInflight = inflightAtSwitch
				st.LastSwitch.RolledBack = true
				st.LastSwitch.Warnings = append(st.LastSwitch.Warnings, warnings...)
				st.LastSwitch.Error = msg
			}
			return nil
		})
		if merr != nil {
			warnings = append(warnings, "persist failure: "+merr.Error())
			updated = switching
		}
		status := http.StatusInternalServerError
		code := "E_DRAIN_FAILED"
		if errors.Is(drainErr, proxy.ErrDrainTimeout) {
			status = http.StatusGatewayTimeout
			code = "E_DRAIN_TIMEOUT"
		}
		writeJSON(w, status, map[string]any{
			"switched": false, "traffic_changed": false, "rolled_back": true,
			"code": code, "error": msg, "from_slot": oldSlot, "to_slot": slot,
			"drain_inflight": inflightAtSwitch, "evidence": updated.LastSwitch, "state": updated,
		})
		return
	}

	oldStopped := false
	if s.StopOld != nil {
		stopCtx, stopCancel := context.WithTimeout(execCtx, stopTimeout)
		err := s.StopOld(stopCtx, oldSlot)
		stopCancel()
		if err != nil {
			warnings = append(warnings, "old process stop failed: "+err.Error())
		} else {
			oldStopped = true
		}
	} else {
		warnings = append(warnings, "old process stop hook not configured; old process left running")
	}

	finished := time.Now().UTC()
	updated, err := s.Store.Mutate(nil, "", func(st *state.State) error {
		st.ActiveSlot = slot
		st.Phase = state.PhaseSwitched
		st.LastError = ""
		st.Draining = &state.DrainState{
			Slot: oldSlot, StartedAt: switchedAt, Deadline: switchedAt.Add(drainTimeout),
			Inflight: inflightAtSwitch, InflightAtStart: inflightAtSwitch,
			DurationMS: drainMS, Completed: true,
		}
		if rec := st.Slots[slot]; rec != nil {
			rec.Role = "active"
		}
		if rec := st.Slots[oldSlot]; rec != nil {
			rec.Role = "standby"
			rec.Draining = false
		}
		if st.Rollback != nil && st.Rollback.ActiveSlot != oldSlot {
			st.Rollback.ActiveSlot = oldSlot
		}
		if st.LastSwitch != nil {
			st.LastSwitch.FinishedAt = finished
			st.LastSwitch.DurationMS = finished.Sub(started).Milliseconds()
			st.LastSwitch.WriteDrainMS = writeDrainMS
			st.LastSwitch.WriteHeldPeak = s.Router.PeakHeldWrites()
			st.LastSwitch.DrainMS = drainMS
			st.LastSwitch.DrainInflight = inflightAtSwitch
			st.LastSwitch.OldStopped = oldStopped
			st.LastSwitch.Warnings = append(st.LastSwitch.Warnings, warnings...)
			st.LastSwitch.Error = ""
		}
		return nil
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"switched": true, "traffic_changed": true, "from_slot": oldSlot, "to_slot": slot,
		"drain_inflight": inflightAtSwitch, "drain_ms": drainMS, "old_stopped": oldStopped,
		"warnings": warnings, "evidence": updated.LastSwitch, "state": updated,
	})
}

func (s *Server) handleTakeover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "E_METHOD", "POST required")
		return
	}
	opID, gen, ok := s.parseMutationHeaders(w, r)
	if !ok {
		return
	}
	var req takeoverRequest
	if !decodeStrictJSON(w, r, &req) {
		return
	}
	if !req.ConfirmMaintenanceWindow {
		writeErr(w, http.StatusBadRequest, "E_MAINTENANCE_WINDOW_REQUIRED", "first takeover requires confirm_maintenance_window=true (one-time maintenance window; no zero-downtime claim)")
		return
	}
	expected := s.expectedVersion(req.ExpectedVersion)
	if expected == "" {
		writeErr(w, http.StatusBadRequest, "E_EXPECTED_VERSION_REQUIRED", "expected_version is required (body or gateway --expected-version)")
		return
	}
	slot, upstream, ok := s.resolveSlot(w, req.Slot)
	if !ok {
		return
	}
	if s.Router == nil || s.Validator == nil {
		writeErr(w, http.StatusServiceUnavailable, "E_SWITCH_NOT_CONFIGURED", "switch validator/router is not configured")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.Store.Load()
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if st.Generation != gen {
		writeGenerationMismatch(w, st.Generation, gen)
		return
	}
	if st.TakenOver {
		writeErr(w, http.StatusConflict, "E_ALREADY_TAKEN_OVER", "gateway already took over traffic; use /control/v1/switch")
		return
	}
	started := time.Now().UTC()
	ev := s.Validator.ValidateTakeover(r.Context(), upstream, expected, slot)
	if !ev.OK {
		msg := "takeover precheck failed: " + ev.FirstError()
		updated, merr := s.Store.Mutate(&gen, opID, func(st *state.State) error {
			now := time.Now().UTC()
			st.Phase = state.PhaseFailed
			st.LastError = msg
			applyEvidenceHealth(st.Slots[slot], ev, now)
			st.LastSwitch = &state.SwitchEvidence{
				Kind: "takeover", OperationID: opID, ToSlot: slot,
				ExpectedVersion: expected, Version: ev.Version, DataIdentity: ev.DataIdentity,
				StartedAt: started, FinishedAt: now, DurationMS: now.Sub(started).Milliseconds(),
				Checks: toStateChecks(ev.Checks), Error: msg,
			}
			return nil
		})
		if merr != nil {
			s.writeStoreError(w, merr)
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"taken_over": false, "traffic_changed": false, "code": "E_TAKEOVER_PRECHECK_FAILED",
			"error": msg, "evidence": ev, "state": updated,
		})
		return
	}
	if err := s.Router.SetActive(true, slot); err != nil {
		writeErr(w, http.StatusInternalServerError, "E_ROUTER_SWITCH_FAILED", "failed to activate slot")
		return
	}
	finished := time.Now().UTC()
	updated, err := s.Store.Mutate(&gen, opID, func(st *state.State) error {
		st.TakenOver = true
		st.ActiveSlot = slot
		st.Phase = state.PhaseTakenOver
		st.LastError = ""
		st.Rollback = nil
		applyEvidenceHealth(st.Slots[slot], ev, finished)
		for name, rec := range st.Slots {
			if name == slot {
				rec.Role = "active"
			} else {
				rec.Role = "standby"
			}
		}
		st.LastSwitch = &state.SwitchEvidence{
			Kind: "takeover", OperationID: opID, ToSlot: slot,
			ExpectedVersion: expected, Version: ev.Version, DataIdentity: ev.DataIdentity,
			StartedAt: started, FinishedAt: finished, DurationMS: finished.Sub(started).Milliseconds(),
			Checks: toStateChecks(ev.Checks),
		}
		return nil
	})
	if err != nil {
		_ = s.Router.SetActive(false, "")
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"taken_over": true, "traffic_changed": true, "slot": slot, "evidence": ev, "state": updated,
	})
}

func (s *Server) handleLiveRollback(w http.ResponseWriter, r *http.Request, opID string, gen uint64, target state.Slot) {
	if s.Router == nil || s.Validator == nil {
		writeErr(w, http.StatusServiceUnavailable, "E_SWITCH_NOT_CONFIGURED", "rollback validator/router is not configured")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	st, err := s.Store.Load()
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	if st.Generation != gen {
		writeGenerationMismatch(w, st.Generation, gen)
		return
	}
	if !st.TakenOver || !st.ActiveSlot.Valid() {
		writeErr(w, http.StatusConflict, "E_NOT_TAKEN_OVER", "gateway is not taken over")
		return
	}
	current := st.ActiveSlot
	if target == "" || !target.Valid() || target == current {
		writeErr(w, http.StatusConflict, "E_ROLLBACK_TARGET_INVALID", "rollback target is missing or already active")
		return
	}
	targetUp := s.Slots[target]
	currentUp := s.Slots[current]
	if targetUp == "" || currentUp == "" {
		writeErr(w, http.StatusInternalServerError, "E_SLOT_CONFIG", "rollback slot is not configured")
		return
	}
	expectIdentity := ""
	if rec := st.Slots[current]; rec != nil {
		expectIdentity = rec.Health.DataIdentity
	}
	started := time.Now().UTC()
	ev := s.Validator.ValidateRollback(r.Context(), targetUp, expectIdentity, target)
	if !ev.OK {
		msg := "rollback target validation failed: " + ev.FirstError()
		updated, merr := s.Store.Mutate(&gen, opID, func(st *state.State) error {
			now := time.Now().UTC()
			st.Phase = state.PhaseFailed
			st.LastError = msg
			st.LastSwitch = &state.SwitchEvidence{
				Kind: "rollback", OperationID: opID, FromSlot: current, ToSlot: target,
				Version: ev.Version, DataIdentity: ev.DataIdentity, StartedAt: started, FinishedAt: now,
				DurationMS: now.Sub(started).Milliseconds(), Checks: toStateChecks(ev.Checks), Error: msg,
			}
			return nil
		})
		if merr != nil {
			s.writeStoreError(w, merr)
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{
			"rolled_back": false, "traffic_changed": false, "code": "E_ROLLBACK_TARGET_UNHEALTHY",
			"error": msg, "evidence": ev, "state": updated,
		})
		return
	}

	switching, err := s.Store.Mutate(&gen, opID, func(st *state.State) error {
		st.Phase = state.PhaseSwitching
		st.LastError = ""
		st.LastSwitch = &state.SwitchEvidence{
			Kind: "rollback", OperationID: opID, FromSlot: current, ToSlot: target,
			Version: ev.Version, DataIdentity: ev.DataIdentity, StartedAt: started,
			Checks: toStateChecks(ev.Checks),
		}
		return nil
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	handoffTimeout := s.handoffTimeout(0)
	drainTimeout := s.drainTimeout(0)
	stopTimeout := s.stopTimeout(0)
	// B5: write-drain wait and post-handoff promotion wait are each bounded by
	// handoffTimeout, so the overall deadline allows both.
	execCtx, cancel := context.WithTimeout(context.Background(), 2*handoffTimeout+drainTimeout+stopTimeout+5*time.Second)
	defer cancel()
	warnings := []string{}

	// B5: same write-path coordination as /control/v1/switch. Close the write
	// gate and let in-flight writes on the current writer finish before it is
	// quiesced; held writes are released exactly once after the target slot
	// has been promoted writable and traffic has been switched to it.
	s.Router.CloseWriteGate()
	writeGateHeld := true
	releaseWriteGate := func() {
		if writeGateHeld {
			s.Router.OpenWriteGate()
			writeGateHeld = false
		}
	}
	defer releaseWriteGate()
	writeDrainStarted := time.Now()
	wdCtx, wdCancel := context.WithTimeout(execCtx, handoffTimeout)
	writeDrainErr := s.Router.WaitWriteInflight(wdCtx, current)
	wdCancel()
	writeDrainMS := time.Since(writeDrainStarted).Milliseconds()
	if writeDrainErr != nil {
		msg := "rollback aborted before quiesce: in-flight writes on current slot did not finish within " + handoffTimeout.String() + ": " + writeDrainErr.Error()
		warnings = append(warnings, "current slot was not quiesced; it remains active and writable")
		now := time.Now().UTC()
		updated, merr := s.Store.Mutate(nil, "", func(st *state.State) error {
			st.Phase = state.PhaseFailed
			st.ActiveSlot = current
			st.LastError = msg
			if st.LastSwitch != nil {
				st.LastSwitch.FinishedAt = now
				st.LastSwitch.DurationMS = now.Sub(started).Milliseconds()
				st.LastSwitch.WriteDrainMS = writeDrainMS
				st.LastSwitch.WriteHeldPeak = s.Router.PeakHeldWrites()
				st.LastSwitch.Warnings = append(st.LastSwitch.Warnings, warnings...)
				st.LastSwitch.Error = msg
			}
			return nil
		})
		if merr != nil {
			warnings = append(warnings, "persist failure: "+merr.Error())
			updated = switching
		}
		writeJSON(w, http.StatusGatewayTimeout, map[string]any{
			"rolled_back": false, "traffic_changed": false, "code": "E_WRITE_DRAIN_TIMEOUT",
			"error": msg, "target_slot": target, "from_slot": current,
			"write_drain_ms": writeDrainMS, "evidence": updated.LastSwitch, "state": updated,
		})
		return
	}

	currentQuiesced := false
	if s.Quiesce != nil {
		if err := s.Quiesce(execCtx, current); err != nil {
			msg := "rollback failed: quiesce current slot " + string(current) + ": " + err.Error()
			warnings = append(warnings, "current slot quiesce failed; writer ownership may still be held by the current slot")
			now := time.Now().UTC()
			updated, merr := s.Store.Mutate(nil, "", func(st *state.State) error {
				st.Phase = state.PhaseFailed
				st.ActiveSlot = current
				st.LastError = msg
				if st.LastSwitch != nil {
					st.LastSwitch.FinishedAt = now
					st.LastSwitch.DurationMS = now.Sub(started).Milliseconds()
					st.LastSwitch.WriteDrainMS = writeDrainMS
					st.LastSwitch.WriteHeldPeak = s.Router.PeakHeldWrites()
					st.LastSwitch.Warnings = append(st.LastSwitch.Warnings, warnings...)
					st.LastSwitch.Error = msg
				}
				return nil
			})
			if merr != nil {
				warnings = append(warnings, "persist failure: "+merr.Error())
				updated = switching
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"rolled_back": false, "traffic_changed": false, "code": "E_ROLLBACK_HANDOFF_FAILED",
				"error": msg, "target_slot": target, "from_slot": current,
				"evidence": updated.LastSwitch, "state": updated,
			})
			return
		}
		currentQuiesced = true
	}

	// Wait until the rollback target is actually the promoted single writer
	// (writable, background tasks enabled, writer lease held) and the previous
	// writer is read-only with no lease. No traffic is switched until then.
	var post switchover.Evidence
	post, handoffErr := s.waitPostHandoff(execCtx, currentUp, targetUp, ev.Version, target, handoffTimeout)
	if handoffErr != nil {
		if currentQuiesced {
			warnings = append(warnings, "current slot was already quiesced; writer recovery may be required")
		}
		if s.Quiesce != nil {
			if qerr := s.Quiesce(execCtx, target); qerr != nil {
				warnings = append(warnings, "best-effort candidate quiesce: "+qerr.Error())
			}
		}
		msg := "rollback handoff failed: " + handoffErr.Error()
		now := time.Now().UTC()
		updated, merr := s.Store.Mutate(nil, "", func(st *state.State) error {
			st.Phase = state.PhaseFailed
			st.ActiveSlot = current
			st.LastError = msg
			if st.LastSwitch != nil {
				st.LastSwitch.FinishedAt = now
				st.LastSwitch.DurationMS = now.Sub(started).Milliseconds()
				st.LastSwitch.PostChecks = toStateChecks(post.Checks)
				st.LastSwitch.WriteDrainMS = writeDrainMS
				st.LastSwitch.WriteHeldPeak = s.Router.PeakHeldWrites()
				st.LastSwitch.Warnings = append(st.LastSwitch.Warnings, warnings...)
				st.LastSwitch.Error = msg
			}
			return nil
		})
		if merr != nil {
			warnings = append(warnings, "persist failure: "+merr.Error())
			updated = switching
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"rolled_back": false, "traffic_changed": false, "code": "E_ROLLBACK_HANDOFF_FAILED",
			"error": msg, "target_slot": target, "from_slot": current,
			"post_evidence": post, "evidence": updated.LastSwitch, "state": updated,
		})
		return
	}

	if err := s.Router.SetActive(true, target); err != nil {
		updated, _ := s.Store.Mutate(nil, "", func(st *state.State) error {
			st.Phase = state.PhaseFailed
			st.ActiveSlot = current
			st.LastError = "router switch failed: " + err.Error()
			return nil
		})
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"rolled_back": false, "traffic_changed": false, "code": "E_ROUTER_SWITCH_FAILED",
			"error": err.Error(), "state": updated,
		})
		return
	}
	releaseWriteGate()
	switchedAt := time.Now().UTC()
	inflight := s.Router.Inflight(current)
	_, err = s.Store.Mutate(nil, "", func(st *state.State) error {
		st.ActiveSlot = target
		st.Phase = state.PhaseDraining
		st.Draining = &state.DrainState{
			Slot: current, StartedAt: switchedAt, Deadline: switchedAt.Add(drainTimeout),
			Inflight: inflight, InflightAtStart: inflight,
		}
		if rec := st.Slots[target]; rec != nil {
			rec.Role = "active"
		}
		if rec := st.Slots[current]; rec != nil {
			rec.Role = "draining"
			rec.Draining = true
		}
		if st.LastSwitch != nil {
			st.LastSwitch.PostChecks = toStateChecks(post.Checks)
		}
		return nil
	})
	if err != nil {
		_ = s.Router.SetActive(true, current)
		s.writeStoreError(w, err)
		return
	}
	drainErr := s.Router.DrainSlot(execCtx, current, drainTimeout)
	drainFinished := time.Now().UTC()
	drainMS := drainFinished.Sub(switchedAt).Milliseconds()
	if drainErr != nil {
		_ = s.Router.SetActive(true, current)
		warnings = append(warnings, "traffic returned to previous slot; its writer ownership was already handed off and requires external restoration")
		msg := "rollback drain failed, traffic returned to previous slot: " + drainErr.Error()
		updated, merr := s.Store.Mutate(nil, "", func(st *state.State) error {
			st.ActiveSlot = current
			st.Phase = state.PhaseFailed
			st.LastError = msg
			st.Draining = &state.DrainState{
				Slot: current, StartedAt: switchedAt, Deadline: switchedAt.Add(drainTimeout),
				Inflight: inflight, InflightAtStart: inflight, DurationMS: drainMS, Error: drainErr.Error(),
			}
			if rec := st.Slots[current]; rec != nil {
				rec.Role = "active"
				rec.Draining = false
			}
			if rec := st.Slots[target]; rec != nil {
				rec.Role = "standby"
				rec.Draining = false
			}
			if st.LastSwitch != nil {
				st.LastSwitch.FinishedAt = drainFinished
				st.LastSwitch.DurationMS = drainFinished.Sub(started).Milliseconds()
				st.LastSwitch.WriteDrainMS = writeDrainMS
				st.LastSwitch.WriteHeldPeak = s.Router.PeakHeldWrites()
				st.LastSwitch.DrainMS = drainMS
				st.LastSwitch.DrainInflight = inflight
				st.LastSwitch.Warnings = append(st.LastSwitch.Warnings, warnings...)
				st.LastSwitch.Error = msg
			}
			return nil
		})
		if merr != nil {
			updated = switching
		}
		status := http.StatusInternalServerError
		code := "E_DRAIN_FAILED"
		if errors.Is(drainErr, proxy.ErrDrainTimeout) {
			status = http.StatusGatewayTimeout
			code = "E_DRAIN_TIMEOUT"
		}
		writeJSON(w, status, map[string]any{
			"rolled_back": false, "traffic_changed": false, "code": code, "error": msg,
			"evidence": updated.LastSwitch, "state": updated,
		})
		return
	}
	oldStopped := false
	if s.StopOld != nil {
		stopCtx, stopCancel := context.WithTimeout(execCtx, stopTimeout)
		err := s.StopOld(stopCtx, current)
		stopCancel()
		if err != nil {
			warnings = append(warnings, "previous active stop failed: "+err.Error())
		} else {
			oldStopped = true
		}
	} else {
		warnings = append(warnings, "previous active stop hook not configured; process left running")
	}
	finished := time.Now().UTC()
	updated, err := s.Store.Mutate(nil, "", func(st *state.State) error {
		st.ActiveSlot = target
		st.Phase = state.PhaseRolledBack
		st.LastError = ""
		st.Rollback = nil
		st.Draining = &state.DrainState{
			Slot: current, StartedAt: switchedAt, Deadline: switchedAt.Add(drainTimeout),
			Inflight: inflight, InflightAtStart: inflight, DurationMS: drainMS, Completed: true,
		}
		if rec := st.Slots[target]; rec != nil {
			rec.Role = "active"
			rec.Draining = false
			applyEvidenceHealth(rec, ev, finished)
		}
		if rec := st.Slots[current]; rec != nil {
			rec.Role = "standby"
			rec.Draining = false
		}
		if st.LastSwitch != nil {
			st.LastSwitch.FinishedAt = finished
			st.LastSwitch.DurationMS = finished.Sub(started).Milliseconds()
			st.LastSwitch.WriteDrainMS = writeDrainMS
			st.LastSwitch.WriteHeldPeak = s.Router.PeakHeldWrites()
			st.LastSwitch.DrainMS = drainMS
			st.LastSwitch.DrainInflight = inflight
			st.LastSwitch.OldStopped = oldStopped
			st.LastSwitch.Warnings = append(st.LastSwitch.Warnings, warnings...)
			st.LastSwitch.Error = ""
		}
		return nil
	})
	if err != nil {
		s.writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"rolled_back": true, "traffic_changed": true, "target_slot": target, "from_slot": current,
		"drain_inflight": inflight, "drain_ms": drainMS, "old_stopped": oldStopped,
		"warnings": warnings, "evidence": updated.LastSwitch, "state": updated,
	})
}
