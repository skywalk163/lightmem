// Package proxy implements the minimal transparent HTTP proxy that sits in
// front of the blue/green lightmem kernel slots.
//
// It deliberately does not copy any business handler, cache memories or
// permissions, rewrite response bodies, or follow redirects. It preserves the
// request method, streaming responses, Authorization and X-Lightmem-* headers
// and upstream status codes/error bodies.
package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/config"
	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/state"
)

const (
	// DefaultResponseHeaderTimeout bounds how long a slow/unresponsive upstream
	// may take before headers arrive. Streaming bodies are not bounded by it.
	DefaultResponseHeaderTimeout = 30 * time.Second
	// DefaultIdleConnTimeout closes idle upstream keep-alive connections.
	DefaultIdleConnTimeout = 60 * time.Second
	// DefaultWriteHoldTimeout bounds how long a write request may be held at the
	// gateway while a switch/rollback hands writer ownership to another slot.
	DefaultWriteHoldTimeout = 30 * time.Second
	// DefaultMaxHeldWrites bounds how many write requests may be held at once.
	DefaultMaxHeldWrites = 1024
)

// ErrDrainTimeout is returned when the retiring slot still has in-flight
// requests after the bounded drain timeout.
var ErrDrainTimeout = errors.New("drain timeout: retiring slot still has in-flight requests")

// ErrUnknownSlot is returned for an unknown slot name.
var ErrUnknownSlot = errors.New("unknown slot")

// readOnlyPOSTPaths mirrors the kernel's read-only POST allowlist
// (kernel/cmd/lightmem-kernel/writer_mode.go readOnlyPOSTPaths). POSTs to
// these exact paths never mutate state and stay usable while a slot is
// read-only; every other non-GET/HEAD/OPTIONS request is classified as a
// write that must be coordinated across a writer handoff. Keeping the same
// rule on both sides guarantees the gateway never routes a request to a
// read-only old slot that the kernel would reject with 503 E_READ_ONLY.
var readOnlyPOSTPaths = map[string]bool{
	"/search/vector":              true,
	"/mem/router":                 true,
	"/tools/memory/recall":        true,
	"/tools/memory/recall/budget": true,
	"/assets/recall":              true,
	"/skills/recall":              true,
}

// IsWriteRequest reports whether a request may mutate state and therefore
// needs writer-handoff coordination. GET/HEAD/OPTIONS and the read-only POST
// allowlist are reads; every other request (including unknown/unsafe methods
// or paths) is conservatively treated as a write.
func IsWriteRequest(method, path string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	case http.MethodPost:
		return !readOnlyPOSTPaths[path]
	default:
		return true
	}
}

// Options configures the proxy router.
type Options struct {
	Blue                  string
	Green                 string
	ResponseHeaderTimeout time.Duration
	IdleConnTimeout       time.Duration
	WriteHoldTimeout      time.Duration
	MaxHeldWrites         int
	Logf                  func(format string, args ...any)
}

type slot struct {
	name          state.Slot
	target        *url.URL
	transport     *http.Transport
	rp            *httputil.ReverseProxy
	inflight      atomic.Int64
	writeInflight atomic.Int64
	draining      atomic.Bool
}

// Router dispatches requests to the currently active slot. An inactive /
// untaken-over router answers 503 and never contacts an upstream.
//
// Write handoff gate (B5): during a blue/green writer handoff the control
// plane closes the write gate before the old slot is quiesced and reopens it
// only after traffic has been switched to the new writer. While closed, new
// write requests are held in a bounded in-memory queue (without being sent to
// any upstream and without reading their bodies) and dispatched exactly once
// to the new active slot after the gate reopens. Reads and read-only POSTs are
// never held.
type Router struct {
	mu               sync.RWMutex
	slots            map[state.Slot]*slot
	active           state.Slot
	takenOver        bool
	writeGateClosed  bool
	writeHoldTimeout time.Duration
	maxHeldWrites    int
	heldWrites       int
	peakHeldWrites   int
	writeWaiters     []chan struct{}
	logf             func(format string, args ...any)
}

