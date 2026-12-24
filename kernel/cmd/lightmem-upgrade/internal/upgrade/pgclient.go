package upgrade

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// PGConn 是一次 PostgreSQL 连接身份（仅在内存中使用；绝不写日志/落盘/进 argv）。
type PGConn struct {
	Host     string
	Port     int
	User     string
	Database string
	Password string
}

// String 返回不含口令的可读标识。
func (c PGConn) String() string {
	return fmt.Sprintf("%s@%s:%d/%s", c.User, c.Host, c.Port, c.Database)
}

// PGConnFromTarget 构造应用（lightmem_app 等价）连接。
func PGConnFromTarget(t *Target) (PGConn, error) {
	if t == nil || t.PG == nil {
		return PGConn{}, fmt.Errorf("target has no pg configuration")
	}
	if t.PG.Host == "" || t.PG.Port <= 0 || t.PG.User == "" || t.PG.Database == "" {
		return PGConn{}, fmt.Errorf("target pg configuration is incomplete")
	}
	if t.PG.Password == "" {
		return PGConn{}, fmt.Errorf("target pg password is empty")
	}
	return PGConn{Host: t.PG.Host, Port: t.PG.Port, User: t.PG.User, Database: t.PG.Database, Password: t.PG.Password}, nil
}

// PGAdminConnFromTarget 构造 superuser 连接（用于 scratch DB 恢复演练）。
func PGAdminConnFromTarget(t *Target) (PGConn, error) {
	if t == nil || t.PG == nil {
		return PGConn{}, fmt.Errorf("target has no pg configuration")
	}
	user := t.PG.SuperUser
	if user == "" {
		user = "postgres"
	}
	if t.PG.SuperPassword == "" {
		return PGConn{}, fmt.Errorf("pg superuser credentials unavailable (super secrets file %q missing or empty): isolated restore drill blocked", t.PG.SuperSecretsFile)
	}
	return PGConn{Host: t.PG.Host, Port: t.PG.Port, User: user, Database: "postgres", Password: t.PG.SuperPassword}, nil
}

// PGClient 抽象 PG 操作：真实实现走 pg_dump/psql/pg_restore，测试用 fake。
type PGClient interface {
	Ping(ctx context.Context, c PGConn) error
	QueryScalar(ctx context.Context, c PGConn, query string) (string, error)
	Exec(ctx context.Context, c PGConn, stmt string) error
	Dump(ctx context.Context, c PGConn, outPath string) error
	Restore(ctx context.Context, c PGConn, dumpPath string) error
	ToolVersions(ctx context.Context) (string, error)
}

// execPGClient 通过外部二进制与 PGPASSFILE（0600 临时文件）完成所有 PG 操作，
// 口令永不出现在 argv、日志或错误信息里。
type execPGClient struct {
	Timeout time.Duration
}

// NewExecPGClient 返回基于 psql/pg_dump/pg_restore 的真实 PG 客户端。
func NewExecPGClient() PGClient { return &execPGClient{Timeout: 10 * time.Minute} }

func pgpassEscape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `:`, `\:`)
	return s
}

func (e *execPGClient) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	t := e.Timeout
	if t <= 0 {
		t = 10 * time.Minute
	}
	return context.WithTimeout(ctx, t)
}

// run 执行 PG 工具并注入 PGPASSFILE。connArgs 只含 -h/-p/-U/-d（无口令）。
func (e *execPGClient) run(ctx context.Context, c PGConn, exe string, extraArgs []string) (string, error) {
	if c.Password == "" {
		return "", fmt.Errorf("%s: empty password refused", exe)
	}
	dir, err := os.MkdirTemp("", "lm-upg-pgpass-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	passFile := filepath.Join(dir, "pgpass")
	line := pgpassEscape(c.Host) + ":" + strconv.Itoa(c.Port) + ":" + pgpassEscape(c.Database) + ":" + pgpassEscape(c.User) + ":" + pgpassEscape(c.Password) + "\n"
	if err := os.WriteFile(passFile, []byte(line), 0o600); err != nil {
		return "", err
	}
	cctx, cancel := e.withTimeout(ctx)
	defer cancel()
	args := append([]string{"-h", c.Host, "-p", strconv.Itoa(c.Port), "-U", c.User, "-d", c.Database}, extraArgs...)
	cmd := exec.CommandContext(cctx, exe, args...)
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "PGPASSFILE=") || strings.HasPrefix(kv, "PGPASSWORD=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "PGPASSFILE="+passFile)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		msg = redactPGMessage(msg, c.Password)
		if msg == "" {
			msg = err.Error()
		}
		return string(out), fmt.Errorf("%s (%s) failed: %s", exe, c.String(), msg)
	}
	return string(out), nil
}

// redactPGMessage 兜底：即使工具误把口令（原文或 pgpass 转义形式）回显进 stderr 也绝不外泄。
func redactPGMessage(msg, password string) string {
	if password != "" {
		msg = strings.ReplaceAll(msg, password, "***")
		msg = strings.ReplaceAll(msg, pgpassEscape(password), "***")
	}
	return msg
}

func (e *execPGClient) Ping(ctx context.Context, c PGConn) error {
	v, err := e.QueryScalar(ctx, c, "SELECT 1")
	if err != nil {
		return err
	}
	if strings.TrimSpace(v) != "1" {
		return fmt.Errorf("pg ping unexpected result %q", v)
	}
	return nil
}

func (e *execPGClient) QueryScalar(ctx context.Context, c PGConn, query string) (string, error) {
	out, err := e.run(ctx, c, "psql", []string{"-X", "-q", "-tA", "-v", "ON_ERROR_STOP=1", "--no-password", "-c", query})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func (e *execPGClient) Exec(ctx context.Context, c PGConn, stmt string) error {
	_, err := e.run(ctx, c, "psql", []string{"-X", "-q", "-v", "ON_ERROR_STOP=1", "--no-password", "-c", stmt})
	return err
}

func (e *execPGClient) Dump(ctx context.Context, c PGConn, outPath string) error {
	if outPath == "" {
		return fmt.Errorf("pg_dump: empty output path")
	}
	_, err := e.run(ctx, c, "pg_dump", []string{"--no-password", "-Fc", "-f", outPath})
	return err
}

func (e *execPGClient) Restore(ctx context.Context, c PGConn, dumpPath string) error {
	if dumpPath == "" {
		return fmt.Errorf("pg_restore: empty dump path")
	}
	_, err := e.run(ctx, c, "pg_restore", []string{"--no-password", "--no-owner", "--no-privileges", "--exit-on-error", dumpPath})
	return err
}

func (e *execPGClient) ToolVersions(ctx context.Context) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var parts []string
	for _, exe := range []string{"psql", "pg_dump", "pg_restore"} {
		out, err := exec.CommandContext(cctx, exe, "--version").Output()
		if err != nil {
			return "", fmt.Errorf("required postgres tool %s unavailable: %w", exe, err)
		}
		parts = append(parts, strings.TrimSpace(string(out)))
	}
	return strings.Join(parts, "; "), nil
}
