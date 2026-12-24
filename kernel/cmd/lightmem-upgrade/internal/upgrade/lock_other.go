//go:build !unix

package upgrade

import "errors"

// ErrLocked 表示另一升级操作正持有同机锁。
var ErrLocked = errors.New("another upgrade operation holds the lock")

// LockInfo 写入锁文件，便于诊断谁持有锁。
type LockInfo struct {
	PID         int    `json:"pid"`
	OperationID string `json:"operation_id,omitempty"`
	StartedAt   string `json:"started_at,omitempty"`
}

// Lock 在非 POSIX 平台上不可用（第一层真机目标是 FreeBSD/Linux）。
type Lock struct{}

// AcquireLock 在非 POSIX 平台上 fail-closed：不支持则不提供降级锁。
func AcquireLock(dir string, info LockInfo) (*Lock, error) {
	return nil, errors.New("upgrade lock requires a POSIX host (flock unavailable on this platform)")
}

// Release 空实现。
func (l *Lock) Release() error { return nil }

// Held 始终为 false。
func (l *Lock) Held() bool { return false }
