package control

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/check"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/state"
)

const testToken = "0123456789abcdef-control-token"

type harness struct {
	t          *testing.T
	store      *state.Store
	srv        *Server
	probeCalls atomic.Int64
	probeRes   check.Result
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	store, err := state.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureInitial("127.0.0.1:18501", "127.0.0.1:18502"); err != nil {
		t.Fatal(err)
	}
	h := &harness{
		t:     t,
		store: store,
		probeRes: check.Result{
			Reachable: true, HealthzOK: true, HealthzStatus: "ok",
			LivezOK: true, ReadyzOK: true, Version: "v2",
			WriteMode: "read_only", BackgroundTasks: "disabled", DataIdentity: "pg:test",
			CheckedAt: time.Now().UTC().Format(time.RFC3339),
		},
	}
	h.srv = &Server{
		Store: store,
		Token: testToken,
		Slots: map[state.Slot]string{
			state.SlotBlue:  "127.0.0.1:18501",
			state.SlotGreen: "127.0.0.1:18502",
		},
		Probe: func(ctx context.Context, upstream string, opts check.Options) check.Result {
			h.probeCalls.Add(1)
			return h.probeRes
		},
		ProbeTimeout: 500 * time.Millisecond,
	}
	return h
}

func (h *harness) do(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	if headers == nil {
		headers = map[string]string{}
	}
	if _, ok := headers["Authorization"]; !ok {
		if _, ok2 := headers[HeaderToken]; !ok2 {
			req.Header.Set("Authorization", "Bearer "+testToken)
		}
	}
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	rec := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func mutationHeaders(opID string, gen uint64) map[string]string {
	return map[string]string{
		HeaderOperation:  opID,
		HeaderGeneration: strconv.FormatUint(gen, 10),
	}
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode response (%d): %v body=%s", rec.Code, err, rec.Body.String())
	}
	return m
}

