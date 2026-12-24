package upgrade

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Engine 编排 plan / apply / rollback；所有真实副作用都经由 Ports 注入。
type Engine struct {
	Ports
	Now      func() time.Time
	NewID    func(time.Time) string
	LogSink  io.Writer
	Redactor *Redactor
}

// NewEngine 用给定端口构造 Engine。
func NewEngine(p Ports) *Engine {
	e := &Engine{Ports: p, Redactor: NewRedactor()}
	e.Now = time.Now
	e.NewID = randomOperationID
	return e
}

func randomOperationID(now time.Time) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return NewOperationID(now, hex.EncodeToString(b))
}

func (e *Engine) ts() string { return e.Now().UTC().Format(time.RFC3339) }

func (e *Engine) init() {
	if e.Now == nil {
		e.Now = time.Now
	}
	if e.NewID == nil {
		e.NewID = randomOperationID
	}
	if e.Redactor == nil {
		e.Redactor = NewRedactor()
	}
}

// Run 执行一次命令并返回结构化报告；报告里的 exit_code 与进程退出码一致。
func (e *Engine) Run(ctx context.Context, opts Options) *Report {
	e.init()
	if ctx == nil {
		ctx = context.Background()
	}
	rep := &Report{Command: opts.Command, StartedAt: e.ts()}
	enable, err := ValidateEnable(opts.Enable)
	if err != nil {
		return e.reject(rep, err)
	}
	opts.Enable = enable
	if opts.Root == "" {
		opts.Root = "/"
	}
	if opts.BackupDir == "" {
		opts.BackupDir = DefaultBackupDir(opts.Root)
	}
	switch opts.Command {
	case CommandPlan:
		return e.runPlan(ctx, opts, rep)
	case CommandApply:
		return e.runApply(ctx, opts, rep)
	case CommandRollback:
		return e.runRollback(ctx, opts, rep)
	default:
		return e.reject(rep, fmt.Errorf("unknown command %q", opts.Command))
	}
}

func (e *Engine) reject(rep *Report, err error) *Report {
	rep.Status = string(StatusRejected)
	rep.ExitCode = ExitRejected
	rep.Error = e.Redactor.Redact(err.Error())
	rep.Message = rep.Error
	rep.FinishedAt = e.ts()
	return rep
}

func (e *Engine) rememberSecrets(t *Target) {
	if t == nil {
		return
	}
	if t.PG != nil {
		if t.PG.Password != "" {
			e.Redactor.AddSecret(t.PG.Password)
		}
		if t.PG.SuperPassword != "" {
			e.Redactor.AddSecret(t.PG.SuperPassword)
		}
	}
	for _, tok := range t.TokenValues {
		e.Redactor.AddSecret(tok)
	}
}

// redactRecords 返回脱敏后的阶段记录副本（阶段 Error/Detail 也可能带出口令/令牌）。
func (e *Engine) redactRecords(recs []PhaseRecord) []PhaseRecord {
	out := make([]PhaseRecord, len(recs))
	for i, r := range recs {
		r.Error = e.Redactor.Redact(r.Error)
		r.Detail = e.Redactor.Redact(r.Detail)
		out[i] = r
	}
	return out
}

// ---------- plan（只读：不建目录、不拿锁、不写文件） ----------

func (e *Engine) runPlan(ctx context.Context, opts Options, rep *Report) *Report {
	if strings.TrimSpace(opts.Source) == "" {
		return e.reject(rep, errors.New("--source is required"))
	}
	if !isDir(opts.Source) {
		return e.reject(rep, fmt.Errorf("source %q is not a directory", opts.Source))
	}
	if !isDir(opts.Root) {
		return e.reject(rep, fmt.Errorf("root %q does not exist", opts.Root))
	}
	if e.Detect == nil {
		return e.reject(rep, fmt.Errorf("detect deployment: %w", ErrNotImplemented))
	}
	t, err := e.Detect.Detect(ctx, DetectRequest{Root: opts.Root, ProfileOverride: opts.Profile, Enable: opts.Enable})
	if err != nil {
		return e.reject(rep, fmt.Errorf("detect deployment: %w", err))
	}
	e.rememberSecrets(t)
	if e.Plan == nil {
		return e.reject(rep, fmt.Errorf("plan: %w", ErrNotImplemented))
	}
	p, err := e.Plan.MakePlan(ctx, t, opts)
	if err != nil {
		return e.reject(rep, fmt.Errorf("plan: %w", err))
	}
	rep.Target = t
	rep.Plan = p
	rep.Status = string(StatusPlanOK)
	rep.ExitCode = ExitOK
	rep.Message = "plan ok (read-only; no files changed)"
	rep.FinishedAt = e.ts()
	return rep
}

