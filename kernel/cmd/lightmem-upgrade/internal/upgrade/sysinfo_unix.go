//go:build unix

package upgrade

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// fileOwnerString 返回 "uid:gid"（用于备份清单审计，不含用户名明文依赖）。
func fileOwnerString(fi os.FileInfo) string {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return ""
	}
	return fmt.Sprintf("%d:%d", st.Uid, st.Gid)
}

// pidAlive 用 kill(pid, 0) 判断进程是否存在（EPERM 也算存在）。
func pidAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
