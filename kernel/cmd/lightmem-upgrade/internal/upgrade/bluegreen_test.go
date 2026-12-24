package upgrade

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

type fakeHotSwitcher struct {
	mu           sync.Mutex
	preflightErr error
	switchErr    error
	rollbackErr  error
	preflights   int
	switches     int
	rollbacks    int
	lastReq      HotSwitchRequest
	switchResult *HotSwitchResult
	rollbackRes  *HotSwitchResult
}

func (f *fakeHotSwitcher) Preflight(ctx context.Context, req HotSwitchRequest) error {
	f.mu.Lock()
	f.preflights++
	f.lastReq = req
	err := f.preflightErr
	f.mu.Unlock()
	return err
}
func (f *fakeHotSwitcher) Switch(ctx context.Context, req HotSwitchRequest) (*HotSwitchResult, error) {
	f.mu.Lock()
	f.switches++
	f.lastReq = req
	err := f.switchErr
	res := f.switchResult
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if res != nil {
		return res, nil
	}
	return &HotSwitchResult{
		Used: true, ControlURL: "http://127.0.0.1:18510", FromSlot: "blue", Slot: "green",
		ExpectedVersion: req.Build.SourceCommit, Generation: 5, Phase: "switched",
		DrainInflight: 2, DurationMS: 42,
		Verification: &Verification{
			OK: true, Version: req.Build.SourceCommit, DataIdentity: "pg:test", Mode: "new",
			Checks: []VerifyCheck{{Name: "gateway_switch", OK: true}},
			Detail: "blue/green switch drained 2 in-flight request(s)",
		},
	}, nil
}
func (f *fakeHotSwitcher) Rollback(ctx context.Context, req HotSwitchRequest) (*HotSwitchResult, error) {
	f.mu.Lock()
	f.rollbacks++
	f.lastReq = req
	err := f.rollbackErr
	res := f.rollbackRes
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if res != nil {
		return res, nil
	}
	return &HotSwitchResult{
		Used: true, RolledBack: true, Slot: "blue", FromSlot: "green",
		Verification: &Verification{
			OK: true, Version: "old-version", DataIdentity: "pg:test", Mode: "rollback",
			Checks: []VerifyCheck{{Name: "gateway_rollback", OK: true}},
		},
	}, nil
}

func newHotRig(t *testing.T) (*testRig, *fakeHotSwitcher) {
	t.Helper()
	rig := newTestRig(t)
	fh := &fakeHotSwitcher{}
	rig.engine.HotSwitch = fh
	return rig, fh
}

func TestApplyDefaultPathUnchangedWhenBlueGreenNotRequested(t *testing.T) {
	rig, fh := newHotRig(t)
	rep := rig.engine.Run(context.Background(), rig.applyOpts())
	if rep.ExitCode != ExitOK || rep.Status != string(StatusSucceeded) {
		t.Fatalf("default apply should succeed: %s", rep.Error)
	}
	if fh.preflights != 0 || fh.switches != 0 || fh.rollbacks != 0 {
		t.Fatalf("hot switch must stay off by default: %+v", fh)
	}
	if rep.HotSwitch != nil {
		t.Fatalf("default report must not include hot_switch: %+v", rep.HotSwitch)
	}
	calls := rig.fake.Calls()
	assertOrder(t, calls, []string{"preflight", "plan", "backup", "build", "changes", "install", "stop:lightmem", "start:lightmem", "verify:new"})
}

