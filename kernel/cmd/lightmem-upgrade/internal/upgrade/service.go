package upgrade

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ServiceRunner 以现有 rc.d 的服务管理语义执行 stop/start。
// 真实实现调用 FreeBSD `service <name> <action>`（service(8) 只认已安装的 rc.d 脚本）。
// 测试通过依赖注入替换，绝不在生产代码里用 kill -9 或 `|| true` 掩盖失败。
type ServiceRunner interface {
	Run(ctx context.Context, service, action string) (string, error)
}

type execServiceRunner struct {
	ServiceExe string
}

func (r execServiceRunner) Run(ctx context.Context, service, action string) (string, error) {
	exe := r.ServiceExe
	if exe == "" {
		exe = "service"
	}
	cmd := exec.CommandContext(ctx, exe, service, action)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		msg = clipDetail(msg)
		if msg != "" {
			return stdout.String(), fmt.Errorf("%s %s %s: %w: %s", exe, service, action, err, msg)
		}
		return stdout.String(), fmt.Errorf("%s %s %s: %w", exe, service, action, err)
	}
	return stdout.String(), nil
}

// RealService 是 ServiceManager 的真实实现：
//   - Stop：先调用 `service <name> stop`（rc.d 先 TERM supervisor，避免被 daemon -R 拉起抢端口），
//     再轮询确认旧 pid 已退出且监听端口已释放；
//   - Start：调用 `service <name> start`，再轮询确认新 pid 存活且监听端口已就绪；
//   - Running：读 rc.conf 对应的 pidfile 并探测进程存活。
//
// 所有轮询都有超时；失败返回带上下文的 error，不吞错、不 kill -9。
type RealService struct {
	Runner       ServiceRunner
	StopTimeout  time.Duration
	StartTimeout time.Duration
	PollInterval time.Duration

	// ProcAlive / PortOpen 默认使用 kill(pid,0) 与 TCP dial；仅供包内测试注入。
	ProcAlive func(pid int) bool
	PortOpen  func(addr string) bool
}

// NewRealService 返回默认的真实服务管理器。
func NewRealService() *RealService { return &RealService{} }

type serviceSpec struct {
	name    string
	pidFile string
	listen  string
	kernel  bool
}

func mcpServiceName(t *Target) string {
	if t == nil || t.MCP == nil || t.MCP.RcScriptPath == "" {
		return ""
	}
	base := filepath.Base(t.MCP.RcScriptPath)
	if base == "." || base == string(filepath.Separator) || base == "" {
		return ""
	}
	return base
}

func resolveServiceSpec(t *Target, service string) (serviceSpec, error) {
	if t == nil {
		return serviceSpec{}, errors.New("no deployment target")
	}
	kernelName := t.ServiceName
	if kernelName == "" {
		kernelName = "lightmem"
	}
	if service == "" || service == kernelName {
		return serviceSpec{name: kernelName, pidFile: t.PidFile, listen: t.Listen, kernel: true}, nil
	}
	if mcpName := mcpServiceName(t); mcpName != "" && service == mcpName {
		return serviceSpec{name: mcpName, pidFile: t.MCP.PIDFile, listen: t.MCP.Listen}, nil
	}
	return serviceSpec{}, fmt.Errorf("unknown service %q (known: %s)", service, strings.Join(knownServices(t), ", "))
}

func knownServices(t *Target) []string {
	names := []string{}
	if t != nil {
		if t.ServiceName != "" {
			names = append(names, t.ServiceName)
		} else {
			names = append(names, "lightmem")
		}
		if m := mcpServiceName(t); m != "" && !containsString(names, m) {
			names = append(names, m)
		}
	}
	return names
}

func parsePidFile(raw string) (int, error) {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return 0, errors.New("empty pidfile")
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("invalid pid %q", fields[0])
	}
	return pid, nil
}

func (s *RealService) runner() ServiceRunner {
	if s.Runner != nil {
		return s.Runner
	}
	return execServiceRunner{}
}

func (s *RealService) procAlive(pid int) bool {
	if s.ProcAlive != nil {
		return s.ProcAlive(pid)
	}
	return procAlive(pid)
}

func (s *RealService) timeoutOr(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func (s *RealService) pollInterval() time.Duration {
	if s.PollInterval > 0 {
		return s.PollInterval
	}
	return 250 * time.Millisecond
}

// listenAddr 把 ":18443" / "0.0.0.0:18443" / "127.0.0.1:18443" 归一到本机可探测地址。
func listenAddr(listen string) (string, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", listen, err)
	}
	if port == "" {
		return "", fmt.Errorf("invalid listen address %q: missing port", listen)
	}
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), nil
}

