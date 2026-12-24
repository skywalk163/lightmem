package upgrade

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTrackerEnforcesOrderAndFailure(t *testing.T) {
	now := time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC)
	tr := NewTracker(ApplyPhaseOrder, func() time.Time { return now })

	if err := tr.Do(PhasePlan, "", func() error { return nil }); err == nil {
		t.Fatal("out-of-order phase must be rejected")
	}
	if err := tr.Do(PhasePreflight, "", func() error { return nil }); err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if err := tr.Skip(PhaseBackup, "wrong order"); err == nil {
		t.Fatal("skip out-of-order must be rejected")
	}
	if err := tr.Do(PhasePlan, "", func() error { return errBoom }); err == nil {
		t.Fatal("failing fn must return error")
	}
	if !tr.Failed() {
		t.Fatal("failed flag not set")
	}
	// 失败后不能继续推进同一阶段
	if err := tr.Do(PhasePlan, "", func() error { return nil }); err == nil {
		t.Fatal("phase after failure must be rejected")
	}
	// 失败后允许记录 rollback
	if err := tr.SetRollback(PhaseRecord{Phase: PhaseRollback, Status: PhaseOK}); err != nil {
		t.Fatalf("set rollback: %v", err)
	}
	recs := tr.Records()
	if len(recs) != 3 || recs[2].Phase != PhaseRollback {
		t.Fatalf("records=%+v", recs)
	}
	// 重试同一回滚：替换而非追加
	if err := tr.SetRollback(PhaseRecord{Phase: PhaseRollback, Status: PhaseFailed, Error: "retry"}); err != nil {
		t.Fatal(err)
	}
	recs = tr.Records()
	if len(recs) != 3 || recs[2].Status != PhaseFailed {
		t.Fatalf("rollback retry should replace last record: %+v", recs)
	}
	if err := ValidatePhaseSequence(recs); err != nil {
		t.Fatalf("failed phase + rollback record should be a valid sequence: %v", err)
	}
}