func TestControlRequiresAuthAndRejectsOrigin(t *testing.T) {
	h := newHarness(t)
	rec := h.do(http.MethodGet, "/control/v1/status", "", map[string]string{"Authorization": ""})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d", rec.Code)
	}
	rec = h.do(http.MethodGet, "/control/v1/status", "", map[string]string{"Authorization": "Bearer wrong-token-000000"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d", rec.Code)
	}
	rec = h.do(http.MethodGet, "/control/v1/status", "", map[string]string{"Origin": "http://evil.example"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("origin request status = %d", rec.Code)
	}
	rec = h.do(http.MethodGet, "/control/v1/status", "", map[string]string{"X-Lightmem-Control-Token": testToken, "Authorization": ""})
	if rec.Code != http.StatusOK {
		t.Fatalf("header token status = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPrecheckSuccessAndDryRunIneligibleInUntakeover(t *testing.T) {
	h := newHarness(t)
	rec := h.do(http.MethodPost, "/control/v1/precheck", `{"slot":"blue"}`, mutationHeaders("op-precheck-1", 0))
	if rec.Code != http.StatusOK {
		t.Fatalf("precheck status = %d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeMap(t, rec)
	if m["ok"] != true {
		t.Fatalf("precheck ok=false: %v", m)
	}
	st := m["state"].(map[string]any)
	if st["generation"].(float64) != 1 || st["phase"] != state.PhasePrechecked || st["taken_over"] != false {
		t.Fatalf("unexpected state: %v", st)
	}
	if h.probeCalls.Load() != 1 {
		t.Fatalf("probe calls = %d", h.probeCalls.Load())
	}
	// Dry-run with the current generation: candidate is healthy but the
	// gateway is explicitly untakeover, so it must not claim eligibility.
	rec = h.do(http.MethodPost, "/control/v1/switch/dry-run", `{"slot":"blue"}`, mutationHeaders("op-dry-1", 1))
	if rec.Code != http.StatusOK {
		t.Fatalf("dry-run status = %d body=%s", rec.Code, rec.Body.String())
	}
	m = decodeMap(t, rec)
	if m["eligible"] != false || m["traffic_changed"] != false {
		t.Fatalf("dry-run must not be eligible in untakeover: %v", m)
	}
	reasons := m["reasons"].([]any)
	found := false
	for _, r := range reasons {
		if r == "gateway_not_taken_over" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing gateway_not_taken_over reason: %v", reasons)
	}
	// Dry-run has no side effects on generation.
	stNow, _ := h.store.Load()
	if stNow.Generation != 1 {
		t.Fatalf("dry-run bumped generation to %d", stNow.Generation)
	}
}

func TestPrecheckFailureRecordedInState(t *testing.T) {
	h := newHarness(t)
	h.probeRes = check.Result{Reachable: true, HealthzOK: false, HealthzStatus: "degraded", LivezOK: true, ReadyzOK: false, Error: "readyz 503"}
	rec := h.do(http.MethodPost, "/control/v1/precheck", `{"slot":"green"}`, mutationHeaders("op-precheck-fail", 0))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	m := decodeMap(t, rec)
	if m["ok"] != false {
		t.Fatal("expected ok=false")
	}
	st := m["state"].(map[string]any)
	if st["phase"] != state.PhaseFailed || st["last_error"] == "" {
		t.Fatalf("failure not recorded: %v", st)
	}
	// Dry-run must reject the unhealthy candidate.
	rec = h.do(http.MethodPost, "/control/v1/switch/dry-run", `{"slot":"green"}`, mutationHeaders("op-dry-fail", 1))
	m = decodeMap(t, rec)
	if m["eligible"] != false {
		t.Fatalf("unhealthy candidate must not be eligible: %v", m)
	}
	raw, _ := json.Marshal(m["reasons"])
	if !bytes.Contains(raw, []byte("candidate_not_ready")) {
		t.Fatalf("missing candidate_not_ready: %s", raw)
	}
}

func TestControlRejectsBadHeadersGenerationSlotAndBody(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		name    string
		body    string
		headers map[string]string
		status  int
		code    string
	}{
		{"missing op", `{"slot":"blue"}`, map[string]string{HeaderOperation: "", HeaderGeneration: "0"}, 400, "E_OPERATION_ID_REQUIRED"},
		{"bad op", `{"slot":"blue"}`, map[string]string{HeaderOperation: "bad id!", HeaderGeneration: "0"}, 400, "E_OPERATION_ID_INVALID"},
		{"missing gen", `{"slot":"blue"}`, map[string]string{HeaderOperation: "op-1", HeaderGeneration: ""}, 400, "E_GENERATION_REQUIRED"},
		{"bad gen", `{"slot":"blue"}`, map[string]string{HeaderOperation: "op-1", HeaderGeneration: "x"}, 400, "E_GENERATION_INVALID"},
		{"stale gen", `{"slot":"blue"}`, mutationHeaders("op-1", 99), 409, "E_GENERATION_MISMATCH"},
		{"bad slot", `{"slot":"purple"}`, mutationHeaders("op-1", 0), 400, "E_SLOT_INVALID"},
		{"url slot", `{"slot":"http://127.0.0.1:1"}`, mutationHeaders("op-1", 0), 400, "E_SLOT_INVALID"},
		{"unknown field", `{"slot":"blue","upstream":"http://evil"}`, mutationHeaders("op-1", 0), 400, "E_BODY_INVALID"},
		{"content type", `{"slot":"blue"}`, map[string]string{HeaderOperation: "op-1", HeaderGeneration: "0", "Content-Type": "text/plain"}, 415, "E_CONTENT_TYPE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/control/v1/precheck", bytes.NewBufferString(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+testToken)
			for k, v := range tc.headers {
				if v == "" {
					req.Header.Del(k)
				} else {
					req.Header.Set(k, v)
				}
			}
			// Re-add content type if the case explicitly set one.
			if ct, ok := tc.headers["Content-Type"]; ok {
				req.Header.Set("Content-Type", ct)
			}
			rec := httptest.NewRecorder()
			h.srv.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d body=%s", rec.Code, tc.status, rec.Body.String())
			}
			m := decodeMap(t, rec)
			if m["code"] != tc.code {
				t.Fatalf("code = %v, want %s", m["code"], tc.code)
			}
		})
	}
	if h.probeCalls.Load() != 0 {
		t.Fatalf("invalid requests must not probe: %d", h.probeCalls.Load())
	}
}

func TestDuplicateOperationRejected(t *testing.T) {
	h := newHarness(t)
	rec := h.do(http.MethodPost, "/control/v1/precheck", `{"slot":"blue"}`, mutationHeaders("op-dup", 0))
	if rec.Code != http.StatusOK {
		t.Fatalf("first precheck: %d", rec.Code)
	}
	// Same op id with the new generation is a duplicate.
	rec = h.do(http.MethodPost, "/control/v1/precheck", `{"slot":"blue"}`, mutationHeaders("op-dup", 1))
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate status = %d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeMap(t, rec)
	if m["code"] != "E_DUPLICATE_OPERATION" {
		t.Fatalf("code = %v", m["code"])
	}
}

func TestConcurrentMutationsSingleWinner(t *testing.T) {
	h := newHarness(t)
	const n = 12
	var wg sync.WaitGroup
	var okCount, conflictCount atomic.Int64
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := h.do(http.MethodPost, "/control/v1/precheck", `{"slot":"blue"}`, mutationHeaders("op-concurrent-"+strconv.Itoa(i), 0))
			switch rec.Code {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusConflict:
				conflictCount.Add(1)
			default:
				t.Errorf("unexpected status %d body=%s", rec.Code, rec.Body.String())
			}
		}(i)
	}
	wg.Wait()
	if okCount.Load() != 1 {
		t.Fatalf("expected exactly one winner, ok=%d conflict=%d", okCount.Load(), conflictCount.Load())
	}
	st, _ := h.store.Load()
	if st.Generation != 1 {
		t.Fatalf("generation = %d, want 1", st.Generation)
	}
}