func (s *RealService) portOpen(listen string) bool {
	if strings.TrimSpace(listen) == "" {
		return false
	}
	addr, err := listenAddr(listen)
	if err != nil {
		return false
	}
	if s.PortOpen != nil {
		return s.PortOpen(addr)
	}
	conn, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// Running 返回 (是否存活, pid, error)；pidfile 不存在视为未运行。
func (s *RealService) Running(ctx context.Context, t *Target, service string) (bool, int, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, 0, err
		}
	}
	spec, err := resolveServiceSpec(t, service)
	if err != nil {
		return false, 0, err
	}
	if spec.pidFile == "" {
		return false, 0, fmt.Errorf("service %s has no configured pidfile", spec.name)
	}
	data, err := os.ReadFile(spec.pidFile)
	if errors.Is(err, os.ErrNotExist) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("read pidfile %s: %w", spec.pidFile, err)
	}
	pid, perr := parsePidFile(string(data))
	if perr != nil {
		return false, 0, fmt.Errorf("parse pidfile %s: %w", spec.pidFile, perr)
	}
	return s.procAlive(pid), pid, nil
}

func (s *RealService) waitStopped(ctx context.Context, spec serviceSpec, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	interval := s.pollInterval()
	var lastRunning bool
	var lastPID int
	var lastPort bool
	for {
		running, pid, rerr := s.runningSpec(ctx, spec)
		if rerr == nil {
			lastRunning = running
			lastPID = pid
		} else {
			lastRunning = true
		}
		lastPort = s.portOpen(spec.listen)
		if !lastRunning && !lastPort {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("service %s still running after stop: pid=%d alive=%v port=%s open=%v",
				spec.name, lastPID, lastRunning, spec.listen, lastPort)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for service %s to stop: %w", spec.name, ctx.Err())
		case <-time.After(interval):
		}
	}
}

func (s *RealService) waitReady(ctx context.Context, spec serviceSpec, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	interval := s.pollInterval()
	var lastRunning bool
	var lastPID int
	var lastPort bool
	for {
		running, pid, rerr := s.runningSpec(ctx, spec)
		if rerr == nil {
			lastRunning = running
			lastPID = pid
		}
		lastPort = s.portOpen(spec.listen)
		portOK := strings.TrimSpace(spec.listen) == "" || lastPort
		if lastRunning && portOK {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("service %s did not become ready: pid=%d alive=%v port=%s open=%v",
				spec.name, lastPID, lastRunning, spec.listen, lastPort)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for service %s to start: %w", spec.name, ctx.Err())
		case <-time.After(interval):
		}
	}
}

// runningSpec 与 Running 相同，但直接使用已解析的 serviceSpec（避免 refetch target 丢失 MCP 信息）。
func (s *RealService) runningSpec(ctx context.Context, spec serviceSpec) (bool, int, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, 0, err
		}
	}
	if spec.pidFile == "" {
		return false, 0, fmt.Errorf("service %s has no configured pidfile", spec.name)
	}
	data, err := os.ReadFile(spec.pidFile)
	if errors.Is(err, os.ErrNotExist) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("read pidfile %s: %w", spec.pidFile, err)
	}
	pid, perr := parsePidFile(string(data))
	if perr != nil {
		return false, 0, fmt.Errorf("parse pidfile %s: %w", spec.pidFile, perr)
	}
	return s.procAlive(pid), pid, nil
}

// Stop 受控停止服务：rc.d stop（先 TERM supervisor），然后等旧 pid 与监听端口都退出。
func (s *RealService) Stop(ctx context.Context, t *Target, service string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	spec, err := resolveServiceSpec(t, service)
	if err != nil {
		return err
	}
	timeout := s.timeoutOr(s.StopTimeout, 60*time.Second)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, err := s.runner().Run(runCtx, spec.name, "stop"); err != nil {
		return fmt.Errorf("stop service %s: %w", spec.name, err)
	}
	if err := s.waitStopped(ctx, spec, timeout); err != nil {
		return fmt.Errorf("stop service %s: %w", spec.name, err)
	}
	return nil
}

// Start 受控启动服务：rc.d start，然后等新 pid 存活且监听端口就绪。
func (s *RealService) Start(ctx context.Context, t *Target, service string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	spec, err := resolveServiceSpec(t, service)
	if err != nil {
		return err
	}
	timeout := s.timeoutOr(s.StartTimeout, 60*time.Second)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, err := s.runner().Run(runCtx, spec.name, "start"); err != nil {
		return fmt.Errorf("start service %s: %w", spec.name, err)
	}
	if err := s.waitReady(ctx, spec, timeout); err != nil {
		return fmt.Errorf("start service %s: %w", spec.name, err)
	}
	return nil
}
