package control

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/proxy"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/state"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/switchover"
)

type fakeSwitchValidator struct {
	mu        sync.Mutex
	pre       switchover.Evidence
	post      switchover.Evidence
	takeover  switchover.Evidence
	rollback  switchover.Evidence
	postCalls atomic.Int64
	// postFn, when set, overrides the fixed post-handoff evidence so tests can
	// model a candidate that only becomes writable after the old writer is
	// quiesced. slot is the candidate slot being validated.
	postFn func(slot state.Slot) switchover.Evidence
}

func (f *fakeSwitchValidator) setPre(ok bool, detail string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pre = evidenceWith(ok, detail)
}
func (f *fakeSwitchValidator) setPost(ok bool, detail string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.post = evidenceWith(ok, detail)
}
func (f *fakeSwitchValidator) setTakeover(ok bool, detail string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.takeover = evidenceWith(ok, detail)
}
func (f *fakeSwitchValidator) setRollback(ok bool, detail string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rollback = evidenceWith(ok, detail)
}
func evidenceWith(ok bool, detail string) switchover.Evidence {
	ev := switchover.Evidence{
		OK: ok, Version: "v2", DataIdentity: "pgvector:test1234",
		WriteMode: "read_write", BackgroundTasks: "enabled", WriterRole: "active", WriterLeaseHeld: true,
	}
	if !ok {
		ev.Checks = []switchover.Check{{Name: "fake_check", OK: false, Detail: detail}}
		ev.Error = "fake_check: " + detail
	} else {
		ev.Checks = []switchover.Check{{Name: "fake_check", OK: true}}
	}
	return ev
}

