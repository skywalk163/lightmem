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
)

// ErrDrainTimeout is returned when the retiring slot still has in-flight
// requests after the bounded drain timeout.
var ErrDrainTimeout = errors.New("drain timeout: retiring slot still has in-flight requests")

// ErrUnknownSlot is returned for an unknown slot name.
var ErrUnknownSlot = errors.New("unknown slot")

// Options configures the proxy router.
type Options struct {
	Blue                  string
	Green                 string
	ResponseHeaderTimeout time.Duration
	IdleConnTimeout       time.Duration
	Logf                  func(format string, args ...any)
}

type slot struct {
	name      state.Slot
	target    *url.URL
	transport *http.Transport
	rp        *httputil.ReverseProxy
	inflight  atomic.Int64
	draining  atomic.Bool
}

// Router dispatches requests to the currently active slot. An inactive /
// untaken-over router answers 503 and never contacts an upstream.
type Router struct {
	mu        sync.RWMutex
	slots     map[state.Slot]*slot
	active    state.Slot
	takenOver bool
	logf      func(format string, args ...any)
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
	r := &Router{slots: map[state.Slot]*slot{}, logf: opts.Logf}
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

// ServeHTTP dispatches to the active slot, or answers 503 in untakeover mode.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.RLock()
	active := r.active
	takenOver := r.takenOver
	var s *slot
	if takenOver {
		s = r.slots[active]
	}
	r.mu.RUnlock()

	if !takenOver || s == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "gateway_not_taken_over", "gateway has not taken over traffic; direct deployment is unchanged")
		return
	}
	if s.draining.Load() {
		writeJSONError(w, http.StatusServiceUnavailable, "slot_draining", "target slot is draining")
		return
	}
	s.inflight.Add(1)
	defer s.inflight.Add(-1)
	s.rp.ServeHTTP(w, req)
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
