// Package switchover implements candidate validation and process-ownership
// helpers for the blue/green traffic switch (card B3).
//
// Validation is strictly read-only: health/livez/readyz probes, an
// unauthorized-status check, an authorized GET /search sentinel query and an
// old-memory-readability comparison. It never writes to a candidate.
package switchover

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/check"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/state"
)

const (
	defaultTimeout     = 2 * time.Second
	maxSearchBodyBytes = 1 << 20
)

// Check is one auditable validation item.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Evidence is the result of validating one slot.
type Evidence struct {
	OK              bool       `json:"ok"`
	Slot            state.Slot `json:"slot,omitempty"`
	Version         string     `json:"version,omitempty"`
	DataIdentity    string     `json:"data_identity,omitempty"`
	WriteMode       string     `json:"write_mode,omitempty"`
	BackgroundTasks string     `json:"background_tasks,omitempty"`
	WriterRole      string     `json:"writer_role,omitempty"`
	WriterLeaseHeld bool       `json:"writer_lease_held,omitempty"`
	MemoryIDs       []string   `json:"memory_ids,omitempty"`
	Checks          []Check    `json:"checks,omitempty"`
	Error           string     `json:"error,omitempty"`
}

// FirstError returns a concise failure string; it never includes tokens or
// response bodies.
func (e Evidence) FirstError() string {
	if e.OK {
		return ""
	}
	for _, c := range e.Checks {
		if !c.OK {
			if c.Detail != "" {
				return c.Name + ": " + c.Detail
			}
			return c.Name
		}
	}
	if e.Error != "" {
		return e.Error
	}
	return "validation failed"
}

// SwitchValidator is the validation contract used by the control plane.
type SwitchValidator interface {
	ValidatePre(ctx context.Context, oldUpstream, candidateUpstream, expectedVersion string, slot state.Slot) Evidence
	ValidatePostHandoff(ctx context.Context, oldUpstream, candidateUpstream, expectedVersion string, slot state.Slot) Evidence
	ValidateTakeover(ctx context.Context, upstream, expectedVersion string, slot state.Slot) Evidence
	ValidateRollback(ctx context.Context, upstream, expectDataIdentity string, slot state.Slot) Evidence
}

// Validator is the default HTTP-based validator. Token/Tenant/Query are
// required for switch/takeover auth+sentinel checks; if any is missing those
// validations fail closed with probe_not_configured.
type Validator struct {
	Token            string
	Tenant           string
	Query            string
	Viewer           string
	Timeout          time.Duration
	RequireOldMemory bool
	ProbeFn          func(ctx context.Context, upstream string, opts check.Options) check.Result
}

func (v *Validator) timeout() time.Duration {
	if v != nil && v.Timeout > 0 {
		return v.Timeout
	}
	return defaultTimeout
}

func (v *Validator) probe(ctx context.Context, upstream string) check.Result {
	if v.ProbeFn != nil {
		return v.ProbeFn(ctx, upstream, check.Options{Timeout: v.timeout()})
	}
	return check.Probe(ctx, upstream, check.Options{Timeout: v.timeout()})
}

func (v *Validator) configured() (bool, string) {
	if v == nil {
		return false, "validator is nil"
	}
	switch {
	case strings.TrimSpace(v.Token) == "":
		return false, "agent probe token is not configured"
	case strings.TrimSpace(v.Tenant) == "":
		return false, "sentinel tenant is not configured"
	case strings.TrimSpace(v.Query) == "":
		return false, "sentinel query is not configured"
	}
	return true, ""
}

func probeChecks(prefix string, p check.Result) []Check {
	statusDetail := p.HealthzStatus
	if statusDetail == "" {
		statusDetail = p.Error
	}
	return []Check{
		{Name: prefix + "_healthz", OK: p.Reachable && p.HealthzOK && p.HealthzStatus == "ok", Detail: statusDetail},
		{Name: prefix + "_livez", OK: p.Reachable && p.LivezOK, Detail: fmt.Sprintf("code=%d", p.LivezCode)},
		{Name: prefix + "_readyz", OK: p.Reachable && p.ReadyzOK, Detail: fmt.Sprintf("code=%d", p.ReadyzCode)},
	}
}

