//go:build unix

package upgrade

import (
	"errors"
	"syscall"
)

// procAlive 用 kill(pid, 0) 探测进程是否存在（不发送信号、不改变进程状态）。
// EPERM 表示进程存在但属于其他用户（仍算存活）。
func procAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
