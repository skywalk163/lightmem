package upgrade

import (
	"errors"
	"os"
)

// 本文件是默认端口装配：
//   - T-1262：Detect / Preflight / Plan / Backup 真实实现；
//   - T-1263：Build / Changes / Install（含 CheckRestore / Restore）真实实现；
//   - T-1265：Service（真实 rc.d stop/start + pid/端口等待）与 Verify（livez/readyz/healthz/版本/
//     鉴权/只读数据/临时哨兵/MCP）真实实现。
// 任一端口缺失时 Engine 仍 fail-closed（返回 ErrNotImplemented），绝不假装成功。

// osAdminChecker 要求 apply/rollback 以 root 运行（真实系统权限）。
type osAdminChecker struct{}

func (osAdminChecker) RequireAdmin() error {
	if os.Geteuid() != 0 {
		return errors.New("apply/rollback must be run as root (administrator)")
	}
	return nil
}

// DefaultPorts 返回默认端口装配：全部为真实实现（服务启停与验证不再有占位 stub）。
func DefaultPorts() Ports {
	return Ports{
		Detect:    NewRealDetector(),
		Preflight: NewRealPreflight(),
		Plan:      realPlanner{},
		Backup:    NewRealBackuper(),
		Build:     NewRealBuilder(),
		Changes:   realChangePlanner{},
		Install:   NewRealInstaller(),
		Service:   NewRealService(),
		Verify:    NewRealVerifier(),
		Admin:     osAdminChecker{},
		HotSwitch: NewGatewayHotSwitcher(),
	}
}