// ---------- apply ----------

func (e *Engine) runApply(ctx context.Context, opts Options, rep *Report) *Report {
	if strings.TrimSpace(opts.Source) == "" {
		return e.reject(rep, errors.New("--source is required"))
	}
	if !isDir(opts.Source) {
		return e.reject(rep, fmt.Errorf("source %q is not a directory", opts.Source))
	}
	if !isDir(opts.Root) {
		return e.reject(rep, fmt.Errorf("root %q does not exist", opts.Root))
	}
	if opts.DryRun {
		return e.runPlan(ctx, opts, rep)
	}
	if e.Detect == nil || e.Plan == nil || e.Backup == nil || e.Build == nil || e.Changes == nil || e.Install == nil || e.Service == nil || e.Verify == nil {
		return e.reject(rep, fmt.Errorf("apply ports incomplete: %w", ErrNotImplemented))
	}
	if e.Admin != nil {
		if err := e.Admin.RequireAdmin(); err != nil {
			return e.reject(rep, err)
		}
	}

	lk, err := AcquireLock(StateRoot(opts.Root), LockInfo{PID: os.Getpid(), StartedAt: e.ts()})
	if err != nil {
		return e.reject(rep, err)
	}
	defer func() { _ = lk.Release() }()

	t, err := e.Detect.Detect(ctx, DetectRequest{Root: opts.Root, ProfileOverride: opts.Profile, Enable: opts.Enable})
	if err != nil {
		return e.reject(rep, fmt.Errorf("detect deployment: %w", err))
	}
	e.rememberSecrets(t)

	now := e.Now()
	id := e.NewID(now)
	if !ValidOperationID(id) {
		id = randomOperationID(now)
	}
	dir := OperationDir(opts.Root, id)
	if err := EnsurePrivateDir(dir); err != nil {
		return e.reject(rep, fmt.Errorf("create operation dir: %w", err))
	}
	if err := EnsurePrivateDir(filepath.Join(opts.BackupDir, id)); err != nil {
		return e.reject(rep, fmt.Errorf("create backup dir: %w", err))
	}
	m := newManifest(opts, id, now, opts.BackupDir)
	m.Target = t
	m.Old = t.Digest
	m.Capabilities = CapabilitiesDelta(t.Abilities, desiredAbilities(t.Abilities, opts.Enable))
	op := &Operation{ID: id, Root: opts.Root, Dir: dir, BackupDir: opts.BackupDir, Manifest: m, Redactor: e.Redactor}
	op.closeLog = e.attachLog(op)
	defer op.closeLog()

	rep.OperationID = id
	rep.OperationDir = dir
	rep.Target = t
	op.Logf("operation %s started: root=%s source=%s ref=%s enable=%v", id, opts.Root, opts.Source, opts.Ref, opts.Enable)
	if err := op.Save(); err != nil {
		return e.reject(rep, fmt.Errorf("save manifest: %w", err))
	}

	tracker := NewTracker(ApplyPhaseOrder, e.Now)
	save := func() {
		m.Phases = e.redactRecords(tracker.Records())
		if recs := e.redactRecords(tracker.Records()); len(recs) > 0 {
			m.Phase = string(recs[len(recs)-1].Phase)
		}
		m.UpdatedAt = e.ts()
		if serr := op.Save(); serr != nil {
			op.Logf("save manifest: %v", serr)
		}
	}

	// 1) preflight
	err = tracker.Do(PhasePreflight, "verify deployment prerequisites", func() error {
		if e.Preflight == nil {
			return nil
		}
		pf, perr := e.Preflight.Preflight(ctx, t, opts)
		if perr != nil {
			return perr
		}
		if pf == nil || !pf.OK {
			return errors.New(firstFailedCheck(pf))
		}
		return nil
	})
	save()
	if err != nil {
		e.finish(op, rep, tracker, StatusRejected, ExitRejected, fmt.Errorf("preflight: %w", err))
		return rep
	}

	// 2) plan（只读预演）
	err = tracker.Do(PhasePlan, "build read-only execution plan", func() error {
		p, perr := e.Plan.MakePlan(ctx, t, opts)
		if perr != nil {
			return perr
		}
		rep.Plan = p
		return nil
	})
	save()
	if err != nil {
		e.finish(op, rep, tracker, StatusRejected, ExitRejected, fmt.Errorf("plan: %w", err))
		return rep
	}

	// 3) backup（旧程序/配置快照 + 数据备份 + 隔离恢复演练）
	err = tracker.Do(PhaseBackup, "snapshot program/config and back up data", func() error {
		br, berr := e.Backup.Backup(ctx, op, t)
		if berr != nil {
			return berr
		}
		if br == nil {
			return errors.New("backup returned no result")
		}
		m.Backups = br
		rep.Backups = br
		// 备份后立即重新校验校验和/大小/恢复演练记录，不通过就停在构建之前。
		if verr := e.Backup.VerifyBackup(ctx, op, m); verr != nil {
			return verr
		}
		return nil
	})
	save()
	if err != nil {
		e.finish(op, rep, tracker, StatusFailed, ExitApplyFailed, fmt.Errorf("backup: %w", err))
		return rep
	}

	// 4) build（隔离构建 + 暂存，不触碰用户工作树）
	var build *BuildResult
	err = tracker.Do(PhaseBuild, "build new binaries into staging", func() error {
		b, berr := e.Build.Build(ctx, BuildRequest{
			Op:       op,
			Target:   t,
			Source:   opts.Source,
			Ref:      opts.Ref,
			BuildMCP: t.MCP != nil && t.MCP.Installed,
		})
		if berr != nil {
			return berr
		}
		if b == nil || b.Kernel == nil {
			return errors.New("build returned no kernel binary")
		}
		build = b
		m.Build = b
		rep.Build = b
		return nil
	})
	save()
	if err != nil {
		e.finish(op, rep, tracker, StatusFailed, ExitApplyFailed, fmt.Errorf("build: %w", err))
		return rep
	}

	// 5) change set（决定 no-op 或原子安装）
	cs, cerr := e.Changes.PlanChanges(ctx, t, build, opts)
	if cerr != nil {
		_ = tracker.Do(PhaseInstall, "compute change set", func() error { return cerr })
		save()
		e.finish(op, rep, tracker, StatusFailed, ExitApplyFailed, fmt.Errorf("plan changes: %w", cerr))
		return rep
	}
	if cs == nil {
		cerr = errors.New("change planner returned nil")
		_ = tracker.Do(PhaseInstall, "compute change set", func() error { return cerr })
		save()
		e.finish(op, rep, tracker, StatusFailed, ExitApplyFailed, fmt.Errorf("plan changes: %w", cerr))
		return rep
	}
	m.Changes = cs
	m.New = cs.New
	rep.Changes = cs
	if len(cs.New.Abilities) == 0 {
		cs.New.Abilities = desiredAbilities(t.Abilities, opts.Enable)
		m.New.Abilities = cs.New.Abilities
	}
	m.Capabilities = CapabilitiesDelta(t.Abilities, cs.New.Abilities)
	m.Capabilities.Old = sortedCopy(m.Old.Abilities)
	if m.Capabilities.Old == nil {
		m.Capabilities.Old = sortedCopy(t.Abilities)
	}

	if cs.NoChanges {
		_ = tracker.Skip(PhaseInstall, "no changes to install")
		_ = tracker.Skip(PhaseRestart, "no changes to restart")
		_ = tracker.Skip(PhaseVerify, "no changes to verify")
		save()
		op.Logf("no changes detected; skipping install/restart/verify")
		e.finish(op, rep, tracker, StatusNoop, ExitOK, nil)
		rep.Message = "no changes; nothing installed or restarted"
		return rep
	}

	services := servicesToRestart(cs, t)

	hotEnabled := strings.TrimSpace(opts.BlueGreenConfig) != ""
	var hotReq HotSwitchRequest
	if hotEnabled {
		if e.HotSwitch == nil {
			e.finish(op, rep, tracker, StatusFailed, ExitApplyFailed, errors.New("blue/green hot switch requested but HotSwitch port is not configured"))
			return rep
		}
		hotReq = HotSwitchRequest{
			OperationID: op.ID,
			ConfigPath:  opts.BlueGreenConfig,
			Target:      t,
			Build:       build,
			Changes:     cs,
		}
		if herr := validateHotEligibility(t, cs, m.Capabilities); herr != nil {
			_ = tracker.Do(PhaseInstall, "check blue/green hot path eligibility", func() error { return herr })
			save()
			e.finish(op, rep, tracker, StatusFailed, ExitApplyFailed, fmt.Errorf("blue/green hot path: %w", herr))
			return rep
		}
		if herr := e.HotSwitch.Preflight(ctx, hotReq); herr != nil {
			_ = tracker.Do(PhaseInstall, "blue/green hot path preflight", func() error { return herr })
			save()
			e.finish(op, rep, tracker, StatusFailed, ExitApplyFailed, fmt.Errorf("blue/green preflight: %w", herr))
			return rep
		}
	}

	// 6) install（同文件系统原子替换）
	err = tracker.Do(PhaseInstall, "atomically install changed files", func() error {
		return e.Install.Install(ctx, op, t, build, cs)
	})
	save()
	if err != nil {
		if hotEnabled {
			e.rollbackAfterHotFailure(ctx, op, rep, tracker, hotReq, t, fmt.Errorf("install: %w", err))
			return rep
		}
		e.rollbackAfterFailure(ctx, op, rep, tracker, t, services, fmt.Errorf("install: %w", err))
		return rep
	}

	if hotEnabled {
		var hotRes *HotSwitchResult
		err = tracker.Do(PhaseRestart, "blue/green hot switch (validate candidate, hand off writer, switch traffic, drain old)", func() error {
			res, herr := e.HotSwitch.Switch(ctx, hotReq)
			if herr != nil {
				return herr
			}
			if res == nil || !res.Used {
				return errors.New("hot switch returned no result")
			}
			if res.Verification == nil || !res.Verification.OK {
				return errors.New("hot switch verification failed")
			}
			hotRes = res
			m.HotSwitch = res
			rep.HotSwitch = res
			m.Verification = res.Verification
			rep.Verification = res.Verification
			return nil
		})
		save()
		if err != nil {
			e.rollbackAfterHotFailure(ctx, op, rep, tracker, hotReq, t, fmt.Errorf("hot switch: %w", err))
			return rep
		}
		err = tracker.Do(PhaseVerify, "verify blue/green candidate version, auth, sentinel and drain evidence", func() error {
			if hotRes == nil || hotRes.Verification == nil || !hotRes.Verification.OK {
				return errors.New("hot switch verification missing")
			}
			return nil
		})
		save()
		if err != nil {
			e.rollbackAfterHotFailure(ctx, op, rep, tracker, hotReq, t, fmt.Errorf("verify: %w", err))
			return rep
		}
		e.finish(op, rep, tracker, StatusSucceeded, ExitOK, nil)
		rep.Message = "upgrade applied via blue/green hot switch (kernel binary/application config only; gateway/MCP binary upgrades excluded)"
		return rep
	}

	// 7) restart（按 rc.d 语义启停受影响服务：先逆序停（MCP 先于 kernel），等退出后再正序启（kernel 先于 MCP））
	err = tracker.Do(PhaseRestart, "restart affected services", func() error {
		for i := len(services) - 1; i >= 0; i-- {
			svc := services[i]
			if serr := e.Service.Stop(ctx, t, svc); serr != nil {
				return fmt.Errorf("stop %s: %w", svc, serr)
			}
		}
		for _, svc := range services {
			if serr := e.Service.Start(ctx, t, svc); serr != nil {
				return fmt.Errorf("start %s: %w", svc, serr)
			}
		}
		return nil
	})
	save()
	if err != nil {
		e.rollbackAfterFailure(ctx, op, rep, tracker, t, services, fmt.Errorf("restart: %w", err))
		return rep
	}

	// 8) verify（healthz/livez/readyz + 鉴权 + 版本 + 数据哨兵）
	err = tracker.Do(PhaseVerify, "verify health, version, auth and data sentinel", func() error {
		v, verr := e.Verify.Verify(ctx, VerifyRequest{
			Target:             t,
			ExpectVersion:      cs.New.Version,
			ExpectBinarySHA256: cs.New.BinarySHA256,
			ExpectDataIdentity: cs.New.DataIdentity,
			OperationID:        op.ID,
			Mode:               "new",
			Services:           services,
			ExpectAbilities:    cs.New.Abilities,
		})
		m.Verification = v
		rep.Verification = v
		if verr != nil {
			return verr
		}
		if v == nil || !v.OK {
			return errors.New(verifyFailureDetail(v))
		}
		return nil
	})
	save()
	if err != nil {
		e.rollbackAfterFailure(ctx, op, rep, tracker, t, services, fmt.Errorf("verify: %w", err))
		return rep
	}

	e.finish(op, rep, tracker, StatusSucceeded, ExitOK, nil)
	rep.Message = "upgrade applied and verified"
	return rep
}

