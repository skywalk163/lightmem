//go:build !unix

package upgrade

import "os"

func fileOwnerString(fi os.FileInfo) string { return "" }

func pidAlive(pid int) bool { return false }
