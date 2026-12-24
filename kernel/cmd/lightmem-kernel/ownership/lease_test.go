package ownership

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

func TestTryAcquireExclusiveAndRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writer.lock")
	l1, err := TryAcquire(path, "kernel-blue", "active")
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if l1.Info().Owner != "kernel-blue" || l1.Info().PID == 0 {
		t.Fatalf("unexpected info: %+v", l1.Info())
	}
	if _, err := TryAcquire(path, "kernel-green", "standby"); !errors.Is(err, ErrHeld) {
		t.Fatalf("second acquire err = %v, want ErrHeld", err)
	}
	held, info, err := Inspect(path)
	if err != nil || !held || info.Owner != "kernel-blue" {
		t.Fatalf("Inspect = held:%v info:%+v err:%v", held, info, err)
	}
	if err := l1.Release(); err != nil {
		t.Fatal(err)
	}
	// Idempotent release.
	if err := l1.Release(); err != nil {
		t.Fatal(err)
	}
	held, _, _ = Inspect(path)
	if held {
		t.Fatal("lease still held after release")
	}
	l2, err := TryAcquire(path, "kernel-green", "standby")
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	defer l2.Release()
	if l2.Info().Owner != "kernel-green" {
		t.Fatalf("new owner = %q", l2.Info().Owner)
	}
}

func TestConcurrentTryAcquireOnlyOneWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writer.lock")
	const n = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	leases := []*Lease{}
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			l, err := TryAcquire(path, "candidate", "standby")
			if err == nil {
				mu.Lock()
				leases = append(leases, l)
				mu.Unlock()
				return
			}
			if !errors.Is(err, ErrHeld) {
				t.Errorf("unexpected err: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if len(leases) != 1 {
		t.Fatalf("expected exactly one lease winner, got %d", len(leases))
	}
	leases[0].Release()
}

func TestLeaseReleasedWhenHolderProcessExits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "writer.lock")
	// A separate process acquires and holds the lease, then exits (simulating
	// a crashed writer: the OS must release the flock).
	script := `package main
import (
  "fmt"
  "os"
  "github.com/lightmem/kernel/cmd/lightmem-kernel/ownership"
)
func main() {
  l, err := ownership.TryAcquire(os.Args[1], "child", "active")
  if err != nil { fmt.Println("ERR", err); os.Exit(1) }
  fmt.Println("HELD", l.Info().Owner)
}`
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := writeFile(src, script); err != nil {
		t.Fatal(err)
	}
	// Build/run in repo module context: use `go run` with the worktree root.
	root, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "run", src, path)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Skipf("go run helper unavailable (%v): %s", err, out)
	}
	if string(out) != "HELD child\n" {
		t.Fatalf("helper output = %q", out)
	}
	// Child exited; lease must be acquirable now.
	l, err := TryAcquire(path, "parent", "standby")
	if err != nil {
		t.Fatalf("lease not released after holder exit: %v", err)
	}
	l.Release()
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o600)
}
