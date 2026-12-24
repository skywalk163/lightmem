package upgrade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// BlueGreenConfig is the optional second-layer configuration for
// `lightmem-upgrade --bluegreen-config <file>`. It is never loaded unless the
// flag is explicitly supplied; the first-layer direct path is unchanged.
type BlueGreenConfig struct {
	ControlURL       string                         `json:"control_url"`
	TokenFile        string                         `json:"token_file"`
	ExpectedVersion  string                         `json:"expected_version,omitempty"` // empty/"auto" -> build.SourceCommit
	RollbackSlot     string                         `json:"rollback_slot,omitempty"`
	CandidateWaitMS  int                            `json:"candidate_wait_ms,omitempty"`
	PollIntervalMS   int                            `json:"poll_interval_ms,omitempty"`
	DrainTimeoutMS   int                            `json:"drain_timeout_ms,omitempty"`
	HandoffTimeoutMS int                            `json:"handoff_timeout_ms,omitempty"`
	StopTimeoutMS    int                            `json:"stop_timeout_ms,omitempty"`
	Slots            map[string]BlueGreenSlotConfig `json:"slots"`
}

// BlueGreenSlotConfig describes one internal kernel slot. Command/env support
// placeholders: {binary} {staged_binary} {profile} {root} {slot} {writer_role}.
type BlueGreenSlotConfig struct {
	Upstream string            `json:"upstream,omitempty"`
	Command  []string          `json:"command"`
	Env      map[string]string `json:"env,omitempty"`
	Dir      string            `json:"dir,omitempty"`
	PIDFile  string            `json:"pid_file"`
}

// GatewayHotSwitcher is the real HotSwitcher: it starts a candidate standby
// from installed binary/config on the inactive slot, waits for readiness,
// records gateway precheck, calls /control/v1/switch (validate, handoff,
// traffic switch, bounded drain, post-drain stop old) and verifies the result.
type GatewayHotSwitcher struct{}

func NewGatewayHotSwitcher() *GatewayHotSwitcher { return &GatewayHotSwitcher{} }

func (g *GatewayHotSwitcher) Preflight(ctx context.Context, req HotSwitchRequest) error {
	cfg, token, err := loadBlueGreenConfig(req.ConfigPath)
	if err != nil {
		return err
	}
	if req.Target == nil || strings.TrimSpace(req.Target.BinaryPath) == "" {
		return errors.New("blue/green preflight: target binary path is missing")
	}
	if len(cfg.Slots) == 0 {
		return errors.New("blue/green preflight: no slots configured")
	}
	st, err := fetchGatewayStatus(ctx, cfg.ControlURL, token)
	if err != nil {
		return err
	}
	if !st.State.TakenOver || strings.TrimSpace(st.State.ActiveSlot) == "" {
		return errors.New("blue/green preflight: gateway has not taken over traffic; first takeover requires an explicit maintenance window")
	}
	slot, err := chooseCandidateSlot(cfg, st.State.ActiveSlot, false)
	if err != nil {
		return err
	}
	sc := cfg.Slots[slot]
	if len(sc.Command) == 0 || strings.TrimSpace(sc.PIDFile) == "" || strings.TrimSpace(sc.Upstream) == "" {
		return fmt.Errorf("blue/green preflight: slot %s needs upstream, command and pid_file", slot)
	}
	if _, err := expectedHotVersion(cfg, req); err != nil {
		return err
	}
	return nil
}