// searchRequest issues a GET /search read-only sentinel query. token=="" is
// used for the unauthenticated probe.
func (v *Validator) searchRequest(ctx context.Context, upstream, token string) (int, []string, error) {
	q := url.Values{}
	q.Set("tenant_id", v.Tenant)
	q.Set("q", v.Query)
	if strings.TrimSpace(v.Viewer) != "" {
		q.Set("viewer", v.Viewer)
	}
	u := "http://" + upstream + "/search?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{
		Timeout: v.timeout(),
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(address)
				if err != nil {
					return nil, fmt.Errorf("invalid probe address")
				}
				if host != "127.0.0.1" && host != "::1" && !strings.EqualFold(host, "localhost") {
					return nil, fmt.Errorf("non-loopback probe refused")
				}
				if strings.EqualFold(host, "localhost") {
					host = "127.0.0.1"
				}
				d := &net.Dialer{Timeout: 1 * time.Second}
				return d.DialContext(ctx, network, net.JoinHostPort(host, port))
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxSearchBodyBytes))
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil, nil
	}
	var rows []struct {
		MemoryID string `json:"memory_id"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return resp.StatusCode, nil, fmt.Errorf("search response is not a JSON array")
	}
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		if strings.TrimSpace(r.MemoryID) != "" {
			ids = append(ids, r.MemoryID)
		}
	}
	return resp.StatusCode, ids, nil
}

func containsAll(have, want []string) bool {
	if len(want) == 0 {
		return true
	}
	set := make(map[string]struct{}, len(have))
	for _, id := range have {
		set[id] = struct{}{}
	}
	for _, id := range want {
		if _, ok := set[id]; !ok {
			return false
		}
	}
	return true
}

func (v *Validator) newEvidence(slot state.Slot, checks []Check, p check.Result) Evidence {
	ok := true
	for _, c := range checks {
		if !c.OK {
			ok = false
			break
		}
	}
	ev := Evidence{
		OK:              ok,
		Slot:            slot,
		Version:         p.Version,
		DataIdentity:    p.DataIdentity,
		WriteMode:       p.WriteMode,
		BackgroundTasks: p.BackgroundTasks,
		WriterRole:      p.WriterRole,
		WriterLeaseHeld: p.WriterLeaseHeld,
		Checks:          checks,
	}
	if !ok {
		ev.Error = ev.FirstError()
	}
	return ev
}

// ValidatePre verifies the candidate is a promotable standby in strict
// read-only mode, the old active still owns background tasks/writer lease,
// both share the same data identity, auth is enforced, and old memories are
// readable from the candidate.
func (v *Validator) ValidatePre(ctx context.Context, oldUpstream, candidateUpstream, expectedVersion string, slot state.Slot) Evidence {
	checks := []Check{}
	if ok, detail := v.configured(); !ok {
		checks = append(checks, Check{Name: "probe_configured", OK: false, Detail: detail})
		return Evidence{OK: false, Slot: slot, Checks: checks, Error: "probe_not_configured"}
	}
	if strings.TrimSpace(expectedVersion) == "" {
		checks = append(checks, Check{Name: "expected_version_requested", OK: false, Detail: "expected_version is required"})
	}
	oldP := v.probe(ctx, oldUpstream)
	newP := v.probe(ctx, candidateUpstream)
	checks = append(checks, probeChecks("old", oldP)...)
	checks = append(checks, probeChecks("candidate", newP)...)
	checks = append(checks,
		Check{Name: "candidate_version", OK: expectedVersion != "" && newP.Version == expectedVersion, Detail: fmt.Sprintf("got=%q want=%q", newP.Version, expectedVersion)},
		Check{Name: "candidate_read_only", OK: newP.WriteMode == "read_only", Detail: "write_mode=" + newP.WriteMode},
		Check{Name: "candidate_no_background", OK: newP.BackgroundTasks == "disabled", Detail: "background_tasks=" + newP.BackgroundTasks},
		Check{Name: "candidate_no_writer_lease", OK: !newP.WriterLeaseHeld, Detail: fmt.Sprintf("writer_lease_held=%v", newP.WriterLeaseHeld)},
		Check{Name: "candidate_standby_role", OK: newP.WriterRole == "standby_read_only", Detail: "writer_role=" + newP.WriterRole},
		Check{Name: "candidate_data_identity", OK: newP.DataIdentity != "", Detail: "data_identity=" + newP.DataIdentity},
		Check{Name: "old_writer_ownership", OK: oldP.WriteMode == "read_write" && oldP.BackgroundTasks == "enabled" && oldP.WriterLeaseHeld, Detail: fmt.Sprintf("write_mode=%s background_tasks=%s writer_lease_held=%v", oldP.WriteMode, oldP.BackgroundTasks, oldP.WriterLeaseHeld)},
		Check{Name: "old_data_identity", OK: oldP.DataIdentity != "", Detail: "data_identity=" + oldP.DataIdentity},
		Check{Name: "data_identity_same", OK: oldP.DataIdentity != "" && oldP.DataIdentity == newP.DataIdentity, Detail: fmt.Sprintf("old=%q candidate=%q", oldP.DataIdentity, newP.DataIdentity)},
	)

	denyStatus, _, denyErr := v.searchRequest(ctx, candidateUpstream, "")
	checks = append(checks, Check{Name: "candidate_auth_denied", OK: denyErr == nil && (denyStatus == http.StatusUnauthorized || denyStatus == http.StatusForbidden), Detail: fmt.Sprintf("status=%d", denyStatus)})

	authStatus, candIDs, authErr := v.searchRequest(ctx, candidateUpstream, v.Token)
	checks = append(checks, Check{Name: "candidate_auth_allowed", OK: authErr == nil && authStatus == http.StatusOK, Detail: fmt.Sprintf("status=%d", authStatus)})
	checks = append(checks, Check{Name: "candidate_key_route", OK: authErr == nil && authStatus == http.StatusOK, Detail: fmt.Sprintf("GET /search status=%d", authStatus)})

	oldStatus, oldIDs, oldErr := v.searchRequest(ctx, oldUpstream, v.Token)
	oldSearchOK := oldErr == nil && oldStatus == http.StatusOK
	checks = append(checks, Check{Name: "old_memory_search", OK: oldSearchOK, Detail: fmt.Sprintf("GET /search status=%d", oldStatus)})
	if v.RequireOldMemory && (oldErr != nil || len(oldIDs) == 0) {
		checks = append(checks, Check{Name: "old_memory_nonempty", OK: false, Detail: fmt.Sprintf("old sentinel rows=%d", len(oldIDs))})
	}
	checks = append(checks, Check{Name: "old_memory_readable_on_candidate", OK: oldSearchOK && authErr == nil && authStatus == http.StatusOK && containsAll(candIDs, oldIDs), Detail: fmt.Sprintf("old_rows=%d candidate_rows=%d", len(oldIDs), len(candIDs))})

	ev := v.newEvidence(slot, checks, newP)
	ev.MemoryIDs = oldIDs
	return ev
}

// ValidatePostHandoff verifies ownership moved exactly once: old active is
// read-only with no background tasks/lease, candidate is promoted writable
// with background tasks and the writer lease.
func (v *Validator) ValidatePostHandoff(ctx context.Context, oldUpstream, candidateUpstream, expectedVersion string, slot state.Slot) Evidence {
	checks := []Check{}
	oldP := v.probe(ctx, oldUpstream)
	newP := v.probe(ctx, candidateUpstream)
	checks = append(checks, probeChecks("old", oldP)...)
	checks = append(checks, probeChecks("candidate", newP)...)
	checks = append(checks,
		Check{Name: "old_quiesced_read_only", OK: oldP.WriteMode == "read_only", Detail: "write_mode=" + oldP.WriteMode},
		Check{Name: "old_background_stopped", OK: oldP.BackgroundTasks == "disabled", Detail: "background_tasks=" + oldP.BackgroundTasks},
		Check{Name: "old_lease_released", OK: !oldP.WriterLeaseHeld, Detail: fmt.Sprintf("writer_lease_held=%v", oldP.WriterLeaseHeld)},
		Check{Name: "candidate_version", OK: expectedVersion == "" || newP.Version == expectedVersion, Detail: fmt.Sprintf("got=%q want=%q", newP.Version, expectedVersion)},
		Check{Name: "candidate_writable", OK: newP.WriteMode == "read_write", Detail: "write_mode=" + newP.WriteMode},
		Check{Name: "candidate_background_enabled", OK: newP.BackgroundTasks == "enabled", Detail: "background_tasks=" + newP.BackgroundTasks},
		Check{Name: "candidate_holds_writer_lease", OK: newP.WriterLeaseHeld, Detail: fmt.Sprintf("writer_lease_held=%v", newP.WriterLeaseHeld)},
		Check{Name: "candidate_promoted_role", OK: newP.WriterRole == "standby_promoted" || newP.WriterRole == "active", Detail: "writer_role=" + newP.WriterRole},
		Check{Name: "data_identity_same", OK: oldP.DataIdentity != "" && oldP.DataIdentity == newP.DataIdentity, Detail: fmt.Sprintf("old=%q candidate=%q", oldP.DataIdentity, newP.DataIdentity)},
	)
	if ok, _ := v.configured(); ok {
		st, ids, err := v.searchRequest(ctx, candidateUpstream, v.Token)
		checks = append(checks, Check{Name: "candidate_route_after_handoff", OK: err == nil && st == http.StatusOK, Detail: fmt.Sprintf("GET /search status=%d rows=%d", st, len(ids))})
	}
	return v.newEvidence(slot, checks, newP)
}

// ValidateTakeover verifies a candidate for the explicit maintenance-window
// first takeover: it must already be the writable single writer.
func (v *Validator) ValidateTakeover(ctx context.Context, upstream, expectedVersion string, slot state.Slot) Evidence {
	checks := []Check{}
	okCfg, detail := v.configured()
	if !okCfg {
		checks = append(checks, Check{Name: "probe_configured", OK: false, Detail: detail})
		return Evidence{OK: false, Slot: slot, Checks: checks, Error: "probe_not_configured"}
	}
	p := v.probe(ctx, upstream)
	checks = append(checks, probeChecks("candidate", p)...)
	checks = append(checks,
		Check{Name: "candidate_version", OK: expectedVersion != "" && p.Version == expectedVersion, Detail: fmt.Sprintf("got=%q want=%q", p.Version, expectedVersion)},
		Check{Name: "candidate_writable", OK: p.WriteMode == "read_write", Detail: "write_mode=" + p.WriteMode},
		Check{Name: "candidate_background_enabled", OK: p.BackgroundTasks == "enabled", Detail: "background_tasks=" + p.BackgroundTasks},
		Check{Name: "candidate_holds_writer_lease", OK: p.WriterLeaseHeld, Detail: fmt.Sprintf("writer_lease_held=%v", p.WriterLeaseHeld)},
		Check{Name: "candidate_data_identity", OK: p.DataIdentity != "", Detail: "data_identity=" + p.DataIdentity},
	)
	denyStatus, _, denyErr := v.searchRequest(ctx, upstream, "")
	checks = append(checks, Check{Name: "candidate_auth_denied", OK: denyErr == nil && (denyStatus == http.StatusUnauthorized || denyStatus == http.StatusForbidden), Detail: fmt.Sprintf("status=%d", denyStatus)})
	authStatus, _, authErr := v.searchRequest(ctx, upstream, v.Token)
	checks = append(checks, Check{Name: "candidate_auth_allowed", OK: authErr == nil && authStatus == http.StatusOK, Detail: fmt.Sprintf("status=%d", authStatus)})
	checks = append(checks, Check{Name: "candidate_key_route", OK: authErr == nil && authStatus == http.StatusOK, Detail: fmt.Sprintf("GET /search status=%d", authStatus)})
	return v.newEvidence(slot, checks, p)
}

// ValidateRollback checks the rollback target is healthy and has the same data
// identity as the active slot. Write mode may be read_only (old process kept
// alive after quiesce) or read_write (restarted active); it must be internally
// consistent with background/lease ownership.
func (v *Validator) ValidateRollback(ctx context.Context, upstream, expectDataIdentity string, slot state.Slot) Evidence {
	checks := []Check{}
	p := v.probe(ctx, upstream)
	checks = append(checks, probeChecks("target", p)...)
	checks = append(checks,
		Check{Name: "target_version_present", OK: strings.TrimSpace(p.Version) != "", Detail: "version=" + p.Version},
		Check{Name: "target_data_identity", OK: p.DataIdentity != "", Detail: "data_identity=" + p.DataIdentity},
		Check{Name: "target_data_identity_same", OK: expectDataIdentity == "" || (p.DataIdentity != "" && p.DataIdentity == expectDataIdentity), Detail: fmt.Sprintf("want=%q got=%q", expectDataIdentity, p.DataIdentity)},
	)
	writableConsistent := p.WriteMode == "read_write" && p.BackgroundTasks == "enabled" && p.WriterLeaseHeld
	readonlyConsistent := p.WriteMode == "read_only" && p.BackgroundTasks == "disabled" && !p.WriterLeaseHeld
	checks = append(checks, Check{Name: "target_ownership_consistent", OK: writableConsistent || readonlyConsistent, Detail: fmt.Sprintf("write_mode=%s background_tasks=%s writer_lease_held=%v", p.WriteMode, p.BackgroundTasks, p.WriterLeaseHeld)})
	return v.newEvidence(slot, checks, p)
}