// NewRouter validates both loopback upstreams and builds isolated transports.
func NewRouter(opts Options) (*Router, error) {
	if opts.Logf == nil {
		opts.Logf = log.Printf
	}
	if opts.ResponseHeaderTimeout <= 0 {
		opts.ResponseHeaderTimeout = DefaultResponseHeaderTimeout
	}
	if opts.IdleConnTimeout <= 0 {
		opts.IdleConnTimeout = DefaultIdleConnTimeout
	}
	if opts.WriteHoldTimeout <= 0 {
		opts.WriteHoldTimeout = DefaultWriteHoldTimeout
	}
	if opts.MaxHeldWrites <= 0 {
		opts.MaxHeldWrites = DefaultMaxHeldWrites
	}
	blue, err := config.ValidateUpstream(opts.Blue)
	if err != nil {
		return nil, err
	}
	green, err := config.ValidateUpstream(opts.Green)
	if err != nil {
		return nil, err
	}
	if blue.Addr == green.Addr {
		return nil, errors.New("blue and green upstreams must be distinct")
	}
	r := &Router{
		slots:            map[state.Slot]*slot{},
		writeHoldTimeout: opts.WriteHoldTimeout,
		maxHeldWrites:    opts.MaxHeldWrites,
		logf:             opts.Logf,
	}
	for _, spec := range []struct {
		name state.Slot
		addr string
	}{{state.SlotBlue, blue.Addr}, {state.SlotGreen, green.Addr}} {
		s, err := newSlot(spec.name, spec.addr, opts, r.logf)
		if err != nil {
			return nil, err
		}
		r.slots[spec.name] = s
	}
	return r, nil
}

func newSlot(name state.Slot, addr string, opts Options, logf func(string, ...any)) (*slot, error) {
	u := &url.URL{Scheme: "http", Host: addr}
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			// Defense in depth: only ever dial a loopback address even if the
			// target URL somehow changed.
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, fmt.Errorf("invalid upstream address")
			}
			if !config.IsLoopbackHost(host) {
				return nil, fmt.Errorf("refusing non-loopback upstream dial")
			}
			resolved, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, ip := range resolved {
				if ip.IP.IsLoopback() {
					return dialer.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
				}
			}
			return nil, fmt.Errorf("upstream resolved to no loopback address")
		},
		ResponseHeaderTimeout: opts.ResponseHeaderTimeout,
		IdleConnTimeout:       opts.IdleConnTimeout,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		// Never follow redirects: a redirect is an upstream response passed
		// back to the client untouched.
		DisableCompression: false,
		ForceAttemptHTTP2:  false,
	}
	s := &slot{name: name, target: u, transport: tr}
	rp := &httputil.ReverseProxy{
		Transport: tr,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(u)
			pr.Out.Host = u.Host
			// Preserve Authorization and X-Lightmem-* headers (copied by the
			// stdlib from the inbound request); SetXForwarded only appends
			// forwarding metadata.
			pr.SetXForwarded()
		},
		// -1 flushes every write immediately for streaming responses.
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) || errors.Is(r.Context().Err(), context.Canceled) {
				return
			}
			// Never log headers, tokens, query strings or bodies.
			logf("[gateway] upstream=%s method=%s error=upstream request failed", name, r.Method)
			writeJSONError(w, http.StatusBadGateway, "upstream_unavailable", "upstream request failed")
		},
		ErrorLog: log.New(io.Discard, "", 0),
	}
	s.rp = rp
	return s, nil
}