// validateHotEligibility 限定蓝绿热替换只覆盖内核二进制与应用配置：不处理 MCP 二进制、
// rc.d 服务脚本或新能力启用（这些仍走第一层维护窗口路径）。
func validateHotEligibility(t *Target, cs *ChangeSet, caps CapDelta) error {
	if len(caps.Added) > 0 {
		return fmt.Errorf("new abilities %v are not covered by the blue/green routine path; use the default direct path", caps.Added)
	}
	kernelPath := ""
	if t != nil && t.BinaryPath != "" {
		kernelPath = filepath.Clean(t.BinaryPath)
	}
	for _, ch := range cs.Changes {
		switch ch.Kind {
		case "binary":
			if kernelPath == "" || filepath.Clean(ch.Path) != kernelPath {
				return fmt.Errorf("binary change %q is not the kernel binary %q; MCP/other binary upgrades are not covered by blue/green", ch.Path, kernelPath)
			}
		case "rc.d":
			return fmt.Errorf("rc.d script change %q is not covered by blue/green (gateway/MCP/service script upgrades are not zero-downtime)", ch.Path)
		case "config", "rc.conf":
			// application configuration is allowed
		default:
			return fmt.Errorf("change kind %q (%s) is not covered by blue/green", ch.Kind, ch.Path)
		}
	}
	return nil
}