func TestApplyHotSwitchSkipsFirstLayerServiceRestart(t *testing.T) {
	rig, fh := newHotRig(t)
	opts := rig.applyOpts()
	opts.BlueGreenConfig = filepath.Join(rig.root, "bluegreen.json")
	rep := rig.engine.Run(context.Background(), opts)
	if rep.ExitCode != ExitOK || rep.Status != string(StatusSucceeded) {
		t.Fatalf("hot apply should succeed: status=%s exit=%d err=%s", rep.Status, rep.ExitCode, rep.Error)
	}
	if fh.preflights != 1 || fh.switches != 1 || fh.rollbacks != 0 {
		t.Fatalf("hot switch calls: %+v", fh)
	}
	calls := rig.fake.Calls()
	assertOrder(t, calls, []string{"preflight", "plan", "backup", "build", "changes", "install"})
	for _, c := range calls {
		if c == "stop:lightmem" || c == "start:lightmem" || c == "verify:new" {
			t.Fatalf("hot path must not use first-layer service restart/verify: calls=%v", calls)
		}
	}
	if rep.HotSwitch == nil || !rep.HotSwitch.Used || rep.HotSwitch.Slot != "green" || rep.HotSwitch.DrainInflight != 2 {
		t.Fatalf("hot evidence missing: %+v", rep.HotSwitch)
	}
	if rep.Verification == nil || !rep.Verification.OK {
		t.Fatalf("hot verification missing: %+v", rep.Verification)
	}
	m, err := LoadManifest(OperationDir(rig.root, rep.OperationID), rep.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if m.Status != string(StatusSucceeded) || m.HotSwitch == nil || !m.HotSwitch.Used {
		t.Fatalf("manifest missing hot evidence: %+v", m)
	}
	if m.Rollback != nil {
		t.Fatalf("successful hot apply must not record rollback: %+v", m.Rollback)
	}
}

func TestApplyHotSwitchPreflightFailureInstallsNothing(t *testing.T) {
	rig, fh := newHotRig(t)
	fh.preflightErr = errors.New("gateway not taken over")
	opts := rig.applyOpts()
	opts.BlueGreenConfig = filepath.Join(rig.root, "bluegreen.json")
	rep := rig.engine.Run(context.Background(), opts)
	if rep.ExitCode != ExitApplyFailed || rep.Status != string(StatusFailed) {
		t.Fatalf("preflight fail should exit before install: status=%s exit=%d", rep.Status, rep.ExitCode)
	}
	if rig.fake.count("install") != 0 || fh.switches != 0 {
		t.Fatalf("preflight failure must not install/switch: calls=%v", rig.fake.Calls())
	}
}

func TestApplyHotSwitchFailureRollsBackWithoutServiceStopStart(t *testing.T) {
	rig, fh := newHotRig(t)
	fh.switchErr = errors.New("candidate never promoted")
	opts := rig.applyOpts()
	opts.BlueGreenConfig = filepath.Join(rig.root, "bluegreen.json")
	rep := rig.engine.Run(context.Background(), opts)
	if rep.ExitCode != ExitRolledBack || rep.Status != string(StatusRolledBack) {
		t.Fatalf("hot failure should auto rollback: status=%s exit=%d err=%s", rep.Status, rep.ExitCode, rep.Error)
	}
	if fh.switches != 1 || fh.rollbacks != 1 {
		t.Fatalf("expected switch+rollback calls: %+v", fh)
	}
	calls := rig.fake.Calls()
	if rig.fake.count("restore") != 1 {
		t.Fatalf("expected program/config restore: %v", calls)
	}
	for _, c := range calls {
		if c == "stop:lightmem" || c == "start:lightmem" {
			t.Fatalf("hot rollback must not stop/start first-layer service: %v", calls)
		}
	}
	if rep.Rollback == nil || !rep.Rollback.Triggered || rep.Rollback.DataRestored || !rep.Rollback.Restored || !rep.Rollback.Verified {
		t.Fatalf("hot rollback report wrong: %+v", rep.Rollback)
	}
}

func TestRollbackHotOperationUsesGatewayAndRestoresProgramOnly(t *testing.T) {
	rig, fh := newHotRig(t)
	opts := rig.applyOpts()
	opts.BlueGreenConfig = filepath.Join(rig.root, "bluegreen.json")
	rep := rig.engine.Run(context.Background(), opts)
	if rep.ExitCode != ExitOK {
		t.Fatalf("hot apply failed: %s", rep.Error)
	}
	rbOpts := Options{
		Command: CommandRollback, Root: rig.root, OperationID: rep.OperationID,
		BlueGreenConfig: opts.BlueGreenConfig,
	}
	rbRep := rig.engine.Run(context.Background(), rbOpts)
	if rbRep.ExitCode != ExitOK || rbRep.Status != string(StatusRolledBack) {
		t.Fatalf("hot rollback failed: status=%s exit=%d err=%s", rbRep.Status, rbRep.ExitCode, rbRep.Error)
	}
	if fh.rollbacks != 1 {
		t.Fatalf("expected one gateway rollback call, got %d", fh.rollbacks)
	}
	if rbRep.Rollback == nil || rbRep.Rollback.DataRestored || !rbRep.Rollback.Restored || !rbRep.Rollback.Verified {
		t.Fatalf("rollback info wrong: %+v", rbRep.Rollback)
	}
	for _, c := range rig.fake.Calls() {
		if c == "stop:lightmem" || c == "start:lightmem" {
			t.Fatalf("hot explicit rollback must not use first-layer service stop/start: %v", rig.fake.Calls())
		}
	}
}

func TestRollbackHotOperationRequiresBlueGreenConfig(t *testing.T) {
	rig, _ := newHotRig(t)
	opts := rig.applyOpts()
	opts.BlueGreenConfig = filepath.Join(rig.root, "bluegreen.json")
	rep := rig.engine.Run(context.Background(), opts)
	if rep.ExitCode != ExitOK {
		t.Fatalf("hot apply failed: %s", rep.Error)
	}
	rbOpts := Options{Command: CommandRollback, Root: rig.root, OperationID: rep.OperationID}
	rbRep := rig.engine.Run(context.Background(), rbOpts)
	if rbRep.ExitCode != ExitRejected {
		t.Fatalf("hot rollback without config must be rejected: status=%s exit=%d", rbRep.Status, rbRep.ExitCode)
	}
}

func TestValidateHotEligibility(t *testing.T) {
	tgt := &Target{BinaryPath: "/usr/local/lightmem/lightmem-kernel", MCP: &MCPTarget{BinaryPath: "/usr/local/lightmem/lightmem-mcp"}}
	okChanges := &ChangeSet{Changes: []InstallChange{
		{Path: tgt.BinaryPath, Kind: "binary"},
		{Path: "/usr/local/lightmem/profiles/lims.profile.yaml", Kind: "config"},
		{Path: "/etc/rc.conf", Kind: "rc.conf"},
	}}
	if err := validateHotEligibility(tgt, okChanges, CapDelta{}); err != nil {
		t.Fatalf("kernel+config should be eligible: %v", err)
	}
	if err := validateHotEligibility(tgt, okChanges, CapDelta{Added: []string{AbilityTaskCanvas}}); err == nil {
		t.Fatal("new ability must not use hot path")
	}
	mcp := &ChangeSet{Changes: []InstallChange{{Path: tgt.MCP.BinaryPath, Kind: "binary"}}}
	if err := validateHotEligibility(tgt, mcp, CapDelta{}); err == nil {
		t.Fatal("MCP binary change must not use hot path")
	}
	rcd := &ChangeSet{Changes: []InstallChange{{Path: "/usr/local/etc/rc.d/lightmem", Kind: "rc.d"}}}
	if err := validateHotEligibility(tgt, rcd, CapDelta{}); err == nil {
		t.Fatal("rc.d change must not use hot path")
	}
}