// SetActive atomically changes which slot receives new requests. When
// takenOver is false, requests are rejected with 503 (explicit untakeover).
func (r *Router) SetActive(takenOver bool, active state.Slot) error {
	if takenOver && !active.Valid() {
		return fmt.Errorf("active slot %q invalid", active)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if takenOver && r.slots[active] == nil {
		return ErrUnknownSlot
	}
	r.takenOver = takenOver
	if takenOver {
		r.active = active
	} else {
		r.active = ""
	}
	return nil
}

// Active reports the current active slot and whether the gateway is taken over.
func (r *Router) Active() (state.Slot, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.active, r.takenOver
}

// Inflight returns the number of in-flight requests on a slot.
func (r *Router) Inflight(slot state.Slot) int64 {
	r.mu.RLock()
	s := r.slots[slot]
	r.mu.RUnlock()
	if s == nil {
		return 0
	}
	return s.inflight.Load()
}

// WriteInflight returns the number of in-flight write requests on a slot.
func (r *Router) WriteInflight(slot state.Slot) int64 {
	r.mu.RLock()
	s := r.slots[slot]
	r.mu.RUnlock()
	if s == nil {
		return 0
	}
	return s.writeInflight.Load()
}

// CloseWriteGate pauses new write requests at the gateway. Requests that are
// already in flight continue on their slot; reads and read-only POSTs are not
// affected. It is idempotent and must be paired with OpenWriteGate.
func (r *Router) CloseWriteGate() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writeGateClosed = true
	r.heldWrites = 0
	r.peakHeldWrites = 0
	r.writeWaiters = nil
}

// OpenWriteGate releases all held write requests and resumes normal write
// routing. Every woken request is dispatched exactly once to whichever slot
// is active when it re-checks the router (the new writer after a successful
// handoff, or the unchanged active slot after an aborted handoff).
func (r *Router) OpenWriteGate() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.writeGateClosed = false
	for _, ch := range r.writeWaiters {
		close(ch)
	}
	r.writeWaiters = nil
	r.heldWrites = 0
}

// WriteGateClosed reports whether the write handoff gate is currently closed.
func (r *Router) WriteGateClosed() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.writeGateClosed
}

// HeldWrites returns the current number of write requests held by the gate.
func (r *Router) HeldWrites() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.heldWrites
}

// PeakHeldWrites returns the largest number of write requests held since the
// gate was last closed.
func (r *Router) PeakHeldWrites() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.peakHeldWrites
}

// WaitWriteInflight waits until no write request is in flight on slot, or
// ctx is done. The old writer may only be quiesced after this returns nil:
// once no write is in flight, no request can still be travelling towards the
// old slot's write gate.
func (r *Router) WaitWriteInflight(ctx context.Context, slot state.Slot) error {
	r.mu.RLock()
	s := r.slots[slot]
	r.mu.RUnlock()
	if s == nil {
		return ErrUnknownSlot
	}
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		if s.writeInflight.Load() == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

type writeHoldResult int

const (
	writeHoldReleased writeHoldResult = iota
	writeHoldTimeout
	writeHoldQueueFull
	writeHoldCanceled
)

// holdWrite parks a write request until the gate reopens or a bound trips.
// It never reads or buffers the request body and never contacts an upstream.
func (r *Router) holdWrite(req *http.Request) writeHoldResult {
	r.mu.Lock()
	if !r.writeGateClosed {
		r.mu.Unlock()
		return writeHoldReleased
	}
	if r.maxHeldWrites > 0 && r.heldWrites >= r.maxHeldWrites {
		r.mu.Unlock()
		return writeHoldQueueFull
	}
	ch := make(chan struct{})
	r.writeWaiters = append(r.writeWaiters, ch)
	r.heldWrites++
	if r.heldWrites > r.peakHeldWrites {
		r.peakHeldWrites = r.heldWrites
	}
	timeout := r.writeHoldTimeout
	r.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
		return writeHoldReleased
	case <-timer.C:
		if r.removeWriteWaiter(ch) {
			return writeHoldTimeout
		}
		// The gate opened concurrently with the timer; the request was
		// already released and must be dispatched (not failed).
		return writeHoldReleased
	case <-req.Context().Done():
		r.removeWriteWaiter(ch)
		return writeHoldCanceled
	}
}