func (g *GatewayHotSwitcher) Switch(ctx context.Context, req HotSwitchRequest) (*HotSwitchResult, error) {
	cfg, token, err := loadBlueGreenConfig(req.ConfigPath)
	if err != nil {
		return nil, err
	}
	st, err := fetchGatewayStatus(ctx, cfg.ControlURL, token)
	if err != nil {
		return nil, err
	}
	if !st.State.TakenOver || strings.TrimSpace(st.State.ActiveSlot) == "" {
		return nil, errors.New("blue/green switch: gateway is not taken over; explicit maintenance-window takeover required")
	}
	if !loopbackURL(cfg.ControlURL) {
		return nil, errors.New("blue/green switch: control_url must be loopback")
	}
	slot, err := chooseCandidateSlot(cfg, st.State.ActiveSlot, false)
	if err != nil {
		return nil, err
	}
	sc := cfg.Slots[slot]
	if len(sc.Command) == 0 || strings.TrimSpace(sc.PIDFile) == "" || strings.TrimSpace(sc.Upstream) == "" {
		return nil, fmt.Errorf("blue/green switch: slot %s needs upstream, command and pid_file", slot)
	}
	expected, err := expectedHotVersion(cfg, req)
	if err != nil {
		return nil, err
	}

	proc, err := startSlotProcess(req, sc, slot, "standby")
	if err != nil {
		return nil, fmt.Errorf("start candidate slot %s: %w", slot, err)
	}
	started := time.Now()
	cleanup := func() {
		_ = stopStartedProcess(proc, time.Duration(cfg.StopTimeoutMS)*time.Millisecond)
	}
	candidateWait := time.Duration(cfg.CandidateWaitMS) * time.Millisecond
	if candidateWait <= 0 {
		candidateWait = 15 * time.Second
	}
	if err := waitSlotHealth(ctx, sc.Upstream, expected, "switch", candidateWait, time.Duration(cfg.PollIntervalMS)*time.Millisecond, proc); err != nil {
		cleanup()
		return nil, fmt.Errorf("candidate slot %s not ready: %w", slot, err)
	}
	gen := st.State.Generation
	precheckBody := map[string]any{"slot": slot}
	status, raw, err := controlCall(ctx, cfg.ControlURL, token, http.MethodPost, "/control/v1/precheck", req.OperationID+"-precheck", gen, precheckBody, 10*time.Second)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("gateway precheck: %w", err)
	}
	var pre ctrlPrecheckResp
	if err := json.Unmarshal(raw, &pre); err != nil || status != http.StatusOK || !pre.OK {
		cleanup()
		detail := strings.TrimSpace(string(raw))
		if len(detail) > 300 {
			detail = detail[:300]
		}
		return nil, fmt.Errorf("gateway precheck failed (status=%d): %s", status, detail)
	}
	gen = pre.State.Generation
	body := map[string]any{"slot": slot, "expected_version": expected}
	if cfg.DrainTimeoutMS > 0 {
		body["drain_timeout_ms"] = cfg.DrainTimeoutMS
	}
	if cfg.HandoffTimeoutMS > 0 {
		body["handoff_timeout_ms"] = cfg.HandoffTimeoutMS
	}
	if cfg.StopTimeoutMS > 0 {
		body["stop_timeout_ms"] = cfg.StopTimeoutMS
	}
	callTimeout := time.Duration(cfg.HandoffTimeoutMS+cfg.DrainTimeoutMS+cfg.StopTimeoutMS)*time.Millisecond + 20*time.Second
	status, raw, err = controlCall(ctx, cfg.ControlURL, token, http.MethodPost, "/control/v1/switch", req.OperationID+"-switch", gen, body, callTimeout)
	if err != nil {
		// Unknown outcome: do not stop candidate blindly here; gateway remains
		// the source of truth and explicit/auto rollback will reconcile.
		return nil, fmt.Errorf("gateway switch: %w", err)
	}
	var sw ctrlSwitchResp
	_ = json.Unmarshal(raw, &sw)
	if status != http.StatusOK || !sw.Switched || !sw.TrafficChanged {
		cleanup()
		msg := sw.Code + ": " + sw.Error
		if strings.TrimSpace(sw.Error) == "" {
			msg = strings.TrimSpace(string(raw))
		}
		return nil, fmt.Errorf("gateway switch rejected (status=%d): %s", status, msg)
	}
	ver := buildSwitchVerification(expected, sw)
	if ver == nil || !ver.OK {
		return nil, errors.New("gateway switch succeeded but verification checks are incomplete")
	}
	res := &HotSwitchResult{
		Used:             true,
		ControlURL:       cfg.ControlURL,
		FromSlot:         sw.FromSlot,
		Slot:             slot,
		ExpectedVersion:  expected,
		CandidatePIDFile: sc.PIDFile,
		Generation:       sw.State.Generation,
		Phase:            sw.State.Phase,
		DrainInflight:    sw.DrainInflight,
		DurationMS:       time.Since(started).Milliseconds(),
		Warnings:         append([]string(nil), sw.Warnings...),
		Verification:     ver,
	}
	return res, nil
}

