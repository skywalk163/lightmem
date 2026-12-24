package jepaplugin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lightmem/kernel"
)

const maxRequestBytes = 32 << 20 // 32MiB：容纳较大图片的 base64 请求体

var (
	current   atomic.Pointer[Client]
	routeOnce sync.Once
)

// Enable 启用 JEPA 插件：校验配置 → 构造客户端 → 注册 /plugins/jepa/* 路由。
// 重复调用会替换客户端（测试/热更新用），但路由只向 kernel 注册一次。
func Enable(cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	current.Store(NewClient(cfg))
	routeOnce.Do(func() {
		kernel.RegisterRoutes(RegisterRoutes)
	})
	return nil
}

// Disable 停用插件（清空运行时客户端）；后续请求返回 404 jepa_disabled。
// 生产默认关闭时 Enable 从未调用，routeHooks 不含本插件，/plugins/jepa/* 直接由 mux 404。
func Disable() {
	current.Store(nil)
}

// Enabled 返回当前进程是否已启用插件客户端（测试/诊断用）。
func Enabled() bool {
	return current.Load() != nil
}

// RegisterRoutes 注册插件路由（供 kernel.RegisterRoutes / 测试 mux 调用）。
// 模式带方法前缀：GET /plugins/jepa/health、POST /plugins/jepa/embed、POST /plugins/jepa/similarity。
func RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /plugins/jepa/health", handleHealth)
	mux.HandleFunc("POST /plugins/jepa/embed", handleEmbed)
	mux.HandleFunc("POST /plugins/jepa/similarity", handleSimilarity)
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	c := activeClient(w)
	if c == nil {
		return
	}
	h, err := c.Health(r.Context())
	if err != nil {
		writePluginError(w, err)
		return
	}
	writePluginJSON(w, http.StatusOK, map[string]any{
		"status":    h.Status,
		"model":     h.Model,
		"embed_dim": h.EmbedDim,
		"backend":   h.Backend,
	})
}

type embedRequest struct {
	Path   string `json:"path"`
	Base64 string `json:"base64"`
}

func handleEmbed(w http.ResponseWriter, r *http.Request) {
	c := activeClient(w)
	if c == nil {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	var req embedRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writePluginJSON(w, http.StatusBadRequest, map[string]any{
			"error": "请求体不是合法 JSON：" + err.Error(),
			"code":  "jepa_bad_request",
		})
		return
	}
	path := strings.TrimSpace(req.Path)
	b64 := strings.TrimSpace(req.Base64)
	if path == "" && b64 == "" {
		writePluginError(w, newErr(ErrValidation, "path 或 base64 必须提供其一"))
		return
	}
	if path != "" && b64 != "" {
		writePluginError(w, newErr(ErrValidation, "path 与 base64 只能提供其一"))
		return
	}
	var res *EmbedResult
	var err error
	if path != "" {
		res, err = c.EmbedFile(r.Context(), path)
	} else {
		clean, nerr := NormalizeBase64(req.Base64)
		if nerr != nil {
			writePluginError(w, nerr)
			return
		}
		res, err = c.EmbedBase64(r.Context(), clean)
	}
	if err != nil {
		writePluginError(w, err)
		return
	}
	writePluginJSON(w, http.StatusOK, map[string]any{
		"dimension": res.Dimension,
		"encoding":  "array",
		"embedding": res.Vector,
	})
}

type similarityRequest struct {
	PathA string `json:"path_a"`
	PathB string `json:"path_b"`
}

func handleSimilarity(w http.ResponseWriter, r *http.Request) {
	c := activeClient(w)
	if c == nil {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var req similarityRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writePluginJSON(w, http.StatusBadRequest, map[string]any{
			"error": "请求体不是合法 JSON：" + err.Error(),
			"code":  "jepa_bad_request",
		})
		return
	}
	a := strings.TrimSpace(req.PathA)
	b := strings.TrimSpace(req.PathB)
	if a == "" || b == "" {
		writePluginError(w, newErr(ErrValidation, "path_a 与 path_b 均不能为空"))
		return
	}
	sim, err := c.Similarity(r.Context(), a, b)
	if err != nil {
		writePluginError(w, err)
		return
	}
	writePluginJSON(w, http.StatusOK, map[string]any{
		"similarity": sim,
		"range":      "0..1",
		"metric":     "cosine",
	})
}

func activeClient(w http.ResponseWriter) *Client {
	c := current.Load()
	if c == nil {
		writePluginJSON(w, http.StatusNotFound, map[string]any{
			"error": "JEPA 插件未启用",
			"code":  "jepa_disabled",
		})
		return nil
	}
	return c
}

func writePluginError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	code := string(KindOf(err))
	msg := err.Error()
	switch KindOf(err) {
	case ErrValidation:
		status = http.StatusUnprocessableEntity
	case ErrTimeout:
		status = http.StatusGatewayTimeout
	case ErrUnreachable:
		status = http.StatusServiceUnavailable
	case ErrNon2xx, ErrBadResponse, ErrDimension:
		status = http.StatusBadGateway
	default:
		code = "jepa_internal_error"
		msg = "JEPA 插件内部错误：" + err.Error()
	}
	writePluginJSON(w, status, map[string]any{
		"error": msg,
		"code":  code,
	})
}

func writePluginJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// FormatError 是给日志/MCP 用的稳定单行错误串。
func FormatError(err error) string {
	if err == nil {
		return ""
	}
	if k := KindOf(err); k != "" {
		return fmt.Sprintf("%s: %s", k, err.Error())
	}
	return err.Error()
}
