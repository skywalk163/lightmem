// Package ownership implements the same-host single-writer lease used by the
// blue/green kernel slots.
//
// A lease is an exclusive advisory flock on a shared lease file. Only the
// process holding the lock may run database-writing background loops
// (consolidate, access-flush, maintenance/lifecycle). The lease is released
// on process exit or explicit quiesce; the OS also releases the flock if the
// process crashes, so a dead writer cannot block takeover forever.
package ownership

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"syscall"
	"time"
)

// Info describes the current or last lease holder.
type Info struct {
	Owner      string    `json:"owner,omitempty"`
	Role       string    `json:"role,omitempty"`
	PID        int       `json:"pid,omitempty"`
	AcquiredAt time.Time `json:"acquired_at,omitempty"`
}

// ErrHeld is returned by TryAcquire when another holder owns the lease.
var ErrHeld = errors.New("writer lease is held by another holder")

// Lease is an acquired exclusive single-writer lease.
type Lease struct {
	path     string
	f        *os.File
	info     Info
	released atomic.Bool
}

// TryAcquire attempts a non-blocking exclusive flock on path. On success it
// records owner/role/pid metadata and returns the held Lease.
func TryAcquire(path, owner, role string) (*Lease, error) {
	if path == "" {
		return nil, errors.New("writer lease path is empty")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open writer lease: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, ErrHeld
		}
		return nil, fmt.Errorf("flock writer lease: %w", err)
	}
	info := Info{Owner: owner, Role: role, PID: os.Getpid(), AcquiredAt: time.Now().UTC()}
	b, _ := json.Marshal(info)
	_ = f.Truncate(0)
	if _, err := f.Seek(0, 0); err == nil {
		if _, werr := f.Write(append(b, '\n')); werr == nil {
			_ = f.Sync()
		}
	}
	return &Lease{path: path, f: f, info: info}, nil
}

// Info returns the lease metadata captured at acquisition.
func (l *Lease) Info() Info {
	if l == nil {
		return Info{}
	}
	return l.info
}

// Path returns the lease file path.
func (l *Lease) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Release clears metadata, unlocks and closes the lease file. It is
// idempotent and safe to call from any goroutine.
func (l *Lease) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	if !l.released.CompareAndSwap(false, true) {
		return nil
	}
	_ = l.f.Truncate(0)
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	err := l.f.Close()
	l.f = nil
	return err
}

// Inspect reports whether the lease currently appears held and returns the
// recorded holder metadata when readable. The held probe briefly acquires and
// releases the lock; callers should treat it as diagnostic evidence only.
func Inspect(path string) (held bool, info Info, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, Info{}, fmt.Errorf("open writer lease: %w", err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			held = true
		} else {
			return false, Info{}, fmt.Errorf("flock probe: %w", err)
		}
	} else {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}
	if b, rerr := os.ReadFile(path); rerr == nil && len(b) > 0 {
		_ = json.Unmarshal(b, &info)
	}
	return held, info, nil
}
