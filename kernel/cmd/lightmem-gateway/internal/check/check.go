// Package check performs read-only health/version/readiness prechecks against a
// fixed loopback upstream. It never follows redirects and never mutates the
// candidate; all endpoints used are GET-only probes.
package check

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/lightmem/kernel/cmd/lightmem-gateway/internal/config"
)

const (
	defaultTimeout    = 2 * time.Second
	maxProbeBodyBytes = 64 << 10
)

// Result is the read-only precheck evidence for one upstream.
type Result struct {
	Reachable       bool   `json:"reachable"`
	HealthzOK       bool   `json:"healthz_ok"`
	HealthzStatus   string `json:"healthz_status,omitempty"`
	HealthzCode     int    `json:"healthz_code,omitempty"`
	LivezOK         bool   `json:"livez_ok"`
	LivezCode       int    `json:"livez_code,omitempty"`
	ReadyzOK        bool   `json:"readyz_ok"`
	ReadyzCode      int    `json:"readyz_code,omitempty"`
	Version         string `json:"version,omitempty"`
	WriteMode       string `json:"write_mode,omitempty"`
	BackgroundTasks string `json:"background_tasks,omitempty"`
	WriterRole      string `json:"writer_role,omitempty"`
	WriterLeaseHeld bool   `json:"writer_lease_held,omitempty"`
	DataIdentity    string `json:"data_identity,omitempty"`
	Error           string `json:"error,omitempty"`
	RedirectBlocked bool   `json:"redirect_blocked,omitempty"`
	DurationMS      int64  `json:"duration_ms"`
	CheckedAt       string `json:"checked_at"`
}

// OK reports whether every mandatory read-only probe passed.
func (r Result) OK() bool {
	return r.Reachable && r.HealthzOK && r.LivezOK && r.ReadyzOK && !r.RedirectBlocked
}

// Options configures Probe.
type Options struct {
	Timeout time.Duration
}

// Probe issues GET /healthz, /livez and /readyz to a validated loopback
// upstream. Redirects are rejected (not followed); bodies are size-limited.
func Probe(ctx context.Context, upstream string, opts Options) (res Result) {
	start := time.Now()
	res = Result{CheckedAt: start.UTC().Format(time.RFC3339)}
	defer func() { res.DurationMS = time.Since(start).Milliseconds() }()

	up, err := config.ValidateUpstream(upstream)
	if err != nil {
		res.Error = "invalid upstream"
		return res
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(address)
				if err != nil || !config.IsLoopbackHost(host) {
					return nil, fmt.Errorf("non-loopback probe target refused")
				}
				if strings.EqualFold(host, "localhost") {
					host = "127.0.0.1"
				}
				d := &net.Dialer{Timeout: 1 * time.Second}
				return d.DialContext(ctx, network, net.JoinHostPort(host, port))
			},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	get := func(path string) (int, []byte, bool, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+up.Addr+path, nil)
		if err != nil {
			return 0, nil, false, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, false, err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes))
		redirect := resp.StatusCode >= 300 && resp.StatusCode < 400
		return resp.StatusCode, body, redirect, nil
	}

	// /healthz
	code, body, redirect, err := get("/healthz")
	if err != nil {
		res.Error = "healthz unreachable: " + err.Error()
		return res
	}
	res.Reachable = true
	res.HealthzCode = code
	if redirect {
		res.RedirectBlocked = true
		res.Error = "healthz redirect rejected"
		return res
	}
	var hz map[string]any
	if json.Unmarshal(body, &hz) == nil {
		if s, ok := hz["status"].(string); ok {
			res.HealthzStatus = s
		}
		if v, ok := hz["version"].(string); ok {
			res.Version = v
		}
		if v, ok := hz["write_mode"].(string); ok {
			res.WriteMode = v
		}
		if v, ok := hz["background_tasks"].(string); ok {
			res.BackgroundTasks = v
		}
		if v, ok := hz["writer_role"].(string); ok {
			res.WriterRole = v
		}
		if v, ok := hz["writer_lease_held"].(bool); ok {
			res.WriterLeaseHeld = v
		}
		if v, ok := hz["data_identity"].(string); ok {
			res.DataIdentity = v
		}
	}
	res.HealthzOK = code == http.StatusOK && res.HealthzStatus == "ok"

	// /livez
	code, _, redirect, err = get("/livez")
	if err != nil {
		res.Error = "livez unreachable: " + err.Error()
		return res
	}
	res.LivezCode = code
	if redirect {
		res.RedirectBlocked = true
		res.Error = "livez redirect rejected"
		return res
	}
	res.LivezOK = code == http.StatusOK

	// /readyz
	code, _, redirect, err = get("/readyz")
	if err != nil {
		res.Error = "readyz unreachable: " + err.Error()
		return res
	}
	res.ReadyzCode = code
	if redirect {
		res.RedirectBlocked = true
		res.Error = "readyz redirect rejected"
		return res
	}
	res.ReadyzOK = code == http.StatusOK
	return res
}
