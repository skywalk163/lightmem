//go:build unix

package upgrade

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// ErrLocked 表示另一升级操作正持有同机锁。
var ErrLocked = errors.New("another upgrade operation holds the lock")

// LockInfo 写入锁文件，便于诊断谁持有锁。
type LockInfo struct {
	PID         int    `json:"pid"`
	OperationID string `json:"operation_id,omitempty"`
	StartedAt   string `json:"started_at,omitempty"`
}

// Lock 是 flock(2) 排他锁；进程崩溃时内核自动释放，不会留下死锁。
type Lock struct {
	f    *os.File
	path string
}

// AcquireLock 在 dir 下取得排他锁（非阻塞）；被占用时返回 ErrLocked。
func AcquireLock(dir string, info LockInfo) (*Lock, error) {
	if err := EnsurePrivateDir(dir); err != nil {
		return nil, fmt.Errorf("prepare lock dir: %w", err)
	}
	path := filepath.Join(dir, LockFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock: %w", err)
	}
	_ = f.Chmod(0o600)
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		holder := readLockHolder(f)
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("%w (%s)", ErrLocked, holder)
		}
		return nil, fmt.Errorf("flock: %w", err)
	}
	b, _ := json.Marshal(info)
	if err := f.Truncate(0); err == nil {
		_, _ = f.Seek(0, 0)
		_, _ = f.Write(b)
		_ = f.Sync()
	}
	return &Lock{f: f, path: path}, nil
}

func readLockHolder(f *os.File) string {
	_, _ = f.Seek(0, 0)
	buf := make([]byte, 512)
	n, _ := f.Read(buf)
	if n <= 0 {
		return "holder unknown"
	}
	var info LockInfo
	if err := json.Unmarshal(buf[:n], &info); err != nil {
		return "holder unknown"
	}
	return fmt.Sprintf("pid=%d op=%s started_at=%s", info.PID, info.OperationID, info.StartedAt)
}

// Release 释放锁并关闭文件（锁文件保留，flock 状态随关闭释放）。
func (l *Lock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	err := l.f.Close()
	l.f = nil
	return err
}

// Held 报告当前是否仍持有排他锁（仅本进程视角，用于测试/自证）。
func (l *Lock) Held() bool { return l != nil && l.f != nil }
