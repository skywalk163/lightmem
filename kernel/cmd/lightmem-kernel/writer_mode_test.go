package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightmem/kernel"
	"github.com/lightmem/kernel/cmd/lightmem-kernel/ownership"
)

func TestBackendDataIdentityIsStableAndNonSecret(t *testing.T) {
	p := &kernel.Profile{
		StorageBackend: kernel.BackendPgVector,
		Storage: &kernel.StorageConfig{PG: &kernel.PGConfig{
			Host: "PG.Local", Port: 5432, Database: "lims", User: "lims", Password: "super-secret-password",
		}},
	}
	id1 := backendDataIdentity(p)
	if !strings.HasPrefix(id1, "pgvector:") {
		t.Fatalf("identity = %q", id1)
	}
	if strings.Contains(id1, "super-secret-password") || strings.Contains(id1, "PG.Local") {
		t.Fatalf("identity leaked host/password: %q", id1)
	}
	p2 := *p
	p2.Storage = &kernel.StorageConfig{PG: &kernel.PGConfig{Host: "pg.local", Port: 5432, Database: "lims", User: "lims", Password: "other"}}
	if backendDataIdentity(&p2) != id1 {
		t.Fatal("identity must not depend on password or host case")
	}
	p3 := *p
	p3.Storage = &kernel.StorageConfig{PG: &kernel.PGConfig{Host: "pg.local", Port: 5432, Database: "other", User: "lims"}}
	if backendDataIdentity(&p3) == id1 {
		t.Fatal("identity must differ for a different database")
	}
	mem := &kernel.Profile{StorageBackend: kernel.BackendSQLite, Storage: &kernel.StorageConfig{SQLite: &kernel.SQLiteConfig{Path: ":memory:"}}}
	if got := backendDataIdentity(mem); got != "sqlite:memory" {
		t.Fatalf("memory identity = %q", got)
	}
}

func TestMethodIsReadOnly(t *testing.T) {
	allowed := []struct{ m, p string }{
		{http.MethodGet, "/search"}, {http.MethodHead, "/healthz"}, {http.MethodOptions, "/x"},
		{http.MethodPost, "/tools/memory/recall"}, {http.MethodPost, "/search/vector"},
		{http.MethodPost, "/mem/router"}, {http.MethodPost, "/tools/memory/recall/budget"},
		{http.MethodPost, "/assets/recall"}, {http.MethodPost, "/skills/recall"},
	}
	for _, c := range allowed {
		if !methodIsReadOnly(c.m, c.p) {
			t.Fatalf("expected read-only allowed: %s %s", c.m, c.p)
		}
	}
	denied := []struct{ m, p string }{
		{http.MethodPost, "/memories"}, {http.MethodPost, "/tools/memory/save"},
		{http.MethodPost, "/lifecycle/run"}, {http.MethodPatch, "/task-canvas/tasks/1/nodes/2/status"},
		{http.MethodDelete, "/task-canvas/tasks/1"}, {http.MethodPost, "/mcp"},
		{http.MethodPost, "/api/v1/gdpr/forget"},
	}
	for _, c := range denied {
		if methodIsReadOnly(c.m, c.p) {
			t.Fatalf("expected write denied: %s %s", c.m, c.p)
		}
	}
}

func TestCandidateGateRejectsWritesAndAllowsReads(t *testing.T) {
	g := newWriterGate("candidate")
	var hits atomic.Int64
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1); w.WriteHeader(200) })
	h := g.Middleware(next)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(`{}`)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("write status = %d, want 503", rec.Code)
	}
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["code"] != "E_READ_ONLY" {
		t.Fatalf("write body = %v", body)
	}
	if rec.Header().Get("X-Lightmem-Write-Mode") != "read_only" {
		t.Fatalf("missing write-mode header")
	}
	if hits.Load() != 0 {
		t.Fatal("rejected write reached business handler")
	}

	for _, tc := range []struct{ m, p string }{
		{http.MethodGet, "/search?tenant_id=t&q=x"},
		{http.MethodPost, "/tools/memory/recall"},
		{http.MethodPost, "/search/vector"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.m, tc.p, strings.NewReader(`{}`)))
		if rec.Code != 200 {
			t.Fatalf("read %s %s status = %d", tc.m, tc.p, rec.Code)
		}
	}
	if hits.Load() != 3 {
		t.Fatalf("read hits = %d, want 3", hits.Load())
	}

	// Once promoted to writer, writes pass through.
	g.setWriter(true)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/memories", strings.NewReader(`{}`)))
	if rec.Code != 200 || hits.Load() != 4 {
		t.Fatalf("writer write status=%d hits=%d", rec.Code, hits.Load())
	}
}

func TestLegacyGateIsTransparent(t *testing.T) {
	var hits atomic.Int64
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) })
	g := newWriterGate("")
	g.Middleware(next).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/memories", nil))
	if hits.Load() != 1 {
		t.Fatal("empty mode gate must be transparent")
	}
}

func TestWithWriterHealthAddsFieldsOnlyInWriterMode(t *testing.T) {
	base := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","backend":"sqlite"}`))
	})
	if got := withWriterHealth(base, nil, "x"); got == nil {
		t.Fatal("nil gate should return base")
	}
	g := newWriterGate("candidate")
	h := withWriterHealth(base, g, "sqlite:abc")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	var m map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	if m["status"] != "ok" || m["backend"] != "sqlite" {
		t.Fatalf("existing fields lost: %v", m)
	}
	if m["write_mode"] != "read_only" || m["background_tasks"] != "disabled" || m["writer_role"] != "candidate_read_only" || m["data_identity"] != "sqlite:abc" {
		t.Fatalf("writer fields wrong: %v", m)
	}
	if m["writer_lease_held"] != false {
		t.Fatalf("lease held = %v", m["writer_lease_held"])
	}
	g.setWriter(true)
	g.setLeaseHeld(true)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	_ = json.Unmarshal(rec.Body.Bytes(), &m)
	if m["write_mode"] != "read_write" || m["background_tasks"] != "enabled" || m["writer_lease_held"] != true {
		t.Fatalf("promoted health wrong: %v", m)
	}
}