func (r *Router) removeWriteWaiter(ch chan struct{}) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, c := range r.writeWaiters {
		if c == ch {
			r.writeWaiters = append(r.writeWaiters[:i], r.writeWaiters[i+1:]...)
			if r.heldWrites > 0 {
				r.heldWrites--
			}
			return true
		}
	}
	return false
}

// ServeHTTP dispatches to the active slot, or answers 503 in untakeover mode.
// During a writer handoff, write requests are held in a bounded queue and
// dispatched once to the new active slot after the gate reopens; a full queue
// or expired hold timeout fails explicitly (never a fake 2xx, never a replay).
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	isWrite := IsWriteRequest(req.Method, req.URL.Path)
	for {
		r.mu.RLock()
		active := r.active
		takenOver := r.takenOver
		var s *slot
		if takenOver {
			s = r.slots[active]
		}
		if isWrite && r.writeGateClosed {
			r.mu.RUnlock()
			switch r.holdWrite(req) {
			case writeHoldReleased:
				continue
			case writeHoldTimeout:
				writeJSONError(w, http.StatusGatewayTimeout, "E_WRITE_HANDOFF_TIMEOUT",
					"write request was not dispatched before the handoff hold timeout; nothing was sent upstream")
				return
			case writeHoldQueueFull:
				w.Header().Set("Retry-After", "1")
				writeJSONError(w, http.StatusServiceUnavailable, "E_WRITE_HANDOFF_QUEUE_FULL",
					"write handoff queue is full; retry later (request was not sent upstream)")
				return
			default: // writeHoldCanceled: client went away, nothing was sent upstream
				return
			}
		}
		if !takenOver || s == nil {
			r.mu.RUnlock()
			writeJSONError(w, http.StatusServiceUnavailable, "gateway_not_taken_over", "gateway has not taken over traffic; direct deployment is unchanged")
			return
		}
		if s.draining.Load() {
			r.mu.RUnlock()
			writeJSONError(w, http.StatusServiceUnavailable, "slot_draining", "target slot is draining")
			return
		}
		// Count inflight (and write inflight) while still holding the read
		// lock so CloseWriteGate/WaitWriteInflight observe a consistent view.
		s.inflight.Add(1)
		if isWrite {
			s.writeInflight.Add(1)
		}
		r.mu.RUnlock()
		func() {
			defer func() {
				if isWrite {
					s.writeInflight.Add(-1)
				}
				s.inflight.Add(-1)
			}()
			s.rp.ServeHTTP(w, req)
		}()
		return
	}
}

// DrainSlot waits up to timeout for all in-flight requests on slot to finish,
// then closes idle keep-alive connections. It never kills an in-flight request
// and never replays a non-idempotent write.
func (r *Router) DrainSlot(ctx context.Context, slot state.Slot, timeout time.Duration) error {
	r.mu.RLock()
	s := r.slots[slot]
	r.mu.RUnlock()
	if s == nil {
		return ErrUnknownSlot
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	s.draining.Store(true)
	defer s.draining.Store(false)

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if s.inflight.Load() == 0 {
			// Close idle keep-alive connections so they cannot hold the
			// retiring process open. Active connections are unaffected.
			s.transport.CloseIdleConnections()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("%w: slot=%s inflight=%d timeout=%s", ErrDrainTimeout, slot, s.inflight.Load(), timeout)
		case <-ticker.C:
		}
	}
}

// CloseIdle closes idle connections on all slots (used during shutdown).
func (r *Router) CloseIdle() {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, s := range r.slots {
		s.transport.CloseIdleConnections()
	}
}

func writeJSONError(w http.ResponseWriter, code int, errCode, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg, "code": errCode})
}