func (g *GatewayHotSwitcher) Rollback(ctx context.Context, req HotSwitchRequest) (*HotSwitchResult, error) {
	cfg, token, err := loadBlueGreenConfig(req.ConfigPath)
	if err != nil {
		return nil, err
	}
	st, err := fetchGatewayStatus(ctx, cfg.ControlURL, token)
	if err != nil {
		return nil, err
	}
	if !st.State.TakenOver || strings.TrimSpace(st.State.ActiveSlot) == "" {
		return nil, errors.New("blue/green rollback: gateway is not taken over")
	}
	active := st.State.ActiveSlot
	target, err := chooseCandidateSlot(cfg, active, true)
	if err != nil {
		return nil, err
	}
	sc := cfg.Slots[target]
	if len(sc.Command) == 0 || strings.TrimSpace(sc.PIDFile) == "" || strings.TrimSpace(sc.Upstream) == "" {
		return nil, fmt.Errorf("blue/green rollback: slot %s needs upstream, command and pid_file", target)
	}
	// If rollback target is already active, there is nothing to switch; verify it.
	if target == active {
		return &HotSwitchResult{
			Used:         true,
			ControlURL:   cfg.ControlURL,
			Slot:         target,
			FromSlot:     active,
			Generation:   st.State.Generation,
			Phase:        st.State.Phase,
			RolledBack:   false,
			Verification: verificationFromState("rollback", "", st.State),
		}, nil
	}
	// Ensure the target slot has a live, healthy process (start old binary if it was stopped).
	healthy := probeHealthOK(ctx, sc.Upstream, 800*time.Millisecond)
	if !healthy {
		if _, err := startSlotProcess(req, sc, target, "active"); err != nil {
			return nil, fmt.Errorf("start rollback target slot %s: %w", target, err)
		}
		waitTimeout := time.Duration(cfg.CandidateWaitMS) * time.Millisecond
		if waitTimeout <= 0 {
			waitTimeout = 15 * time.Second
		}
		if err := waitSlotHealth(ctx, sc.Upstream, "", "rollback", waitTimeout, time.Duration(cfg.PollIntervalMS)*time.Millisecond, nil); err != nil {
			return nil, fmt.Errorf("rollback target slot %s not ready: %w", target, err)
		}
	}
	gen := st.State.Generation
	status, raw, err := controlCall(ctx, cfg.ControlURL, token, http.MethodPost, "/control/v1/rollback", req.OperationID+"-rollback", gen,
		map[string]any{"slot": target},
		time.Duration(cfg.DrainTimeoutMS+cfg.StopTimeoutMS)*time.Millisecond+20*time.Second)
	if err != nil {
		return nil, fmt.Errorf("gateway rollback: %w", err)
	}
	var rb ctrlRollbackResp
	_ = json.Unmarshal(raw, &rb)
	if status != http.StatusOK || !rb.RolledBack {
		msg := rb.Code + ": " + rb.Error
		if strings.TrimSpace(rb.Error) == "" {
			msg = strings.TrimSpace(string(raw))
		}
		return nil, fmt.Errorf("gateway rollback rejected (status=%d): %s", status, msg)
	}
	ver := buildRollbackVerification(target, rb)
	if ver == nil || !ver.OK {
		return nil, errors.New("gateway rollback completed but verification checks are incomplete")
	}
	return &HotSwitchResult{
		Used:          true,
		ControlURL:    cfg.ControlURL,
		FromSlot:      rb.FromSlot,
		Slot:          target,
		Generation:    rb.State.Generation,
		Phase:         rb.State.Phase,
		DrainInflight: rb.DrainInflight,
		RolledBack:    rb.TrafficChanged,
		Warnings:      append([]string(nil), rb.Warnings...),
		Verification:  ver,
	}, nil
}

