package jepaplugin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode"
)

// EmbeddingDim 是 jepa-server 的固定向量维度（与 profiles schema / jepa.cpp 契约一致）。
const EmbeddingDim = 384

// maxResponseBytes 是响应体读取上限（384 维 JSON 约 6~10KB；防异常大响应打爆内存）。
const maxResponseBytes = 4 << 20

// ErrorKind 是插件错误分类，映射 HTTP 响应码与 error.code。
type ErrorKind string

const (
	ErrValidation  ErrorKind = "jepa_validation_failed"
	ErrUnreachable ErrorKind = "jepa_unreachable"
	ErrTimeout     ErrorKind = "jepa_timeout"
	ErrNon2xx      ErrorKind = "jepa_upstream_error"
	ErrBadResponse ErrorKind = "jepa_bad_response"
	ErrDimension   ErrorKind = "jepa_dimension_mismatch"
)

// Error 是插件对外错误的统一形态：分类 + 可读文案（不泄漏内部堆栈）。
type Error struct {
	Kind    ErrorKind
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

func newErr(kind ErrorKind, msg string) *Error {
	return &Error{Kind: kind, Message: msg}
}

// KindOf 提取错误分类；非插件错误返回空串。
func KindOf(err error) ErrorKind {
	var je *Error
	if errors.As(err, &je) {
		return je.Kind
	}
	return ""
}

// Doer 是可注入的 HTTP 执行接口（*http.Client 天然满足；单测可注入假 Doer）。
type Doer interface {
	Do(req *http.Request) (*http.Response, error)
}

// Client 是 jepa-server 的最小客户端（只读健康 + 嵌入；无持久状态）。
type Client struct {
	Endpoint string
	Timeout  time.Duration
	doer     Doer
}

// NewClient 按合法配置构造客户端（默认用带超时的 *http.Client）。
func NewClient(cfg Config) *Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Client{
		Endpoint: NormalizeEndpoint(cfg.Endpoint),
		Timeout:  timeout,
		doer:     &http.Client{Timeout: timeout},
	}
}

// NewClientWithDoer 构造注入自定义 Doer 的客户端（单测用假 Doer 测超时/不可达分类）。
func NewClientWithDoer(cfg Config, doer Doer) *Client {
	c := NewClient(cfg)
	if doer != nil {
		c.doer = doer
	}
	return c
}

// Health 是 /health 的摘要。
type Health struct {
	Status   string `json:"status"`
	Model    string `json:"model"`
	EmbedDim int    `json:"embed_dim"`
	Backend  string `json:"backend"`
}

// EmbedResult 是一次图像嵌入的结果（完整 384 维 float 向量）。
type EmbedResult struct {
	Vector    []float32
	Dimension int
}

// Health 调用 GET /health 并返回摘要；非 2xx/非法 JSON/缺字段都返回带分类的错误。
func (c *Client) Health(ctx context.Context) (*Health, error) {
	var raw map[string]any
	if err := c.doJSON(ctx, http.MethodGet, "/health", nil, &raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, newErr(ErrBadResponse, "JEPA 响应形状不对：顶层不是 JSON 对象")
	}
	h := &Health{}
	if v, ok := raw["status"].(string); ok {
		h.Status = v
	}
	if h.Status == "" {
		return nil, newErr(ErrBadResponse, "JEPA 响应形状不对：缺少 status 字段")
	}
	if v, ok := raw["model"].(string); ok {
		h.Model = v
	}
	if v, ok := raw["backend"].(string); ok {
		h.Backend = v
	}
	if v, ok := raw["embed_dim"].(float64); ok {
		h.EmbedDim = int(v)
	}
	if h.EmbedDim < 0 {
		return nil, newErr(ErrBadResponse, "JEPA 响应形状不对：embed_dim 非法")
	}
	return h, nil
}

// EmbedBase64 调用 POST /v1/embeddings（{"input":{"b64":...}}），校验维度必须为 384。
func (c *Client) EmbedBase64(ctx context.Context, b64 string) (*EmbedResult, error) {
	clean := strings.TrimSpace(b64)
	if clean == "" {
		return nil, newErr(ErrValidation, "base64 不能为空")
	}
	payload := map[string]any{
		"input": map[string]any{"b64": clean},
	}
	var out struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/v1/embeddings", payload, &out); err != nil {
		return nil, err
	}
	if len(out.Data) == 0 || len(out.Data[0].Embedding) == 0 {
		return nil, newErr(ErrBadResponse, "JEPA 响应形状不对：缺少 data[0].embedding")
	}
	vec := out.Data[0].Embedding
	if len(vec) != EmbeddingDim {
		return nil, newErr(ErrDimension, fmt.Sprintf("JEPA 向量维度不符：期望 %d，实际 %d", EmbeddingDim, len(vec)))
	}
	for _, v := range vec {
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, newErr(ErrBadResponse, "JEPA 向量包含非法数值（NaN/Inf）")
		}
	}
	return &EmbedResult{Vector: vec, Dimension: len(vec)}, nil
}

