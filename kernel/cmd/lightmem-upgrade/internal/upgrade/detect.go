package upgrade

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// 与 integrations/lims-088-rc.d/lightmem 脚本里的默认值保持一致的识别常量。
// 这些只是「rc.conf 未显式设置时 rc.d 实际会用的默认值」，不是写死部署；
// 显式配置（env > rc.conf > rc.d 默认）永远优先生效。
const (
	defaultChdir      = "/usr/local/lightmem"
	defaultService    = "lightmem"
	defaultListen     = ":18443"
	defaultEmbedder   = "hash"
	defaultPgHost     = "10.0.10.10"
	defaultPgPort     = "5432"
	defaultPgUser     = "postgres"
	defaultPgDB       = "lims_dsh"
	defaultPgSecrets  = "/var/db/lightmem/pg_app.env"
	defaultPgSuperEnv = "/var/db/lightmem/pg_super.env"
	defaultPgWait     = "180"
	defaultTokensFile = "/usr/local/lightmem/agent-tokens.json"
	defaultPidFile    = "/var/run/lightmem/lightmem.pid"
	defaultLogPath    = "/var/log/lightmem.log"
	defaultMCPName    = "lightmem_mcp"
	defaultMCPListen  = ":18444"
	defaultMCPPidFile = "/var/run/lightmem/lightmem-mcp.pid"
	defaultMCPLogPath = "/var/log/lightmem-mcp.log"
)

// profileFile 是 kernel profile YAML 的最小只读结构（只取识别需要的字段）。
type profileFile struct {
	Profile        string `yaml:"profile"`
	StorageBackend string `yaml:"storage_backend"`
	Storage        struct {
		PG *struct {
			Host     string `yaml:"host"`
			Port     int    `yaml:"port"`
			User     string `yaml:"user"`
			Database string `yaml:"database"`
		} `yaml:"pg"`
		SQLite *struct {
			Path string `yaml:"path"`
		} `yaml:"sqlite"`
		Archive struct {
			Backend         string `yaml:"backend"`
			Path            string `yaml:"path"`
			Endpoint        string `yaml:"endpoint"`
			Bucket          string `yaml:"bucket"`
			Region          string `yaml:"region"`
			KeyPrefix       string `yaml:"key_prefix"`
			CredentialsFile string `yaml:"credentials_file"`
		} `yaml:"archive"`
	} `yaml:"storage"`
}

// realDetector 是只读的真实部署识别器：读 rc.conf/rc.conf.local、profile、tokens 文件、
// pidfile 与 healthz，never 写盘、never 输出口令。
type realDetector struct {
	// Getenv 默认 os.Getenv（LIMS_PG_* 环境变量优先，复刻内核 resolveSecrets 语义）。
	Getenv func(string) string
	// HTTPClient 用于只读探测 /healthz。
	HTTPClient *http.Client
	// SkipHTTP 为 true 时不做网络探测（纯文件 fixture 测试可用）。
	SkipHTTP bool
}

// NewRealDetector 返回默认真实部署识别器。
func NewRealDetector() Detector {
	return &realDetector{
		Getenv: os.Getenv,
		HTTPClient: &http.Client{
			Timeout: 800 * time.Millisecond,
		},
	}
}

func (d *realDetector) env(k string) string {
	if d != nil && d.Getenv != nil {
		return strings.TrimSpace(d.Getenv(k))
	}
	return strings.TrimSpace(os.Getenv(k))
}

func (d *realDetector) client() *http.Client {
	if d != nil && d.HTTPClient != nil {
		return d.HTTPClient
	}
	return &http.Client{Timeout: 800 * time.Millisecond}
}

// healthzEndpoint 把 listen 配置（":18443" / "127.0.0.1:18443" / "0.0.0.0:18443"）转成本机探测 URL。
func healthzEndpoint(listen string) string {
	l := strings.TrimSpace(listen)
	if l == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(l)
	if err != nil {
		return ""
	}
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz"
}