// ---------- config / control helpers ----------

func loadBlueGreenConfig(path string) (*BlueGreenConfig, string, error) {
	if strings.TrimSpace(path) == "" {
		return nil, "", errors.New("bluegreen config path is empty")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", fmt.Errorf("read bluegreen config: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var cfg BlueGreenConfig
	if err := dec.Decode(&cfg); err != nil {
		return nil, "", fmt.Errorf("parse bluegreen config: %w", err)
	}
	if !loopbackURL(cfg.ControlURL) {
		return nil, "", errors.New("bluegreen config: control_url must be an http loopback URL")
	}
	if strings.TrimSpace(cfg.TokenFile) == "" {
		return nil, "", errors.New("bluegreen config: token_file is required")
	}
	fi, err := os.Stat(cfg.TokenFile)
	if err != nil {
		return nil, "", fmt.Errorf("bluegreen token file: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, "", errors.New("bluegreen token file must not be group/world accessible (want 0600)")
	}
	tokRaw, err := os.ReadFile(cfg.TokenFile)
	if err != nil {
		return nil, "", fmt.Errorf("bluegreen token file: %w", err)
	}
	token := strings.TrimSpace(string(tokRaw))
	if len(token) < 16 {
		return nil, "", errors.New("bluegreen token file is too short")
	}
	for name, sc := range cfg.Slots {
		if name != "blue" && name != "green" {
			return nil, "", fmt.Errorf("bluegreen config: invalid slot %q", name)
		}
		if strings.TrimSpace(sc.PIDFile) == "" {
			return nil, "", fmt.Errorf("bluegreen config: slot %s pid_file is required", name)
		}
	}
	return &cfg, token, nil
}

func loopbackURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") {
		return false
	}
	host, port, err := net.SplitHostPort(u.Host)
	if err != nil || port == "" {
		return false
	}
	return host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost")
}

func chooseCandidateSlot(cfg *BlueGreenConfig, active string, rollback bool) (string, error) {
	if rollback {
		if cfg.RollbackSlot != "" {
			if _, ok := cfg.Slots[cfg.RollbackSlot]; !ok {
				return "", fmt.Errorf("bluegreen config: rollback_slot %q not configured", cfg.RollbackSlot)
			}
			return cfg.RollbackSlot, nil
		}
		// Prefer the other slot of the one active; gateway /rollback uses state rollback point.
		other := "blue"
		if active == "blue" {
			other = "green"
		}
		if _, ok := cfg.Slots[other]; ok {
			return other, nil
		}
		if _, ok := cfg.Slots[active]; ok {
			return active, nil
		}
		return "", errors.New("bluegreen config: no rollback slot configured")
	}
	slot := "blue"
	if active == "blue" {
		slot = "green"
	} else if active != "green" && active != "blue" {
		return "", fmt.Errorf("gateway active slot %q is invalid", active)
	}
	if _, ok := cfg.Slots[slot]; !ok {
		return "", fmt.Errorf("bluegreen config: inactive slot %q is not configured", slot)
	}
	return slot, nil
}

