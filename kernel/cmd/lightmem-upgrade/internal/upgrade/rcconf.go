package upgrade

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ManagedRCConfKeys 是本工具识别、备份、受控改写与摘要计算的 rc.conf 键集合。
// 不在该集合内的 rc.conf 行永远不会被本工具改动（T-1264 的安装器也只允许写这里面的键）。
var ManagedRCConfKeys = []string{
	"lightmem_enable",
	"lightmem_chdir",
	"lightmem_user",
	"lightmem_name",
	"lightmem_binary",
	"lightmem_profile",
	"lightmem_listen",
	"lightmem_embedder",
	"lightmem_pg_host",
	"lightmem_pg_port",
	"lightmem_pg_user",
	"lightmem_pg_db",
	"lightmem_pg_secrets",
	"lightmem_pg_super_secrets",
	"lightmem_pg_super_user",
	"lightmem_tokens_file",
	"lightmem_log",
	"lightmem_pidfile",
	"lightmem_pg_wait",
	"lightmem_start_wait",
	"lightmem_task_canvas",
	"lightmem_loadout_budget",
	"lightmem_mcp_enable",
	"lightmem_mcp_chdir",
	"lightmem_mcp_user",
	"lightmem_mcp_name",
	"lightmem_mcp_binary",
	"lightmem_mcp_listen",
	"lightmem_mcp_rest_base",
	"lightmem_mcp_tokens_file",
	"lightmem_mcp_require_auth",
	"lightmem_mcp_log",
	"lightmem_mcp_pidfile",
}

var managedRCConfKeySet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(ManagedRCConfKeys))
	for _, k := range ManagedRCConfKeys {
		m[k] = struct{}{}
	}
	return m
}()

// IsManagedRCConfKey 判断某个键是否在受控白名单内。
func IsManagedRCConfKey(key string) bool {
	_, ok := managedRCConfKeySet[key]
	return ok
}

// ManagedRCConfDigest 对受控键的当前取值（含未设置标记）计算稳定摘要，不含任何口令。
func ManagedRCConfDigest(rc map[string]string) string {
	keys := append([]string(nil), ManagedRCConfKeys...)
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		v, ok := rc[k]
		if !ok {
			fmt.Fprintf(h, "%s=(unset)\n", k)
			continue
		}
		v = strings.ReplaceAll(strings.ReplaceAll(v, "\n", "\\n"), "\r", "")
		fmt.Fprintf(h, "%s=%s\n", k, v)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func validShellName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// parseRCValue 解析 sh 风格赋值的右侧：支持 "..."、'...' 或裸值；拒绝未闭合引号。
func parseRCValue(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", true
	}
	switch raw[0] {
	case '"', '\'':
		q := raw[0]
		end := -1
		for i := 1; i < len(raw); i++ {
			if raw[i] == q {
				end = i
				break
			}
		}
		if end < 0 {
			return "", false
		}
		rest := strings.TrimSpace(raw[end+1:])
		if rest != "" && !strings.HasPrefix(rest, "#") {
			return "", false
		}
		return raw[1:end], true
	default:
		if i := strings.Index(raw, " #"); i >= 0 {
			raw = strings.TrimSpace(raw[:i])
		}
		if strings.ContainsAny(raw, "\"'") {
			return "", false
		}
		return raw, true
	}
}

// ParseRCConf 解析 FreeBSD rc.conf 风格的 key=value 文件；忽略注释、空行与非赋值语句。
func ParseRCConf(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		if strings.HasPrefix(key, "export ") {
			key = strings.TrimSpace(strings.TrimPrefix(key, "export "))
		}
		if !validShellName(key) {
			continue
		}
		val, ok := parseRCValue(line[eq+1:])
		if !ok {
			return nil, fmt.Errorf("%s:%d: malformed rc.conf assignment for %s", path, lineNo, key)
		}
		out[key] = val
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// LoadRCConf 读取 <root>/etc/rc.conf，并用 <root>/etc/rc.conf.local 覆盖。
// rc.conf 不存在即视为未知布局（fail-closed）。
func LoadRCConf(root string) (map[string]string, error) {
	main := filepath.Join(root, "etc", "rc.conf")
	rc, err := ParseRCConf(main)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", main, err)
	}
	localPath := filepath.Join(root, "etc", "rc.conf.local")
	if _, err := os.Stat(localPath); err == nil {
		lc, err := ParseRCConf(localPath)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", localPath, err)
		}
		for k, v := range lc {
			rc[k] = v
		}
	}
	return rc, nil
}

// ReadSecretEnvFile 从 KEY=VALUE 形式的环境文件中按顺序取第一个非空键值。
// 值支持单/双引号；文件缺失返回 os.ErrNotExist 包装错误。
func ReadSecretEnvFile(path string, keys ...string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	want := map[string]int{}
	for i, k := range keys {
		want[k] = i
	}
	found := make([]string, len(keys))
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		idx, ok := want[key]
		if !ok || found[idx] != "" {
			continue
		}
		v, ok := parseRCValue(strings.TrimSpace(line[eq+1:]))
		if !ok {
			continue
		}
		found[idx] = v
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	for _, v := range found {
		if v != "" {
			return v, nil
		}
	}
	return "", nil
}

// truthy 解释 rc.conf 风格的布尔值。
func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "yes", "y", "true", "1", "on":
		return true
	}
	return false
}

// hostPath 把「系统视角的绝对路径」映射到 --root 之下，并拒绝任何越界/相对路径。
func hostPath(root, p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", fmt.Errorf("empty path")
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q must be absolute", p)
	}
	clean := filepath.Clean(p)
	rootClean := filepath.Clean(root)
	if rootClean == "/" || rootClean == "." || rootClean == "" {
		return clean, nil
	}
	joined := filepath.Join(rootClean, strings.TrimPrefix(clean, "/"))
	rel, err := filepath.Rel(rootClean, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("path %q escapes root %q", p, rootClean)
	}
	return joined, nil
}

// resolveUnderBase 把可能是相对路径的配置值解析为系统视角绝对路径（相对 base）。
func resolveUnderBase(base, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(base, p))
}

func parsePort(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty port")
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("invalid port %q", s)
	}
	return n, nil
}