func TestTrackerNoopThenRollbackReplacementValid(t *testing.T) {
	tr := NewTracker(ApplyPhaseOrder, nil)
	for _, p := range ApplyPhaseOrder {
		if p == PhaseInstall || p == PhaseRestart || p == PhaseVerify {
			if err := tr.Skip(p, "no changes"); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := tr.Do(p, "", func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if !tr.Skipped(PhaseInstall) || tr.Completed(PhaseInstall) {
		t.Fatal("install should be skipped, not completed")
	}
	if err := ValidatePhaseSequence(tr.Records()); err != nil {
		t.Fatalf("noop sequence invalid: %v", err)
	}
}

func TestValidatePhaseSequenceRejectsBadSequences(t *testing.T) {
	cases := map[string][]PhaseRecord{
		"empty":     nil,
		"no first":  {{Phase: PhasePlan, Status: PhaseOK}},
		"dup":       {{Phase: PhasePreflight, Status: PhaseOK}, {Phase: PhasePreflight, Status: PhaseOK}},
		"after fail": {
			{Phase: PhasePreflight, Status: PhaseOK},
			{Phase: PhasePlan, Status: PhaseFailed},
			{Phase: PhaseBackup, Status: PhaseOK},
		},
		"rollback not last": {
			{Phase: PhasePreflight, Status: PhaseOK},
			{Phase: PhaseRollback, Status: PhaseOK},
			{Phase: PhasePlan, Status: PhaseOK},
		},
		"two rollbacks": {
			{Phase: PhasePreflight, Status: PhaseOK},
			{Phase: PhaseRollback, Status: PhaseOK},
			{Phase: PhaseRollback, Status: PhaseOK},
		},
		"unknown phase": {{Phase: "warp", Status: PhaseOK}},
		"unknown state": {{Phase: PhasePreflight, Status: "maybe"}},
	}
	for name, recs := range cases {
		if err := ValidatePhaseSequence(recs); err == nil {
			t.Fatalf("%s: bad sequence accepted", name)
		}
	}
}

func TestLockExclusiveAndReusableAfterRelease(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	lk, err := AcquireLock(dir, LockInfo{PID: os.Getpid(), OperationID: "op-20261224t010203z-abcdef", StartedAt: "2026-12-24T01:02:03Z"})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if !lk.Held() {
		t.Fatal("lock should report held")
	}
	assertPerm(t, dir, 0o700)
	assertPerm(t, filepath.Join(dir, LockFileName), 0o600)

	if _, err := AcquireLock(dir, LockInfo{PID: 1}); !errors.Is(err, ErrLocked) {
		t.Fatalf("second acquire should fail with ErrLocked, got %v", err)
	} else if !strings.Contains(err.Error(), "op-20261224t010203z-abcdef") {
		t.Fatalf("lock error should name the holder: %v", err)
	}
	if err := lk.Release(); err != nil {
		t.Fatal(err)
	}
	lk2, err := AcquireLock(dir, LockInfo{PID: os.Getpid()})
	if err != nil {
		t.Fatalf("re-acquire after release: %v", err)
	}
	_ = lk2.Release()
}

func TestLockConcurrentGoroutinesOnlyOneWins(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	const n = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins, locked := 0, 0
	locks := make([]*Lock, 0, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lk, err := AcquireLock(dir, LockInfo{PID: os.Getpid()})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				wins++
				locks = append(locks, lk)
			} else if errors.Is(err, ErrLocked) {
				locked++
			}
		}()
	}
	wg.Wait()
	if wins != 1 || locked != n-1 {
		t.Fatalf("wins=%d locked=%d", wins, locked)
	}
	for _, lk := range locks {
		_ = lk.Release()
	}
}

func TestRedactRules(t *testing.T) {
	r := NewRedactor()
	r.AddSecret(testPGPassword)
	r.AddSecret("short") // 过短忽略
	cases := []struct {
		in   string
		want string
		bad  []string
	}{
		{"password=" + testPGPassword, "password=[REDACTED]", []string{testPGPassword}},
		{"PGPASSWORD=abc123456", "PGPASSWORD=[REDACTED]", []string{"abc123456"}},
		{"Authorization: Bearer eyJhbGciOi.payload.sig", "Authorization: [REDACTED]", []string{"eyJhbGciOi"}},
		{"token=t-1234567890abcdef", "token=[REDACTED]", []string{"t-1234567890abcdef"}},
		{`{"password":"hunter2hunter2"}`, `{"password":"[REDACTED]"}`, []string{"hunter2hunter2"}},
		{"db password is " + testPGPassword + " ok", "db password is [REDACTED] ok", []string{testPGPassword}},
	}
	for _, c := range cases {
		got := r.Redact(c.in)
		if got != c.want {
			t.Fatalf("Redact(%q)=%q want %q", c.in, got, c.want)
		}
		for _, b := range c.bad {
			if strings.Contains(got, b) {
				t.Fatalf("Redact(%q) leaked %q", c.in, b)
			}
		}
	}
	if got := r.Redact("plain text short"); got != "plain text short" {
		t.Fatalf("short secret must not be replaced: %q", got)
	}
}

func TestRedactingWriterAndLogger(t *testing.T) {
	r := NewRedactor()
	r.AddSecret(testPGPassword)
	var buf bytes.Buffer
	w := &RedactingWriter{W: &buf, R: r}
	n, err := w.Write([]byte("pain: password=" + testPGPassword + "\n"))
	if err != nil || n == 0 {
		t.Fatalf("write: %v", err)
	}
	if strings.Contains(buf.String(), testPGPassword) || !strings.Contains(buf.String(), "[REDACTED]") {
		t.Fatalf("writer output not redacted: %q", buf.String())
	}
	buf.Reset()
	log := &RedactingLogger{W: &buf, R: r}
	log.Printf("connect failed password=%s", testPGPassword)
	if strings.Contains(buf.String(), testPGPassword) {
		t.Fatalf("logger leaked secret: %q", buf.String())
	}
	// nil logger 安全
	var nilLog *RedactingLogger
	nilLog.Printf("noop %s", "x")
}