// probeHealthz 只读探测 /healthz，返回 (是否收到 lightmem 健康响应, version)。
func (d *realDetector) probeHealthz(ctx context.Context, listen string) (bool, string, error) {
	if d.SkipHTTP {
		return false, "", nil
	}
	u := healthzEndpoint(listen)
	if u == "" {
		return false, "", fmt.Errorf("cannot derive healthz url from listen %q", listen)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, "", err
	}
	resp, err := d.client().Do(req)
	if err != nil {
		return false, "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		return false, "", fmt.Errorf("healthz status %d", resp.StatusCode)
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return false, "", fmt.Errorf("healthz response is not a JSON object")
	}
	// lightmem 的 /healthz 至少含 status 字段；否则可能是同端口的其它服务（歧义 → 不认）。
	if _, ok := payload["status"]; !ok {
		return false, "", fmt.Errorf("healthz response does not look like lightmem")
	}
	v, _ := payload["version"].(string)
	return true, v, nil
}

// Detect 只读识别真实部署；未知布局/歧义一律报错（fail-closed）。
func (d *realDetector) Detect(ctx context.Context, req DetectRequest) (*Target, error) {
	root := strings.TrimSpace(req.Root)
	if root == "" {
		root = "/"
	}
	root = filepath.Clean(root)
	if !isDir(root) {
		return nil, fmt.Errorf("root %q does not exist", root)
	}

	rc, err := LoadRCConf(root)
	if err != nil {
		return nil, fmt.Errorf("detect: %w", err)
	}
	get := func(k, def string) string {
		if v, ok := rc[k]; ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		return def
	}

	en := get("lightmem_enable", "")
	if !truthy(en) {
		return nil, fmt.Errorf("detect: lightmem_enable is %q (not enabled); refusing unknown layout", en)
	}

	serviceName := get("lightmem_name", defaultService)
	if !validShellName(serviceName) {
		return nil, fmt.Errorf("detect: invalid lightmem_name %q", serviceName)
	}

	chdirRaw := get("lightmem_chdir", defaultChdir)
	prefix, err := hostPath(root, chdirRaw)
	if err != nil {
		return nil, fmt.Errorf("detect: lightmem_chdir: %w", err)
	}
	if prefix == root {
		return nil, fmt.Errorf("detect: lightmem_chdir must not be filesystem root")
	}
	if !isDir(prefix) {
		return nil, fmt.Errorf("detect: install prefix %s does not exist", prefix)
	}

	var warnings []string

	binaryRaw := get("lightmem_binary", strings.TrimRight(chdirRaw, "/")+"/lightmem-kernel")
	binaryPath, err := hostPath(root, binaryRaw)
	if err != nil {
		return nil, fmt.Errorf("detect: lightmem_binary: %w", err)
	}
	if fi, err := os.Stat(binaryPath); err != nil || fi.IsDir() {
		return nil, fmt.Errorf("detect: kernel binary %s missing or not a regular file", binaryPath)
	}

	profileRaw := get("lightmem_profile", strings.TrimRight(chdirRaw, "/")+"/profiles/lims-family.profile.yaml")
	if strings.TrimSpace(req.ProfileOverride) != "" {
		profileRaw = strings.TrimSpace(req.ProfileOverride)
	}
	profilePath, err := hostPath(root, profileRaw)
	if err != nil {
		return nil, fmt.Errorf("detect: lightmem_profile: %w", err)
	}
	profileBytes, err := os.ReadFile(profilePath)
	if err != nil {
		return nil, fmt.Errorf("detect: read profile %s: %w", profilePath, err)
	}
	var prof profileFile
	if err := yaml.Unmarshal(profileBytes, &prof); err != nil {
		return nil, fmt.Errorf("detect: parse profile %s: %w", profilePath, err)
	}
	backend := strings.TrimSpace(prof.StorageBackend)
	if backend == "" {
		return nil, fmt.Errorf("detect: profile %s has empty storage_backend", profilePath)
	}

	rcScript := filepath.Join(root, "usr", "local", "etc", "rc.d", serviceName)
	if fi, err := os.Stat(rcScript); err != nil || fi.IsDir() {
		return nil, fmt.Errorf("detect: rc.d script %s missing (unknown layout)", rcScript)
	}

	listen := get("lightmem_listen", defaultListen)
	if _, _, err := net.SplitHostPort(listen); err != nil {
		return nil, fmt.Errorf("detect: invalid lightmem_listen %q", listen)
	}
	embedder := get("lightmem_embedder", defaultEmbedder)
	logPath := get("lightmem_log", defaultLogPath)
	pidFileRaw := get("lightmem_pidfile", defaultPidFile)
	pidFile, err := hostPath(root, pidFileRaw)
	if err != nil {
		// pidfile 不在 root 下不算致命：仅忽略进程探测。
		warnings = append(warnings, fmt.Sprintf("pidfile %q outside root ignored", pidFileRaw))
		pidFile = ""
	}

	t := &Target{
		Root:          root,
		InstallPrefix: prefix,
		ServiceName:   serviceName,
		ServiceUser:   get("lightmem_user", "workbuddy"),
		BinaryPath:    binaryPath,
		ProfilePath:   profilePath,
		Listen:        listen,
		Embedder:      embedder,
		Backend:       backend,
		RcConfPath:    filepath.Join(root, "etc", "rc.conf"),
		RcScriptPath:  rcScript,
		PidFile:       pidFile,
		LogPath:       logPath,
	}

	// --- tokens 文件：只读 key 名称作为 token 原值用于脱敏，不输出。
	tokensRaw := get("lightmem_tokens_file", strings.TrimRight(chdirRaw, "/")+"/agent-tokens.json")
	tokensPath, err := hostPath(root, tokensRaw)
	if err != nil {
		return nil, fmt.Errorf("detect: lightmem_tokens_file: %w", err)
	}
	t.TokensFile = tokensPath
	if data, err := os.ReadFile(tokensPath); err == nil {
		var doc map[string]any
		if jerr := json.Unmarshal(data, &doc); jerr != nil {
			return nil, fmt.Errorf("detect: tokens file %s is not a JSON object: %w", tokensPath, jerr)
		}
		keys := make([]string, 0, len(doc))
		for k := range doc {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			t.TokenValues = append(t.TokenValues, k)
			if s, ok := doc[k].(string); ok && s != "" {
				t.TokenValues = append(t.TokenValues, s)
			}
		}
	} else if os.IsNotExist(err) {
		warnings = append(warnings, fmt.Sprintf("tokens file %s does not exist", tokensPath))
	} else {
		return nil, fmt.Errorf("detect: read tokens file %s: %w", tokensPath, err)
	}

	// --- 后端识别：PG 优先级 env > rc.conf 显式 > rc.d 默认（复刻 rc.d 导出 + 内核 resolveSecrets）。
	switch {
	case strings.HasPrefix(backend, "pgvector"):
		pick := func(envKey, rcKey, def string) string {
			if v := d.env(envKey); v != "" {
				return v
			}
			if v := get(rcKey, ""); v != "" {
				return v
			}
			return def
		}
		host := pick("LIMS_PG_HOST", "lightmem_pg_host", defaultPgHost)
		portStr := pick("LIMS_PG_PORT", "lightmem_pg_port", defaultPgPort)
		port, err := parsePort(portStr)
		if err != nil {
			return nil, fmt.Errorf("detect: pg port: %w", err)
		}
		user := pick("LIMS_PG_USER", "lightmem_pg_user", defaultPgUser)
		db := pick("LIMS_PG_DB", "lightmem_pg_db", defaultPgDB)
		secretsRaw := get("lightmem_pg_secrets", defaultPgSecrets)
		secretsFile, err := hostPath(root, secretsRaw)
		if err != nil {
			return nil, fmt.Errorf("detect: lightmem_pg_secrets: %w", err)
		}
		pass, err := ReadSecretEnvFile(secretsFile, "LIMS_PG_PASSWORD")
		if err != nil {
			return nil, fmt.Errorf("detect: read pg secrets %s: %w", secretsFile, err)
		}
		if pass == "" {
			return nil, fmt.Errorf("detect: pg secrets file %s has no LIMS_PG_PASSWORD", secretsFile)
		}
		superRaw := get("lightmem_pg_super_secrets", defaultPgSuperEnv)
		superFile, err := hostPath(root, superRaw)
		if err != nil {
			superFile = ""
		}
		superUser := d.env("LIMS_PG_SUPERUSER")
		if superUser == "" {
			superUser = get("lightmem_pg_super_user", "postgres")
		}
		var superPass string
		if superFile != "" {
			if sp, serr := ReadSecretEnvFile(superFile, "PGPASSWORD", "LIGHTMEM_PG_PASSWORD"); serr == nil {
				superPass = sp
			}
		}
		if superPass == "" {
			warnings = append(warnings, fmt.Sprintf("pg superuser secret missing (%s): isolated restore drill will be blocked", superFile))
		}
		t.PG = &PGTarget{
			Host:             host,
			Port:             port,
			User:             user,
			Database:         db,
			SecretsFile:      secretsFile,
			SuperSecretsFile: superFile,
			SuperUser:        superUser,
			Password:         pass,
			SuperPassword:    superPass,
		}
		// 记录 profile 与 rc.d 默认是否被覆盖（可审计但不含凭据）。
		if prof.Storage.PG != nil {
			// profile 的值仅在 rc.conf 未显式配置且非默认时才有参考意义；这里只做一致性告警。
			if prof.Storage.PG.Database != "" && prof.Storage.PG.Database != db {
				warnings = append(warnings, fmt.Sprintf("profile storage.pg.database=%q overridden by effective database %q", prof.Storage.PG.Database, db))
			}
		}
	case strings.HasPrefix(backend, "sqlite"):
		if prof.Storage.SQLite == nil || strings.TrimSpace(prof.Storage.SQLite.Path) == "" {
			return nil, fmt.Errorf("detect: sqlite backend requires storage.sqlite.path in %s", profilePath)
		}
		raw := strings.TrimSpace(prof.Storage.SQLite.Path)
		low := strings.ToLower(raw)
		if low == ":memory:" || strings.HasPrefix(low, "file::memory:") || strings.Contains(low, "mode=memory") {
			return nil, fmt.Errorf("detect: sqlite path %q is in-memory; refusing to back up a non-persistent database", raw)
		}
		resolved := resolveUnderBase(chdirRaw, raw)
		sqlitePath, err := hostPath(root, resolved)
		if err != nil {
			return nil, fmt.Errorf("detect: sqlite path %q: %w", raw, err)
		}
		if fi, err := os.Stat(sqlitePath); err != nil || fi.IsDir() {
			return nil, fmt.Errorf("detect: sqlite database %s missing or not a regular file", sqlitePath)
		}
		t.SQLite = &SQLiteTarget{Path: sqlitePath}
	default:
		return nil, fmt.Errorf("detect: unsupported storage_backend %q (want pgvector* or sqlite*)", backend)
	}

	// --- 归档后端：local 且 wired 才 tar；minio 配置有效且非离线时由备份阶段 SigV4 上传；
	// 其余后端/显式离线/配置无效明确 BLOCKED（不 tar 冒充对象存储备份）。
	ar := prof.Storage.Archive
	t.Archive = ArchiveTarget{
		Backend:   strings.TrimSpace(ar.Backend),
		Endpoint:  strings.TrimSpace(ar.Endpoint),
		Bucket:    strings.TrimSpace(ar.Bucket),
		Region:    strings.TrimSpace(ar.Region),
		KeyPrefix: strings.TrimSpace(ar.KeyPrefix),
	}
	if p := strings.TrimSpace(ar.Path); p != "" {
		resolved := resolveUnderBase(chdirRaw, p)
		ap, err := hostPath(root, resolved)
		if err != nil {
			return nil, fmt.Errorf("detect: archive path %q: %w", p, err)
		}
		t.Archive.Path = ap
	}
	if cf := strings.TrimSpace(ar.CredentialsFile); cf != "" {
		resolved := resolveUnderBase(chdirRaw, cf)
		cp, err := hostPath(root, resolved)
		if err != nil {
			return nil, fmt.Errorf("detect: archive credentials_file %q: %w", cf, err)
		}
		t.Archive.CredentialsFile = cp
	}
	if t.Archive.Backend == "" || t.Archive.Backend == "local" {
		if t.Archive.Path == "" {
			t.Archive.Wired = false
			warnings = append(warnings, "local archive path not configured: archive data is not covered")
		} else if isDir(t.Archive.Path) {
			t.Archive.Wired = true
		} else {
			t.Archive.Wired = false
			warnings = append(warnings, fmt.Sprintf("local archive path %s does not exist yet: nothing to back up", t.Archive.Path))
		}
	} else {
		if t.Archive.Path != "" {
			return nil, fmt.Errorf("detect: archive backend %q with local path %q is ambiguous/unsupported; refusing", t.Archive.Backend, t.Archive.Path)
		}
		if strings.EqualFold(t.Archive.Backend, archiveBackendMinio) {
			// 显式离线：保持原 BLOCKED 语义，不做任何远端探测/上传。
			offline := truthy(d.env(archiveEnvOffline)) || truthy(d.env("LIGHTMEM_ARCHIVE_OFFLINE"))
			switch {
			case offline:
				t.Archive.Offline = true
				t.Archive.Wired = false
				warnings = append(warnings, fmt.Sprintf("archive backend %q is offline (LIMS_ARCHIVE_OFFLINE): remote archive backup is BLOCKED; local tar never substitutes remote object storage", t.Archive.Backend))
			case validateMinioArchiveConfig(t.Archive.Endpoint, t.Archive.Bucket) != "":
				t.Archive.Wired = false
				warnings = append(warnings, fmt.Sprintf("archive backend %q misconfigured (%s): remote archive backup is BLOCKED", t.Archive.Backend, validateMinioArchiveConfig(t.Archive.Endpoint, t.Archive.Bucket)))
			default:
				t.Archive.Wired = true
				t.Archive.Remote = true
			}
		} else {
			t.Archive.Wired = false
			warnings = append(warnings, fmt.Sprintf("archive backend %q (endpoint=%s bucket=%s) is not supported: remote archive backup is BLOCKED (kernel does not wire refstore without archive.path)", t.Archive.Backend, t.Archive.Endpoint, t.Archive.Bucket))
		}
		// 保持原 backend 名，不伪装成 local。
	}
	if t.SQLite != nil {
		if t.Archive.Path != "" && (t.Archive.Backend == "" || t.Archive.Backend == "local") {
			t.SQLite.ArchivePath = t.Archive.Path
		}
	}

	// --- 能力开关（显式 rc.conf 键 → 白名单能力名；不做任意字符串拼接）。
	if truthy(get("lightmem_task_canvas", "")) {
		t.Abilities = append(t.Abilities, AbilityTaskCanvas)
	}
	if truthy(get("lightmem_loadout_budget", "")) {
		t.Abilities = append(t.Abilities, AbilityLoadoutBudget)
	}
	sort.Strings(t.Abilities)

	// --- MCP 服务（可选）。
	if truthy(get("lightmem_mcp_enable", "")) {
		mcpName := get("lightmem_mcp_name", defaultMCPName)
		if !validShellName(mcpName) {
			return nil, fmt.Errorf("detect: invalid lightmem_mcp_name %q", mcpName)
		}
		mcpScript := filepath.Join(root, "usr", "local", "etc", "rc.d", mcpName)
		mcpScriptInstalled := fileExists(mcpScript)
		mcpBinRaw := get("lightmem_mcp_binary", strings.TrimRight(chdirRaw, "/")+"/lightmem-mcp")
		mcpBin, err := hostPath(root, mcpBinRaw)
		if err != nil {
			return nil, fmt.Errorf("detect: lightmem_mcp_binary: %w", err)
		}
		mcpTokensRaw := get("lightmem_mcp_tokens_file", strings.TrimRight(chdirRaw, "/")+"/agent-tokens.json")
		mcpTokens, err := hostPath(root, mcpTokensRaw)
		if err != nil {
			return nil, fmt.Errorf("detect: lightmem_mcp_tokens_file: %w", err)
		}
		mcpPidRaw := get("lightmem_mcp_pidfile", defaultMCPPidFile)
		mcpPidPath, _ := hostPath(root, mcpPidRaw)
		pid, alive := readPidFile(mcpPidPath)
		m := &MCPTarget{
			Installed:     fileExists(mcpBin) && mcpScriptInstalled,
			Running:       alive,
			BinaryPath:    mcpBin,
			RcScriptPath:  mcpScript,
			Listen:        get("lightmem_mcp_listen", defaultMCPListen),
			PIDFile:       mcpPidPath,
			RestBase:      get("lightmem_mcp_rest_base", "http://127.0.0.1:18443"),
			RequireAuth:   truthy(get("lightmem_mcp_require_auth", "NO")),
			RequireAuthIn: get("lightmem_mcp_require_auth", "NO"),
			TokensFile:    mcpTokens,
			PID:           pid,
		}
		if fi, err := os.Stat(mcpBin); err == nil && !fi.IsDir() {
			if sha, _, serr := SHA256File(mcpBin); serr == nil {
				m.BinarySHA256 = sha
			}
		}
		if mcpScriptInstalled {
			if sha, _, serr := SHA256File(mcpScript); serr == nil {
				m.RcScriptSHA = sha
			}
		}
		if !m.Installed {
			warnings = append(warnings, "lightmem_mcp_enable=YES but binary/rc.d script is missing")
		}
		t.MCP = m
	}

	// --- 内核进程状态与版本（只读）。
	if t.PidFile != "" {
		if pid, alive := readPidFile(t.PidFile); alive {
			t.PID = pid
			t.Running = true
		}
	}
	// 仅在 pidfile 进程存活时才探测 /healthz（避免把同端口上的其它服务误认成 lightmem）。
	var version string
	if t.Running {
		healthy, v, herr := d.probeHealthz(ctx, listen)
		switch {
		case healthy:
			version = v
		case herr != nil:
			warnings = append(warnings, fmt.Sprintf("healthz probe failed: %v", herr))
		default:
			warnings = append(warnings, "healthz response does not look like lightmem")
		}
	}

	t.Warnings = warnings
	t.Digest = BuildStateDigest(t, rc)
	t.Digest.Version = version
	return t, nil
}

