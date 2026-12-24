package upgrade

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testSourceCommit = "1111111111111111111111111111111111111111"
	testNewSHA       = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testOldSHA       = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testPGPassword   = "Pg-Secret-Pa55w0rd!"
	testPGSuperPass  = "Super-Secret-Pa55w0rd!"
)

// fakePorts 是所有侧效应端口的假实现：记录调用顺序并允许注入任意失败。
type fakePorts struct {
	mu    sync.Mutex
	calls []string

	targetFn func(root string) *Target

	detectErr       error
	preflight       *PreflightResult
	planErr         error
	backupErr       error
	buildErr        error
	buildRes        *BuildResult
	changesErr      error
	noChanges       bool
	installErr      error
	checkRestoreErr error
	restoreErr      error
	stopErr         error
	startErr        error
	verifyQueue     []*Verification
	verifyErr       error

	// extraServices（测试注入）：覆盖变更集里的 ServicesToRestart，用于验证多服务重启顺序。
	extraServices []string
}

func defaultTarget(root string) *Target {
	prefix := filepath.Join(root, "usr/local/lightmem")
	t := &Target{
		Root:          root,
		InstallPrefix: prefix,
		ServiceName:   "lightmem",
		ServiceUser:   "lightmem",
		BinaryPath:    filepath.Join(prefix, "lightmem-kernel"),
		ProfilePath:   filepath.Join(prefix, "profiles", "lims-family.profile.yaml"),
		Listen:        ":18443",
		Embedder:      "auto",
		Backend:       "pgvector",
		PG: &PGTarget{
			Host:             "10.0.10.10",
			Port:             5432,
			User:             "lightmem_app",
			Database:         "lims_dsh",
			SecretsFile:      filepath.Join(root, "var/db/lightmem/pg_app.env"),
			SuperSecretsFile: filepath.Join(root, "var/db/lightmem/pg_super.env"),
			Password:         testPGPassword,
			SuperPassword:    testPGSuperPass,
		},
		TokensFile:   filepath.Join(prefix, "agent-tokens.json"),
		RcConfPath:   filepath.Join(root, "etc/rc.conf"),
		RcScriptPath: filepath.Join(root, "usr/local/etc/rc.d/lightmem"),
		Digest: StateDigest{
			Version:      "old-version",
			BinaryPath:   filepath.Join(prefix, "lightmem-kernel"),
			BinarySHA256: testOldSHA,
			BinarySize:   1234,
			BinaryMode:   "0755",
			ProfilePath:  filepath.Join(prefix, "profiles", "lims-family.profile.yaml"),
			Listen:       ":18443",
			Backend:      "pgvector",
			DataIdentity: "pg:10.0.10.10:5432/lims_dsh:oid=1001",
		},
	}
	return t
}

func defaultBuildResult() *BuildResult {
	return &BuildResult{
		SourceCommit: testSourceCommit,
		Toolchain:    "go1.25.14 freebsd/amd64",
		Kernel: &StagedBinary{
			Path:       "build/lightmem-kernel",
			SHA256:     testNewSHA,
			Size:       2345,
			Version:    testSourceCommit,
			ArchOK:     true,
			Executable: true,
		},
	}
}

func (f *fakePorts) rec(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
}

