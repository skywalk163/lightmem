package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/lightmem/kernel/cmd/lightmem-upgrade/internal/upgrade"
)

const helpText = `lightmem-upgrade — lightmem 一键安全重启升级 (plan / apply / rollback)

USAGE
  lightmem-upgrade plan     --source <git-worktree> [--root <root>] [--ref <rev>] [--profile <file>] [--enable a,b] [--backup-dir <dir>]
  lightmem-upgrade apply    --source <git-worktree> [--ref <rev>] [--root <root>] [--profile <file>] [--enable task-canvas,loadout-budget] [--backup-dir <dir>] [--dry-run] [--bluegreen-config <file>]
  lightmem-upgrade rollback <operation_id> [--root <root>] [--backup-dir <dir>] [--bluegreen-config <file>]
  lightmem-upgrade --help

COMMANDS
  plan      只读预演：不建目录、不拿锁、不写任何文件；stdout 输出结构化计划 JSON。
  apply     备份 -> 隔离构建 -> 原子替换变化的文件 -> 重启受影响服务 -> 验证。
            无变化（哈希一致且未启新能力）时跳过安装/重启/验证并直接 noop 成功。
            安装开始后任一失败都会自动回滚程序与配置（数据永不自动回滚）。
  rollback  按历史操作 manifest 的备份恢复旧程序与配置、重启并验证旧版本。

OPTIONS
  --source DIR       git 工作树（构建用；不 reset/clean/checkout 用户脏工作树）
  --ref REV          构建的 git 提交/版本（默认 source 的 HEAD）
  --root DIR         受控系统根/安装前缀（默认 "/"）
  --profile FILE     目标 profile 覆盖（默认用识别到的现存 profile；默认不替换 profile 文件）
  --enable LIST      显式启用的能力白名单：task-canvas, loadout-budget
                     （默认空 = 保持现有能力；只写受支持 rc.conf 项，不做任意字符串拼接）
  --backup-dir DIR   备份根目录（默认 <root>/var/backups/lightmem）
  --dry-run          仅 apply：等价于 plan，不改动任何东西
  --operation-id ID  rollback：操作 ID（也可作为位置参数传入）
  --bluegreen-config FILE  可选（默认关闭）：第二层蓝绿热替换配置 JSON。
                    仅在网关已接管（taken_over）后用于内核二进制/应用配置变更：
                    验证候选、交接写者、切流、有界排空、回滚走网关控制面；
                    不覆盖 MCP/网关自身二进制、rc.d 脚本变更或新能力启用；
                    首次接管仍需显式维护窗口；不恢复生产数据、不自动迁移 schema。

STATE / OUTPUT
  操作目录: <root>/var/upgrade/<operation_id>/   (manifest.json, report.json, log.txt; 0700)
  备份目录: <backup-dir>/<operation_id>/
  stdout: 单个 JSON 报告；stderr: 脱敏进度日志

EXIT CODES
  0   成功（plan ok / 升级并验证成功 / 无变化 noop / 回滚成功）
  2   用法或参数错误
  3   改动前被拒（前置检查失败、并发锁占用、未知或损坏的 manifest）
  5   升级在安装/切换前失败（未改动安装，无需回滚）
  10  升级失败但自动回滚成功（程序与配置已恢复，数据未动）
  11  回滚失败，需要人工介入
`

type parsedArgs struct {
	opts upgrade.Options
	help bool
}

var valueFlags = map[string]bool{
	"--source":           true,
	"--root":             true,
	"--ref":              true,
	"--profile":          true,
	"--enable":           true,
	"--backup-dir":       true,
	"--operation-id":     true,
	"--bluegreen-config": true,
}

func parseArgs(args []string) (parsedArgs, error) {
	var pa parsedArgs
	if len(args) == 0 {
		return pa, errors.New("missing command")
	}
	if args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		pa.help = true
		return pa, nil
	}
	cmd := args[0]
	switch cmd {
	case upgrade.CommandPlan, upgrade.CommandApply, upgrade.CommandRollback:
	default:
		return pa, fmt.Errorf("unknown command %q", cmd)
	}
	pa.opts.Command = cmd
	var enables []string

	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--help" || arg == "-h" {
			pa.help = true
			return pa, nil
		}
		if arg == "--dry-run" {
			if cmd != upgrade.CommandApply {
				return pa, fmt.Errorf("--dry-run is only valid for apply")
			}
			pa.opts.DryRun = true
			continue
		}
		if strings.HasPrefix(arg, "--") {
			name, val, hasEq := strings.Cut(arg, "=")
			if !valueFlags[name] {
				return pa, fmt.Errorf("unknown flag %q", name)
			}
			if !hasEq {
				if i+1 >= len(args) {
					return pa, fmt.Errorf("flag %s requires a value", name)
				}
				i++
				val = args[i]
			}
			switch name {
			case "--source":
				if cmd == upgrade.CommandRollback {
					return pa, fmt.Errorf("--source is not valid for rollback")
				}
				pa.opts.Source = val
			case "--root":
				pa.opts.Root = val
			case "--ref":
				if cmd == upgrade.CommandRollback {
					return pa, fmt.Errorf("--ref is not valid for rollback")
				}
				pa.opts.Ref = val
			case "--profile":
				if cmd == upgrade.CommandRollback {
					return pa, fmt.Errorf("--profile is not valid for rollback")
				}
				pa.opts.Profile = val
			case "--enable":
				if cmd == upgrade.CommandRollback {
					return pa, fmt.Errorf("--enable is not valid for rollback")
				}
				enables = append(enables, val)
			case "--backup-dir":
				pa.opts.BackupDir = val
			case "--operation-id":
				pa.opts.OperationID = val
			case "--bluegreen-config":
				if cmd == upgrade.CommandPlan {
					return pa, fmt.Errorf("--bluegreen-config is only valid for apply/rollback")
				}
				pa.opts.BlueGreenConfig = val
			}
			continue
		}
		if cmd == upgrade.CommandRollback && pa.opts.OperationID == "" {
			pa.opts.OperationID = arg
			continue
		}
		return pa, fmt.Errorf("unexpected argument %q", arg)
	}

	pa.opts.Enable = enables
	switch cmd {
	case upgrade.CommandPlan, upgrade.CommandApply:
		if strings.TrimSpace(pa.opts.Source) == "" {
			return pa, errors.New("--source is required")
		}
	case upgrade.CommandRollback:
		if strings.TrimSpace(pa.opts.OperationID) == "" {
			return pa, errors.New("operation_id is required (positional or --operation-id)")
		}
	}
	return pa, nil
}

func run(args []string, stdout, stderr io.Writer) int {
	pa, err := parseArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "lightmem-upgrade: %v\n", err)
		fmt.Fprintln(stderr, "run 'lightmem-upgrade --help' for usage")
		return upgrade.ExitUsage
	}
	if pa.help {
		_, _ = io.WriteString(stdout, helpText)
		return upgrade.ExitOK
	}

	eng := upgrade.NewEngine(upgrade.DefaultPorts())
	eng.LogSink = stderr

	ctx, cancel := context.WithTimeout(context.Background(), upgrade.DefaultTimeout)
	defer cancel()
	rep := eng.Run(ctx, pa.opts)

	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rep); err != nil {
		fmt.Fprintf(stderr, "lightmem-upgrade: encode report: %v\n", err)
		return upgrade.ExitApplyFailed
	}
	return rep.ExitCode
}
