package upgrade

import (
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Redactor 负责日志/报告/错误消息的脱敏：
//   - 规则替换 password / token / secret / authorization / bearer / pgpassword 形态的值；
//   - 精确替换运行期登记过的真实凭据值（来自 secrets / token 文件）。
//
// 任何写进 manifest / report / 日志的文本都必须过 Redactor。
type Redactor struct {
	mu      sync.RWMutex
	secrets []string
}

// NewRedactor 创建空 Redactor。
func NewRedactor() *Redactor { return &Redactor{} }

// AddSecret 登记一个真实敏感值（长度过短或空白则忽略，避免误伤普通文本）。
func (r *Redactor) AddSecret(v string) {
	v = strings.TrimSpace(v)
	if len(v) < 6 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, x := range r.secrets {
		if x == v {
			return
		}
	}
	r.secrets = append(r.secrets, v)
	sort.Slice(r.secrets, func(i, j int) bool { return len(r.secrets[i]) > len(r.secrets[j]) })
}

var (
	reJSONSecret   = regexp.MustCompile(`(?i)"(password|passwd|pwd|token|secret|authorization|pgpassword|api[_-]?key|lims_pg_password|lims_agent_tokens)"\s*:\s*"[^"]*"`)
	reAuthHeader   = regexp.MustCompile(`(?i)\bauthorization\s*[:=]\s*(?:bearer|basic|token)\s+[^\s,;]+`)
	reBearer       = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{4,}`)
	reAssignSecret = regexp.MustCompile(`(?i)\b(password|passwd|pwd|token|secret|authorization|pgpassword|api[_-]?key|lims_pg_password|lims_agent_tokens)\b(\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s,;]+)`)
	reTokenKey     = regexp.MustCompile(`\bt-[A-Za-z0-9._-]{6,}\b`)
)

// Redact 对一段文本做规则脱敏 + 敏感值精确替换（幂等）。
func (r *Redactor) Redact(s string) string {
	if s == "" {
		return s
	}
	if r != nil {
		r.mu.RLock()
		secrets := append([]string(nil), r.secrets...)
		r.mu.RUnlock()
		for _, sec := range secrets {
			if strings.Contains(s, sec) {
				s = strings.ReplaceAll(s, sec, "[REDACTED]")
			}
		}
	}
	// 1) JSON 形态的 "key":"value"
	s = reJSONSecret.ReplaceAllString(s, `"$1":"[REDACTED]"`)
	// 2) Authorization 头（含 bearer/basic/token scheme）
	s = reAuthHeader.ReplaceAllString(s, "Authorization: [REDACTED]")
	// 3) 裸 Bearer token
	s = reBearer.ReplaceAllString(s, "Bearer [REDACTED]")
	// 4) key=value / key: value 形态
	s = reAssignSecret.ReplaceAllStringFunc(s, func(m string) string {
		loc := reAssignSecret.FindStringSubmatchIndex(m)
		if loc == nil {
			return m
		}
		key := m[loc[2]:loc[3]]
		sep := m[loc[4]:loc[5]]
		val := m[loc[6]:loc[7]]
		if strings.Trim(val, `"'`) == "[REDACTED]" {
			return m
		}
		return key + sep + "[REDACTED]"
	})
	// 5) 游离的 t-xxxx token
	s = reTokenKey.ReplaceAllString(s, "[REDACTED]")
	return s
}

func (r *Redactor) redactErr(err error) string {
	if err == nil {
		return ""
	}
	return r.Redact(err.Error())
}

// RedactBytes 对字节串脱敏。
func (r *Redactor) RedactBytes(b []byte) []byte { return []byte(r.Redact(string(b))) }

// RedactMap 返回脱敏后的字符串映射副本。
func (r *Redactor) RedactMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = r.Redact(v)
	}
	return out
}

// RedactingWriter 包一层 io.Writer，写入前做脱敏（用于日志文件/终端）。
type RedactingWriter struct {
	W io.Writer
	R *Redactor
}

// Write 实现 io.Writer。
func (w *RedactingWriter) Write(p []byte) (int, error) {
	if w.R == nil {
		return w.W.Write(p)
	}
	if _, err := w.W.Write(w.R.RedactBytes(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// RedactingLogger 把格式化日志脱敏后写入 W（可为 nil）。
type RedactingLogger struct {
	W  io.Writer
	R  *Redactor
	Mu sync.Mutex
}

// Printf 写一行脱敏日志。
func (l *RedactingLogger) Printf(format string, args ...any) {
	if l == nil || l.W == nil {
		return
	}
	msg := format
	if len(args) > 0 {
		msg = fmt.Sprintf(format, args...)
	}
	if l.R != nil {
		msg = l.R.Redact(msg)
	}
	l.Mu.Lock()
	defer l.Mu.Unlock()
	_, _ = io.WriteString(l.W, msg+"\n")
}
