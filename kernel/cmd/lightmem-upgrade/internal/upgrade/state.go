package upgrade

import (
	"fmt"
	"time"
)

// Tracker 是 apply 的阶段状态机：只允许按 ApplyPhaseOrder 顺序推进；
// 未完成的阶段不能被标记为 ok；失败后只允许追加 rollback 记录。
type Tracker struct {
	order   []Phase
	records []PhaseRecord
	cur     int
	failed  bool
	now     func() time.Time
}

// NewTracker 创建阶段跟踪器；now 为空时用 time.Now。
func NewTracker(order []Phase, now func() time.Time) *Tracker {
	if now == nil {
		now = time.Now
	}
	return &Tracker{order: append([]Phase(nil), order...), now: now}
}

func (t *Tracker) ts() string { return t.now().UTC().Format(time.RFC3339) }

// Current 返回下一个期望阶段（全部结束返回空串）。
func (t *Tracker) Current() Phase {
	if t.cur >= len(t.order) {
		return ""
	}
	return t.order[t.cur]
}

// Do 执行一个阶段；fn 返回 error 时记录 failed 并停止推进。
func (t *Tracker) Do(phase Phase, detail string, fn func() error) error {
	if t.failed {
		return fmt.Errorf("phase %s: tracker already failed; record rollback instead", phase)
	}
	if t.cur >= len(t.order) {
		return fmt.Errorf("phase %s: all phases already finished", phase)
	}
	want := t.order[t.cur]
	if phase != want {
		return fmt.Errorf("phase %s out of order (expected %s)", phase, want)
	}
	rec := PhaseRecord{Phase: phase, Status: PhaseRunning, Detail: detail, StartedAt: t.ts()}
	t.records = append(t.records, rec)
	err := fn()
	last := &t.records[len(t.records)-1]
	last.FinishedAt = t.ts()
	if err != nil {
		last.Status = PhaseFailed
		last.Error = err.Error()
		t.failed = true
		return err
	}
	last.Status = PhaseOK
	t.cur++
	return nil
}

// Skip 把一个阶段标记为 skipped（例如无变化跳过安装/重启/验证）。
func (t *Tracker) Skip(phase Phase, detail string) error {
	if t.failed {
		return fmt.Errorf("phase %s: tracker already failed; record rollback instead", phase)
	}
	if t.cur >= len(t.order) {
		return fmt.Errorf("phase %s: all phases already finished", phase)
	}
	want := t.order[t.cur]
	if phase != want {
		return fmt.Errorf("phase %s out of order (expected %s)", phase, want)
	}
	now := t.ts()
	t.records = append(t.records, PhaseRecord{Phase: phase, Status: PhaseSkipped, Detail: detail, StartedAt: now, FinishedAt: now})
	t.cur++
	return nil
}

// AppendPhase 追加一条不属于 apply 主序的记录（rollback）。
func (t *Tracker) AppendPhase(rec PhaseRecord) error {
	if rec.Phase != PhaseRollback {
		return fmt.Errorf("AppendPhase only accepts rollback records, got %s", rec.Phase)
	}
	t.records = append(t.records, rec)
	return nil
}

// Records 返回阶段记录副本。
func (t *Tracker) Records() []PhaseRecord {
	return append([]PhaseRecord(nil), t.records...)
}

// SetRollback 追加一次 rollback 记录；若末尾已是 rollback 记录（回滚失败后重试）则就地替换。
func (t *Tracker) SetRollback(rec PhaseRecord) error {
	if rec.Phase != PhaseRollback {
		return fmt.Errorf("SetRollback only accepts rollback records, got %s", rec.Phase)
	}
	if n := len(t.records); n > 0 && t.records[n-1].Phase == PhaseRollback {
		t.records[n-1] = rec
		return nil
	}
	t.records = append(t.records, rec)
	return nil
}

// Completed 报告某阶段是否以 ok 结束。
func (t *Tracker) Completed(phase Phase) bool {
	for _, r := range t.records {
		if r.Phase == phase && r.Status == PhaseOK {
			return true
		}
	}
	return false
}

// Skipped 报告某阶段是否被跳过。
func (t *Tracker) Skipped(phase Phase) bool {
	for _, r := range t.records {
		if r.Phase == phase && r.Status == PhaseSkipped {
			return true
		}
	}
	return false
}

// Failed 报告是否已有 failed 记录。
func (t *Tracker) Failed() bool {
	for _, r := range t.records {
		if r.Status == PhaseFailed {
			return true
		}
	}
	return false
}

