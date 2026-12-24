package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/state"
)

func addrOf(s *httptest.Server) string {
	return strings.TrimPrefix(s.URL, "http://")
}

func newTestRouter(t *testing.T, blue, green string) *Router {
	t.Helper()
	r, err := NewRouter(Options{Blue: blue, Green: green, ResponseHeaderTimeout: 2 * time.Second, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	return r
}

func TestUntakeoverReturns503WithoutTouchingUpstream(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer up.Close()
	r := newTestRouter(t, addrOf(up), "127.0.0.1:1")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["code"] != "gateway_not_taken_over" {
		t.Fatalf("unexpected body: %v", body)
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream was contacted in untakeover mode")
	}
}

func TestRejectsNonLoopbackUpstream(t *testing.T) {
	for _, up := range []string{"10.1.2.3:8080", "example.com:80", "http://127.0.0.1:8080"} {
		if _, err := NewRouter(Options{Blue: up, Green: "127.0.0.1:8081", Logf: func(string, ...any) {}}); err == nil {
			t.Fatalf("NewRouter accepted %q", up)
		}
	}
}

func TestForwardPreservesMethodHeadersStatusAndBody(t *testing.T) {
	type seen struct {
		method, path, query, auth, tenant, agent, probe string
	}
	ch := make(chan seen, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ch <- seen{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("X-Lightmem-Tenant"), r.Header.Get("X-Lightmem-Agent"), string(b)}
		w.Header().Set("WWW-Authenticate", "Bearer realm=test")
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte(`{"detail":"upstream-error"}`))
	}))
	defer up.Close()
	r := newTestRouter(t, addrOf(up), "127.0.0.1:1")
	if err := r.SetActive(true, state.SlotBlue); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPatch, "/memories/42?x=1&y=2", strings.NewReader("hello-body"))
	req.Header.Set("Authorization", "Bearer secret-token")
	req.Header.Set("X-Lightmem-Tenant", "tenant-a")
	req.Header.Set("X-Lightmem-Agent", "agent-1")
	req.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusTeapot {
		t.Fatalf("status = %d, want 418", rec.Code)
	}
	if rec.Header().Get("WWW-Authenticate") != "Bearer realm=test" {
		t.Fatalf("response header not preserved: %v", rec.Header())
	}
	if rec.Body.String() != `{"detail":"upstream-error"}` {
		t.Fatalf("body = %q", rec.Body.String())
	}
	got := <-ch
	want := seen{http.MethodPatch, "/memories/42", "x=1&y=2", "Bearer secret-token", "tenant-a", "agent-1", "hello-body"}
	if got != want {
		t.Fatalf("upstream saw %+v, want %+v", got, want)
	}
}

func TestStreamingIsNotBuffered(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: first\n\n")
		if fl != nil {
			fl.Flush()
		}
		<-release
		_, _ = io.WriteString(w, "data: second\n\n")
		if fl != nil {
			fl.Flush()
		}
	}))
	defer up.Close()
	r := newTestRouter(t, addrOf(up), "127.0.0.1:1")
	if err := r.SetActive(true, state.SlotBlue); err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(r)
	defer front.Close()
	resp, err := http.Get(front.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	lineCh := make(chan string, 1)
	go func() {
		line, _ := br.ReadString('\n')
		lineCh <- line
	}()
	select {
	case line := <-lineCh:
		if line != "data: first\n" {
			t.Fatalf("first line = %q", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first streamed chunk was buffered")
	}
	close(release)
	rest, _ := io.ReadAll(br)
	if !strings.Contains(string(rest), "data: second") {
		t.Fatalf("second chunk missing: %q", rest)
	}
}

func TestRedirectIsReturnedNotFollowed(t *testing.T) {
	var targetHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(200)
	}))
	defer target.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, addrURL(target), http.StatusFound)
	}))
	defer up.Close()
	r := newTestRouter(t, addrOf(up), "127.0.0.1:1")
	if err := r.SetActive(true, state.SlotBlue); err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(r)
	defer front.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(front.URL + "/go")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302 (no auto-follow)", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, addrOf(target)) {
		t.Fatalf("Location not preserved: %q", loc)
	}
	if targetHits.Load() != 0 {
		t.Fatal("proxy followed redirect")
	}
}

func addrURL(s *httptest.Server) string { return "http://" + addrOf(s) + "/elsewhere" }

func TestUpstreamFailureIs502JSON(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := ln.Addr().String()
	_ = ln.Close()
	r := newTestRouter(t, deadAddr, "127.0.0.1:1")
	if err := r.SetActive(true, state.SlotBlue); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/memories", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["code"] != "upstream_unavailable" {
		t.Fatalf("unexpected body: %v", body)
	}
}