func expectedHotVersion(cfg *BlueGreenConfig, req HotSwitchRequest) (string, error) {
	v := strings.TrimSpace(cfg.ExpectedVersion)
	if v != "" && !strings.EqualFold(v, "auto") {
		return v, nil
	}
	if req.Build != nil && strings.TrimSpace(req.Build.SourceCommit) != "" {
		return strings.TrimSpace(req.Build.SourceCommit), nil
	}
	if req.Changes != nil && strings.TrimSpace(req.Changes.New.Version) != "" {
		return strings.TrimSpace(req.Changes.New.Version), nil
	}
	return "", errors.New("bluegreen: cannot determine expected candidate version (set expected_version or build source commit)")
}

func controlCall(ctx context.Context, base, token, method, path, opID string, gen uint64, body any, timeout time.Duration) (int, []byte, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(cctx, method, strings.TrimRight(base, "/")+path, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if opID != "" {
		req.Header.Set("X-Lightmem-Operation-Id", opID)
	}
	if gen != 0 || (opID != "" && method == http.MethodPost) {
		req.Header.Set("X-Lightmem-Generation", strconv.FormatUint(gen, 10))
	}
	client := &http.Client{
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, raw, nil
}

type ctrlHealth struct {
	CheckedAt       string `json:"checked_at"`
	OK              bool   `json:"ok"`
	Version         string `json:"version"`
	WriteMode       string `json:"write_mode"`
	BackgroundTasks string `json:"background_tasks"`
	WriterRole      string `json:"writer_role"`
	WriterLeaseHeld bool   `json:"writer_lease_held"`
	DataIdentity    string `json:"data_identity"`
	Error           string `json:"error"`
}
type ctrlSlot struct {
	Role   string     `json:"role"`
	Health ctrlHealth `json:"health"`
}
type ctrlRollbackPoint struct {
	ActiveSlot string `json:"active_slot"`
}
type ctrlState struct {
	TakenOver  bool               `json:"taken_over"`
	ActiveSlot string             `json:"active_slot"`
	Generation uint64             `json:"generation"`
	Phase      string             `json:"phase"`
	Rollback   *ctrlRollbackPoint `json:"rollback"`
	Draining   *struct {
		Completed bool   `json:"completed"`
		Error     string `json:"error"`
	} `json:"draining"`
	Slots map[string]ctrlSlot `json:"slots"`
}
type ctrlStatusResp struct {
	State ctrlState `json:"state"`
}
type ctrlPrecheckResp struct {
	OK    bool      `json:"ok"`
	State ctrlState `json:"state"`
}
type ctrlEvidence struct {
	Checks     []VerifyCheck `json:"checks"`
	PostChecks []VerifyCheck `json:"post_checks"`
	Error      string        `json:"error"`
}
type ctrlSwitchResp struct {
	Switched       bool         `json:"switched"`
	TrafficChanged bool         `json:"traffic_changed"`
	FromSlot       string       `json:"from_slot"`
	ToSlot         string       `json:"to_slot"`
	DrainInflight  int64        `json:"drain_inflight"`
	DrainMS        int64        `json:"drain_ms"`
	OldStopped     bool         `json:"old_stopped"`
	Warnings       []string     `json:"warnings"`
	Code           string       `json:"code"`
	Error          string       `json:"error"`
	Evidence       ctrlEvidence `json:"evidence"`
	State          ctrlState    `json:"state"`
}
type ctrlRollbackResp struct {
	RolledBack     bool         `json:"rolled_back"`
	TrafficChanged bool         `json:"traffic_changed"`
	FromSlot       string       `json:"from_slot"`
	TargetSlot     string       `json:"target_slot"`
	DrainInflight  int64        `json:"drain_inflight"`
	DrainMS        int64        `json:"drain_ms"`
	Warnings       []string     `json:"warnings"`
	Code           string       `json:"code"`
	Error          string       `json:"error"`
	Evidence       ctrlEvidence `json:"evidence"`
	State          ctrlState    `json:"state"`
}

func fetchGatewayStatus(ctx context.Context, base, token string) (*ctrlStatusResp, error) {
	status, raw, err := controlCall(ctx, base, token, http.MethodGet, "/control/v1/status", "", 0, nil, 10*time.Second)
	if err != nil {
		return nil, fmt.Errorf("gateway status: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("gateway status returned HTTP %d", status)
	}
	var resp ctrlStatusResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("gateway status decode: %w", err)
	}
	return &resp, nil
}

func verificationChecksFromEvidence(ev ctrlEvidence) []VerifyCheck {
	out := make([]VerifyCheck, 0, len(ev.Checks)+len(ev.PostChecks)+1)
	out = append(out, ev.Checks...)
	out = append(out, ev.PostChecks...)
	return out
}

func buildSwitchVerification(expected string, sw ctrlSwitchResp) *Verification {
	checks := verificationChecksFromEvidence(sw.Evidence)
	checks = append(checks,
		VerifyCheck{Name: "gateway_switch_accepted", OK: sw.Switched && sw.TrafficChanged, Detail: fmt.Sprintf("from=%s to=%s", sw.FromSlot, sw.ToSlot)},
		VerifyCheck{Name: "drain_completed", OK: sw.State.Draining == nil || sw.State.Draining.Completed, Detail: fmt.Sprintf("inflight=%d drain_ms=%d", sw.DrainInflight, sw.DrainMS)},
	)
	h := sw.State.Slots[sw.ToSlot].Health
	checks = append(checks,
		VerifyCheck{Name: "active_health_ok", OK: h.OK, Detail: h.Error},
		VerifyCheck{Name: "active_version", OK: expected == "" || h.Version == expected, Detail: fmt.Sprintf("got=%q want=%q", h.Version, expected)},
		VerifyCheck{Name: "active_data_identity", OK: h.DataIdentity != "", Detail: h.DataIdentity},
		VerifyCheck{Name: "active_writer_ownership", OK: h.WriteMode == "read_write" && h.BackgroundTasks == "enabled" && h.WriterLeaseHeld, Detail: fmt.Sprintf("write_mode=%s background_tasks=%s writer_lease_held=%v", h.WriteMode, h.BackgroundTasks, h.WriterLeaseHeld)},
	)
	ok := true
	for _, c := range checks {
		if !c.OK {
			ok = false
		}
	}
	if sw.Evidence.Error != "" {
		ok = false
		checks = append(checks, VerifyCheck{Name: "evidence_error", OK: false, Detail: sw.Evidence.Error})
	}
	return &Verification{
		OK: ok, Version: h.Version, DataIdentity: h.DataIdentity, Mode: "new", Checks: checks,
		Detail: fmt.Sprintf("blue/green switch drained %d in-flight request(s) in %dms; old_stopped=%v", sw.DrainInflight, sw.DrainMS, sw.OldStopped),
	}
}

func buildRollbackVerification(target string, rb ctrlRollbackResp) *Verification {
	checks := verificationChecksFromEvidence(rb.Evidence)
	checks = append(checks,
		VerifyCheck{Name: "gateway_rollback_accepted", OK: rb.RolledBack && rb.TrafficChanged, Detail: fmt.Sprintf("%s -> %s", rb.FromSlot, rb.TargetSlot)},
		VerifyCheck{Name: "drain_completed", OK: rb.State.Draining == nil || rb.State.Draining.Completed, Detail: fmt.Sprintf("inflight=%d drain_ms=%d", rb.DrainInflight, rb.DrainMS)},
	)
	h := rb.State.Slots[target].Health
	checks = append(checks,
		VerifyCheck{Name: "target_health_ok", OK: h.OK, Detail: h.Error},
		VerifyCheck{Name: "target_version", OK: h.Version != "", Detail: h.Version},
		VerifyCheck{Name: "target_data_identity", OK: h.DataIdentity != "", Detail: h.DataIdentity},
		VerifyCheck{Name: "target_state_active", OK: rb.State.ActiveSlot == target, Detail: rb.State.ActiveSlot},
	)
	ok := true
	for _, c := range checks {
		if !c.OK {
			ok = false
		}
	}
	return &Verification{
		OK: ok, Version: h.Version, DataIdentity: h.DataIdentity, Mode: "rollback", Checks: checks,
		Detail: fmt.Sprintf("blue/green rollback drained %d in-flight request(s) in %dms", rb.DrainInflight, rb.DrainMS),
	}
}

func verificationFromState(mode, expected string, st ctrlState) *Verification {
	h := st.Slots[st.ActiveSlot].Health
	checks := []VerifyCheck{
		{Name: "active_slot", OK: st.ActiveSlot != "", Detail: st.ActiveSlot},
		{Name: "active_health_ok", OK: h.OK, Detail: h.Error},
		{Name: "active_version", OK: h.Version != "" && (expected == "" || h.Version == expected), Detail: h.Version},
		{Name: "active_data_identity", OK: h.DataIdentity != "", Detail: h.DataIdentity},
	}
	ok := true
	for _, c := range checks {
		if !c.OK {
			ok = false
		}
	}
	return &Verification{OK: ok, Version: h.Version, DataIdentity: h.DataIdentity, Mode: mode, Checks: checks, Detail: "no traffic change required"}
}

// ---------- candidate process management ----------

type startedSlotProcess struct {
	cmd     *exec.Cmd
	pid     int
	done    chan struct{}
	waitErr error
}

func (p *startedSlotProcess) exited() (bool, error) {
	if p == nil || p.done == nil {
		return false, nil
	}
	select {
	case <-p.done:
		return true, p.waitErr
	default:
		return false, nil
	}
}

func substituteSlot(s string, req HotSwitchRequest, slot, writerRole string) string {
	binaryPath := ""
	staged := ""
	profile := ""
	root := ""
	if req.Target != nil {
		binaryPath = req.Target.BinaryPath
		profile = req.Target.ProfilePath
		root = req.Target.Root
	}
	if req.Build != nil && req.Build.Kernel != nil {
		staged = req.Build.Kernel.Path
	}
	if binaryPath == "" {
		binaryPath = staged
	}
	return strings.NewReplacer(
		"{binary}", binaryPath,
		"{staged_binary}", staged,
		"{profile}", profile,
		"{root}", root,
		"{slot}", slot,
		"{writer_role}", writerRole,
	).Replace(s)
}

func startSlotProcess(req HotSwitchRequest, sc BlueGreenSlotConfig, slot, writerRole string) (*startedSlotProcess, error) {
	if len(sc.Command) == 0 {
		return nil, errors.New("empty slot command")
	}
	argv := make([]string, 0, len(sc.Command))
	for _, a := range sc.Command {
		argv = append(argv, substituteSlot(a, req, slot, writerRole))
	}
	bin := argv[0]
	if !filepath.IsAbs(bin) {
		if lp, err := exec.LookPath(bin); err == nil {
			bin = lp
		}
	}
	cmd := exec.Command(bin, argv[1:]...)
	if sc.Dir != "" {
		cmd.Dir = sc.Dir
	}
	envMap := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	for k, v := range sc.Env {
		envMap[k] = substituteSlot(v, req, slot, writerRole)
	}
	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, k := range keys {
		env = append(env, k+"="+envMap[k])
	}
	cmd.Env = env
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	proc := &startedSlotProcess{cmd: cmd, pid: cmd.Process.Pid, done: make(chan struct{})}
	go func() {
		proc.waitErr = cmd.Wait()
		close(proc.done)
	}()
	if err := os.MkdirAll(filepath.Dir(sc.PIDFile), 0o700); err != nil {
		_ = syscall.Kill(proc.pid, syscall.SIGTERM)
		return nil, fmt.Errorf("create pid dir: %w", err)
	}
	tmp := sc.PIDFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(proc.pid)+"\n"), 0o600); err != nil {
		_ = syscall.Kill(proc.pid, syscall.SIGTERM)
		return nil, fmt.Errorf("write pid file: %w", err)
	}
	if err := os.Rename(tmp, sc.PIDFile); err != nil {
		_ = os.Remove(tmp)
		_ = syscall.Kill(proc.pid, syscall.SIGTERM)
		return nil, fmt.Errorf("rename pid file: %w", err)
	}
	return proc, nil
}