// rollbackAfterHotFailure 回滚蓝绿热替换失败：先让网关/槽位回到旧槽（如已切流），
// 再仅恢复程序与配置；不停止/重启第一层服务（旧进程按旧 inode 继续运行），数据永不回滚。
func (e *Engine) rollbackAfterHotFailure(ctx context.Context, op *Operation, rep *Report, tracker *Tracker, req HotSwitchRequest, t *Target, cause error) {
	m := op.Manifest
	rb := &RollbackInfo{
		Triggered:    true,
		Reason:       e.Redactor.Redact(cause.Error()),
		DataRestored: false,
		StartedAt:    e.ts(),
	}
	op.Logf("hot path failure: %s -> rolling back blue/green traffic and program/config (data untouched)", rb.Reason)
	var problems []string
	var ver *Verification
	hotOK := true
	if e.HotSwitch != nil {
		res, herr := e.HotSwitch.Rollback(ctx, req)
		if herr != nil {
			hotOK = false
			problems = append(problems, fmt.Sprintf("hot rollback: %v", herr))
		}
		if res != nil {
			if res.Verification != nil {
				ver = res.Verification
			}
			if len(res.Warnings) > 0 {
				problems = append(problems, res.Warnings...)
			}
		}
	}
	restoreOK := false
	if err := e.Install.CheckRestore(ctx, op, t, m); err != nil {
		problems = append(problems, fmt.Sprintf("check restore: %v", err))
	} else if err := e.Install.Restore(ctx, op, t); err != nil {
		problems = append(problems, fmt.Sprintf("restore: %v", err))
	} else {
		restoreOK = true
	}
	rb.Restored = restoreOK && hotOK
	rb.Verified = ver != nil && ver.OK
	if ver != nil {
		rb.Checks = ver.Checks
	}
	rb.FinishedAt = e.ts()
	if len(problems) > 0 {
		rb.Error = e.Redactor.Redact(strings.Join(problems, "; "))
	}
	m.Rollback = rb
	rep.Rollback = rb
	rec := PhaseRecord{Phase: PhaseRollback, Status: PhaseOK, Detail: "automatic blue/green rollback (program/config only)", StartedAt: rb.StartedAt, FinishedAt: rb.FinishedAt}
	if !rb.Restored || !rb.Verified {
		rec.Status = PhaseFailed
		rec.Error = rb.Error
	}
	if err := tracker.SetRollback(rec); err != nil {
		op.Logf("record rollback phase: %v", err)
	}
	if rb.Restored && rb.Verified {
		op.Logf("automatic blue/green rollback succeeded")
		e.finish(op, rep, tracker, StatusRolledBack, ExitRolledBack, cause)
	} else {
		op.Logf("automatic blue/green rollback FAILED: %s", rb.Error)
		e.finish(op, rep, tracker, StatusRollbackFailed, ExitRollbackFailed, cause)
	}
}