// EmbedFile 读取本地图片（二进制安全）→ Base64 → EmbedBase64。
func (c *Client) EmbedFile(ctx context.Context, path string) (*EmbedResult, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return nil, newErr(ErrValidation, "path 不能为空")
	}
	info, err := os.Stat(p)
	if err != nil {
		return nil, newErr(ErrValidation, "图片文件不存在："+p)
	}
	if info.IsDir() {
		return nil, newErr(ErrValidation, "路径不是普通文件："+p)
	}
	if info.Size() == 0 {
		return nil, newErr(ErrValidation, "图片文件为空："+p)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, newErr(ErrValidation, "读取图片失败："+err.Error())
	}
	return c.EmbedBase64(ctx, base64.StdEncoding.EncodeToString(data))
}

// Similarity 计算两张本地图片的余弦相似度（0~1，保留 6 位）。
func (c *Client) Similarity(ctx context.Context, pathA, pathB string) (float64, error) {
	a, err := c.EmbedFile(ctx, pathA)
	if err != nil {
		return 0, fmt.Errorf("图A: %w", err)
	}
	b, err := c.EmbedFile(ctx, pathB)
	if err != nil {
		return 0, fmt.Errorf("图B: %w", err)
	}
	sim, err := Cosine(a.Vector, b.Vector)
	if err != nil {
		return 0, fmt.Errorf("相似度计算: %w", err)
	}
	return sim, nil
}

// Cosine 计算余弦相似度并按 0~1 口径截断（负相关按 0 计），四舍五入到 6 位小数。
// 任一向量全零返回 0；长度不等/为空返回 ErrDimension/ErrValidation。
func Cosine(a, b []float32) (float64, error) {
	if len(a) == 0 || len(b) == 0 {
		return 0, newErr(ErrValidation, "向量不能为空")
	}
	if len(a) != len(b) {
		return 0, newErr(ErrDimension, fmt.Sprintf("向量维度不一致：%d vs %d", len(a), len(b)))
	}
	var dot, na, nb float64
	for i := range a {
		x, y := float64(a[i]), float64(b[i])
		dot += x * y
		na += x * x
		nb += y * y
	}
	if na <= 0 || nb <= 0 {
		return 0, nil
	}
	v := dot / (math.Sqrt(na) * math.Sqrt(nb))
	if v < 0 {
		v = 0
	}
	if v > 1 {
		v = 1
	}
	return math.Round(v*1e6) / 1e6, nil
}

// NormalizeBase64 去掉空白并校验标准 Base64（缺失填充也接受，但只清理不重编码）。
func NormalizeBase64(raw string) (string, error) {
	var b strings.Builder
	for _, r := range raw {
		if !unicode.IsSpace(r) {
			b.WriteRune(r)
		}
	}
	clean := b.String()
	if clean == "" {
		return "", newErr(ErrValidation, "base64 不能为空")
	}
	if _, err := base64.StdEncoding.DecodeString(clean); err != nil {
		if _, err2 := base64.RawStdEncoding.DecodeString(clean); err2 != nil {
			return "", newErr(ErrValidation, "base64 非法："+err.Error())
		}
	}
	return clean, nil
}

// doJSON 发一次 JSON HTTP 请求并解析响应；错误一律转成 *Error 分类。
func (c *Client) doJSON(ctx context.Context, method, path string, reqBody any, out any) error {
	if c == nil {
		return newErr(ErrUnreachable, "JEPA 客户端未初始化")
	}
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()

	var body io.Reader
	if reqBody != nil {
		payload, err := json.Marshal(reqBody)
		if err != nil {
			return newErr(ErrValidation, "请求体序列化失败："+err.Error())
		}
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Endpoint+path, body)
	if err != nil {
		return newErr(ErrValidation, "构造 JEPA 请求失败："+err.Error())
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	doer := c.doer
	if doer == nil {
		doer = &http.Client{Timeout: c.Timeout}
	}
	resp, err := doer.Do(req)
	if err != nil {
		if isTimeoutErr(err) {
			return newErr(ErrTimeout, "JEPA 服务请求超时："+err.Error())
		}
		return newErr(ErrUnreachable, "JEPA 服务不可达："+err.Error())
	}
	defer resp.Body.Close()

	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if rerr != nil {
		if isTimeoutErr(rerr) {
			return newErr(ErrTimeout, "读取 JEPA 响应超时："+rerr.Error())
		}
		return newErr(ErrUnreachable, "读取 JEPA 响应失败："+rerr.Error())
	}
	if len(raw) > maxResponseBytes {
		return newErr(ErrBadResponse, "JEPA 响应过大，已拒绝解析")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &Error{
			Kind:    ErrNon2xx,
			Status:  resp.StatusCode,
			Message: fmt.Sprintf("JEPA 服务返回非 2xx（HTTP %d）", resp.StatusCode),
		}
	}
	if out != nil {
		dec := json.NewDecoder(bytes.NewReader(raw))
		if derr := dec.Decode(out); derr != nil {
			return newErr(ErrBadResponse, "JEPA 响应不是合法 JSON 或形状不对："+derr.Error())
		}
	}
	return nil
}

func isTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "timeout") || strings.Contains(msg, "timed out") || strings.Contains(msg, "超时")
}