func (f *fakeSwitchValidator) ValidatePre(ctx context.Context, oldUpstream, candidateUpstream, expectedVersion string, slot state.Slot) switchover.Evidence {
	f.mu.Lock()
	defer f.mu.Unlock()
	ev := f.pre
	ev.Slot = slot
	return ev
}
func (f *fakeSwitchValidator) ValidatePostHandoff(ctx context.Context, oldUpstream, candidateUpstream, expectedVersion string, slot state.Slot) switchover.Evidence {
	f.postCalls.Add(1)
	f.mu.Lock()
	fn := f.postFn
	f.mu.Unlock()
	if fn != nil {
		ev := fn(slot)
		ev.Slot = slot
		return ev
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ev := f.post
	ev.Slot = slot
	return ev
}
func (f *fakeSwitchValidator) ValidateTakeover(ctx context.Context, upstream, expectedVersion string, slot state.Slot) switchover.Evidence {
	f.mu.Lock()
	defer f.mu.Unlock()
	ev := f.takeover
	ev.Slot = slot
	return ev
}
func (f *fakeSwitchValidator) ValidateRollback(ctx context.Context, upstream, expectDataIdentity string, slot state.Slot) switchover.Evidence {
	f.mu.Lock()
	defer f.mu.Unlock()
	ev := f.rollback
	ev.Slot = slot
	return ev
}

type switchHarness struct {
	*harness
	validator *fakeSwitchValidator
	router    *proxy.Router
	quiesceMu sync.Mutex
	quiesced  []state.Slot
	stopMu    sync.Mutex
	stopped   []state.Slot
	stopFn    func(slot state.Slot) error
	quiesceFn func(slot state.Slot) error
}

func serverAddr(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	u := strings.TrimPrefix(srv.URL, "http://")
	if u == "" {
		t.Fatal("empty server URL")
	}
	return u
}

func newSwitchHarness(t *testing.T, blue, green http.Handler) *switchHarness {
	t.Helper()
	blueSrv := httptest.NewServer(blue)
	t.Cleanup(blueSrv.Close)
	greenSrv := httptest.NewServer(green)
	t.Cleanup(greenSrv.Close)
	blueAddr, greenAddr := serverAddr(t, blueSrv), serverAddr(t, greenSrv)

	store, err := state.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureInitial(blueAddr, greenAddr); err != nil {
		t.Fatal(err)
	}
	router, err := proxy.NewRouter(proxy.Options{Blue: blueAddr, Green: greenAddr, Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	sh := &switchHarness{validator: &fakeSwitchValidator{}}
	sh.validator.setPre(true, "")
	sh.validator.setPost(true, "")
	sh.validator.setTakeover(true, "")
	sh.validator.setRollback(true, "")
	h := &harness{t: t, store: store}
	sh.harness = h
	sh.router = router
	h.srv = &Server{
		Store: store, Router: router, Token: testToken,
		Slots:           map[state.Slot]string{state.SlotBlue: blueAddr, state.SlotGreen: greenAddr},
		Validator:       sh.validator,
		ExpectedVersion: "v2",
		DrainTimeout:    2 * time.Second,
		HandoffTimeout:  300 * time.Millisecond,
		StopTimeout:     500 * time.Millisecond,
		PollInterval:    5 * time.Millisecond,
	}
	h.srv.Quiesce = func(_ context.Context, slot state.Slot) error {
		sh.quiesceMu.Lock()
		sh.quiesced = append(sh.quiesced, slot)
		sh.quiesceMu.Unlock()
		if sh.quiesceFn != nil {
			return sh.quiesceFn(slot)
		}
		return nil
	}
	h.srv.StopOld = func(_ context.Context, slot state.Slot) error {
		if sh.stopFn != nil {
			if err := sh.stopFn(slot); err != nil {
				return err
			}
		}
		sh.stopMu.Lock()
		sh.stopped = append(sh.stopped, slot)
		sh.stopMu.Unlock()
		return nil
	}
	return sh
}

func (sh *switchHarness) activateBlue(t *testing.T) uint64 {
	t.Helper()
	st, err := sh.store.Mutate(nil, "op-init", func(st *state.State) error {
		st.TakenOver = true
		st.ActiveSlot = state.SlotBlue
		st.Phase = state.PhaseTakenOver
		st.Slots[state.SlotBlue].Role = "active"
		st.Slots[state.SlotGreen].Role = "standby"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sh.router.SetActive(true, state.SlotBlue); err != nil {
		t.Fatal(err)
	}
	return st.Generation
}

func (sh *switchHarness) quiesceCalls() []state.Slot {
	sh.quiesceMu.Lock()
	defer sh.quiesceMu.Unlock()
	return append([]state.Slot(nil), sh.quiesced...)
}

func (sh *switchHarness) stopCalls() []state.Slot {
	sh.stopMu.Lock()
	defer sh.stopMu.Unlock()
	return append([]state.Slot(nil), sh.stopped...)
}

func TestSwitchPrecheckFailureKeepsOldActive(t *testing.T) {
	var blueHits, greenHits atomic.Int64
	blue := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { blueHits.Add(1); _, _ = w.Write([]byte("blue")) })
	green := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { greenHits.Add(1); _, _ = w.Write([]byte("green")) })
	sh := newSwitchHarness(t, blue, green)
	gen := sh.activateBlue(t)
	sh.validator.setPre(false, "candidate_version mismatch")
	rec := sh.do(http.MethodPost, "/control/v1/switch", `{"slot":"green","expected_version":"v2"}`, mutationHeaders("op-sw-pre-fail", gen))
	if rec.Code != http.StatusConflict {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeMap(t, rec)
	if m["code"] != "E_PRECHECK_FAILED" || m["switched"] != false || m["traffic_changed"] != false {
		t.Fatalf("unexpected response: %v", m)
	}
	if active, taken := sh.router.Active(); !taken || active != state.SlotBlue {
		t.Fatalf("router changed: active=%s taken=%v", active, taken)
	}
	st, _ := sh.store.Load()
	if st.ActiveSlot != state.SlotBlue || st.Phase != state.PhaseFailed || st.LastSwitch == nil || st.LastSwitch.Error == "" {
		t.Fatalf("state not recorded correctly: %+v", st)
	}
	if got := len(sh.quiesceCalls()); got != 0 {
		t.Fatalf("quiesce must not run on precheck failure: %v", sh.quiesceCalls())
	}
	// Traffic still goes to blue only.
	req := httptest.NewRequest(http.MethodGet, "/slow", nil)
	w := httptest.NewRecorder()
	sh.router.ServeHTTP(w, req)
	if w.Code != 200 || w.Body.String() != "blue" || greenHits.Load() != 0 {
		t.Fatalf("traffic after failure: code=%d body=%q greenHits=%d", w.Code, w.Body.String(), greenHits.Load())
	}
}

func TestSwitchHappyPathDrainsInflightAndStopsOldOnlyAfterDrain(t *testing.T) {
	blueStarted := make(chan struct{})
	releaseBlue := make(chan struct{})
	blue := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(blueStarted)
			<-releaseBlue
			_, _ = w.Write([]byte("blue-slow"))
			return
		}
		_, _ = w.Write([]byte("blue"))
	})
	green := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("green")) })
	sh := newSwitchHarness(t, blue, green)
	gen := sh.activateBlue(t)

	slowDone := make(chan string, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/slow", nil)
		w := httptest.NewRecorder()
		sh.router.ServeHTTP(w, req)
		slowDone <- w.Body.String()
	}()
	<-blueStarted

	stopObserved := make(chan struct{}, 1)
	sh.stopFn = func(slot state.Slot) error {
		if sh.router.Inflight(state.SlotBlue) != 0 {
			return nil
		}
		stopObserved <- struct{}{}
		return nil
	}
	switchDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		switchDone <- sh.do(http.MethodPost, "/control/v1/switch",
			`{"slot":"green","expected_version":"v2","drain_timeout_ms":2000}`,
			mutationHeaders("op-sw-ok", gen))
	}()
	// Wait until drain is actually waiting for the in-flight blue request.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if active, _ := sh.router.Active(); active == state.SlotGreen {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if active, _ := sh.router.Active(); active != state.SlotGreen {
		t.Fatalf("router did not switch to green")
	}
	if len(sh.stopCalls()) != 0 {
		t.Fatal("old process stopped before in-flight request completed")
	}
	// New requests during drain go to green immediately.
	w := httptest.NewRecorder()
	sh.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))
	if w.Code != 200 || w.Body.String() != "green" {
		t.Fatalf("new request during drain: code=%d body=%q", w.Code, w.Body.String())
	}
	close(releaseBlue)
	if body := <-slowDone; body != "blue-slow" {
		t.Fatalf("in-flight old request body=%q", body)
	}
	rec := <-switchDone
	if rec.Code != http.StatusOK {
		t.Fatalf("switch status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeMap(t, rec)
	if m["switched"] != true || m["from_slot"] != "blue" || m["to_slot"] != "green" || m["old_stopped"] != true {
		t.Fatalf("unexpected switch response: %v", m)
	}
	if got := sh.stopCalls(); len(got) != 1 || got[0] != state.SlotBlue {
		t.Fatalf("stop calls=%v", got)
	}
	select {
	case <-stopObserved:
	default:
		t.Fatal("stop was not called only after drain reached inflight=0")
	}
	if q := sh.quiesceCalls(); len(q) != 1 || q[0] != state.SlotBlue {
		t.Fatalf("expected quiesce old blue, got %v", q)
	}
	st, _ := sh.store.Load()
	if st.Phase != state.PhaseSwitched || st.ActiveSlot != state.SlotGreen || st.Draining == nil || !st.Draining.Completed || st.Draining.InflightAtStart != 1 {
		t.Fatalf("unexpected state: %+v", st)
	}
	if st.Rollback == nil || st.Rollback.ActiveSlot != state.SlotBlue {
		t.Fatalf("rollback point missing: %+v", st.Rollback)
	}
	if st.LastSwitch == nil || st.LastSwitch.Kind != "switch" || st.LastSwitch.OldStopped != true || st.LastSwitch.DrainInflight != 1 {
		t.Fatalf("evidence wrong: %+v", st.LastSwitch)
	}
}

func TestSwitchDrainTimeoutRollsTrafficBackWithoutStoppingOld(t *testing.T) {
	blueStarted := make(chan struct{})
	releaseBlue := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseBlue) }) }
	t.Cleanup(release)
	blue := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hang" {
			close(blueStarted)
			<-releaseBlue
			_, _ = w.Write([]byte("late"))
			return
		}
		_, _ = w.Write([]byte("blue"))
	})
	green := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("green")) })
	sh := newSwitchHarness(t, blue, green)
	gen := sh.activateBlue(t)

	go func() {
		w := httptest.NewRecorder()
		sh.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/hang", nil))
	}()
	<-blueStarted

	rec := sh.do(http.MethodPost, "/control/v1/switch",
		`{"slot":"green","expected_version":"v2","drain_timeout_ms":150,"handoff_timeout_ms":300}`,
		mutationHeaders("op-sw-timeout", gen))
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeMap(t, rec)
	if m["code"] != "E_DRAIN_TIMEOUT" || m["rolled_back"] != true || m["traffic_changed"] != false {
		t.Fatalf("unexpected response: %v", m)
	}
	if active, _ := sh.router.Active(); active != state.SlotBlue {
		t.Fatalf("traffic not returned to blue: %s", active)
	}
	if len(sh.stopCalls()) != 0 {
		t.Fatalf("must not stop old on drain timeout: %v", sh.stopCalls())
	}
	// Old request is still alive (not killed); release it and verify it completes.
	release()
	time.Sleep(30 * time.Millisecond)
	st, _ := sh.store.Load()
	if st.Phase != state.PhaseRolledBack || st.ActiveSlot != state.SlotBlue {
		t.Fatalf("state after drain timeout: %+v", st)
	}
	if st.LastSwitch == nil || !st.LastSwitch.RolledBack || !strings.Contains(st.LastSwitch.Error, "drain") {
		t.Fatalf("evidence missing: %+v", st.LastSwitch)
	}
	if st.Draining == nil || st.Draining.Completed || st.Draining.Error == "" {
		t.Fatalf("draining evidence wrong: %+v", st.Draining)
	}
	// Rollback attempted to quiesce the promoted candidate after old was already quiesced.
	q := sh.quiesceCalls()
	if len(q) != 2 || q[0] != state.SlotBlue || q[1] != state.SlotGreen {
		t.Fatalf("quiesce calls=%v", q)
	}
}

