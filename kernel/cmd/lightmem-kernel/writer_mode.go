package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lightmem/kernel"
	"github.com/lightmem/kernel/cmd/lightmem-kernel/ownership"
)

// readOnlyPOSTPaths are POST routes that are strictly read-only queries and
// therefore remain usable while a candidate slot is in read-only mode.
var readOnlyPOSTPaths = map[string]bool{
	"/search/vector":              true,
	"/mem/router":                 true,
	"/tools/memory/recall":        true,
	"/tools/memory/recall/budget": true,
	"/assets/recall":              true,
	"/skills/recall":              true,
}

// writerGate tracks whether this kernel process is currently the single
// database writer. It is nil / disabled in the legacy default mode so that
// default behaviour (and /healthz output) is byte-for-byte unchanged.
type writerGate struct {
	mode      string // active | candidate | standby
	mu        sync.RWMutex
	writer    bool
	leaseHeld bool
	promoted  int64
}

func newWriterGate(mode string) *writerGate {
	return &writerGate{mode: mode}
}

func (g *writerGate) IsWriter() bool {
	if g == nil {
		return true
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.writer
}

func (g *writerGate) setWriter(w bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.writer = w
	g.mu.Unlock()
}

func (g *writerGate) setLeaseHeld(held bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.leaseHeld = held
	g.mu.Unlock()
}

func (g *writerGate) WriteMode() string {
	if g.IsWriter() {
		return "read_write"
	}
	return "read_only"
}

func (g *writerGate) BackgroundTasks() string {
	if g.IsWriter() {
		return "enabled"
	}
	return "disabled"
}

func (g *writerGate) Role() string {
	if g == nil {
		return ""
	}
	switch g.mode {
	case "active":
		return "active"
	case "candidate":
		return "candidate_read_only"
	case "standby":
		if g.IsWriter() {
			return "standby_promoted"
		}
		return "standby_read_only"
	default:
		return g.mode
	}
}

func (g *writerGate) LeaseHeld() bool {
	if g == nil {
		return false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.leaseHeld
}

// Middleware rejects mutating requests while this slot is not the writer.
// Read-only queries (GET/HEAD/OPTIONS and the read-only POST allowlist) pass.
// When the gate is nil (legacy mode) it is transparent.
func (g *writerGate) Middleware(next http.Handler) http.Handler {
	if g == nil || g.mode == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.IsWriter() {
			next.ServeHTTP(w, r)
			return
		}
		if methodIsReadOnly(r.Method, r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("X-Lightmem-Write-Mode", "read_only")
		w.Header().Set("X-Lightmem-Background-Tasks", "disabled")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "candidate slot is read-only; database writes and background tasks are disabled",
			"code":  "E_READ_ONLY",
		})
	})
}

func methodIsReadOnly(method, path string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	case http.MethodPost:
		return readOnlyPOSTPaths[path]
	}
	return false
}

// backgroundRunner starts/stops one generation of database-writing background
// loops. Each promotion gets a fresh context so loops can be restarted without
// restarting the process.
type backgroundRunner struct {
	mu      sync.Mutex
	started bool
	cancel  context.CancelFunc
	wg      *sync.WaitGroup
	maint   *kernel.Maintenance
	startFn func(ctx context.Context, wg *sync.WaitGroup) *kernel.Maintenance
}

func (r *backgroundRunner) Start() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.started {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	wg := &sync.WaitGroup{}
	r.cancel = cancel
	r.wg = wg
	r.maint = r.startFn(ctx, wg)
	r.started = true
}

