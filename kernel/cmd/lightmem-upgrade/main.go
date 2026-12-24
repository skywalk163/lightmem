// Command lightmem-upgrade 是 lightmem 的安全重启升级入口（第一层）。
package main

import "os"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
