package upgrade

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// realChangePlanner 根据目标部署与已暂存构建产物计算本次变更集：
//   - 只把 sha256 真正变化的文件纳入变更；无变化 → NoChanges=true（engine 跳过安装/重启/验证）；
//   - 默认安全策略：MCP 只在「已安装、当前运行且二进制需要更新」时纳入，否则如实跳过；
//   - 只计算与记录（不写任何文件）。
type realChangePlanner struct{}

func shortDigest(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func sortedAbilities(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// currentFileSHA 返回文件当前 sha256；不存在或读失败返回 ""。
func currentFileSHA(path string) string {
	if path == "" {
		return ""
	}
	sha, _, err := SHA256File(path)
	if err != nil {
		return ""
	}
	return sha
}

func (realChangePlanner) PlanChanges(ctx context.Context, t *Target, b *BuildResult, opts Options) (*ChangeSet, error) {
	if t == nil || b == nil || b.Kernel == nil {
		return nil, fmt.Errorf("plan changes: missing target or staged kernel binary")
	}
	staged := b.Kernel
	if !staged.Executable || !staged.ArchOK {
		return nil, fmt.Errorf("plan changes: staged kernel failed verification (executable=%v arch_ok=%v)", staged.Executable, staged.ArchOK)
	}
	if staged.Path == "" {
		return nil, fmt.Errorf("plan changes: staged kernel has no path")
	}
	sha, size, err := SHA256File(staged.Path)
	if err != nil {
		return nil, fmt.Errorf("plan changes: staged kernel unreadable: %w", err)
	}
	if sha != staged.SHA256 {
		return nil, fmt.Errorf("plan changes: staged kernel checksum changed since build (manifest=%s now=%s)", shortDigest(staged.SHA256), shortDigest(sha))
	}
	if staged.Version == "" {
		return nil, fmt.Errorf("plan changes: staged kernel has no injected version evidence")
	}

	cs := &ChangeSet{}
	newD := t.Digest
	newD.Version = staged.Version
	newD.BinaryPath = t.BinaryPath
	newD.BinarySHA256 = sha
	newD.BinarySize = size
	newD.BinaryMode = "0755"
	newD.ProfilePath = t.ProfilePath
	newD.RcScriptPath = t.RcScriptPath
	newD.RcConfPath = t.RcConfPath
	newD.Listen = t.Listen
	newD.Backend = t.Backend
	newD.Abilities = sortedAbilities(t.Abilities)

	// 1) kernel 二进制
	oldKernel := t.Digest.BinarySHA256
	if oldKernel == "" {
		oldKernel = currentFileSHA(t.BinaryPath)
	}
	if oldKernel == "" {
		return nil, fmt.Errorf("plan changes: cannot determine installed kernel checksum at %s", t.BinaryPath)
	}
	if oldKernel != sha {
		cs.Changes = append(cs.Changes, InstallChange{
			Path:      t.BinaryPath,
			Kind:      "binary",
			OldSHA256: oldKernel,
			NewSHA256: sha,
			Detail:    fmt.Sprintf("lightmem-kernel %s -> %s", shortDigest(oldKernel), shortDigest(staged.Version)),
		})
		cs.ServicesToRestart = append(cs.ServicesToRestart, t.ServiceName)
	}

	// 1b) 受控能力开关（--enable 白名单）：只写受支持的 rc.conf 键；
	//     未显式请求时绝不改动 rc.conf；已启用的能力不重复写。
	requested, verr := ValidateEnable(opts.Enable)
	if verr != nil {
		return nil, fmt.Errorf("plan changes: %w", verr)
	}
	if len(requested) > 0 {
		wantAbilities := desiredAbilities(t.Abilities, requested)
		if !sameStringSet(wantAbilities, t.Abilities) {
			newRC, rcChanged, rerr := rcConfWithAbilities(t.RcConfPath, rcConfLocalPath(t), wantAbilities)
			if rerr != nil {
				return nil, fmt.Errorf("plan changes: enable abilities: %w", rerr)
			}
			if rcChanged {
				oldSha, _, serr := SHA256File(t.RcConfPath)
				if serr != nil {
					return nil, fmt.Errorf("plan changes: checksum rc.conf: %w", serr)
				}
				newSha := SHA256Bytes(newRC)
				if oldSha != newSha {
					cs.Changes = append(cs.Changes, InstallChange{
						Path:      t.RcConfPath,
						Kind:      "rc.conf",
						OldSHA256: oldSha,
						NewSHA256: newSha,
						Detail:    "enable rc.conf managed abilities: " + strings.Join(addedAbilities(t.Abilities, wantAbilities), ","),
					})
					if t.ServiceName != "" && !containsString(cs.ServicesToRestart, t.ServiceName) {
						cs.ServicesToRestart = append(cs.ServicesToRestart, t.ServiceName)
					}
				}
			}
			newD.Abilities = sortedCopy(wantAbilities)
			dig, derr := rcConfDigestWithAbilities(t, wantAbilities)
			if derr != nil {
				return nil, fmt.Errorf("plan changes: rc.conf digest: %w", derr)
			}
			newD.RcConfManagedSHA256 = dig
		}
	}

	// 2) MCP：只在已安装、当前运行且二进制确实变化时纳入；否则明确跳过。
	var notes []string
	if t.MCP != nil && t.MCP.Installed && b.MCP != nil {
		mcpSvc := filepath.Base(t.MCP.RcScriptPath)
		oldMCP := t.MCP.BinarySHA256
		if oldMCP == "" {
			oldMCP = currentFileSHA(t.MCP.BinaryPath)
		}
		switch {
		case t.MCP.Running && oldMCP != "" && oldMCP != b.MCP.SHA256:
			cs.Changes = append(cs.Changes, InstallChange{
				Path:      t.MCP.BinaryPath,
				Kind:      "binary",
				OldSHA256: oldMCP,
				NewSHA256: b.MCP.SHA256,
				Detail:    "lightmem-mcp " + shortDigest(oldMCP) + " -> " + shortDigest(b.MCP.SHA256),
			})
			if mcpSvc != "" {
				cs.ServicesToRestart = append(cs.ServicesToRestart, mcpSvc)
			}
			newD.MCPBinarySHA256 = b.MCP.SHA256
		case t.MCP.Running && oldMCP == b.MCP.SHA256:
			// 无需更新
		case !t.MCP.Running:
			notes = append(notes, "lightmem-mcp installed but not running: binary update skipped (default policy: only running MCP is upgraded)")
		}
	}

	cs.New = newD
	cs.NoChanges = len(cs.Changes) == 0
	if cs.NoChanges {
		cs.Detail = "no changes: installed binaries already match staged build"
	} else {
		cs.Detail = fmt.Sprintf("%d file(s) will change: %s", len(cs.Changes), joinChangePaths(cs.Changes))
	}
	if len(notes) > 0 {
		cs.Detail += "; " + strings.Join(notes, "; ")
	}
	return cs, nil
}

func joinChangePaths(changes []InstallChange) string {
	s := ""
	for i, c := range changes {
		if i > 0 {
			s += ", "
		}
		s += c.Path
	}
	return s
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
