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

// fileUIDGID 返回文件属主数字 uid/gid；无法取得时返回 -1,-1（表示不改属主）。
func fileUIDGID(fi os.FileInfo) (int, int) {
	if fi == nil {
		return -1, -1
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return -1, -1
	}
	return int(st.Uid), int(st.Gid)
}

// pidAlive 用 kill(pid, 0) 判断进程是否存在（EPERM 也算存在）。
func pidAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
