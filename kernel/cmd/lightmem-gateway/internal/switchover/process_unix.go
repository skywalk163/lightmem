//go:build unix

package switchover

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func readPIDFile(pidFile string) (int, error) {
	if strings.TrimSpace(pidFile) == "" {
		return 0, errors.New("pid file is not configured for slot")
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return 0, fmt.Errorf("read pid file: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		return 0, errors.New("pid file does not contain a valid pid")
	}
	return pid, nil
}

// QuiescePIDFile sends SIGUSR2 to the process in pidFile. For writer-aware
// lightmem-kernel this puts it in read-only mode, stops background tasks and
// releases the writer lease while HTTP keeps serving for drain.
func QuiescePIDFile(pidFile string) error {
	pid, err := readPIDFile(pidFile)
	if err != nil {
		return err
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if err := p.Signal(syscall.SIGUSR2); err != nil {
		return fmt.Errorf("signal SIGUSR2 pid %d: %w", pid, err)
	}
	return nil
}

// pidAlive reports whether pid exists and is not a zombie. We do not kill on
// timeout: stopping an old process is only done after drain completed.
func pidAlive(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "stat=").Output()
	if err != nil {
		return false
	}
	stat := strings.TrimSpace(string(out))
	if stat == "" || strings.HasPrefix(stat, "Z") {
		return false
	}
	return true
}

// StopPIDFile sends SIGTERM to pidFile and waits until the process exits or
// timeout. It never sends SIGKILL: callers must not use kill as drain.
func StopPIDFile(ctx context.Context, pidFile string, timeout time.Duration) error {
	pid, err := readPIDFile(pidFile)
	if err != nil {
		return err
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	if !pidAlive(pid) {
		return nil
	}
	if err := p.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("signal SIGTERM pid %d: %w", pid, err)
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for pidAlive(pid) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("process %d did not exit within %s after SIGTERM", pid, timeout)
		case <-ticker.C:
		}
	}
	return nil
}