func stopStartedProcess(proc *startedSlotProcess, timeout time.Duration) error {
	if proc == nil || proc.cmd == nil || proc.cmd.Process == nil {
		return nil
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if pidAlive(proc.pid) {
		_ = proc.cmd.Process.Signal(syscall.SIGTERM)
	}
	select {
	case <-proc.done:
		return nil
	case <-time.After(timeout):
		_ = proc.cmd.Process.Kill()
		select {
		case <-proc.done:
		case <-time.After(2 * time.Second):
		}
		return fmt.Errorf("candidate process %d did not exit after SIGTERM", proc.pid)
	}
}

type slotHealth struct {
	Status          string `json:"status"`
	Version         string `json:"version"`
	WriteMode       string `json:"write_mode"`
	BackgroundTasks string `json:"background_tasks"`
	WriterRole      string `json:"writer_role"`
	WriterLeaseHeld bool   `json:"writer_lease_held"`
}

func fetchSlotHealth(ctx context.Context, upstream string, timeout time.Duration) (slotHealth, error) {
	if timeout <= 0 {
		timeout = 1 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, "http://"+upstream+"/healthz", nil)
	if err != nil {
		return slotHealth{}, err
	}
	client := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return slotHealth{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return slotHealth{}, fmt.Errorf("healthz HTTP %d", resp.StatusCode)
	}
	var h slotHealth
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&h); err != nil {
		return slotHealth{}, err
	}
	if h.Status != "ok" {
		return h, fmt.Errorf("healthz status=%q", h.Status)
	}
	return h, nil
}

