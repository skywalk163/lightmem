//go:build !unix

package upgrade

import "os"

func fileOwnerString(fi os.FileInfo) string { return "" }

func fileUIDGID(fi os.FileInfo) (int, int) { return -1, -1 }

func pidAlive(pid int) bool { return false }
