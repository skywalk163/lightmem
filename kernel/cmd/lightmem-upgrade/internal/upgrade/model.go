// Package upgrade 实现 lightmem「一键安全重启升级」第一层的可测试核心：
// 状态机、版本化 operation manifest、并发锁、脱敏报告，以及 plan/apply/rollback 编排骨架。
//
// 该包只负责编排与契约；真实系统副作用（部署识别、PG/SQLite 备份、Go 构建、
// 原子安装、rc.d 服务启停、HTTP 验证）全部通过 Ports 接口注入，
// 以便在临时 root / 假依赖上完整测试失败、取消与回滚路径。
package upgrade

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	// ManifestVersion 是 manifest / report 的结构版本；不匹配即拒绝解析。
	ManifestVersion = 1

	ManifestFileName = "manifest.json"
	ReportFileName   = "report.json"
	LockFileName     = ".lock"
	LogFileName      = "log.txt"

	// 受控状态根（相对 --root）：<root>/var/upgrade/<operation_id>/
	stateSubdir = "var/upgrade"
	// 默认备份根（相对 --root）
	backupSubdir = "var/backups/lightmem"
)

// 退出码（结构化报告里的 exit_code 与此一致）。
const (
	// ExitOK：plan 成功、apply 成功（含无变化 noop）、显式 rollback 成功。
	ExitOK = 0
	// ExitUsage：参数错误 / 用法错误。
	ExitUsage = 2
	// ExitRejected：在改动任何安装文件之前被拒（前置检查失败、并发锁、未知操作、manifest 损坏）。
	ExitRejected = 3
	// ExitApplyFailed：apply 在安装/切换之前失败（未改动安装，无需回滚）。
	ExitApplyFailed = 5
	// ExitRolledBack：升级在安装/重启/验证失败，自动回滚成功（只恢复程序与配置，不恢复数据）。
	ExitRolledBack = 10
	// ExitRollbackFailed：回滚也失败，需要人工介入。
	ExitRollbackFailed = 11
)

// 允许的能力白名单（--enable 只接受这些名字，映射到明确的启动开关，不做任意字符串拼接）。
const (
	AbilityTaskCanvas    = "task-canvas"
	AbilityLoadoutBudget = "loadout-budget"
)

var allowedAbilities = []string{AbilityTaskCanvas, AbilityLoadoutBudget}