// LoadRecords 用已落盘的记录重建跟踪器状态（用于显式 rollback 续写 manifest）。
func (t *Tracker) LoadRecords(recs []PhaseRecord) {
	t.records = append([]PhaseRecord(nil), recs...)
	n := 0
	for _, p := range t.order {
		seen := false
		for _, r := range recs {
			if r.Phase == p && r.Phase != PhaseRollback {
				seen = true
				break
			}
		}
		if !seen {
			break
		}
		n++
	}
	t.cur = n
}

// ValidatePhaseSequence 校验落盘阶段记录是否满足状态机不变量：
//   - 非空，且以 preflight 开头；
//   - apply 阶段严格按 ApplyPhaseOrder 顺序、不重复；
//   - 出现 failed 记录之后只允许 rollback 记录；
//   - rollback 记录只能出现在最后。
func ValidatePhaseSequence(recs []PhaseRecord) error {
	if len(recs) == 0 {
		return fmt.Errorf("manifest has no phase records")
	}
	if recs[0].Phase != PhasePreflight {
		return fmt.Errorf("first phase must be preflight, got %s", recs[0].Phase)
	}
	orderIdx := map[Phase]int{}
	for i, p := range ApplyPhaseOrder {
		orderIdx[p] = i
	}
	next := 0
	failed := false
	rollbackSeen := false
	for i, r := range recs {
		if !validPhase(r.Phase) {
			return fmt.Errorf("phase[%d]: unknown phase %q", i, r.Phase)
		}
		switch r.Status {
		case PhaseOK, PhaseSkipped, PhaseFailed, PhaseRunning:
		default:
			return fmt.Errorf("phase[%d]: unknown phase status %q", i, r.Status)
		}
		if r.Phase == PhaseRollback {
			if rollbackSeen {
				return fmt.Errorf("phase[%d]: duplicate rollback record", i)
			}
			rollbackSeen = true
			if i != len(recs)-1 {
				return fmt.Errorf("phase[%d]: rollback record must be last", i)
			}
			if r.Status == PhaseRunning {
				return fmt.Errorf("phase[%d]: rollback record cannot be running", i)
			}
			continue
		}
		if rollbackSeen {
			return fmt.Errorf("phase[%d]: apply phase %s after rollback", i, r.Phase)
		}
		if failed {
			return fmt.Errorf("phase[%d]: apply phase %s after a failed phase", i, r.Phase)
		}
		idx, ok := orderIdx[r.Phase]
		if !ok {
			return fmt.Errorf("phase[%d]: phase %s is not an apply phase", i, r.Phase)
		}
		if idx != next {
			return fmt.Errorf("phase[%d]: phase %s out of order (expected %s)", i, r.Phase, ApplyPhaseOrder[next])
		}
		next++
		if r.Status == PhaseFailed {
			failed = true
		}
		if r.Status == PhaseRunning && i != len(recs)-1 {
			return fmt.Errorf("phase[%d]: running phase %s followed by more records", i, r.Phase)
		}
	}
	return nil
}

// VerifyApplySuccess 校验「succeeded」的 manifest 必须真的走完验证阶段且全部 ok。
func VerifyApplySuccess(m *Manifest) error {
	if m == nil {
		return fmt.Errorf("nil manifest")
	}
	if err := ValidatePhaseSequence(m.Phases); err != nil {
		return err
	}
	last := m.Phases[len(m.Phases)-1]
	if last.Phase != PhaseVerify || last.Status != PhaseOK {
		return fmt.Errorf("status succeeded requires verify phase ok, got %s/%s", last.Phase, last.Status)
	}
	for _, r := range m.Phases {
		if r.Status != PhaseOK {
			return fmt.Errorf("status succeeded requires all phases ok, phase %s is %s", r.Phase, r.Status)
		}
	}
	if m.New.BinarySHA256 == "" {
		return fmt.Errorf("status succeeded requires new.binary_sha256")
	}
	if m.Verification == nil || !m.Verification.OK {
		return fmt.Errorf("status succeeded requires verification.ok=true")
	}
	return nil
}

// VerifyNoop 校验「noop」：至少完成 preflight/plan，且 install/restart/verify 被跳过。
func VerifyNoop(m *Manifest) error {
	if m == nil {
		return fmt.Errorf("nil manifest")
	}
	if err := ValidatePhaseSequence(m.Phases); err != nil {
		return err
	}
	done := map[Phase]PhaseStatus{}
	for _, r := range m.Phases {
		done[r.Phase] = r.Status
	}
	if done[PhasePreflight] != PhaseOK || done[PhasePlan] != PhaseOK {
		return fmt.Errorf("status noop requires preflight and plan ok")
	}
	for _, p := range []Phase{PhaseInstall, PhaseRestart, PhaseVerify} {
		if st, ok := done[p]; ok && st != PhaseSkipped {
			return fmt.Errorf("status noop requires %s skipped, got %s", p, st)
		}
	}
	return nil
}