func (f *fakePorts) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakePorts) count(prefix string) int {
	n := 0
	for _, c := range f.Calls() {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakePorts) Detect(ctx context.Context, req DetectRequest) (*Target, error) {
	f.rec("detect")
	if f.detectErr != nil {
		return nil, f.detectErr
	}
	fn := f.targetFn
	if fn == nil {
		fn = defaultTarget
	}
	t := fn(req.Root)
	t.Root = req.Root
	return t, nil
}

func (f *fakePorts) Preflight(ctx context.Context, t *Target, opts Options) (*PreflightResult, error) {
	f.rec("preflight")
	if f.preflight != nil {
		return f.preflight, nil
	}
	return &PreflightResult{OK: true, Checks: []VerifyCheck{{Name: "root_writable", OK: true}}}, nil
}

func (f *fakePorts) MakePlan(ctx context.Context, t *Target, opts Options) (*Plan, error) {
	f.rec("plan")
	if f.planErr != nil {
		return nil, f.planErr
	}
	return &Plan{
		Target:       t,
		SourceCommit: opts.Ref,
		Enable:       append([]string(nil), opts.Enable...),
		Actions:      []string{"backup", "build", "install", "restart", "verify"},
		BackupNeeds:  []string{"kernel binary", "pg_dump"},
	}, nil
}

func (f *fakePorts) Backup(ctx context.Context, op *Operation, t *Target) (*BackupResult, error) {
	f.rec("backup")
	if f.backupErr != nil {
		return nil, f.backupErr
	}
	return &BackupResult{
		Entries: []BackupEntry{
			{Name: "kernel_binary", Path: "backup/lightmem-kernel.old", SHA256: testOldSHA, Size: 1234, Purpose: "old kernel binary"},
		},
		RestoreDrill: &RestoreDrill{Performed: true, OK: true, Detail: "scratch restore ok"},
	}, nil
}

func (f *fakePorts) VerifyBackup(ctx context.Context, op *Operation, m *Manifest) error {
	f.rec("verify_backup")
	return nil
}

func (f *fakePorts) Build(ctx context.Context, req BuildRequest) (*BuildResult, error) {
	f.rec("build")
	if f.buildErr != nil {
		return nil, f.buildErr
	}
	if f.buildRes != nil {
		return f.buildRes, nil
	}
	return defaultBuildResult(), nil
}

func (f *fakePorts) PlanChanges(ctx context.Context, t *Target, b *BuildResult, opts Options) (*ChangeSet, error) {
	f.rec("changes")
	if f.changesErr != nil {
		return nil, f.changesErr
	}
	if f.noChanges {
		return &ChangeSet{NoChanges: true, New: t.Digest}, nil
	}
	cs := &ChangeSet{
		Changes: []InstallChange{{
			Path:      t.BinaryPath,
			Kind:      "binary",
			OldSHA256: t.Digest.BinarySHA256,
			NewSHA256: b.Kernel.SHA256,
		}},
		ServicesToRestart: []string{t.ServiceName},
		New: StateDigest{
			Version:       b.Kernel.Version,
			BinaryPath:    t.BinaryPath,
			BinarySHA256:  b.Kernel.SHA256,
			BinarySize:    b.Kernel.Size,
			BinaryMode:    "0755",
			ProfilePath:   t.Digest.ProfilePath,
			ProfileSHA256: t.Digest.ProfileSHA256,
			Listen:        t.Listen,
			Backend:       t.Backend,
			DataIdentity:  t.Digest.DataIdentity,
		},
	}
	if len(f.extraServices) > 0 {
		cs.ServicesToRestart = append([]string(nil), f.extraServices...)
	}
	return cs, nil
}

func (f *fakePorts) Install(ctx context.Context, op *Operation, t *Target, b *BuildResult, cs *ChangeSet) error {
	f.rec("install")
	if f.installErr != nil {
		return f.installErr
	}
	return nil
}

func (f *fakePorts) CheckRestore(ctx context.Context, op *Operation, t *Target, m *Manifest) error {
	f.rec("check_restore")
	if f.checkRestoreErr != nil {
		return f.checkRestoreErr
	}
	return nil
}

func (f *fakePorts) Restore(ctx context.Context, op *Operation, t *Target) error {
	f.rec("restore")
	if f.restoreErr != nil {
		return f.restoreErr
	}
	return nil
}

func (f *fakePorts) Stop(ctx context.Context, t *Target, service string) error {
	f.rec("stop:" + service)
	if f.stopErr != nil {
		return f.stopErr
	}
	return nil
}

func (f *fakePorts) Start(ctx context.Context, t *Target, service string) error {
	f.rec("start:" + service)
	if f.startErr != nil {
		return f.startErr
	}
	return nil
}

func (f *fakePorts) Running(ctx context.Context, t *Target, service string) (bool, int, error) {
	f.rec("running:" + service)
	return true, 4242, nil
}

func (f *fakePorts) Verify(ctx context.Context, req VerifyRequest) (*Verification, error) {
	f.rec("verify:" + req.Mode)
	f.mu.Lock()
	var queued *Verification
	if len(f.verifyQueue) > 0 {
		queued = f.verifyQueue[0]
		f.verifyQueue = f.verifyQueue[1:]
	}
	f.mu.Unlock()
	if f.verifyErr != nil {
		return &Verification{OK: false, Mode: req.Mode}, f.verifyErr
	}
	if queued != nil {
		if queued.Mode == "" {
			queued.Mode = req.Mode
		}
		return queued, nil
	}
	return &Verification{
		OK:           true,
		Mode:         req.Mode,
		Version:      req.ExpectVersion,
		DataIdentity: req.ExpectDataIdentity,
		Checks:       []VerifyCheck{{Name: "healthz", OK: true}},
	}, nil
}

func (f *fakePorts) ports() Ports {
	return Ports{
		Detect:    f,
		Preflight: f,
		Plan:      f,
		Backup:    f,
		Build:     f,
		Changes:   f,
		Install:   f,
		Service:   f,
		Verify:    f,
	}
}

// testRig 打包一个引擎 + 假端口 + 临时 root/source。
type testRig struct {
	t      *testing.T
	fake   *fakePorts
	engine *Engine
	root   string
	source string
}

var fixedTime = time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC)

func newTestRig(t *testing.T) *testRig {
	t.Helper()
	root := t.TempDir()
	source := t.TempDir()
	fake := &fakePorts{}
	eng := NewEngine(fake.ports())
	now := fixedTime
	eng.Now = func() time.Time {
		now = now.Add(time.Second)
		return now
	}
	eng.NewID = func(time.Time) string { return "op-20261224t010203z-abcdef" }
	return &testRig{t: t, fake: fake, engine: eng, root: root, source: source}
}

func (r *testRig) applyOpts() Options {
	return Options{Command: CommandApply, Root: r.root, Source: r.source}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

var errBoom = errors.New("boom: injected failure")

func fmtErr(format string, args ...any) error { return fmt.Errorf(format, args...) }
