//go:build unix

package upgrade

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestUpgradeLockHelperProcess is not a real test: it is the child process
// entry point used by TestLockMultiProcessExactlyOneWinsAndRetryAfterRelease.
// It acquires the upgrade state-root lock, signals readiness, holds the lock
// until a release marker file appears (or 10s), then releases and exits 0.
// On ErrLocked / any acquire error it prints LOCK_ERROR:<err> and exits 3.
func TestUpgradeLockHelperProcess(t *testing.T) {
	if os.Getenv("LM_UPGRADE_LOCK_HELPER") != "1" {
		t.Skip("helper process for multi-process upgrade lock test")
	}
	dir := os.Getenv("LM_UPGRADE_LOCK_DIR")
	ready := os.Getenv("LM_UPGRADE_LOCK_READY")
	release := os.Getenv("LM_UPGRADE_LOCK_RELEASE")
	op := os.Getenv("LM_UPGRADE_LOCK_OP")

	lk, err := AcquireLock(dir, LockInfo{PID: os.Getpid(), OperationID: op,
		StartedAt: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		fmt.Printf("LOCK_ERROR:%v\n", err)
		os.Exit(3)
	}
	fmt.Println("LOCK_ACQUIRED")
	if ready != "" {
		if werr := os.WriteFile(ready, []byte("acquired\n"), 0o600); werr != nil {
			fmt.Printf("READY_ERROR:%v\n", werr)
			os.Exit(5)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(release); statErr == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if rerr := lk.Release(); rerr != nil {
		fmt.Printf("RELEASE_ERROR:%v\n", rerr)
		os.Exit(4)
	}
	fmt.Println("LOCK_RELEASED")
	os.Exit(0)
}

func upgradeLockHelperCmd(t *testing.T, dir, ready, release, op string) (*exec.Cmd, *bytes.Buffer) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestUpgradeLockHelperProcess$")
	cmd.Env = append(os.Environ(),
		"LM_UPGRADE_LOCK_HELPER=1",
		"LM_UPGRADE_LOCK_DIR="+dir,
		"LM_UPGRADE_LOCK_READY="+ready,
		"LM_UPGRADE_LOCK_RELEASE="+release,
		"LM_UPGRADE_LOCK_OP="+op,
	)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	return cmd, &buf
}

func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

// TestLockMultiProcessExactlyOneWinsAndRetryAfterRelease exercises the real
// same-host flock fencer across two OS processes (not just goroutines):
//   - process 1 acquires the upgrade lock on a shared state root and holds it;
//   - process 2 contends on the same state root -> fails fast with ErrLocked
//     naming the holder (explicit refusal, no second writer/upgrader);
//   - after process 1 releases (exits), a retry process succeeds.
func TestLockMultiProcessExactlyOneWinsAndRetryAfterRelease(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	markers := t.TempDir()

	ready1 := filepath.Join(markers, "ready1")
	release1 := filepath.Join(markers, "release1")
	cmd1, buf1 := upgradeLockHelperCmd(t, dir, ready1, release1, "op-holder-one")
	if err := cmd1.Start(); err != nil {
		t.Fatalf("start helper 1: %v", err)
	}
	waitForFile(t, ready1, 5*time.Second)

	// Contending process must be refused explicitly (ErrLocked) and must name
	// the current holder's operation id.
	ready2 := filepath.Join(markers, "ready2")
	release2 := filepath.Join(markers, "release2")
	cmd2, buf2 := upgradeLockHelperCmd(t, dir, ready2, release2, "op-contender-two")
	err2 := cmd2.Run()
	if err2 == nil {
		t.Fatalf("contending process unexpectedly acquired the lock; output=%s", buf2.String())
	}
	var exit2 *exec.ExitError
	if !errors.As(err2, &exit2) || exit2.ExitCode() != 3 {
		t.Fatalf("contending process exit=%v (want exit code 3); output=%s", err2, buf2.String())
	}
	out2 := buf2.String()
	if !strings.Contains(out2, "LOCK_ERROR:") || !strings.Contains(out2, "op-holder-one") {
		t.Fatalf("contending process must fail with ErrLocked naming the holder, got: %s", out2)
	}
	if _, err := os.Stat(ready2); err == nil {
		t.Fatalf("contending process must not have acquired the lock")
	}

	// Release the winner (process exits, flock released) and let it finish.
	if err := os.WriteFile(release1, []byte("release\n"), 0o600); err != nil {
		t.Fatalf("write release1: %v", err)
	}
	if err := cmd1.Wait(); err != nil {
		t.Fatalf("holder process exit: %v; output=%s", err, buf1.String())
	}
	if !strings.Contains(buf1.String(), "LOCK_ACQUIRED") || !strings.Contains(buf1.String(), "LOCK_RELEASED") {
		t.Fatalf("holder output unexpected: %s", buf1.String())
	}

	// Retry after the winner released: a fresh process now acquires and releases.
	ready3 := filepath.Join(markers, "ready3")
	release3 := filepath.Join(markers, "release3")
	cmd3, buf3 := upgradeLockHelperCmd(t, dir, ready3, release3, "op-retry-three")
	if err := cmd3.Start(); err != nil {
		t.Fatalf("start retry helper: %v", err)
	}
	waitForFile(t, ready3, 5*time.Second)
	if err := os.WriteFile(release3, []byte("release\n"), 0o600); err != nil {
		t.Fatalf("write release3: %v", err)
	}
	if err := cmd3.Wait(); err != nil {
		t.Fatalf("retry process exit: %v; output=%s", err, buf3.String())
	}
	if !strings.Contains(buf3.String(), "LOCK_ACQUIRED") || !strings.Contains(buf3.String(), "LOCK_RELEASED") {
		t.Fatalf("retry output unexpected: %s", buf3.String())
	}
}