func TestSwitchHandoffFailureKeepsOldActive(t *testing.T) {
	blue := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("blue")) })
	green := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("green")) })
	sh := newSwitchHarness(t, blue, green)
	gen := sh.activateBlue(t)
	sh.validator.setPost(false, "candidate never promoted")
	rec := sh.do(http.MethodPost, "/control/v1/switch",
		`{"slot":"green","expected_version":"v2","handoff_timeout_ms":120}`,
		mutationHeaders("op-sw-handoff-fail", gen))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeMap(t, rec)
	if m["code"] != "E_SWITCH_HANDOFF_FAILED" || m["switched"] != false || m["traffic_changed"] != false {
		t.Fatalf("unexpected response: %v", m)
	}
	if active, _ := sh.router.Active(); active != state.SlotBlue {
		t.Fatalf("router changed on handoff failure: %s", active)
	}
	if len(sh.stopCalls()) != 0 {
		t.Fatalf("old must not be stopped on handoff failure")
	}
	st, _ := sh.store.Load()
	if st.Phase != state.PhaseFailed || st.ActiveSlot != state.SlotBlue || !strings.Contains(st.LastError, "handoff") {
		t.Fatalf("state after handoff failure: %+v", st)
	}
	if sh.validator.postCalls.Load() < 2 {
		t.Fatalf("expected repeated handoff validation, got %d", sh.validator.postCalls.Load())
	}
}