func TestSwitchAndTakeoverRequireExplicitInputsAndGeneration(t *testing.T) {
	h := newHarness(t)
	// Switch requires an explicit expected_version so /healthz 200 alone can never switch.
	rec := h.do(http.MethodPost, "/control/v1/switch", `{"slot":"blue"}`, mutationHeaders("op-switch", 0))
	if rec.Code != http.StatusBadRequest || decodeMap(t, rec)["code"] != "E_EXPECTED_VERSION_REQUIRED" {
		t.Fatalf("switch missing version status=%d body=%s", rec.Code, rec.Body.String())
	}
	// First takeover requires explicit maintenance-window confirmation.
	rec = h.do(http.MethodPost, "/control/v1/takeover", `{}`, mutationHeaders("op-takeover", 0))
	if rec.Code != http.StatusBadRequest || decodeMap(t, rec)["code"] != "E_MAINTENANCE_WINDOW_REQUIRED" {
		t.Fatalf("takeover status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Auth still required.
	rec = h.do(http.MethodPost, "/control/v1/switch", `{"slot":"blue","expected_version":"v2"}`, map[string]string{"Authorization": "", HeaderOperation: "op-s2", HeaderGeneration: "0"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated switch status = %d", rec.Code)
	}
	// Wrong generation rejected before doing any validation/switch.
	rec = h.do(http.MethodPost, "/control/v1/switch", `{"slot":"blue","expected_version":"v2"}`, mutationHeaders("op-s3", 5))
	if rec.Code != http.StatusConflict || decodeMap(t, rec)["code"] != "E_GENERATION_MISMATCH" {
		t.Fatalf("stale switch status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Untakeover switch with correct generation is refused until explicit takeover.
	rec = h.do(http.MethodPost, "/control/v1/switch", `{"slot":"blue","expected_version":"v2"}`, mutationHeaders("op-s4", 0))
	if rec.Code != http.StatusConflict || decodeMap(t, rec)["code"] != "E_NOT_TAKEN_OVER" {
		t.Fatalf("untakeover switch status=%d body=%s", rec.Code, rec.Body.String())
	}
	st, _ := h.store.Load()
	if st.Generation != 0 || st.TakenOver {
		t.Fatalf("refused endpoints changed state: %+v", st)
	}
}

func TestRollbackNoopInUntakeover(t *testing.T) {
	h := newHarness(t)
	rec := h.do(http.MethodPost, "/control/v1/rollback", `{}`, mutationHeaders("op-rollback", 0))
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback status = %d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeMap(t, rec)
	if m["rolled_back"] != false || m["traffic_changed"] != false || m["reason"] != "gateway_not_taken_over" {
		t.Fatalf("unexpected rollback response: %v", m)
	}
	st, _ := h.store.Load()
	if st.Phase != state.PhaseRolledBack || st.TakenOver || st.Generation != 1 {
		t.Fatalf("unexpected state after rollback: %+v", st)
	}
	// Rollback requires generation too.
	rec = h.do(http.MethodPost, "/control/v1/rollback", `{}`, mutationHeaders("op-rollback-2", 0))
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale rollback status = %d", rec.Code)
	}
}

func TestDryRunRejectsNonReadOnlyMissingIdentityOrLeaseHeld(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*check.Result)
		reason string
	}{
		{"writable", func(r *check.Result) { r.WriteMode = "read_write" }, "candidate_not_read_only"},
		{"background", func(r *check.Result) { r.BackgroundTasks = "enabled" }, "candidate_background_tasks_enabled"},
		{"lease held", func(r *check.Result) { r.WriterLeaseHeld = true }, "candidate_holds_writer_lease"},
		{"no identity", func(r *check.Result) { r.DataIdentity = "" }, "missing_data_identity"},
		{"legacy kernel missing fields", func(r *check.Result) { r.WriteMode = ""; r.BackgroundTasks = "" }, "candidate_not_read_only"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			tc.mutate(&h.probeRes)
			slug := strings.ReplaceAll(tc.name, " ", "-")
			rec := h.do(http.MethodPost, "/control/v1/precheck", `{"slot":"blue"}`, mutationHeaders("op-pre-"+slug, 0))
			if rec.Code != http.StatusOK {
				t.Fatalf("precheck status = %d body=%s", rec.Code, rec.Body.String())
			}
			rec = h.do(http.MethodPost, "/control/v1/switch/dry-run", `{"slot":"blue"}`, mutationHeaders("op-dry-"+slug, 1))
			if rec.Code != http.StatusOK {
				t.Fatalf("dry-run status = %d", rec.Code)
			}
			m := decodeMap(t, rec)
			raw, _ := json.Marshal(m["reasons"])
			if m["eligible"] != false || !bytes.Contains(raw, []byte(tc.reason)) {
				t.Fatalf("expected reason %s, got eligible=%v reasons=%s", tc.reason, m["eligible"], raw)
			}
		})
	}
}