// rollbackAfterFailure 在安装/重启/验证失败后自动回滚：只恢复程序与配置，不恢复数据。
func (e *Engine) rollbackAfterFailure(ctx context.Context, op *Operation, rep *Report, tracker *Tracker, t *Target, services []string, cause error) {
	m := op.Manifest
	rb := &RollbackInfo{
		Triggered:    true,
		Reason:       e.Redactor.Redact(cause.Error()),
		DataRestored: false,
		StartedAt:    e.ts(),
	}
	op.Logf("failure: %s -> starting automatic rollback (program/config only, data untouched)", rb.Reason)
	var problems []string
	for i := len(services) - 1; i >= 0; i-- {
		svc := services[i]
		if err := e.Service.Stop(ctx, t, svc); err != nil {
			problems = append(problems, fmt.Sprintf("stop %s: %v", svc, err))
		}
	}
	restoreOK := false
	if err := e.Install.CheckRestore(ctx, op, t, m); err != nil {
		problems = append(problems, fmt.Sprintf("check restore: %v", err))
	} else if err := e.Install.Restore(ctx, op, t); err != nil {
		problems = append(problems, fmt.Sprintf("restore: %v", err))
	} else {
		restoreOK = true
	}
	startOK := true
	for _, svc := range services {
		if err := e.Service.Start(ctx, t, svc); err != nil {
			startOK = false
			problems = append(problems, fmt.Sprintf("start %s: %v", svc, err))
		}
	}
	var ver *Verification
	if restoreOK && startOK {
		ver = e.verifyAfterRollback(ctx, t, m, services, &problems)
	}
	rb.Restored = restoreOK && startOK
	rb.Verified = ver != nil && ver.OK
	if ver != nil {
		rb.Checks = ver.Checks
	}
	rb.FinishedAt = e.ts()
	if len(problems) > 0 {
		rb.Error = e.Redactor.Redact(strings.Join(problems, "; "))
	}
	m.Rollback = rb
	rep.Rollback = rb
	rec := PhaseRecord{Phase: PhaseRollback, Status: PhaseOK, Detail: "automatic rollback (program/config only)", StartedAt: rb.StartedAt, FinishedAt: rb.FinishedAt}
	if !rb.Restored || !rb.Verified {
		rec.Status = PhaseFailed
		rec.Error = rb.Error
	}
	if err := tracker.SetRollback(rec); err != nil {
		op.Logf("record rollback phase: %v", err)
	}
	if rb.Restored && rb.Verified {
		op.Logf("automatic rollback succeeded and verified old version")
		e.finish(op, rep, tracker, StatusRolledBack, ExitRolledBack, cause)
	} else {
		op.Logf("automatic rollback FAILED: %s", rb.Error)
		e.finish(op, rep, tracker, StatusRollbackFailed, ExitRollbackFailed, cause)
	}
}

