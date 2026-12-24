package upgrade

import (
	"context"
	"errors"
	"time"
)

// ErrNotImplemented 由 T-1261 骨架的默认适配器返回；真实适配器在后续卡片接线。
var ErrNotImplemented = errors.New("not implemented in upgrade skeleton")

// DetectRequest 是部署识别的输入。
type DetectRequest struct {
	Root            string
	ProfileOverride string
	Enable          []string
}

// Detector 负责只读地识别当前部署（安装前缀、二进制、profile、服务、后端、当前状态）。
type Detector interface {
	Detect(ctx context.Context, req DetectRequest) (*Target, error)
}

// PreflightResult 是可选的前置检查结果（任一不满足即在改动前退出）。
type PreflightResult struct {
	Checks []VerifyCheck `json:"checks,omitempty"`
	OK     bool          `json:"ok"`
	Detail string        `json:"detail,omitempty"`
}

// Preflighter 是可选的前置检查器。
type Preflighter interface {
	Preflight(ctx context.Context, t *Target, opts Options) (*PreflightResult, error)
}

// Planner 生成只读预演计划（plan 阶段使用；plan 不允许产生任何副作用）。
type Planner interface {
	MakePlan(ctx context.Context, t *Target, opts Options) (*Plan, error)
}

// Backuper 负责备份旧程序/配置/数据并校验校验和；不提供数据恢复接口——
// 回滚只恢复程序与配置，数据永远不自动回滚。
type Backuper interface {
	Backup(ctx context.Context, op *Operation, t *Target) (*BackupResult, error)
	VerifyBackup(ctx context.Context, op *Operation, m *Manifest) error
}

// BuildRequest 是构建/暂存计划的输入。
type BuildRequest struct {
	Op       *Operation
	Target   *Target
	Source   string
	Ref      string
	BuildMCP bool
}

// Builder 在隔离 checkout/归档中构建新二进制到暂存目录（不触碰用户工作树）。
type Builder interface {
	Build(ctx context.Context, req BuildRequest) (*BuildResult, error)
}

// ChangePlanner 根据当前 target 与构建产物计算变更集（含 no-op 判定与能力差异）。
type ChangePlanner interface {
	PlanChanges(ctx context.Context, t *Target, b *BuildResult, opts Options) (*ChangeSet, error)
}

// Installer 负责同文件系统原子替换程序/配置，以及把备份里的旧程序/配置原子恢复。
type Installer interface {
	Install(ctx context.Context, op *Operation, t *Target, b *BuildResult, cs *ChangeSet) error
	// CheckRestore 校验备份完整性、当前安装状态与本次操作是否可回滚（不写任何文件）。
	CheckRestore(ctx context.Context, op *Operation, t *Target, m *Manifest) error
	// Restore 只恢复程序与配置（二进制、rc.d 脚本、rc.conf 受控项），绝不恢复数据。
	Restore(ctx context.Context, op *Operation, t *Target) error
}

// ServiceManager 按现有 rc.d 语义启停服务。
type ServiceManager interface {
	Stop(ctx context.Context, t *Target, service string) error
	Start(ctx context.Context, t *Target, service string) error
	Running(ctx context.Context, t *Target, service string) (bool, int, error)
}

// VerifyRequest 是重启后验证（或回滚后验证）的输入。
type VerifyRequest struct {
	Target             *Target
	ExpectVersion      string
	ExpectBinarySHA256 string
	ExpectDataIdentity string
	OperationID        string // 用于生成唯一临时哨兵 ID（不含凭据）
	Mode               string // "new" | "rollback"
	Services           []string
	ExpectAbilities    []string
}

// Verifier 做健康/版本/鉴权/只读哨兵校验。
type Verifier interface {
	Verify(ctx context.Context, req VerifyRequest) (*Verification, error)
}

// AdminChecker 校验执行权限（生产默认实现要求 root；测试注入放行版本）。
type AdminChecker interface {
	RequireAdmin() error
}

// Ports 汇总所有真实副作用端口（T-1261 用假端口测试；后续卡片填入真实实现）。
type Ports struct {
	Detect    Detector
	Preflight Preflighter
	Plan      Planner
	Backup    Backuper
	Build     Builder
	Changes   ChangePlanner
	Install   Installer
	Service   ServiceManager
	Verify    Verifier
	Admin     AdminChecker
	// HotSwitch is optional (second-layer blue/green); nil keeps first-layer direct path.
	HotSwitch HotSwitcher
}

// DefaultTimeout 是单次操作的默认上下文超时上限（由 CLI 层按需覆盖）。
const DefaultTimeout = 30 * time.Minute
