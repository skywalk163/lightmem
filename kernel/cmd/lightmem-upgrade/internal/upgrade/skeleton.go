package upgrade

import (
	"context"
	"errors"
	"fmt"
	"os"
)

// 本文件是默认端口装配：
//   - T-1262 起 Detect（真实部署识别）、Preflight（改动前检查）、Plan（真实预演）、
//     Backup（程序/配置快照 + PG/SQLite 备份 + 隔离恢复演练）已接真实实现；
//   - Build / Changes / Install / Service / Verify 仍由 stubBackend 占位（T-1263..T-1265 接线），
//     在接线前统一返回 ErrNotImplemented（fail-closed，绝不假装成功）。

// stubBackend 在真实副作用端口接线前替代 Build/Changes/Install/Service/Verify。
type stubBackend struct{}

func (stubBackend) Backup(ctx context.Context, op *Operation, t *Target) (*BackupResult, error) {
	return nil, fmt.Errorf("backup: %w", ErrNotImplemented)
}
func (stubBackend) VerifyBackup(ctx context.Context, op *Operation, m *Manifest) error {
	return fmt.Errorf("verify backup: %w", ErrNotImplemented)
}
func (stubBackend) Build(ctx context.Context, req BuildRequest) (*BuildResult, error) {
	return nil, fmt.Errorf("build: %w", ErrNotImplemented)
}
func (stubBackend) PlanChanges(ctx context.Context, t *Target, b *BuildResult, opts Options) (*ChangeSet, error) {
	return nil, fmt.Errorf("plan changes: %w", ErrNotImplemented)
}
func (stubBackend) Install(ctx context.Context, op *Operation, t *Target, b *BuildResult, cs *ChangeSet) error {
	return fmt.Errorf("install: %w", ErrNotImplemented)
}
func (stubBackend) CheckRestore(ctx context.Context, op *Operation, t *Target, m *Manifest) error {
	return fmt.Errorf("check restore: %w", ErrNotImplemented)
}
func (stubBackend) Restore(ctx context.Context, op *Operation, t *Target) error {
	return fmt.Errorf("restore: %w", ErrNotImplemented)
}
func (stubBackend) Stop(ctx context.Context, t *Target, service string) error {
	return fmt.Errorf("stop %s: %w", service, ErrNotImplemented)
}
func (stubBackend) Start(ctx context.Context, t *Target, service string) error {
	return fmt.Errorf("start %s: %w", service, ErrNotImplemented)
}
func (stubBackend) Running(ctx context.Context, t *Target, service string) (bool, int, error) {
	return false, 0, fmt.Errorf("running %s: %w", service, ErrNotImplemented)
}
func (stubBackend) Verify(ctx context.Context, req VerifyRequest) (*Verification, error) {
	return nil, fmt.Errorf("verify: %w", ErrNotImplemented)
}

// osAdminChecker 要求 apply/rollback 以 root 运行（真实系统权限）。
type osAdminChecker struct{}

func (osAdminChecker) RequireAdmin() error {
	if os.Geteuid() != 0 {
		return errors.New("apply/rollback must be run as root (administrator)")
	}
	return nil
}

// DefaultPorts 返回默认端口装配：识别/预检/预演/备份/构建/变更集/安装回退为真实实现，服务与验证仍为 fail-closed 占位。
func DefaultPorts() Ports {
	stub := stubBackend{}
	return Ports{
		Detect:    NewRealDetector(),
		Preflight: NewRealPreflight(),
		Plan:      realPlanner{},
		Backup:    NewRealBackuper(),
		Build:     NewRealBuilder(),
		Changes:   realChangePlanner{},
		Install:   NewRealInstaller(),
		Service:   stub,
		Verify:    stub,
		Admin:     osAdminChecker{},
	}
}