func (e *Engine) verifyAfterRollback(ctx context.Context, t *Target, m *Manifest, services []string, problems *[]string) *Verification {
	v, err := e.Verify.Verify(ctx, VerifyRequest{
		Target:             t,
		ExpectVersion:      m.Old.Version,
		ExpectBinarySHA256: m.Old.BinarySHA256,
		ExpectDataIdentity: m.Old.DataIdentity,
		OperationID:        m.OperationID,
		Mode:               "rollback",
		Services:           services,
		ExpectAbilities:    m.Old.Abilities,
	})
	if err != nil {
		*problems = append(*problems, fmt.Sprintf("verify old version: %v", err))
		return nil
	}
	if v == nil || !v.OK {
		*problems = append(*problems, "verify old version: "+verifyFailureDetail(v))
		if v == nil {
			return nil
		}
	}
	return v
}

// ---------- 显式 rollback ----------

func (e *Engine) runRollback(ctx context.Context, opts Options, rep *Report) *Report {
	if !ValidOperationID(opts.OperationID) {
		return e.reject(rep, fmt.Errorf("invalid operation id %q (want op-YYYYMMDDTHHMMSSZ-xxxxxx)", opts.OperationID))
	}
	if !isDir(opts.Root) {
		return e.reject(rep, fmt.Errorf("root %q does not exist", opts.Root))
	}
	if e.Install == nil || e.Service == nil || e.Verify == nil {
		return e.reject(rep, fmt.Errorf("rollback ports incomplete: %w", ErrNotImplemented))
	}
	if e.Admin != nil {
		if err := e.Admin.RequireAdmin(); err != nil {
			return e.reject(rep, err)
		}
	}
	lk, err := AcquireLock(StateRoot(opts.Root), LockInfo{PID: os.Getpid(), OperationID: opts.OperationID, StartedAt: e.ts()})
	if err != nil {
		return e.reject(rep, err)
	}
	defer func() { _ = lk.Release() }()

	dir := OperationDir(opts.Root, opts.OperationID)
	m, err := LoadManifest(dir, opts.OperationID)
	if err != nil {
		return e.reject(rep, err)
	}
	rep.OperationID = m.OperationID
	rep.OperationDir = dir
	if m.Target == nil {
		return e.reject(rep, errors.New("manifest has no target deployment; refusing to roll back"))
	}
	t := m.Target
	rep.Target = t
	e.rememberSecrets(t)

	switch Status(m.Status) {
	case StatusInProgress:
		return e.reject(rep, fmt.Errorf("operation %s is still in progress or crashed mid-way; refusing concurrent rollback", m.OperationID))
	case StatusRolledBack:
		rep.Status = string(StatusNoop)
		rep.ExitCode = ExitOK
		rep.Message = "operation already rolled back; nothing to do"
		rep.FinishedAt = e.ts()
		return rep
	case StatusSucceeded, StatusRollbackFailed:
		// 可回滚
	default:
		return e.reject(rep, fmt.Errorf("operation %s has status %s: no installed change to roll back", m.OperationID, m.Status))
	}

	backupDir := m.BackupDir
	if backupDir == "" {
		backupDir = opts.BackupDir
	}
	op := &Operation{ID: m.OperationID, Root: opts.Root, Dir: dir, BackupDir: backupDir, Manifest: m, Redactor: e.Redactor}
	op.closeLog = e.attachLog(op)
	defer op.closeLog()

	tracker := NewTracker(ApplyPhaseOrder, e.Now)
	tracker.LoadRecords(m.Phases)
	services := servicesToRestart(m.Changes, t)

	rb := &RollbackInfo{
		Triggered:    true,
		Explicit:     true,
		Reason:       "explicit rollback request",
		DataRestored: false,
		StartedAt:    e.ts(),
	}
	op.Logf("explicit rollback of %s started (program/config only, data untouched)", m.OperationID)

	var problems []string
	restoreOK := false
	startOK := true
	var ver *Verification
	hotRollback := m.HotSwitch != nil && m.HotSwitch.Used
	if hotRollback {
		if e.HotSwitch == nil || strings.TrimSpace(opts.BlueGreenConfig) == "" {
			return e.reject(rep, errors.New("operation used blue/green hot switch; --bluegreen-config is required for rollback"))
		}
		if err := e.Install.CheckRestore(ctx, op, t, m); err != nil {
			problems = append(problems, fmt.Sprintf("check restore: %v", err))
		} else if rerr := e.Install.Restore(ctx, op, t); rerr != nil {
			problems = append(problems, fmt.Sprintf("restore: %v", rerr))
		} else {
			restoreOK = true
		}
		if restoreOK {
			req := HotSwitchRequest{
				OperationID: op.ID,
				ConfigPath:  opts.BlueGreenConfig,
				Target:      t,
				Build:       m.Build,
				Changes:     m.Changes,
			}
			res, herr := e.HotSwitch.Rollback(ctx, req)
			if herr != nil {
				startOK = false
				problems = append(problems, fmt.Sprintf("hot rollback: %v", herr))
			}
			if res != nil {
				if res.Verification != nil {
					ver = res.Verification
				}
				if len(res.Warnings) > 0 {
					problems = append(problems, res.Warnings...)
				}
			}
		}
	} else {
		if err := e.Install.CheckRestore(ctx, op, t, m); err != nil {
			problems = append(problems, fmt.Sprintf("check restore: %v", err))
		} else {
			for i := len(services) - 1; i >= 0; i-- {
				svc := services[i]
				if serr := e.Service.Stop(ctx, t, svc); serr != nil {
					problems = append(problems, fmt.Sprintf("stop %s: %v", svc, serr))
				}
			}
			if rerr := e.Install.Restore(ctx, op, t); rerr != nil {
				problems = append(problems, fmt.Sprintf("restore: %v", rerr))
			} else {
				restoreOK = true
			}
			for _, svc := range services {
				if serr := e.Service.Start(ctx, t, svc); serr != nil {
					startOK = false
					problems = append(problems, fmt.Sprintf("start %s: %v", svc, serr))
				}
			}
		}
		if restoreOK && startOK {
			ver = e.verifyAfterRollback(ctx, t, m, services, &problems)
		}
	}
	rb.Restored = restoreOK && startOK
	rb.Verified = ver != nil && ver.OK
	if ver != nil {
		rb.Checks = ver.Checks
	}
	rb.FinishedAt = e.ts()
	if len(problems) > 0 {
		rb.Error = e.Redactor.Redact(strings.Join(problems, "; "))
	}
	m.Rollback = rb
	rep.Rollback = rb

	rec := PhaseRecord{Phase: PhaseRollback, Status: PhaseOK, Detail: "explicit rollback (program/config only)", StartedAt: rb.StartedAt, FinishedAt: rb.FinishedAt}
	if !rb.Restored || !rb.Verified {
		rec.Status = PhaseFailed
		rec.Error = rb.Error
	}
	if err := tracker.SetRollback(rec); err != nil {
		op.Logf("record rollback phase: %v", err)
	}

	now := e.ts()
	m.Phases = e.redactRecords(tracker.Records())
	m.Phase = string(PhaseRollback)
	m.UpdatedAt = now
	m.FinishedAt = now
	if rb.Restored && rb.Verified {
		m.Status = string(StatusRolledBack)
		m.ExitCode = ExitOK
		m.Error = ""
		rep.Message = "rollback succeeded and verified old version"
	} else {
		m.Status = string(StatusRollbackFailed)
		m.ExitCode = ExitRollbackFailed
		m.Error = rb.Error
		rep.Error = m.Error
		rep.Message = "rollback failed; manual intervention required"
	}
	if verr := ValidateManifest(m); verr != nil {
		op.Logf("manifest invariant after rollback: %v", verr)
		rep.Warnings = append(rep.Warnings, verr.Error())
	}
	if serr := op.Save(); serr != nil {
		rep.Warnings = append(rep.Warnings, "save manifest: "+serr.Error())
	}
	rep.Command = CommandRollback
	rep.OperationID = m.OperationID
	rep.OperationDir = dir
	rep.Status = m.Status
	rep.ExitCode = m.ExitCode
	rep.Phases = m.Phases
	rep.Verification = ver
	rep.FinishedAt = now
	if serr := WriteReport(dir, rep); serr != nil {
		rep.Warnings = append(rep.Warnings, "write report: "+serr.Error())
	}
	return rep
}