// readPidFile 读取 pidfile 并判断进程是否存活。
func readPidFile(path string) (int, bool) {
	if path == "" {
		return 0, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		return 0, false
	}
	if !pidAlive(pid) {
		return pid, false
	}
	return pid, true
}

// BuildStateDigest 根据已识别的 Target 与 rc.conf 计算可审计摘要（无凭据）。
func BuildStateDigest(t *Target, rc map[string]string) StateDigest {
	d := StateDigest{
		Version:      t.Digest.Version,
		BinaryPath:   t.BinaryPath,
		ProfilePath:  t.ProfilePath,
		RcScriptPath: t.RcScriptPath,
		RcConfPath:   t.RcConfPath,
		Abilities:    sortedCopy(t.Abilities),
		Listen:       t.Listen,
		Backend:      t.Backend,
	}
	if t.Backend != "" {
		d.Backend = t.Backend
		if t.PG != nil {
			d.DataIdentity = fmt.Sprintf("pg:%s:%d/%s", t.PG.Host, t.PG.Port, t.PG.Database)
		} else if t.SQLite != nil {
			d.DataIdentity = "sqlite:" + t.SQLite.Path
		}
	}
	if fi, err := os.Stat(t.BinaryPath); err == nil && !fi.IsDir() {
		d.BinaryMode = fileModeString(fi.Mode())
		d.BinarySize = fi.Size()
		if sha, _, serr := SHA256File(t.BinaryPath); serr == nil {
			d.BinarySHA256 = sha
		}
	}
	if sha, _, err := SHA256File(t.ProfilePath); err == nil {
		d.ProfileSHA256 = sha
	}
	if t.RcScriptPath != "" {
		if sha, _, err := SHA256File(t.RcScriptPath); err == nil {
			d.RcScriptSHA256 = sha
		}
	}
	if rc != nil {
		d.RcConfManagedSHA256 = ManagedRCConfDigest(rc)
	}
	if t.TokensFile != "" {
		if sha, _, err := SHA256File(t.TokensFile); err == nil {
			d.TokensSHA256 = sha
		}
	}
	if t.MCP != nil {
		d.MCPBinarySHA256 = t.MCP.BinarySHA256
		d.MCPScriptSHA256 = t.MCP.RcScriptSHA
	}
	return d
}