func probeHealthOK(ctx context.Context, upstream string, timeout time.Duration) bool {
	_, err := fetchSlotHealth(ctx, upstream, timeout)
	return err == nil
}

func waitSlotHealth(ctx context.Context, upstream, expected, mode string, timeout, interval time.Duration, proc *startedSlotProcess) error {
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if interval <= 0 {
		interval = 100 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if exited, err := proc.exited(); exited {
			return fmt.Errorf("process exited before ready: %v", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		h, err := fetchSlotHealth(ctx, upstream, 800*time.Millisecond)
		if err == nil {
			switch mode {
			case "switch":
				if expected != "" && h.Version != expected {
					lastErr = fmt.Errorf("version=%q want=%q", h.Version, expected)
				} else if h.WriteMode != "read_only" || h.BackgroundTasks != "disabled" || h.WriterLeaseHeld || h.WriterRole != "standby_read_only" {
					lastErr = fmt.Errorf("candidate not a read-only standby: write_mode=%s background_tasks=%s lease=%v role=%s", h.WriteMode, h.BackgroundTasks, h.WriterLeaseHeld, h.WriterRole)
				} else {
					return nil
				}
			case "rollback":
				writable := h.WriteMode == "read_write" && h.BackgroundTasks == "enabled" && h.WriterLeaseHeld
				readonly := h.WriteMode == "read_only" && h.BackgroundTasks == "disabled" && !h.WriterLeaseHeld
				if writable || readonly {
					return nil
				}
				lastErr = fmt.Errorf("rollback target ownership not consistent: write_mode=%s background_tasks=%s lease=%v", h.WriteMode, h.BackgroundTasks, h.WriterLeaseHeld)
			default:
				return nil
			}
		} else {
			lastErr = err
		}
		if !time.Now().Before(deadline) {
			if lastErr == nil {
				lastErr = errors.New("timeout")
			}
			return fmt.Errorf("not ready within %s: %w", timeout, lastErr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
		if exited, err := proc.exited(); exited {
			return fmt.Errorf("process exited before ready: %v", err)
		}
	}
}