// ---------- 收尾与工具函数 ----------

func (e *Engine) finish(op *Operation, rep *Report, tracker *Tracker, status Status, exit int, cause error) {
	m := op.Manifest
	now := e.ts()
	m.Status = string(status)
	m.ExitCode = exit
	m.UpdatedAt = now
	m.FinishedAt = now
	if tracker != nil {
		m.Phases = e.redactRecords(tracker.Records())
		if recs := e.redactRecords(tracker.Records()); len(recs) > 0 {
			m.Phase = string(recs[len(recs)-1].Phase)
		}
	}
	if cause != nil {
		m.Error = e.Redactor.Redact(cause.Error())
		rep.Error = m.Error
		rep.Message = m.Error
	}
	if err := ValidateManifest(m); err != nil {
		// 绝不写出违反状态机不变量的「成功」：降级为 failed 并保留原因。
		rep.Warnings = append(rep.Warnings, "manifest invariant: "+err.Error())
		m.Status = string(StatusFailed)
		m.ExitCode = ExitApplyFailed
		if m.Error == "" {
			m.Error = e.Redactor.Redact(err.Error())
		}
	}
	if err := op.Save(); err != nil {
		rep.Warnings = append(rep.Warnings, "save manifest: "+err.Error())
	}
	rep.Command = CommandApply
	rep.OperationID = op.ID
	rep.OperationDir = op.Dir
	rep.Status = m.Status
	rep.ExitCode = m.ExitCode
	rep.Phases = m.Phases
	rep.Verification = m.Verification
	if rep.Target == nil {
		rep.Target = m.Target
	}
	if rep.StartedAt == "" {
		rep.StartedAt = m.CreatedAt
	}
	rep.FinishedAt = now
	if rep.Message == "" && cause == nil {
		rep.Message = "ok"
	}
	if err := WriteReport(op.Dir, rep); err != nil {
		rep.Warnings = append(rep.Warnings, "write report: "+err.Error())
	}
}