func TestBackgroundRunnerStartStop(t *testing.T) {
	var started, stopped atomic.Int32
	r := &backgroundRunner{startFn: func(ctx context.Context, wg *sync.WaitGroup) *kernel.Maintenance {
		started.Add(1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ctx.Done()
			stopped.Add(1)
		}()
		return nil
	}}
	r.Start()
	r.Start() // idempotent
	if started.Load() != 1 {
		t.Fatalf("started = %d", started.Load())
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := r.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if stopped.Load() != 1 {
		t.Fatalf("stopped = %d", stopped.Load())
	}
	// Restart works with a fresh generation.
	r.Start()
	if started.Load() != 2 {
		t.Fatalf("restart started = %d", started.Load())
	}
	_ = r.Stop(ctx)
}

func TestActiveRefusesWhenLeaseHeld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writer.lock")
	holder, err := ownership.TryAcquire(path, "old-active", "active")
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	started := atomic.Int32{}
	sup := newWriterSupervisor("active", path, "new-active", func(ctx context.Context, wg *sync.WaitGroup) *kernel.Maintenance {
		started.Add(1)
		return nil
	})
	if err := sup.Start(); !errors.Is(err, ownership.ErrHeld) {
		t.Fatalf("active Start err = %v, want ErrHeld", err)
	}
	if started.Load() != 0 || sup.gate.IsWriter() {
		t.Fatal("second active must not start background tasks or become writer")
	}
}

func TestCandidateNeverRunsBackgroundOrAcquiresLease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writer.lock")
	started := atomic.Int32{}
	sup := newWriterSupervisor("candidate", path, "candidate", func(ctx context.Context, wg *sync.WaitGroup) *kernel.Maintenance {
		started.Add(1)
		return nil
	})
	if err := sup.Start(); err != nil {
		t.Fatal(err)
	}
	defer sup.Shutdown(context.Background())
	time.Sleep(150 * time.Millisecond)
	if started.Load() != 0 || sup.gate.IsWriter() {
		t.Fatal("candidate must stay read-only and never start background tasks")
	}
	held, _, err := ownership.Inspect(path)
	if err != nil {
		t.Fatal(err)
	}
	if held {
		t.Fatal("candidate must not acquire writer lease")
	}
	if sup.gate.BackgroundTasks() != "disabled" || sup.gate.WriteMode() != "read_only" {
		t.Fatalf("candidate health state wrong: %s/%s", sup.gate.WriteMode(), sup.gate.BackgroundTasks())
	}
}

func TestStandbyPromotesOnlyAfterLeaseReleaseAndQuiesces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writer.lock")
	holder, err := ownership.TryAcquire(path, "old-active", "active")
	if err != nil {
		t.Fatal(err)
	}
	var started atomic.Int32
	sup := newWriterSupervisor("standby", path, "standby-1", func(ctx context.Context, wg *sync.WaitGroup) *kernel.Maintenance {
		started.Add(1)
		wg.Add(1)
		go func() { defer wg.Done(); <-ctx.Done() }()
		return nil
	})
	if err := sup.Start(); err != nil {
		t.Fatal(err)
	}
	defer sup.Shutdown(context.Background())
	time.Sleep(250 * time.Millisecond)
	if started.Load() != 0 || sup.gate.IsWriter() {
		t.Fatal("standby promoted while old writer held lease")
	}
	if sup.gate.Role() != "standby_read_only" || sup.gate.LeaseHeld() {
		t.Fatalf("standby state wrong: role=%s lease=%v", sup.gate.Role(), sup.gate.LeaseHeld())
	}
	if err := holder.Release(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !sup.gate.IsWriter() {
		time.Sleep(20 * time.Millisecond)
	}
	if !sup.gate.IsWriter() || started.Load() != 1 {
		t.Fatalf("standby did not promote: writer=%v started=%d", sup.gate.IsWriter(), started.Load())
	}
	if sup.gate.Role() != "standby_promoted" || sup.gate.WriteMode() != "read_write" || !sup.gate.LeaseHeld() {
		t.Fatalf("promoted state wrong: role=%s mode=%s lease=%v", sup.gate.Role(), sup.gate.WriteMode(), sup.gate.LeaseHeld())
	}
	held, info, _ := ownership.Inspect(path)
	if !held || info.Owner != "standby-1" {
		t.Fatalf("lease info wrong: held=%v info=%+v", held, info)
	}

	// Quiesce: stop background, release lease, reject new writes.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := sup.Quiesce(ctx); err != nil {
		t.Fatal(err)
	}
	if sup.gate.IsWriter() || sup.gate.LeaseHeld() {
		t.Fatal("quiesce did not release writer state")
	}
	held, _, _ = ownership.Inspect(path)
	if held {
		t.Fatal("lease still held after quiesce")
	}
	// Another standby/active can now acquire the lease.
	l2, err := ownership.TryAcquire(path, "next", "active")
	if err != nil {
		t.Fatalf("lease not acquirable after quiesce: %v", err)
	}
	l2.Release()
}