func (r *backgroundRunner) Stop(ctx context.Context) error {
	r.mu.Lock()
	if !r.started {
		r.mu.Unlock()
		return nil
	}
	cancel, wg, maint := r.cancel, r.wg, r.maint
	r.started = false
	r.cancel, r.wg, r.maint = nil, nil, nil
	r.mu.Unlock()

	var firstErr error
	if maint != nil {
		maint.Stop()
		if err := maint.Wait(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if cancel != nil {
		cancel()
	}
	if wg != nil {
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
			if firstErr == nil {
				firstErr = ctx.Err()
			}
		}
	}
	return firstErr
}

func (r *backgroundRunner) WaitBackground(ctx context.Context) error {
	r.mu.Lock()
	wg := r.wg
	r.mu.Unlock()
	if wg == nil {
		return nil
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *backgroundRunner) WaitMaintenance(ctx context.Context) error {
	r.mu.Lock()
	m := r.maint
	r.mu.Unlock()
	if m == nil {
		return nil
	}
	return m.Wait(ctx)
}

// writerSupervisor owns the writer lease, the read-only gate and background
// loop lifecycle for -writer-role modes.
type writerSupervisor struct {
	gate      *writerGate
	runner    *backgroundRunner
	leasePath string
	owner     string

	mu       sync.Mutex
	lease    *ownership.Lease
	stopCh   chan struct{}
	stopOnce sync.Once
}

func newWriterSupervisor(mode, leasePath, owner string, startFn func(context.Context, *sync.WaitGroup) *kernel.Maintenance) *writerSupervisor {
	return &writerSupervisor{
		gate:      newWriterGate(mode),
		runner:    &backgroundRunner{startFn: startFn},
		leasePath: leasePath,
		owner:     owner,
		stopCh:    make(chan struct{}),
	}
}

// Start applies the initial role semantics:
//   - active: acquire the lease immediately or fail (split-brain guard);
//   - candidate: strictly read-only, no background tasks, no lease acquisition;
//   - standby: read-only until the lease becomes free, then acquire + promote.
func (s *writerSupervisor) Start() error {
	switch s.gate.mode {
	case "active":
		if err := s.acquireAndPromote(); err != nil {
			return err
		}
		return nil
	case "candidate":
		s.gate.setWriter(false)
		s.gate.setLeaseHeld(false)
		log.Printf("[writer] candidate read-only mode: writes rejected, background tasks disabled (no lease acquisition)")
		return nil
	case "standby":
		s.gate.setWriter(false)
		log.Printf("[writer] standby read-only mode: waiting for writer lease %s", s.leasePath)
		go s.watchLease()
		return nil
	default:
		return fmt.Errorf("unknown writer role %q", s.gate.mode)
	}
}

func (s *writerSupervisor) acquireAndPromote() error {
	l, err := ownership.TryAcquire(s.leasePath, s.owner, s.gate.mode)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.lease = l
	s.mu.Unlock()
	s.gate.setLeaseHeld(true)
	s.gate.setWriter(true)
	atomic.AddInt64(&s.gate.promoted, 1)
	s.runner.Start()
	log.Printf("[writer] acquired lease %s (owner=%s role=%s): background tasks enabled, write_mode=read_write", s.leasePath, s.owner, s.gate.mode)
	return nil
}

func (s *writerSupervisor) watchLease() {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
		}
		l, err := ownership.TryAcquire(s.leasePath, s.owner, "standby")
		if errors.Is(err, ownership.ErrHeld) {
			continue
		}
		if err != nil {
			log.Printf("[writer] standby lease probe error: %v", err)
			continue
		}
		s.mu.Lock()
		// Re-check in case Quiesce/Shutdown ran concurrently.
		select {
		case <-s.stopCh:
			s.mu.Unlock()
			_ = l.Release()
			return
		default:
		}
		s.lease = l
		s.mu.Unlock()
		s.gate.setLeaseHeld(true)
		s.gate.setWriter(true)
		atomic.AddInt64(&s.gate.promoted, 1)
		s.runner.Start()
		log.Printf("[writer] standby promoted after lease became free (owner=%s): background tasks enabled, write_mode=read_write", s.owner)
		return
	}
}