func (e *Engine) attachLog(op *Operation) func() {
	var f *os.File
	var w io.Writer
	if lf, err := os.OpenFile(filepath.Join(op.Dir, LogFileName), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		f = lf
		w = lf
		if e.LogSink != nil {
			w = io.MultiWriter(lf, e.LogSink)
		}
	} else if e.LogSink != nil {
		w = e.LogSink
	}
	op.Log = &RedactingLogger{W: w, R: e.Redactor}
	return func() {
		if f != nil {
			_ = f.Close()
		}
	}
}

func desiredAbilities(existing, requested []string) []string {
	set := map[string]struct{}{}
	for _, a := range existing {
		set[a] = struct{}{}
	}
	for _, a := range requested {
		set[a] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for a := range set {
		out = append(out, a)
	}
	return sortedCopy(out)
}

func servicesToRestart(cs *ChangeSet, t *Target) []string {
	var out []string
	if cs != nil && len(cs.ServicesToRestart) > 0 {
		out = append([]string(nil), cs.ServicesToRestart...)
	}
	if len(out) == 0 && t != nil && t.ServiceName != "" {
		out = []string{t.ServiceName}
	}
	return out
}

func firstFailedCheck(pf *PreflightResult) string {
	if pf == nil {
		return "preflight returned no result"
	}
	for _, c := range pf.Checks {
		if !c.OK {
			if c.Detail != "" {
				return fmt.Sprintf("preflight check %s failed: %s", c.Name, c.Detail)
			}
			return fmt.Sprintf("preflight check %s failed", c.Name)
		}
	}
	if pf.Detail != "" {
		return "preflight failed: " + pf.Detail
	}
	return "preflight failed"
}

func verifyFailureDetail(v *Verification) string {
	if v == nil {
		return "verification returned no result"
	}
	var parts []string
	for _, c := range v.Checks {
		if !c.OK {
			if c.Detail != "" {
				parts = append(parts, fmt.Sprintf("%s: %s", c.Name, c.Detail))
			} else {
				parts = append(parts, c.Name)
			}
		}
	}
	if len(parts) > 0 {
		return "verification failed: " + strings.Join(parts, "; ")
	}
	if v.Detail != "" {
		return "verification failed: " + v.Detail
	}
	return "verification failed"
}