func TestSwitchSendsNewRequestsToGreenAndDrainWaitsForInflight(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	blue := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(started)
			<-release
			_, _ = io.WriteString(w, "blue-slow-done")
			return
		}
		_, _ = io.WriteString(w, "blue")
	}))
	defer blue.Close()
	green := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "green")
	}))
	defer green.Close()
	r := newTestRouter(t, addrOf(blue), addrOf(green))
	if err := r.SetActive(true, state.SlotBlue); err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(r)
	defer front.Close()

	slowDone := make(chan string, 1)
	go func() {
		resp, err := http.Get(front.URL + "/slow")
		if err != nil {
			slowDone <- "ERR:" + err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		slowDone <- string(b)
	}()
	<-started

	// Flip active before the old in-flight request finishes.
	if err := r.SetActive(true, state.SlotGreen); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(front.URL + "/fast")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "green" {
		t.Fatalf("new request got %q, want green", b)
	}

	// Drain must still be waiting on the old request.
	errCh := make(chan error, 1)
	go func() { errCh <- r.DrainSlot(context.Background(), state.SlotBlue, 3*time.Second) }()
	select {
	case err := <-errCh:
		t.Fatalf("drain returned before old in-flight request completed: %v", err)
	case <-time.After(120 * time.Millisecond):
	}
	if r.Inflight(state.SlotBlue) != 1 {
		t.Fatalf("blue inflight = %d, want 1", r.Inflight(state.SlotBlue))
	}
	close(release)
	select {
	case got := <-slowDone:
		if got != "blue-slow-done" {
			t.Fatalf("in-flight response = %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight request did not complete")
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("DrainSlot: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not return after in-flight completed")
	}
	if r.Inflight(state.SlotBlue) != 0 {
		t.Fatalf("blue inflight after drain = %d", r.Inflight(state.SlotBlue))
	}
}

func TestDrainTimeoutReturnsErrorAndDoesNotKillInflight(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var completed atomic.Bool
	blue := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		completed.Store(true)
		_, _ = io.WriteString(w, "done")
	}))
	defer blue.Close()
	r := newTestRouter(t, addrOf(blue), "127.0.0.1:1")
	if err := r.SetActive(true, state.SlotBlue); err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(r)
	defer front.Close()
	go func() {
		resp, err := http.Get(front.URL + "/slow")
		if err == nil {
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
	}()
	<-started
	err := r.DrainSlot(context.Background(), state.SlotBlue, 80*time.Millisecond)
	if !errors.Is(err, ErrDrainTimeout) {
		t.Fatalf("want ErrDrainTimeout, got %v", err)
	}
	if completed.Load() {
		t.Fatal("drain timeout killed the in-flight request")
	}
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for !completed.Load() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !completed.Load() {
		t.Fatal("in-flight request did not complete after release")
	}
}

func TestConcurrentRequestsDuringSwitchNoFailures(t *testing.T) {
	blue := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Millisecond)
		_, _ = io.WriteString(w, "blue")
	}))
	defer blue.Close()
	green := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "green")
	}))
	defer green.Close()
	r := newTestRouter(t, addrOf(blue), addrOf(green))
	if err := r.SetActive(true, state.SlotBlue); err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(r)
	defer front.Close()
	var wg sync.WaitGroup
	errCh := make(chan error, 1)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := &http.Client{Timeout: 5 * time.Second}
			for j := 0; j < 20; j++ {
				resp, err := client.Get(front.URL + "/m")
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				_, _ = io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 {
					select {
					case errCh <- errors.New("non-200 during switch"):
					default:
					}
					return
				}
			}
		}()
	}
	time.Sleep(15 * time.Millisecond)
	_ = r.SetActive(true, state.SlotGreen)
	wg.Wait()
	select {
	case err := <-errCh:
		t.Fatalf("request failed during switch: %v", err)
	default:
	}
}

func TestKeepAliveIdleConnectionsClosedByDrain(t *testing.T) {
	var conns atomic.Int64
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	up.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			conns.Add(1)
		}
	}
	up.Start()
	defer up.Close()
	r := newTestRouter(t, addrOf(up), "127.0.0.1:1")
	if err := r.SetActive(true, state.SlotBlue); err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(r)
	defer front.Close()
	client := &http.Client{}
	for i := 0; i < 2; i++ {
		resp, err := client.Get(front.URL + "/x")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	if conns.Load() != 1 {
		t.Fatalf("expected keep-alive reuse on one upstream conn, got %d", conns.Load())
	}
	if err := r.DrainSlot(context.Background(), state.SlotBlue, time.Second); err != nil {
		t.Fatal(err)
	}
	// A request after idle connections are closed must still work via a new conn.
	resp, err := client.Get(front.URL + "/x")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if conns.Load() != 2 {
		t.Fatalf("expected new upstream conn after idle close, got %d", conns.Load())
	}
}

func TestSetActiveRejectsUnknownSlot(t *testing.T) {
	if err := newTestRouter(t, "127.0.0.1:1", "127.0.0.1:2").SetActive(true, state.Slot("purple")); err == nil {
		t.Fatal("expected error for unknown slot")
	}
}
