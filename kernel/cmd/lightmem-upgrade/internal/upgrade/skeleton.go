package upgrade

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// 本文件是 T-1261 的默认端口骨架：只提供最小的只读识别与 plan 文案，
// 真实副作用（备份/构建/安装/启停/验证）在 T-1262..T-1265 接线，
// 在接线前统一返回 ErrNotImplemented（fail-closed，绝不假装成功）。

type skeletonDetector struct{}

func (skeletonDetector) Detect(ctx context.Context, req DetectRequest) (*Target, error) {
	if !isDir(req.Root) {
		return nil, fmt.Errorf("root %q does not exist", req.Root)
	}
	prefix := filepath.Join(req.Root, "usr", "local", "lightmem")
	t := &Target{
		Root:          req.Root,
		InstallPrefix: prefix,
		ServiceName:   "lightmem",
		BinaryPath:    filepath.Join(prefix, "lightmem-kernel"),
		ProfilePath:   filepath.Join(prefix, "profiles", "lims-family.profile.yaml"),
		Listen:        ":18443",
		Backend:       "unknown",
	}
	t.Digest = StateDigest{
		BinaryPath:  t.BinaryPath,
		ProfilePath: t.ProfilePath,
		Listen:      t.Listen,
		Backend:     t.Backend,
	}
	if st, err := os.Stat(t.BinaryPath); err == nil && !st.IsDir() {
		if sha, size, serr := SHA256File(t.BinaryPath); serr == nil {
			t.Digest.BinarySHA256 = sha
			t.Digest.BinarySize = size
			t.Digest.BinaryMode = fileModeString(st.Mode())
		}
	}
	return t, nil
}

type skeletonPlanner struct{}

func (skeletonPlanner) MakePlan(ctx context.Context, t *Target, opts Options) (*Plan, error) {
	return &Plan{
		Target:       t,
		SourceCommit: opts.Ref,
		Enable:       append([]string(nil), opts.Enable...),
		Actions: []string{
			"preflight: verify deployment layout, permissions and Go toolchain",
			"backup: snapshot old kernel binary, profile, rc.d scripts, rc.conf managed keys and tokens (with checksums)",
			"backup: dump database (pg_dump or sqlite VACUUM INTO) and run an isolated restore drill",
			"build: isolated git archive checkout and go build with injected BuildVersion",
			"changes: compare staged sha256 against installed files; skip install/restart on no-op",
			"install: same-filesystem atomic replace of changed files only",
			"restart: stop/start affected rc.d services (only changed ones)",
			"verify: /livez /readyz /healthz(version) + auth deny/allow + read-only data sentinel",
			"failure: automatic rollback of program and config only (data is never restored)",
		},
		BackupNeeds: []string{
			"kernel binary", "profile", "rc.d scripts", "rc.conf managed keys", "tokens file",
			"database dump", "isolated restore drill",
		},
	}, nil
}

// stubBackend 在 T-1261 里替代所有真实副作用端口。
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

// DefaultPorts 返回 T-1261 的默认端口骨架。
func DefaultPorts() Ports {
	stub := stubBackend{}
	return Ports{
		Detect:  skeletonDetector{},
		Plan:    skeletonPlanner{},
		Backup:  stub,
		Build:   stub,
		Changes: stub,
		Install: stub,
		Service: stub,
		Verify:  stub,
		Admin:   osAdminChecker{},
	}
}