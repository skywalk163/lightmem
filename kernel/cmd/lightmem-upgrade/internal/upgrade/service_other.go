//go:build !unix

package upgrade

// procAlive 在非 POSIX 平台上无法探测进程：返回 false（fail-closed，不假装服务已退出）。
func procAlive(pid int) bool { return false }
