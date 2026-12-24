// Package config holds the validated configuration for lightmem-gateway.
//
// Security posture (B1):
//   - blue/green upstreams are fixed to loopback host:port values; no URL,
//     path, userinfo, query or non-loopback host is accepted;
//   - the control listener must bind loopback only;
//   - control token files must not be readable by group/other.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
)

const (
	// MinTokenLen is the minimum accepted control token length.
	MinTokenLen = 16
)

// Upstream is a validated loopback host:port target.
type Upstream struct {
	Addr string // canonical host:port, safe to build http:// URL from
}

// Config is the fully validated gateway configuration.
type Config struct {
	StateDir      string
	Listen        string
	ControlListen string
	ControlToken  string
	Blue          Upstream
	Green         Upstream
}

// ValidateUpstream parses and validates a fixed loopback upstream address.
// It rejects schemes, paths, userinfo, queries, empty ports and non-loopback
// hosts, so an operator cannot point the gateway at an arbitrary URL.
func ValidateUpstream(raw string) (Upstream, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Upstream{}, errors.New("upstream address is empty")
	}
	if strings.ContainsAny(s, "/?#@ \t\r\n") {
		return Upstream{}, fmt.Errorf("upstream %q must be host:port without scheme/path/userinfo", raw)
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return Upstream{}, fmt.Errorf("upstream %q: %v", raw, err)
	}
	if host == "" || port == "" {
		return Upstream{}, fmt.Errorf("upstream %q: host and port are required", raw)
	}
	if !isLoopbackHost(host) {
		return Upstream{}, fmt.Errorf("upstream %q: only loopback hosts are allowed (127.0.0.1, ::1, localhost)", raw)
	}
	if err := validatePort(port); err != nil {
		return Upstream{}, fmt.Errorf("upstream %q: %v", raw, err)
	}
	return Upstream{Addr: net.JoinHostPort(host, port)}, nil
}

func validatePort(port string) error {
	n, err := net.LookupPort("tcp", port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("invalid port %q", port)
	}
	return nil
}

// IsLoopbackHost reports whether host is localhost or a loopback IP literal.
func IsLoopbackHost(host string) bool { return isLoopbackHost(host) }

func isLoopbackHost(host string) bool {
	h := strings.Trim(strings.TrimSpace(host), "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(h)
	if err != nil {
		return false
	}
	return ip.IsLoopback()
}

// ValidateListen validates the public/frontend listener address. A host is
// optional (":18443"); a bind host, when present, may be any valid address
// because this is the stable entry point. It never accepts a URL.
func ValidateListen(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return errors.New("listen address is empty")
	}
	if strings.ContainsAny(s, "/?#@ \t\r\n") {
		return fmt.Errorf("listen %q must be host:port without scheme", raw)
	}
	_, port, err := net.SplitHostPort(s)
	if err != nil {
		return fmt.Errorf("listen %q: %v", raw, err)
	}
	if err := validatePort(port); err != nil {
		return fmt.Errorf("listen %q: %v", raw, err)
	}
	return nil
}

// ValidateControlListen requires a loopback control-plane address. The control
// API must never be reachable from other machines.
func ValidateControlListen(raw string) error {
	s := strings.TrimSpace(raw)
	if s == "" {
		return errors.New("control listen address is empty")
	}
	if strings.ContainsAny(s, "/?#@ \t\r\n") {
		return fmt.Errorf("control listen %q must be host:port without scheme", raw)
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return fmt.Errorf("control listen %q: %v", raw, err)
	}
	if host == "" || !isLoopbackHost(host) {
		return fmt.Errorf("control listen %q must bind a loopback host (127.0.0.1 or ::1)", raw)
	}
	if err := validatePort(port); err != nil {
		return fmt.Errorf("control listen %q: %v", raw, err)
	}
	return nil
}

// LoadTokenFile reads a control token from a file whose permissions must not
// allow group/other access. The returned token is trimmed of leading/trailing
// whitespace; the caller must never log it.
func LoadTokenFile(path string) (string, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return "", errors.New("control token file is required")
	}
	info, err := os.Stat(p)
	if err != nil {
		return "", fmt.Errorf("stat control token file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("control token file %s is not a regular file", p)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("control token file %s permissions %04o are too open (require no group/other access, e.g. 0600)", p, info.Mode().Perm())
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", fmt.Errorf("read control token file: %w", err)
	}
	tok := strings.TrimSpace(string(b))
	if len(tok) < MinTokenLen {
		return "", fmt.Errorf("control token is too short (minimum %d characters)", MinTokenLen)
	}
	if strings.ContainsAny(tok, " \t\r\n") {
		return "", errors.New("control token must be a single token without whitespace")
	}
	return tok, nil
}

// Validate checks all config fields and returns a canonicalized copy.
func (c Config) Validate() (Config, error) {
	out := c
	dir := strings.TrimSpace(c.StateDir)
	if dir == "" {
		return out, errors.New("state dir is required")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return out, fmt.Errorf("state dir: %w", err)
	}
	out.StateDir = abs
	if err := ValidateListen(c.Listen); err != nil {
		return out, err
	}
	if err := ValidateControlListen(c.ControlListen); err != nil {
		return out, err
	}
	if len(c.ControlToken) < MinTokenLen {
		return out, fmt.Errorf("control token is too short (minimum %d characters)", MinTokenLen)
	}
	blue, err := ValidateUpstream(c.Blue.Addr)
	if err != nil {
		return out, err
	}
	green, err := ValidateUpstream(c.Green.Addr)
	if err != nil {
		return out, err
	}
	if blue.Addr == green.Addr {
		return out, errors.New("blue and green upstreams must be distinct")
	}
	out.Blue, out.Green = blue, green
	return out, nil
}