// ValidateEnable 校验并规范化 --enable 白名单；未知能力一律拒绝。
func ValidateEnable(list []string) ([]string, error) {
	out := make([]string, 0, len(list))
	seen := map[string]struct{}{}
	for _, raw := range list {
		for _, item := range strings.Split(raw, ",") {
			name := strings.TrimSpace(item)
			if name == "" {
				continue
			}
			ok := false
			for _, a := range allowedAbilities {
				if name == a {
					ok = true
					break
				}
			}
			if !ok {
				return nil, fmt.Errorf("unsupported ability %q (allowed: %s)", name, strings.Join(allowedAbilities, ", "))
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Phase 是状态机的阶段名。
type Phase string

const (
	PhasePreflight Phase = "preflight"
	PhasePlan      Phase = "plan"
	PhaseBackup    Phase = "backup"
	PhaseBuild     Phase = "build"
	PhaseInstall   Phase = "install"
	PhaseRestart   Phase = "restart"
	PhaseVerify    Phase = "verify"
	PhaseRollback  Phase = "rollback"
)

// ApplyPhaseOrder 是 apply 的固定阶段顺序（状态机只允许按序推进）。
var ApplyPhaseOrder = []Phase{
	PhasePreflight, PhasePlan, PhaseBackup, PhaseBuild,
	PhaseInstall, PhaseRestart, PhaseVerify,
}

func validPhase(p Phase) bool {
	for _, x := range ApplyPhaseOrder {
		if p == x {
			return true
		}
	}
	return p == PhaseRollback
}

// PhaseStatus 是单条阶段记录的状态。
type PhaseStatus string

const (
	PhaseRunning PhaseStatus = "running"
	PhaseOK      PhaseStatus = "ok"
	PhaseSkipped PhaseStatus = "skipped"
	PhaseFailed  PhaseStatus = "failed"
)

// PhaseRecord 记录一个阶段的执行结果（写入 manifest）。
type PhaseRecord struct {
	Phase      Phase       `json:"phase"`
	Status     PhaseStatus `json:"status"`
	Detail     string      `json:"detail,omitempty"`
	Error      string      `json:"error,omitempty"`
	StartedAt  string      `json:"started_at,omitempty"`
	FinishedAt string      `json:"finished_at,omitempty"`
}

// Status 是操作终态。
type Status string

const (
	StatusInProgress     Status = "in_progress"
	StatusPlanOK         Status = "plan_ok"
	StatusSucceeded      Status = "succeeded"
	StatusNoop           Status = "noop"
	StatusRejected       Status = "rejected"
	StatusFailed         Status = "failed"
	StatusRolledBack     Status = "rolled_back"
	StatusRollbackFailed Status = "rollback_failed"
)

func validStatus(s Status) bool {
	switch s {
	case StatusInProgress, StatusPlanOK, StatusSucceeded, StatusNoop,
		StatusRejected, StatusFailed, StatusRolledBack, StatusRollbackFailed:
		return true
	}
	return false
}

// Command 是 CLI 子命令。
const (
	CommandPlan     = "plan"
	CommandApply    = "apply"
	CommandRollback = "rollback"
)

// Options 是一次调用的输入参数（CLI 解析后传入 Engine）。
type Options struct {
	Command     string
	Root        string
	Source      string
	Ref         string
	Profile     string
	BackupDir   string
	Enable      []string
	DryRun      bool
	OperationID string
	// BlueGreenConfig 是可选的第二层蓝绿热替换配置；为空时保持第一层直接单进程路径不变。
	BlueGreenConfig string
}

// OperationIDPattern 限制操作 ID 的安全形态（也用于拒绝路径穿越）。
var OperationIDPattern = regexp.MustCompile(`^op-[0-9]{8}t[0-9]{6}z-[0-9a-f]{6}$`)

// ValidOperationID 校验 operation ID 是否合法。
func ValidOperationID(id string) bool { return OperationIDPattern.MatchString(id) }

// NewOperationID 生成一个带 UTC 时间戳与随机后缀的操作 ID。
func NewOperationID(now time.Time, randHex string) string {
	return fmt.Sprintf("op-%s-%s", now.UTC().Format("20060102t150405z"), randHex)
}

// DefaultBackupDir 返回 <root>/var/backups/lightmem。
func DefaultBackupDir(root string) string {
	return filepath.Join(root, "var", "backups", "lightmem")
}

// StateRoot 返回 <root>/var/upgrade。
func StateRoot(root string) string {
	return filepath.Join(root, "var", "upgrade")
}

// OperationDir 返回 <root>/var/upgrade/<id>。
func OperationDir(root, id string) string {
	return filepath.Join(StateRoot(root), id)
}

// PGTarget 描述 PostgreSQL Family 后端的连接身份（不含明文口令）。
type PGTarget struct {
	Host             string `json:"host,omitempty"`
	Port             int    `json:"port,omitempty"`
	User             string `json:"user,omitempty"`
	Database         string `json:"database,omitempty"`
	SecretsFile      string `json:"secrets_file,omitempty"`
	SuperSecretsFile string `json:"super_secrets_file,omitempty"`
	SuperUser        string `json:"super_user,omitempty"`

	// 以下字段只存在于内存，绝不序列化进 manifest / report。
	Password      string `json:"-"`
	SuperPassword string `json:"-"`
}

// SQLiteTarget 描述 Solo 档 SQLite 存储位置与本地归档边界。
type SQLiteTarget struct {
	Path        string `json:"path,omitempty"`
	ArchivePath string `json:"archive_path,omitempty"`
}

// ArchiveTarget 描述 L3 归档后端：
//   - backend 为空/local：内核本地 refstore 目录（archive.path 存在才由本工具 tar 入备份）；
//   - backend=minio：远端对象存储归档，由本工具在备份完成后经 SigV4 PutObject 上传
//     备份产物（tar.gz + 清单 + sha256）并校验（T-1327）；未配置/显式离线/配置无效时
//     保持原 BLOCKED 语义，绝不以本地 tar 冒充远端；
//   - 其它后端：仍显式 BLOCKED（未实现）。
type ArchiveTarget struct {
	Backend  string `json:"backend,omitempty"`
	Path     string `json:"path,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	Bucket   string `json:"bucket,omitempty"`
	Region   string `json:"region,omitempty"`
	// KeyPrefix 是远端对象 key 前缀（默认 upgrade-backups）。
	KeyPrefix string `json:"key_prefix,omitempty"`
	// CredentialsFile 是 0600 归档凭据文件路径（只记录路径，绝不序列化内容）。
	CredentialsFile string `json:"credentials_file,omitempty"`
	// Wired 报告归档是否已接入备份：local 目录存在，或 minio endpoint/bucket 配置有效且非离线。
	Wired bool `json:"wired,omitempty"`
	// Remote 报告归档为远端对象存储后端（minio）且已接入上传。
	Remote bool `json:"remote,omitempty"`
	// Offline 报告显式离线（LIMS_ARCHIVE_OFFLINE）：禁用远端上传，保持原 BLOCKED 语义。
	Offline bool `json:"offline,omitempty"`
}

// RemoteArchive 记录一次 minio 远端归档上传与校验结果（不含任何凭据）。
type RemoteArchive struct {
	Backend      string `json:"backend"`
	Endpoint     string `json:"endpoint,omitempty"`
	Region       string `json:"region,omitempty"`
	Bucket       string `json:"bucket"`
	Key          string `json:"key"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
	ManifestKey  string `json:"manifest_key,omitempty"`
	ChecksumKey  string `json:"checksum_key,omitempty"`
	Verified     bool   `json:"verified"`
	VerifyDetail string `json:"verify_detail,omitempty"`
	UploadedAt   string `json:"uploaded_at,omitempty"`
}

// MCPTarget 描述可选的 lightmem-mcp 服务。
type MCPTarget struct {
	Installed     bool   `json:"installed,omitempty"`
	Running       bool   `json:"running,omitempty"`
	BinaryPath    string `json:"binary_path,omitempty"`
	BinarySHA256  string `json:"binary_sha256,omitempty"`
	RcScriptPath  string `json:"rc_script_path,omitempty"`
	RcScriptSHA   string `json:"rc_script_sha256,omitempty"`
	Listen        string `json:"listen,omitempty"`
	PIDFile       string `json:"pidfile,omitempty"`
	RestBase      string `json:"rest_base,omitempty"`
	RequireAuth   bool   `json:"require_auth,omitempty"`
	RequireAuthIn string `json:"require_auth_raw,omitempty"`
	TokensFile    string `json:"tokens_file,omitempty"`
	PID           int    `json:"pid,omitempty"`
}

// StateDigest 是某个安装状态（旧/新）的可审计摘要：只有哈希/路径/版本，无凭据。
type StateDigest struct {
	Version             string   `json:"version,omitempty"`
	BinaryPath          string   `json:"binary_path,omitempty"`
	BinarySHA256        string   `json:"binary_sha256,omitempty"`
	BinarySize          int64    `json:"binary_size,omitempty"`
	BinaryMode          string   `json:"binary_mode,omitempty"`
	ProfilePath         string   `json:"profile_path,omitempty"`
	ProfileSHA256       string   `json:"profile_sha256,omitempty"`
	RcScriptPath        string   `json:"rc_script_path,omitempty"`
	RcScriptSHA256      string   `json:"rc_script_sha256,omitempty"`
	RcConfPath          string   `json:"rc_conf_path,omitempty"`
	RcConfManagedSHA256 string   `json:"rc_conf_managed_sha256,omitempty"`
	Abilities           []string `json:"abilities,omitempty"`
	Listen              string   `json:"listen,omitempty"`
	Backend             string   `json:"backend,omitempty"`
	DataIdentity        string   `json:"data_identity,omitempty"`
	TokensSHA256        string   `json:"tokens_sha256,omitempty"`
	MCPBinarySHA256     string   `json:"mcp_binary_sha256,omitempty"`
	MCPScriptSHA256     string   `json:"mcp_script_sha256,omitempty"`
}

// Target 是部署识别结果（T-1262 起由真实适配器填充；T-1261 用最小骨架）。
type Target struct {
	Root          string        `json:"root"`
	InstallPrefix string        `json:"install_prefix,omitempty"`
	ServiceName   string        `json:"service_name,omitempty"`
	ServiceUser   string        `json:"service_user,omitempty"`
	BinaryPath    string        `json:"binary_path,omitempty"`
	ProfilePath   string        `json:"profile_path,omitempty"`
	Listen        string        `json:"listen,omitempty"`
	Embedder      string        `json:"embedder,omitempty"`
	Backend       string        `json:"backend,omitempty"`
	PG            *PGTarget     `json:"pg,omitempty"`
	SQLite        *SQLiteTarget `json:"sqlite,omitempty"`
	Archive       ArchiveTarget `json:"archive,omitempty"`
	TokensFile    string        `json:"tokens_file,omitempty"`
	RcConfPath    string        `json:"rc_conf_path,omitempty"`
	RcScriptPath  string        `json:"rc_script_path,omitempty"`
	PidFile       string        `json:"pidfile,omitempty"`
	LogPath       string        `json:"log_path,omitempty"`
	Abilities     []string      `json:"abilities,omitempty"`
	MCP           *MCPTarget    `json:"mcp,omitempty"`
	Running       bool          `json:"running,omitempty"`
	PID           int           `json:"pid,omitempty"`
	Digest        StateDigest   `json:"digest,omitempty"`
	Warnings      []string      `json:"warnings,omitempty"`

	// TokenValues 是运行期读到的 agent token 原值，只存在于内存用于脱敏，绝不序列化。
	TokenValues []string `json:"-"`
}

// ChangesSet 的单个变更（原子替换条目）。
type InstallChange struct {
	Path      string `json:"path"`
	Kind      string `json:"kind"` // binary | rc.d | rc.conf | config
	OldSHA256 string `json:"old_sha256,omitempty"`
	NewSHA256 string `json:"new_sha256"`
	Detail    string `json:"detail,omitempty"`
}

// ChangeSet 是 apply 变更集；NoChanges 时跳过安装/重启/验证并直接 noop 成功。
type ChangeSet struct {
	NoChanges         bool            `json:"no_changes"`
	Changes           []InstallChange `json:"changes,omitempty"`
	ServicesToRestart []string        `json:"services_to_restart,omitempty"`
	New               StateDigest     `json:"new"`
	Detail            string          `json:"detail,omitempty"`
}

// BackupEntry 是备份清单的一条（路径相对 <backup_dir>/<operation_id>/）。
type BackupEntry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	Purpose string `json:"purpose,omitempty"`
	Mode    string `json:"mode,omitempty"`
	Owner   string `json:"owner,omitempty"`
}

// RestoreDrill 记录隔离恢复演练结果（只在 scratch 环境执行，不触碰生产数据）。
type RestoreDrill struct {
	Performed bool   `json:"performed"`
	OK        bool   `json:"ok"`
	Detail    string `json:"detail,omitempty"`
}

// BackupResult 是 backup 阶段产物。
type BackupResult struct {
	Entries       []BackupEntry  `json:"entries,omitempty"`
	RestoreDrill  *RestoreDrill  `json:"restore_drill,omitempty"`
	Notes         []string       `json:"notes,omitempty"`
	RemoteArchive *RemoteArchive `json:"remote_archive,omitempty"`
}

// VerifyCheck 是单条验证项。
type VerifyCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Verification 是升级后/回滚后的验证结果。
type Verification struct {
	OK           bool          `json:"ok"`
	Version      string        `json:"version,omitempty"`
	DataIdentity string        `json:"data_identity,omitempty"`
	Mode         string        `json:"mode,omitempty"`
	Checks       []VerifyCheck `json:"checks,omitempty"`
	Detail       string        `json:"detail,omitempty"`
}

// RollbackInfo 记录一次回滚（自动或显式）的证据。
type RollbackInfo struct {
	Triggered    bool          `json:"triggered"`
	Explicit     bool          `json:"explicit,omitempty"`
	Reason       string        `json:"reason,omitempty"`
	Restored     bool          `json:"restored"`
	Verified     bool          `json:"verified"`
	DataRestored bool          `json:"data_restored"` // 恒为 false：回滚只恢复程序与配置
	StartedAt    string        `json:"started_at,omitempty"`
	FinishedAt   string        `json:"finished_at,omitempty"`
	Error        string        `json:"error,omitempty"`
	Checks       []VerifyCheck `json:"checks,omitempty"`
}

// StagedBinary 是构建/暂存产物。
type StagedBinary struct {
	Path       string `json:"path"`
	SHA256     string `json:"sha256"`
	Size       int64  `json:"size"`
	Version    string `json:"version"`
	ArchOK     bool   `json:"arch_ok"`
	Executable bool   `json:"executable"`
}

// BuildResult 是 build 阶段产物。
type BuildResult struct {
	Kernel       *StagedBinary `json:"kernel,omitempty"`
	MCP          *StagedBinary `json:"mcp,omitempty"`
	SourceCommit string        `json:"source_commit"`
	Toolchain    string        `json:"toolchain,omitempty"`
}

// CapDelta 记录能力差异。
type CapDelta struct {
	Old     []string `json:"old,omitempty"`
	New     []string `json:"new,omitempty"`
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
}

// Manifest 是每次 apply 的不可变审计元数据（版本化，严格解析）。
type Manifest struct {
	ManifestVersion int              `json:"manifest_version"`
	OperationID     string           `json:"operation_id"`
	Command         string           `json:"command"`
	CreatedAt       string           `json:"created_at"`
	UpdatedAt       string           `json:"updated_at,omitempty"`
	FinishedAt      string           `json:"finished_at,omitempty"`
	Root            string           `json:"root"`
	Source          string           `json:"source,omitempty"`
	Ref             string           `json:"ref,omitempty"`
	Enable          []string         `json:"enable,omitempty"`
	BackupDir       string           `json:"backup_dir,omitempty"`
	Phase           string           `json:"phase,omitempty"`
	Status          string           `json:"status"`
	ExitCode        int              `json:"exit_code"`
	Error           string           `json:"error,omitempty"`
	Target          *Target          `json:"target,omitempty"`
	Old             StateDigest      `json:"old"`
	New             StateDigest      `json:"new"`
	Capabilities    CapDelta         `json:"capabilities"`
	Changes         *ChangeSet       `json:"changes,omitempty"`
	Backups         *BackupResult    `json:"backups,omitempty"`
	Build           *BuildResult     `json:"build,omitempty"`
	Verification    *Verification    `json:"verification,omitempty"`
	Rollback        *RollbackInfo    `json:"rollback,omitempty"`
	HotSwitch       *HotSwitchResult `json:"hot_switch,omitempty"`
	Phases          []PhaseRecord    `json:"phases,omitempty"`
	RollbackOf      string           `json:"rollback_of,omitempty"`
}

// Plan 是 plan 阶段的只读预演结果。
type Plan struct {
	Target       *Target  `json:"target,omitempty"`
	SourceCommit string   `json:"source_commit,omitempty"`
	Actions      []string `json:"actions,omitempty"`
	BackupNeeds  []string `json:"backup_needs,omitempty"`
	Enable       []string `json:"enable,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
	NoChanges    bool     `json:"no_changes,omitempty"`
}

// Report 是 CLI 的标准输出（结构化报告；同时落盘到操作目录 report.json）。
type Report struct {
	Command      string           `json:"command"`
	OperationID  string           `json:"operation_id,omitempty"`
	OperationDir string           `json:"operation_dir,omitempty"`
	Status       string           `json:"status"`
	ExitCode     int              `json:"exit_code"`
	Message      string           `json:"message,omitempty"`
	Phase        string           `json:"phase,omitempty"`
	Target       *Target          `json:"target,omitempty"`
	Plan         *Plan            `json:"plan,omitempty"`
	Changes      *ChangeSet       `json:"changes,omitempty"`
	Backups      *BackupResult    `json:"backups,omitempty"`
	Build        *BuildResult     `json:"build,omitempty"`
	Verification *Verification    `json:"verification,omitempty"`
	Rollback     *RollbackInfo    `json:"rollback,omitempty"`
	HotSwitch    *HotSwitchResult `json:"hot_switch,omitempty"`
	Phases       []PhaseRecord    `json:"phases,omitempty"`
	Error        string           `json:"error,omitempty"`
	Warnings     []string         `json:"warnings,omitempty"`
	StartedAt    string           `json:"started_at,omitempty"`
	FinishedAt   string           `json:"finished_at,omitempty"`
}

// HotSwitchRequest 是可选的蓝绿热替换请求（仅内核二进制/应用配置，默认关闭）。
type HotSwitchRequest struct {
	OperationID     string
	ConfigPath      string
	Target          *Target
	Build           *BuildResult
	Changes         *ChangeSet
	ExpectedVersion string
}

// HotSwitchResult 是蓝绿热替换的结构化证据。
type HotSwitchResult struct {
	Used             bool          `json:"used"`
	ControlURL       string        `json:"control_url,omitempty"`
	FromSlot         string        `json:"from_slot,omitempty"`
	Slot             string        `json:"slot,omitempty"`
	ExpectedVersion  string        `json:"expected_version,omitempty"`
	CandidatePIDFile string        `json:"candidate_pid_file,omitempty"`
	Generation       uint64        `json:"generation,omitempty"`
	Phase            string        `json:"phase,omitempty"`
	DrainInflight    int64         `json:"drain_inflight,omitempty"`
	DurationMS       int64         `json:"duration_ms,omitempty"`
	RolledBack       bool          `json:"rolled_back,omitempty"`
	Warnings         []string      `json:"warnings,omitempty"`
	Verification     *Verification `json:"verification,omitempty"`
}

// HotSwitcher 是第二层蓝绿热替换的可选端口；未配置 --bluegreen-config 时 is never called.
type HotSwitcher interface {
	Preflight(ctx context.Context, req HotSwitchRequest) error
	Switch(ctx context.Context, req HotSwitchRequest) (*HotSwitchResult, error)
	Rollback(ctx context.Context, req HotSwitchRequest) (*HotSwitchResult, error)
}

// CapabilitiesDelta 计算 old→new 的能力差异。
func CapabilitiesDelta(oldAb, newAb []string) CapDelta {
	d := CapDelta{Old: sortedCopy(oldAb), New: sortedCopy(newAb)}
	oldSet := map[string]struct{}{}
	for _, a := range oldAb {
		oldSet[a] = struct{}{}
	}
	newSet := map[string]struct{}{}
	for _, a := range newAb {
		newSet[a] = struct{}{}
	}
	for a := range newSet {
		if _, ok := oldSet[a]; !ok {
			d.Added = append(d.Added, a)
		}
	}
	for a := range oldSet {
		if _, ok := newSet[a]; !ok {
			d.Removed = append(d.Removed, a)
		}
	}
	sort.Strings(d.Added)
	sort.Strings(d.Removed)
	return d
}

func sortedCopy(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func validStatusString(s string) bool { return validStatus(Status(s)) }