// Quiesce stops background tasks and releases the writer lease while keeping
// the HTTP server alive to drain in-flight requests. New writes are rejected
// from the moment quiesce starts (E_READ_ONLY). Idempotent.
func (s *writerSupervisor) Quiesce(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.gate.setWriter(false)
	s.mu.Lock()
	l := s.lease
	s.lease = nil
	s.mu.Unlock()
	s.gate.setLeaseHeld(false)
	var firstErr error
	if l != nil {
		if err := s.runner.Stop(ctx); err != nil {
			firstErr = err
			log.Printf("[writer] background stop during quiesce: %v", err)
		}
		if err := l.Release(); err != nil && firstErr == nil {
			firstErr = err
		}
		log.Printf("[writer] quiesced: background tasks stopped, writer lease released")
	} else {
		// Candidate/standby that never held the lease: ensure nothing is running.
		if err := s.runner.Stop(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Shutdown stops the standby watcher and quiesces.
func (s *writerSupervisor) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.stopOnce.Do(func() { close(s.stopCh) })
	return s.Quiesce(ctx)
}

// backendDataIdentity returns a non-secret, stable digest identifying the
// storage target (never includes passwords/tokens). Both slots of a blue/green
// pair must report the same identity before traffic is switched.
func backendDataIdentity(p *kernel.Profile) string {
	if p == nil {
		return ""
	}
	var raw string
	switch p.StorageBackend {
	case kernel.BackendPgVector, kernel.BackendPgShard:
		if p.Storage != nil && p.Storage.PG != nil {
			pg := p.Storage.PG
			port := pg.Port
			if port == 0 {
				port = 5432
			}
			raw = fmt.Sprintf("pg|%s|%d|%s|%s", strings.ToLower(strings.TrimSpace(pg.Host)), port, strings.TrimSpace(pg.Database), strings.TrimSpace(pg.User))
		} else {
			raw = "pg|missing"
		}
	case kernel.BackendSQLite:
		path := ""
		if p.Storage != nil && p.Storage.SQLite != nil {
			path = strings.TrimSpace(p.Storage.SQLite.Path)
		}
		if path == "" || path == ":memory:" {
			return "sqlite:memory"
		}
		raw = "sqlite|" + path
	default:
		raw = string(p.StorageBackend)
	}
	sum := sha256.Sum256([]byte(raw))
	return string(p.StorageBackend) + ":" + hex.EncodeToString(sum[:8])
}

// writerHealthCapture captures a JSON response so extra writer fields can be
// merged in without altering existing healthz semantics.
type writerHealthCapture struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *writerHealthCapture) Header() http.Header { return c.header }
func (c *writerHealthCapture) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
}
func (c *writerHealthCapture) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.body.Write(b)
}

// withWriterHealth decorates /healthz with writer-mode fields ONLY when the
// writer gate is enabled. In legacy default mode base is returned unchanged.
func withWriterHealth(base http.Handler, g *writerGate, identity string) http.Handler {
	if base == nil || g == nil || g.mode == "" {
		return base
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &writerHealthCapture{header: http.Header{}}
		base.ServeHTTP(rec, r)
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		var obj map[string]any
		if err := json.Unmarshal(rec.body.Bytes(), &obj); err != nil {
			copyHTTPHeader(w.Header(), rec.header)
			w.WriteHeader(status)
			_, _ = w.Write(rec.body.Bytes())
			return
		}
		obj["write_mode"] = g.WriteMode()
		obj["background_tasks"] = g.BackgroundTasks()
		obj["writer_role"] = g.Role()
		obj["writer_lease_held"] = g.LeaseHeld()
		if identity != "" {
			obj["data_identity"] = identity
		}
		out, err := json.Marshal(obj)
		if err != nil {
			copyHTTPHeader(w.Header(), rec.header)
			w.WriteHeader(status)
			_, _ = w.Write(rec.body.Bytes())
			return
		}
		copyHTTPHeader(w.Header(), rec.header)
		w.WriteHeader(status)
		_, _ = w.Write(out)
	})
}

func copyHTTPHeader(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}
