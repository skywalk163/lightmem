package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/state"
)

type writeGateUpstream struct {
	srv     *httptest.Server
	writes  atomic.Int64
	reads   atomic.Int64
	recalls atomic.Int64
}

func newWriteGateUpstream(t *testing.T) *writeGateUpstream {
	t.Helper()
	u := &writeGateUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			u.reads.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("read"))
		case r.Method == http.MethodPost && r.URL.Path == "/tools/memory/recall":
			u.recalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`[]`))
		default:
			u.writes.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"status":"created"}`))
		}
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func waitFor(t *testing.T, what string, cond func() bool) {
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

func TestWriteGateHoldsWritesAndDispatchesOnceToNewWriter(t *testing.T) {
	blue := newWriteGateUpstream(t)
	green := newWriteGateUpstream(t)
	r := newTestRouter(t, addrOf(blue.srv), addrOf(green.srv))
	if err := r.SetActive(true, state.SlotBlue); err != nil {
		t.Fatal(err)
	}
	r.CloseWriteGate()

	// Reads and read-only POSTs are never held.
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/search?tenant_id=t", nil))
	if rec.Code != http.StatusOK || blue.reads.Load() != 1 {
		t.Fatalf("read during closed gate: code=%d blueReads=%d", rec.Code, blue.reads.Load())
	}
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/tools/memory/recall", strings.NewReader(`{"tenant_id":"t"}`)))
	if rec.Code != http.StatusOK || blue.recalls.Load() != 1 {
		t.Fatalf("read-only POST during closed gate: code=%d blueRecalls=%d", rec.Code, blue.recalls.Load())
	}

	// A write is held: never sent to the old slot, not even after quiesce.
	heldRec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.ServeHTTP(heldRec, httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(`{"fact":"w1"}`)))
	}()
	waitFor(t, "write to be held", func() bool { return r.HeldWrites() == 1 })
	time.Sleep(60 * time.Millisecond)
	select {
	case <-done:
		t.Fatalf("write was not held while the gate was closed")
	default:
	}
	if blue.writes.Load() != 0 || green.writes.Load() != 0 {
		t.Fatalf("held write contacted an upstream: blue=%d green=%d", blue.writes.Load(), green.writes.Load())
	}
	if r.WriteInflight(state.SlotBlue) != 0 {
		t.Fatalf("held write counted as in-flight on blue")
	}
	if r.PeakHeldWrites() != 1 {
		t.Fatalf("peak held writes = %d, want 1", r.PeakHeldWrites())
	}

	// Traffic switches to the new writer, then the gate reopens: the held
	// write is dispatched exactly once to the new slot.
	if err := r.SetActive(true, state.SlotGreen); err != nil {
		t.Fatal(err)
	}
	r.OpenWriteGate()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("held write was not released after OpenWriteGate")
	}
	if heldRec.Code != http.StatusCreated {
		t.Fatalf("held write status = %d body=%s, want 201", heldRec.Code, heldRec.Body.String())
	}
	if blue.writes.Load() != 0 || green.writes.Load() != 1 {
		t.Fatalf("held write dispatch: blue=%d green=%d, want 0/1", blue.writes.Load(), green.writes.Load())
	}
	if r.HeldWrites() != 0 || r.WriteGateClosed() {
		t.Fatalf("gate state after release: held=%d closed=%v", r.HeldWrites(), r.WriteGateClosed())
	}
}

func TestWriteGateQueueFullFailsExplicitly(t *testing.T) {
	blue := newWriteGateUpstream(t)
	green := newWriteGateUpstream(t)
	r, err := NewRouter(Options{Blue: addrOf(blue.srv), Green: addrOf(green.srv), MaxHeldWrites: 2,
		WriteHoldTimeout: 2 * time.Second, ResponseHeaderTimeout: 2 * time.Second, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.SetActive(true, state.SlotBlue); err != nil {
		t.Fatal(err)
	}
	r.CloseWriteGate()

	var wg sync.WaitGroup
	held := make([]*httptest.ResponseRecorder, 2)
	for i := range held {
		held[i] = httptest.NewRecorder()
		wg.Add(1)
		go func(rec *httptest.ResponseRecorder, i int) {
			defer wg.Done()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(`{"fact":"held"}`)))
		}(held[i], i)
	}
	waitFor(t, "queue to fill", func() bool { return r.HeldWrites() == 2 })

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(`{"fact":"overflow"}`)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("overflow status = %d body=%s, want 503", rec.Code, rec.Body.String())
	}
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["code"] != "E_WRITE_HANDOFF_QUEUE_FULL" {
		t.Fatalf("overflow code = %q, want E_WRITE_HANDOFF_QUEUE_FULL", body["code"])
	}
	if blue.writes.Load() != 0 {
		t.Fatalf("overflow/held writes must not contact upstream; blue writes=%d", blue.writes.Load())
	}

	r.OpenWriteGate()
	wg.Wait()
	for i, h := range held {
		if h.Code != http.StatusCreated {
			t.Fatalf("held[%d] status = %d, want 201", i, h.Code)
		}
	}
	if blue.writes.Load() != 2 {
		t.Fatalf("released writes = %d, want 2", blue.writes.Load())
	}
}

func TestWriteGateHoldTimeoutFailsExplicitly(t *testing.T) {
	blue := newWriteGateUpstream(t)
	green := newWriteGateUpstream(t)
	r, err := NewRouter(Options{Blue: addrOf(blue.srv), Green: addrOf(green.srv),
		WriteHoldTimeout: 50 * time.Millisecond, ResponseHeaderTimeout: 2 * time.Second, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.SetActive(true, state.SlotBlue); err != nil {
		t.Fatal(err)
	}
	r.CloseWriteGate()
	start := time.Now()
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(`{"fact":"late"}`)))
	if elapsed := time.Since(start); elapsed < 40*time.Millisecond {
		t.Fatalf("hold timeout returned too early: %s", elapsed)
	}
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("hold timeout status = %d body=%s, want 504", rec.Code, rec.Body.String())
	}
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["code"] != "E_WRITE_HANDOFF_TIMEOUT" {
		t.Fatalf("hold timeout code = %q, want E_WRITE_HANDOFF_TIMEOUT", body["code"])
	}
	if blue.writes.Load() != 0 || green.writes.Load() != 0 {
		t.Fatalf("timed-out write contacted upstream: blue=%d green=%d", blue.writes.Load(), green.writes.Load())
	}
	if r.HeldWrites() != 0 {
		t.Fatalf("held writes after timeout = %d, want 0", r.HeldWrites())
	}
	// Reopening the gate later must not dispatch the timed-out request.
	r.OpenWriteGate()
	time.Sleep(30 * time.Millisecond)
	if blue.writes.Load() != 0 || r.WriteInflight(state.SlotBlue) != 0 {
		t.Fatalf("timed-out write was dispatched after release: blue=%d inflight=%d", blue.writes.Load(), r.WriteInflight(state.SlotBlue))
	}
}

func TestWriteGateClientCancelWhileHeldDoesNotDispatch(t *testing.T) {
	blue := newWriteGateUpstream(t)
	green := newWriteGateUpstream(t)
	r := newTestRouter(t, addrOf(blue.srv), addrOf(green.srv))
	if err := r.SetActive(true, state.SlotBlue); err != nil {
		t.Fatal(err)
	}
	r.CloseWriteGate()
	ctx, cancel := context.WithCancel(context.Background())
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(`{"fact":"cancel"}`)).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.ServeHTTP(rec, req)
	}()
	waitFor(t, "write to be held", func() bool { return r.HeldWrites() == 1 })
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("canceled write did not leave the hold queue")
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("canceled hold wrote a response body: %q", rec.Body.String())
	}
	r.OpenWriteGate()
	time.Sleep(30 * time.Millisecond)
	if blue.writes.Load() != 0 || green.writes.Load() != 0 {
		t.Fatalf("canceled held write was dispatched: blue=%d green=%d", blue.writes.Load(), green.writes.Load())
	}
	if r.HeldWrites() != 0 || r.PeakHeldWrites() != 1 {
		t.Fatalf("held counters: held=%d peak=%d", r.HeldWrites(), r.PeakHeldWrites())
	}
}

func TestWaitWriteInflightBlocksUntilInFlightWriteCompletes(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var blueWrites atomic.Int64
	blue := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blueWrites.Add(1)
		started <- struct{}{}
		<-release
		w.WriteHeader(http.StatusCreated)
	}))
	defer blue.Close()
	green := newWriteGateUpstream(t)
	r := newTestRouter(t, addrOf(blue), addrOf(green.srv))
	if err := r.SetActive(true, state.SlotBlue); err != nil {
		t.Fatal(err)
	}
	first := httptest.NewRecorder()
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		r.ServeHTTP(first, httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(`{"fact":"inflight"}`)))
	}()
	<-started
	if r.WriteInflight(state.SlotBlue) != 1 {
		t.Fatalf("write inflight = %d, want 1", r.WriteInflight(state.SlotBlue))
	}
	// Closing the gate does not touch the request already in flight.
	r.CloseWriteGate()
	second := httptest.NewRecorder()
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		r.ServeHTTP(second, httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(`{"fact":"held"}`)))
	}()
	waitFor(t, "second write held", func() bool { return r.HeldWrites() == 1 })

	shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	err := r.WaitWriteInflight(shortCtx, state.SlotBlue)
	cancel()
	if err == nil {
		t.Fatal("WaitWriteInflight returned nil while a write was still in flight")
	}
	if blueWrites.Load() != 1 {
		t.Fatalf("held write reached blue while waiting: %d", blueWrites.Load())
	}
	close(release)
	<-firstDone
	if first.Code != http.StatusCreated {
		t.Fatalf("in-flight write status = %d, want 201", first.Code)
	}
	okCtx, okCancel := context.WithTimeout(context.Background(), time.Second)
	err = r.WaitWriteInflight(okCtx, state.SlotBlue)
	okCancel()
	if err != nil {
		t.Fatalf("WaitWriteInflight after completion: %v", err)
	}
	if r.WriteInflight(state.SlotBlue) != 0 {
		t.Fatalf("write inflight after completion = %d, want 0", r.WriteInflight(state.SlotBlue))
	}
	r.OpenWriteGate()
	<-secondDone
	if second.Code != http.StatusCreated || blueWrites.Load() != 2 {
		t.Fatalf("released write: code=%d blueWrites=%d", second.Code, blueWrites.Load())
	}
}

func TestIsWriteRequestClassification(t *testing.T) {
	cases := []struct {
		method, path string
		write        bool
	}{
		{http.MethodGet, "/search", false},
		{http.MethodHead, "/healthz", false},
		{http.MethodOptions, "/memories", false},
		{http.MethodPost, "/search/vector", false},
		{http.MethodPost, "/mem/router", false},
		{http.MethodPost, "/tools/memory/recall", false},
		{http.MethodPost, "/tools/memory/recall/budget", false},
		{http.MethodPost, "/assets/recall", false},
		{http.MethodPost, "/skills/recall", false},
		{http.MethodPost, "/search/vector/extra", true},
		{http.MethodPost, "/search/vector/", true},
		{http.MethodPost, "/memories", true},
		{http.MethodPost, "/tools/memory/save", true},
		{http.MethodPost, "/unknown", true},
		{http.MethodPut, "/memories/1", true},
		{http.MethodPatch, "/memories/1", true},
		{http.MethodDelete, "/memories/1", true},
		{http.MethodConnect, "example.com:443", true},
	}
	for _, c := range cases {
		if got := IsWriteRequest(c.method, c.path); got != c.write {
			t.Errorf("IsWriteRequest(%s %s) = %v, want %v", c.method, c.path, got, c.write)
		}
	}
}

// TestReadOnlyPOSTWhitelistMatchesKernel guards the gateway's classification
// against drift from the kernel's readOnlyPOSTPaths allowlist, which is the
// single source of truth for what a read-only slot still accepts.
func TestReadOnlyPOSTWhitelistMatchesKernel(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "lightmem-kernel", "writer_mode.go"))
	if err != nil {
		t.Skipf("kernel writer_mode.go not readable from this tree: %v", err)
	}
	text := string(src)
	start := strings.Index(text, "readOnlyPOSTPaths")
	if start < 0 {
		t.Fatal("readOnlyPOSTPaths not found in kernel writer_mode.go")
	}
	end := strings.Index(text[start:], "}")
	if end < 0 {
		t.Fatal("readOnlyPOSTPaths block not terminated")
	}
	block := text[start : start+end]
	for path := range readOnlyPOSTPaths {
		if !strings.Contains(block, `"`+path+`"`) {
			t.Errorf("gateway read-only POST path %q missing from kernel readOnlyPOSTPaths", path)
		}
	}
	if got := strings.Count(block, `":`); got != len(readOnlyPOSTPaths) {
		t.Errorf("kernel readOnlyPOSTPaths has %d entries, gateway mirrors %d", got, len(readOnlyPOSTPaths))
	}
}
