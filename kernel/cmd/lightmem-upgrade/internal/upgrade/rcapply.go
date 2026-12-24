package upgrade

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// abilityRCConfKeys 把 --enable 白名单能力映射到 rc.conf 的受控受支持键。
// 仅这两项允许被升级工具写入，其它能力或任意字符串一律拒绝（不做任意拼接）。
var abilityRCConfKeys = map[string]string{
	AbilityTaskCanvas:    "lightmem_task_canvas",
	AbilityLoadoutBudget: "lightmem_loadout_budget",
}

// RCConfAbilityKeys 返回白名单能力到 rc.conf 键映射的副本（供文档/测试断言）。
func RCConfAbilityKeys() map[string]string {
	out := make(map[string]string, len(abilityRCConfKeys))
	for k, v := range abilityRCConfKeys {
		out[k] = v
	}
	return out
}

func abilityRCConfKey(ability string) (string, error) {
	key, ok := abilityRCConfKeys[ability]
	if !ok {
		return "", fmt.Errorf("unsupported ability %q (supported: %s, %s)", ability, AbilityTaskCanvas, AbilityLoadoutBudget)
	}
	if !IsManagedRCConfKey(key) {
		return "", fmt.Errorf("ability key %q is not in the managed rc.conf key whitelist", key)
	}
	return key, nil
}

// rcConfLocalPath 返回与 rc.conf 同目录的 rc.conf.local 路径（可能不存在）。
func rcConfLocalPath(t *Target) string {
	if t == nil || t.RcConfPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(t.RcConfPath), "rc.conf.local")
}

// splitRCConfAssign 把 rc.conf 的一行拆为 key 与等号右侧原文。
// 注释/空行/非赋值行返回 ok=false。
func splitRCConfAssign(line string) (key, right string, ok bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", "", false
	}
	eq := strings.Index(trimmed, "=")
	if eq <= 0 {
		return "", "", false
	}
	key = strings.TrimSpace(trimmed[:eq])
	if !validShellName(key) {
		return "", "", false
	}
	return key, trimmed[eq+1:], true
}

// readRCConfLocalOverrides 读取 rc.conf.local 的键（文件不存在返回空 map）。
func readRCConfLocalOverrides(path string) (map[string]string, error) {
	if path == "" {
		return nil, nil
	}
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	m, err := ParseRCConf(path)
	if err != nil {
		return nil, err
	}
	return m, nil
}

// rcConfWithAbilities 计算「在现有 rc.conf 基础上启用 want 中能力」的受控最小改写：
//   - 只触碰白名单能力键（lightmem_task_canvas / lightmem_loadout_budget）；
//   - 保留其它所有行、注释、顺序与行尾；已有键就地改写为 key="YES"，缺失键追加到末尾；
//   - 若 rc.conf.local 显式覆盖该键：truthy 视为已启用（无需改写），非 truthy 直接拒绝
//     （fail-closed，不静默绕过本地覆盖）；重复赋值/无法解析的赋值一律拒绝。
//
// changed 表示字节是否真的变化；未变化时 out 等于原始字节。
func rcConfWithAbilities(rcPath, rcLocalPath string, want []string) (out []byte, changed bool, err error) {
	orig, err := os.ReadFile(rcPath)
	if err != nil {
		return nil, false, fmt.Errorf("read rc.conf: %w", err)
	}
	local, err := readRCConfLocalOverrides(rcLocalPath)
	if err != nil {
		return nil, false, fmt.Errorf("read rc.conf.local: %w", err)
	}
	lines := strings.Split(string(orig), "\n")
	appended := make([]string, 0, len(want))
	mutated := false
	for _, ab := range sortedCopy(want) {
		key, kerr := abilityRCConfKey(ab)
		if kerr != nil {
			return nil, false, kerr
		}
		if lv, ok := local[key]; ok {
			if truthy(lv) {
				continue
			}
			return nil, false, fmt.Errorf("ability %q is explicitly disabled by %s=%q in rc.conf.local; refusing to bypass local override", ab, key, lv)
		}
		found := -1
		for i, ln := range lines {
			k, _, ok := splitRCConfAssign(ln)
			if !ok || k != key {
				continue
			}
			if found >= 0 {
				return nil, false, fmt.Errorf("duplicate rc.conf assignment for %s", key)
			}
			found = i
		}
		if found < 0 {
			appended = append(appended, key+`="YES"`)
			continue
		}
		ln := lines[found]
		cr := ""
		if strings.HasSuffix(ln, "\r") {
			cr = "\r"
			ln = strings.TrimSuffix(ln, "\r")
		}
		_, right, _ := splitRCConfAssign(ln)
		v, vok := parseRCValue(right)
		if !vok {
			return nil, false, fmt.Errorf("cannot parse rc.conf value for %s", key)
		}
		if truthy(v) {
			continue
		}
		lines[found] = key + `="YES"` + cr
		mutated = true
	}
	if !mutated && len(appended) == 0 {
		return orig, false, nil
	}
	content := strings.Join(lines, "\n")
	if len(appended) > 0 {
		if content != "" && !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		content += strings.Join(appended, "\n") + "\n"
	}
	out = []byte(content)
	if bytes.Equal(out, orig) {
		return orig, false, nil
	}
	return out, true, nil
}

// rcConfDigestWithAbilities 计算启用 want 后 rc.conf 受控键摘要（含 rc.conf.local 覆盖语义）。
func rcConfDigestWithAbilities(t *Target, want []string) (string, error) {
	if t == nil || t.RcConfPath == "" {
		return "", fmt.Errorf("no rc.conf path")
	}
	rc, err := ParseRCConf(t.RcConfPath)
	if err != nil {
		return "", err
	}
	local, err := readRCConfLocalOverrides(rcConfLocalPath(t))
	if err != nil {
		return "", err
	}
	merged := make(map[string]string, len(rc)+len(local))
	for k, v := range rc {
		merged[k] = v
	}
	for k, v := range local {
		merged[k] = v
	}
	for _, ab := range sortedCopy(want) {
		key, kerr := abilityRCConfKey(ab)
		if kerr != nil {
			return "", kerr
		}
		merged[key] = "YES"
	}
	return ManagedRCConfDigest(merged), nil
}

// addedAbilities 返回 want 中不在 existing 的能力（排序）。
func addedAbilities(existing, want []string) []string {
	has := map[string]bool{}
	for _, a := range existing {
		has[a] = true
	}
	var out []string
	for _, a := range sortedCopy(want) {
		if !has[a] {
			out = append(out, a)
		}
	}
	return out
}

func sameStringSet(a, b []string) bool {
	as, bs := sortedCopy(a), sortedCopy(b)
	if len(as) != len(bs) {
		return false
	}
	for i := range as {
		if as[i] != bs[i] {
			return false
		}
	}
	return true
}