func TestTakeoverAndLiveRollback(t *testing.T) {
	blue := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("blue")) })
	green := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("green")) })
	sh := newSwitchHarness(t, blue, green)

	// Untakeover: switch refused, takeover requires confirmation.
	rec := sh.do(http.MethodPost, "/control/v1/switch", `{"slot":"blue","expected_version":"v2"}`, mutationHeaders("op-pre-takeover", 0))
	if rec.Code != http.StatusConflict || decodeMap(t, rec)["code"] != "E_NOT_TAKEN_OVER" {
		t.Fatalf("untakeover switch: %d %s", rec.Code, rec.Body.String())
	}
	rec = sh.do(http.MethodPost, "/control/v1/takeover", `{"slot":"blue","expected_version":"v2"}`, mutationHeaders("op-takeover-noconfirm", 0))
	if rec.Code != http.StatusBadRequest || decodeMap(t, rec)["code"] != "E_MAINTENANCE_WINDOW_REQUIRED" {
		t.Fatalf("takeover without confirm: %d %s", rec.Code, rec.Body.String())
	}
	rec = sh.do(http.MethodPost, "/control/v1/takeover",
		`{"slot":"blue","expected_version":"v2","confirm_maintenance_window":true}`,
		mutationHeaders("op-takeover-ok", 0))
	if rec.Code != http.StatusOK {
		t.Fatalf("takeover status=%d body=%s", rec.Code, rec.Body.String())
	}
	st, _ := sh.store.Load()
	if !st.TakenOver || st.ActiveSlot != state.SlotBlue || st.Generation != 1 {
		t.Fatalf("state after takeover: %+v", st)
	}
	if active, taken := sh.router.Active(); !taken || active != state.SlotBlue {
		t.Fatalf("router after takeover: %s %v", active, taken)
	}

	// Switch blue -> green.
	rec = sh.do(http.MethodPost, "/control/v1/switch",
		`{"slot":"green","expected_version":"v2","drain_timeout_ms":500}`,
		mutationHeaders("op-sw-1", st.Generation))
	if rec.Code != http.StatusOK {
		t.Fatalf("switch status=%d body=%s", rec.Code, rec.Body.String())
	}
	st, _ = sh.store.Load()
	if st.ActiveSlot != state.SlotGreen || st.Phase != state.PhaseSwitched {
		t.Fatalf("state after switch: %+v", st)
	}
	gen := st.Generation

	// Unhealthy rollback target keeps green active.
	sh.validator.setRollback(false, "rollback target unhealthy")
	rec = sh.do(http.MethodPost, "/control/v1/rollback", `{}`, mutationHeaders("op-rb-bad", gen))
	if rec.Code != http.StatusConflict || decodeMap(t, rec)["code"] != "E_ROLLBACK_TARGET_UNHEALTHY" {
		t.Fatalf("bad rollback: %d %s", rec.Code, rec.Body.String())
	}
	if active, _ := sh.router.Active(); active != state.SlotGreen {
		t.Fatalf("unhealthy rollback changed traffic: %s", active)
	}
	st, _ = sh.store.Load()
	if st.ActiveSlot != state.SlotGreen || st.Generation != gen+1 {
		t.Fatalf("state after rejected rollback: %+v", st)
	}
	gen = st.Generation

	// Successful live rollback returns traffic to blue and drains green.
	sh.validator.setRollback(true, "")
	rec = sh.do(http.MethodPost, "/control/v1/rollback", `{}`, mutationHeaders("op-rb-ok", gen))
	if rec.Code != http.StatusOK {
		t.Fatalf("rollback status=%d body=%s", rec.Code, rec.Body.String())
	}
	m := decodeMap(t, rec)
	if m["rolled_back"] != true || m["traffic_changed"] != true || m["target_slot"] != "blue" {
		t.Fatalf("unexpected rollback response: %v", m)
	}
	if active, _ := sh.router.Active(); active != state.SlotBlue {
		t.Fatalf("router after rollback: %s", active)
	}
	st, _ = sh.store.Load()
	if st.Phase != state.PhaseRolledBack || st.ActiveSlot != state.SlotBlue || st.Rollback != nil {
		t.Fatalf("state after rollback: %+v", st)
	}
	if st.LastSwitch == nil || st.LastSwitch.Kind != "rollback" || st.LastSwitch.FromSlot != state.SlotGreen || st.LastSwitch.ToSlot != state.SlotBlue {
		t.Fatalf("rollback evidence: %+v", st.LastSwitch)
	}

	// Second rollback has no rollback point and is refused.
	rec = sh.do(http.MethodPost, "/control/v1/rollback", `{}`, mutationHeaders("op-rb-again", st.Generation))
	if rec.Code != http.StatusConflict {
		t.Fatalf("second rollback status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSwitchWrongGenerationDoesNotTouchState(t *testing.T) {
	blue := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("blue")) })
	green := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("green")) })
	sh := newSwitchHarness(t, blue, green)
	gen := sh.activateBlue(t)
	rec := sh.do(http.MethodPost, "/control/v1/switch", `{"slot":"green","expected_version":"v2"}`, mutationHeaders("op-wrong-gen", gen+7))
	if rec.Code != http.StatusConflict || decodeMap(t, rec)["code"] != "E_GENERATION_MISMATCH" {
		t.Fatalf("wrong generation: %d %s", rec.Code, rec.Body.String())
	}
	st, _ := sh.store.Load()
	if st.Generation != gen || st.ActiveSlot != state.SlotBlue {
		t.Fatalf("wrong generation changed state: %+v", st)
	}
	if rec := sh.do(http.MethodPost, "/control/v1/switch", `{"slot":"green","expected_version":"v2","drain_timeout_ms":`+strconv.Itoa(100)+`}`, mutationHeaders("op-right-gen", gen)); rec.Code != http.StatusOK {
		t.Fatalf("correct generation status=%d body=%s", rec.Code, rec.Body.String())
	}
}
