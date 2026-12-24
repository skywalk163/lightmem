// Package jepaplugin 实现 lightmem 的可选 JEPA 视觉插件（默认关）。
//
// 插件只做三件事：查同机 jepa-server 健康、把本地图片/Base64 图片转成 384 维向量、
// 算两张图的余弦相似度。所有能力由显式配置开启（profile plugins.jepa.enabled、
// LIGHTMEM_PLUGIN_JEPA=1 或 -plugin-jepa），关闭时不注册路由、不创建 HTTP 客户端、
// 不读取端点配置，对既有服务零行为变化。
package jepaplugin

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// DefaultEndpoint 是 jepa-server 的默认同机地址（仅回环，无鉴权）。
	DefaultEndpoint = "http://127.0.0.1:8080"
	// DefaultTimeout 是默认请求超时（10~15s 区间的 12s）。
	DefaultTimeout = 12 * time.Second
	// MaxTimeout 是配置允许的最大超时。
	MaxTimeout = 5 * time.Minute

	// EnvEnabled / EnvEndpoint / EnvTimeoutMS 是等价环境变量（LIGHTMEM_* 命名）。
	EnvEnabled  = "LIGHTMEM_PLUGIN_JEPA"
	EnvEndpoint = "LIGHTMEM_JEPA_ENDPOINT"
	EnvTimeout  = "LIGHTMEM_JEPA_TIMEOUT_MS"
)

// Config 是 JEPA 插件运行配置。
type Config struct {
	Enabled  bool
	Endpoint string
	Timeout  time.Duration
}

// DefaultConfig 返回默认值：关闭、同机 8080、12s 超时。
func DefaultConfig() Config {
	return Config{
		Enabled:  false,
		Endpoint: DefaultEndpoint,
		Timeout:  DefaultTimeout,
	}
}

type rawProfile struct {
	Plugins struct {
		JEPA struct {
			Enabled   bool   `yaml:"enabled"`
			Endpoint  string `yaml:"endpoint"`
			TimeoutMS *int   `yaml:"timeout_ms"`
		} `yaml:"jepa"`
	} `yaml:"plugins"`
}

// LoadConfig 从 profile YAML 的 plugins.jepa 段与环境变量装配配置。
//
// 优先级：profile < 环境变量（显式启动参数由调用方在之后覆盖）。
// 关闭时（enabled=false 且未用环境变量开启）直接返回，不读取/校验端点配置，
// 保证「关闭时零行为变化、不读端点配置」。
func LoadConfig(profilePath string, env func(string) string) (Config, error) {
	if env == nil {
		env = os.Getenv
	}
	cfg := DefaultConfig()
	if strings.TrimSpace(profilePath) != "" {
		raw, err := os.ReadFile(profilePath)
		if err != nil {
			return cfg, fmt.Errorf("load jepa profile: %w", err)
		}
		var p rawProfile
		if err := yaml.Unmarshal(raw, &p); err != nil {
			return cfg, fmt.Errorf("parse jepa profile %s: %w", profilePath, err)
		}
		cfg.Enabled = p.Plugins.JEPA.Enabled
		if v := strings.TrimSpace(p.Plugins.JEPA.Endpoint); v != "" {
			cfg.Endpoint = v
		}
		if p.Plugins.JEPA.TimeoutMS != nil {
			cfg.Timeout = time.Duration(*p.Plugins.JEPA.TimeoutMS) * time.Millisecond
		}
	}
	if v := strings.TrimSpace(env(EnvEnabled)); v != "" {
		b, err := parseBoolish(v)
		if err != nil {
			return cfg, fmt.Errorf("invalid %s=%q: want 1/0/true/false/on/off", EnvEnabled, v)
		}
		cfg.Enabled = b
	}
	if !cfg.Enabled {
		return cfg, nil
	}
	// 只有开启时才读取端点/超时环境变量与做合法性校验。
	if v := strings.TrimSpace(env(EnvEndpoint)); v != "" {
		cfg.Endpoint = v
	}
	if v := strings.TrimSpace(env(EnvTimeout)); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return cfg, fmt.Errorf("invalid %s=%q: want positive integer milliseconds", EnvTimeout, v)
		}
		cfg.Timeout = time.Duration(n) * time.Millisecond
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// Validate 校验已启用配置的合法性：端点必须是 http/https 且带主机名；超时在 (0, MaxTimeout]。
func (c *Config) Validate() error {
	ep := strings.TrimSpace(c.Endpoint)
	if ep == "" {
		return fmt.Errorf("jepa.endpoint 不能为空（默认 %s）", DefaultEndpoint)
	}
	u, err := url.Parse(ep)
	if err != nil {
		return fmt.Errorf("jepa.endpoint 非法：%v", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("jepa.endpoint 必须使用 http/https，当前为 %q", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("jepa.endpoint 缺少主机名：%q", ep)
	}
	if c.Timeout <= 0 {
		return fmt.Errorf("jepa.timeout_ms 必须为正数（默认 12000）")
	}
	if c.Timeout > MaxTimeout {
		return fmt.Errorf("jepa.timeout_ms 过大：%s（上限 %s）", c.Timeout, MaxTimeout)
	}
	return nil
}

// NormalizeEndpoint 去掉首尾空白与尾部斜杠，返回规范化端点。
func NormalizeEndpoint(endpoint string) string {
	ep := strings.TrimSpace(endpoint)
	for strings.HasSuffix(ep, "/") {
		ep = strings.TrimSuffix(ep, "/")
	}
	return ep
}

func parseBoolish(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "on", "yes", "enabled":
		return true, nil
	case "0", "false", "off", "no", "disabled":
		return false, nil
	default:
		return false, fmt.Errorf("not a bool")
	}
}
