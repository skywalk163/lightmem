package control

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/proxy"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/state"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/switchover"
)

// writeSlot is a scriptable upstream that models the kernel's writer gate:
// once read-only, POST /memories is rejected with the upstream 503 E_READ_ONLY
// (never faked, never retried by the gateway).
type writeSlot struct {
	name      string
	mu        sync.Mutex
	readOnly  bool
	writable  bool
	promoted  bool
	slowFacts map[string]chan struct{}
	entered   chan string
}

func newWriteSlot(name string, writable bool) *writeSlot {
	return &writeSlot{name: name, writable: writable, slowFacts: map[string]chan struct{}{}, entered: make(chan string, 16)}
}

func (s *writeSlot) setReadOnly(v bool) {
	s.mu.Lock()
	s.readOnly = v
	s.mu.Unlock()
}

func (s *writeSlot) setWritable(v bool) {
	s.mu.Lock()
	s.writable = v
	s.mu.Unlock()
}

func (s *writeSlot) setPromoted(v bool) {
	s.mu.Lock()
	s.promoted = v
	s.mu.Unlock()
}

func (s *writeSlot) state() (readOnly, writable, promoted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readOnly, s.writable, s.promoted
}

func (s *writeSlot) blockFact(fact string) chan struct{} {
	ch := make(chan struct{})
	s.mu.Lock()
	s.slowFacts[fact] = ch
	s.mu.Unlock()
	return ch
}

func (s *writeSlot) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(s.name))
		case r.Method == http.MethodPost && r.URL.Path == "/tools/memory/recall":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("[]"))
		case r.Method == http.MethodPost && r.URL.Path == "/memories":
			body, _ := io.ReadAll(r.Body)
			var req struct {
				Fact string `json:"fact"`
			}
			_ = json.Unmarshal(body, &req)
			select {
			case s.entered <- req.Fact:
			default:
			}
			s.mu.Lock()
			ch := s.slowFacts[req.Fact]
			ro := s.readOnly
			wr := s.writable
			s.mu.Unlock()
			if ch != nil {
				<-ch
			}
			if ro || !wr {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"slot is read-only","code":"E_READ_ONLY"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"status":"created","slot":"` + s.name + `"}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(s.name))
		}
	})
}

func postWrite(router *proxy.Router, fact string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(`{"fact":"`+fact+`"}`)))
	return rec
}

func waitCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestSwitchHoldsWritesAcrossQuiesceAndHandoff(t *testing.T) {
	blue := newWriteSlot("blue", true)
	green := newWriteSlot("green", false)
	sh := newSwitchHarness(t, blue.Handler(), green.Handler())
	gen := sh.activateBlue(t)
	sh.quiesceFn = func(slot state.Slot) error {
		if slot == state.SlotBlue {
			blue.setReadOnly(true)
		}
		if slot == state.SlotGreen {
			green.setReadOnly(true)
		}
		return nil
	}
	// Candidate becomes writable only while the old writer is quiesced.
	sh.validator.postFn = func(slot state.Slot) switchover.Evidence {
		if slot != state.SlotGreen {
			return evidenceWith(false, "unexpected candidate slot")
		}
		blueRO, _, _ := blue.state()
		if !blueRO {
			return evidenceWith(false, "old slot not quiesced yet")
		}
		green.setWritable(true)
		green.setPromoted(true)
		return evidenceWith(true, "")
	}

	// One slow write is already in flight on the old writer when the switch starts.
	releaseSlow := blue.blockFact("slow")
	slowDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { slowDone <- postWrite(sh.router, "slow") }()
	waitCond(t, "slow write to reach blue", func() bool {
		blue.mu.Lock()
		_, ok := blue.slowFacts["slow"]
		blue.mu.Unlock()
		return ok
	})
	waitCond(t, "slow write in-flight", func() bool { return sh.router.WriteInflight(state.SlotBlue) == 1 })

	swDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		swDone <- sh.do(http.MethodPost, "/control/v1/switch",
			`{"slot":"green","expected_version":"v2","drain_timeout_ms":1000,"handoff_timeout_ms":1500}`,
			mutationHeaders("op-sw-hold", gen))
	}()
	waitCond(t, "write gate closed", sh.router.WriteGateClosed)

	// The old slot must NOT be quiesced while a write is still in flight.
	time.Sleep(40 * time.Millisecond)
	if got := sh.quiesceCalls(); len(got) != 0 {
		t.Fatalf("old slot was quiesced while a write was still in flight: %v", got)
	}

	// New writes arriving now are held at the gateway (not sent to old, not 503).
	const held = 4
	heldDone := make([]chan *httptest.ResponseRecorder, held)
	for i := 0; i < held; i++ {
		heldDone[i] = make(chan *httptest.ResponseRecorder, 1)
		go func(i int) {
			heldDone[i] <- postWrite(sh.router, "held-"+string(rune('a'+i)))
		}(i)
	}
	waitCond(t, "writes held", func() bool { return sh.router.HeldWrites() == held })

	// Reads keep flowing to the old (still writable) slot while writes wait.
	rec := httptest.NewRecorder()
	sh.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search?tenant_id=t", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "blue" {
		t.Fatalf("read during closed gate: code=%d body=%q", rec.Code, rec.Body.String())
	}
	for _, ch := range heldDone {
		select {
		case r := <-ch:
			t.Fatalf("write was not held: status=%d body=%s", r.Code, r.Body.String())
		default:
		}
	}

	// Completing the in-flight write lets the handoff proceed.
	close(releaseSlow)
	if r := <-slowDone; r.Code != http.StatusCreated {
		t.Fatalf("slow write status = %d body=%s, want 201 from old writer", r.Code, r.Body.String())
	}
	sw := <-swDone
	if sw.Code != http.StatusOK {
		t.Fatalf("switch status = %d body=%s", sw.Code, sw.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(sw.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode switch body: %v", err)
	}
	if body["switched"] != true {
		t.Fatalf("switch body: %v", body)
	}
	for i, ch := range heldDone {
		r := <-ch
		if r.Code != http.StatusCreated {
			t.Fatalf("held write %d status = %d body=%s, want 201 from new writer", i, r.Code, r.Body.String())
		}
		if !strings.Contains(r.Body.String(), `"slot":"green"`) {
			t.Fatalf("held write %d did not land on new writer: %s", i, r.Body.String())
		}
	}
	if got := sh.quiesceCalls(); len(got) != 1 || got[0] != state.SlotBlue {
		t.Fatalf("quiesce calls = %v, want [blue]", got)
	}
	if got := sh.stopCalls(); len(got) != 1 || got[0] != state.SlotBlue {
		t.Fatalf("stop calls = %v, want [blue]", got)
	}
	st, _ := sh.store.Load()
	if st.ActiveSlot != state.SlotGreen || st.Phase != state.PhaseSwitched {
		t.Fatalf("state after switch: %+v", st)
	}
	if st.LastSwitch == nil || st.LastSwitch.WriteHeldPeak < held {
		t.Fatalf("write held peak evidence: %+v", st.LastSwitch)
	}
}

func TestSwitchAbortsBeforeQuiesceWhenInFlightWriteTimesOut(t *testing.T) {
	blue := newWriteSlot("blue", true)
	green := newWriteSlot("green", false)
	sh := newSwitchHarness(t, blue.Handler(), green.Handler())
	gen := sh.activateBlue(t)
	sh.quiesceFn = func(slot state.Slot) error {
		if slot == state.SlotBlue {
			blue.setReadOnly(true)
		}
		return nil
	}
	sh.validator.postFn = func(slot state.Slot) switchover.Evidence {
		green.setWritable(true)
		green.setPromoted(true)
		return evidenceWith(true, "")
	}

	releaseSlow := blue.blockFact("stuck")
	slowDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { slowDone <- postWrite(sh.router, "stuck") }()
	waitCond(t, "stuck write in-flight", func() bool { return sh.router.WriteInflight(state.SlotBlue) == 1 })

	swDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		swDone <- sh.do(http.MethodPost, "/control/v1/switch",
			`{"slot":"green","expected_version":"v2","drain_timeout_ms":1000,"handoff_timeout_ms":80}`,
			mutationHeaders("op-sw-abort", gen))
	}()
	waitCond(t, "write gate closed", sh.router.WriteGateClosed)
	// A write arriving during the closed gate is held and released once the
	// aborted handoff reopens the gate.
	heldDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { heldDone <- postWrite(sh.router, "held-during-abort") }()
	waitCond(t, "write held", func() bool { return sh.router.HeldWrites() == 1 })

	sw := <-swDone
	if sw.Code != http.StatusGatewayTimeout {
		t.Fatalf("aborted switch status = %d body=%s, want 504", sw.Code, sw.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(sw.Body.Bytes(), &body)
	if body["code"] != "E_WRITE_DRAIN_TIMEOUT" || body["traffic_changed"] != false {
		t.Fatalf("aborted switch body: %v", body)
	}
	if got := sh.quiesceCalls(); len(got) != 0 {
		t.Fatalf("quiesce ran despite aborted write drain: %v", got)
	}
	if got := sh.stopCalls(); len(got) != 0 {
		t.Fatalf("stop ran despite aborted write drain: %v", got)
	}
	if active, _ := sh.router.Active(); active != state.SlotBlue {
		t.Fatalf("active slot changed on aborted switch: %s", active)
	}
	if ro, wr, _ := blue.state(); ro || !wr {
		t.Fatalf("old slot must remain writable after abort: readOnly=%v writable=%v", ro, wr)
	}

	// The held write is released to the still-active old writer and succeeds.
	if r := <-heldDone; r.Code != http.StatusCreated || !strings.Contains(r.Body.String(), `"slot":"blue"`) {
		t.Fatalf("held write after abort: code=%d body=%s", r.Code, r.Body.String())
	}
	close(releaseSlow)
	if r := <-slowDone; r.Code != http.StatusCreated {
		t.Fatalf("stuck write status = %d body=%s, want 201", r.Code, r.Body.String())
	}
	st, _ := sh.store.Load()
	if st.Phase != state.PhaseFailed || st.ActiveSlot != state.SlotBlue || st.LastSwitch == nil || st.LastSwitch.Error == "" {
		t.Fatalf("state after aborted switch: %+v", st)
	}
	if st.LastSwitch.WriteDrainMS < 70 {
		t.Fatalf("write_drain_ms = %d, want >= 70", st.LastSwitch.WriteDrainMS)
	}
	// Old writer is still healthy: a later switch succeeds normally.
	rec := sh.do(http.MethodPost, "/control/v1/switch",
		`{"slot":"green","expected_version":"v2","drain_timeout_ms":1000,"handoff_timeout_ms":500}`,
		mutationHeaders("op-sw-after-abort", st.Generation))
	if rec.Code != http.StatusOK {
		t.Fatalf("recovery switch status = %d body=%s", rec.Code, rec.Body.String())
	}
}

// setupRollbackHarness activates blue, switches to green, and leaves blue as a
// quiesced, promotable standby controlled by the returned state machine.
func setupRollbackHarness(t *testing.T) (*switchHarness, *writeSlot, *writeSlot, uint64) {
	t.Helper()
	blue := newWriteSlot("blue", true)
	green := newWriteSlot("green", false)
	sh := newSwitchHarness(t, blue.Handler(), green.Handler())
	gen := sh.activateBlue(t)
	sh.quiesceFn = func(slot state.Slot) error {
		switch slot {
		case state.SlotBlue:
			blue.setReadOnly(true)
			blue.setWritable(false)
		case state.SlotGreen:
			green.setReadOnly(true)
			green.setWritable(false)
			// The promoted standby acquires the lease shortly after release.
			go func() {
				time.Sleep(40 * time.Millisecond)
				blue.setReadOnly(false)
				blue.setWritable(true)
				blue.setPromoted(true)
			}()
		}
		return nil
	}
	sh.validator.postFn = func(slot state.Slot) switchover.Evidence {
		greenRO, greenW, _ := green.state()
		blueRO, blueW, bluePromoted := blue.state()
		if slot == state.SlotGreen {
			// setup switch: blue is the old writer (quiesced), green the candidate.
			if !blueRO {
				return evidenceWith(false, "old slot not quiesced yet")
			}
			if blueW {
				blue.setWritable(false)
			}
			green.setReadOnly(false)
			green.setWritable(true)
			green.setPromoted(true)
			return evidenceWith(true, "")
		}
		// rollback: green is the old writer (quiesced), blue the promoted standby.
		if !greenRO || greenW || blueRO || !blueW || !bluePromoted {
			return evidenceWith(false, "candidate not promoted writable yet")
		}
		return evidenceWith(true, "")
	}
	sw := sh.do(http.MethodPost, "/control/v1/switch",
		`{"slot":"green","expected_version":"v2","drain_timeout_ms":1000,"handoff_timeout_ms":1500}`,
		mutationHeaders("op-sw-setup", gen))
	if sw.Code != http.StatusOK {
		t.Fatalf("setup switch failed: %d %s", sw.Code, sw.Body.String())
	}
	st, _ := sh.store.Load()
	// Reset quiesce/stop recordings so assertions only observe the rollback.
	sh.quiesceMu.Lock()
	sh.quiesced = nil
	sh.quiesceMu.Unlock()
	sh.stopMu.Lock()
	sh.stopped = nil
	sh.stopMu.Unlock()
	return sh, blue, green, st.Generation
}

func TestRollbackHoldsWritesUntilTargetPromoted(t *testing.T) {
	sh, _, green, gen := setupRollbackHarness(t)
	if ro, wr, _ := green.state(); ro || !wr {
		t.Fatalf("green should be the writable writer after setup switch: ro=%v wr=%v", ro, wr)
	}
	rbDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rbDone <- sh.do(http.MethodPost, "/control/v1/rollback", `{}`, mutationHeaders("op-rb-hold", gen))
	}()
	waitCond(t, "write gate closed for rollback", sh.router.WriteGateClosed)
	const held = 3
	heldDone := make([]chan *httptest.ResponseRecorder, held)
	for i := 0; i < held; i++ {
		heldDone[i] = make(chan *httptest.ResponseRecorder, 1)
		go func(i int) { heldDone[i] <- postWrite(sh.router, "rb-held-"+string(rune('a'+i))) }(i)
	}
	waitCond(t, "rollback writes held", func() bool { return sh.router.HeldWrites() == held })
	for i, ch := range heldDone {
		select {
		case r := <-ch:
			t.Fatalf("rollback write %d was not held: %d %s", i, r.Code, r.Body.String())
		default:
		}
	}
	rb := <-rbDone
	if rb.Code != http.StatusOK {
		t.Fatalf("rollback status = %d body=%s", rb.Code, rb.Body.String())
	}
	for i, ch := range heldDone {
		r := <-ch
		if r.Code != http.StatusCreated || !strings.Contains(r.Body.String(), `"slot":"blue"`) {
			t.Fatalf("rollback held write %d: code=%d body=%s, want 201 from blue", i, r.Code, r.Body.String())
		}
	}
	if got := sh.quiesceCalls(); len(got) != 1 || got[0] != state.SlotGreen {
		t.Fatalf("rollback quiesce calls = %v, want [green]", got)
	}
	st, _ := sh.store.Load()
	if st.Phase != state.PhaseRolledBack || st.ActiveSlot != state.SlotBlue {
		t.Fatalf("state after rollback: %+v", st)
	}
	if st.LastSwitch == nil || st.LastSwitch.Kind != "rollback" || st.LastSwitch.WriteHeldPeak < held {
		t.Fatalf("rollback evidence: %+v", st.LastSwitch)
	}
	if len(st.LastSwitch.PostChecks) == 0 {
		t.Fatalf("rollback post-handoff checks were not recorded")
	}
}

func TestRollbackHandoffFailureKeepsTrafficAndRecordsChecks(t *testing.T) {
	sh, blue, green, gen := setupRollbackHarness(t)
	// Candidate never becomes writable: rollback must fail before switching.
	sh.validator.postFn = func(slot state.Slot) switchover.Evidence {
		return evidenceWith(false, "candidate_writable: write_mode=read_only")
	}
	blue.setPromoted(false)
	rb := sh.do(http.MethodPost, "/control/v1/rollback", `{}`, mutationHeaders("op-rb-fail", gen))
	if rb.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed rollback status = %d body=%s, want 503", rb.Code, rb.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(rb.Body.Bytes(), &body)
	if body["code"] != "E_ROLLBACK_HANDOFF_FAILED" || body["traffic_changed"] != false {
		t.Fatalf("failed rollback body: %v", body)
	}
	if active, _ := sh.router.Active(); active != state.SlotGreen {
		t.Fatalf("traffic changed on failed rollback: %s", active)
	}
	st, _ := sh.store.Load()
	if st.Phase != state.PhaseFailed || st.ActiveSlot != state.SlotGreen {
		t.Fatalf("state after failed rollback: %+v", st)
	}
	if st.LastSwitch == nil || len(st.LastSwitch.PostChecks) == 0 || st.LastSwitch.Error == "" {
		t.Fatalf("failed rollback evidence: %+v", st.LastSwitch)
	}
	foundWarn := false
	for _, w := range st.LastSwitch.Warnings {
		if strings.Contains(w, "quiesced") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("missing writer recovery warning: %v", st.LastSwitch.Warnings)
	}
	// Gate must not stay closed after a failed rollback.
	if sh.router.WriteGateClosed() {
		t.Fatalf("write gate left closed after failed rollback")
	}
	_ = green
}

func TestRollbackWriteDrainTimeoutAbortsBeforeQuiesce(t *testing.T) {
	sh, _, green, gen := setupRollbackHarness(t)
	sh.harness.srv.HandoffTimeout = 80 * time.Millisecond
	releaseSlow := green.blockFact("rb-slow")
	slowDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { slowDone <- postWrite(sh.router, "rb-slow") }()
	waitCond(t, "slow green write in-flight", func() bool { return sh.router.WriteInflight(state.SlotGreen) == 1 })

	rbDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rbDone <- sh.do(http.MethodPost, "/control/v1/rollback", `{}`, mutationHeaders("op-rb-abort", gen))
	}()
	waitCond(t, "write gate closed for rollback", sh.router.WriteGateClosed)
	heldDone := make(chan *httptest.ResponseRecorder, 1)
	go func() { heldDone <- postWrite(sh.router, "rb-held-abort") }()
	waitCond(t, "write held", func() bool { return sh.router.HeldWrites() == 1 })

	rb := <-rbDone
	if rb.Code != http.StatusGatewayTimeout {
		t.Fatalf("aborted rollback status = %d body=%s, want 504", rb.Code, rb.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(rb.Body.Bytes(), &body)
	if body["code"] != "E_WRITE_DRAIN_TIMEOUT" || body["traffic_changed"] != false {
		t.Fatalf("aborted rollback body: %v", body)
	}
	if got := sh.quiesceCalls(); len(got) != 0 {
		t.Fatalf("current slot was quiesced despite aborted write drain: %v", got)
	}
	if active, _ := sh.router.Active(); active != state.SlotGreen {
		t.Fatalf("active changed on aborted rollback: %s", active)
	}
	if ro, wr, _ := green.state(); ro || !wr {
		t.Fatalf("current slot must stay writable after aborted rollback: ro=%v wr=%v", ro, wr)
	}
	if r := <-heldDone; r.Code != http.StatusCreated || !strings.Contains(r.Body.String(), `"slot":"green"`) {
		t.Fatalf("held write after aborted rollback: code=%d body=%s", r.Code, r.Body.String())
	}
	close(releaseSlow)
	if r := <-slowDone; r.Code != http.StatusCreated {
		t.Fatalf("slow green write status = %d, want 201", r.Code)
	}
	st, _ := sh.store.Load()
	if st.Phase != state.PhaseFailed || st.ActiveSlot != state.SlotGreen {
		t.Fatalf("state after aborted rollback: %+v", st)
	}
}
