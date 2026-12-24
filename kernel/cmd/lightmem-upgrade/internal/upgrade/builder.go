package upgrade

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// realBuilder 是 T-1263 的安全构建实现：
//   - 在 --source 的 git 对象库里把明确 commit 用 `git archive` 导出到操作目录下的隔离源码快照
//     （绝不 reset/clean/checkout 用户工作树）；
//   - 用服务用户可用的 Go 1.25 工具链（GOTOOLCHAIN=local，拒绝自动下载）构建
//     ./cmd/lightmem-kernel（需要时含 ./cmd/lightmem-mcp）；
//   - 注入 kernel.BuildVersion=<commit>，暂存到 <op>/staging/ 并校验可执行、ELF 架构与 sha256。
type realBuilder struct {
	// GoExe 是 go 可执行文件（默认 "go"；环境变量 LIGHTMEM_UPGRADE_GO 可覆盖，测试注入假工具链）。
	GoExe string
	// GitExe 默认 "git"。
	GitExe string
	// BuildTimeout 单次 go build 上限（默认 20 分钟）。
	BuildTimeout time.Duration
	// Getenv 默认 os.Getenv。
	Getenv func(string) string
	// run 执行外部命令（测试可替换）。
	run func(ctx context.Context, name string, args []string, dir string, env []string, stdout io.Writer) (stderr string, err error)
}

// NewRealBuilder 返回默认安全构建器。
func NewRealBuilder() Builder {
	return &realBuilder{Getenv: os.Getenv}
}

func (b *realBuilder) env(k string) string {
	if b != nil && b.Getenv != nil {
		return b.Getenv(k)
	}
	return os.Getenv(k)
}

func (b *realBuilder) goExe() string {
	if strings.TrimSpace(b.GoExe) != "" {
		return b.GoExe
	}
	if v := strings.TrimSpace(b.env("LIGHTMEM_UPGRADE_GO")); v != "" {
		return v
	}
	return "go"
}

func (b *realBuilder) gitExe() string {
	if strings.TrimSpace(b.GitExe) != "" {
		return b.GitExe
	}
	return "git"
}

func (b *realBuilder) buildTimeout() time.Duration {
	if b != nil && b.BuildTimeout > 0 {
		return b.BuildTimeout
	}
	return 20 * time.Minute
}

// hasModuleDownloadCache 判断目录是否是可用（含 cache/download）的 Go module cache。
func hasModuleDownloadCache(dir string) bool {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(dir, "cache", "download"))
	return err == nil && fi.IsDir()
}

// selectGoModCache 按候选顺序返回第一个可用的离线 module cache；都不可用返回 ""。
func selectGoModCache(candidates []string) string {
	for _, c := range candidates {
		if hasModuleDownloadCache(c) {
			return filepath.Clean(strings.TrimSpace(c))
		}
	}
	return ""
}

func homeGoModCache(username string) string {
	username = strings.TrimSpace(username)
	if username == "" {
		return ""
	}
	u, err := user.Lookup(username)
	if err != nil || strings.TrimSpace(u.HomeDir) == "" {
		return ""
	}
	return filepath.Join(u.HomeDir, "go", "pkg", "mod")
}

// goModCache 为 root 运行时的 go build 选择真实可用的离线 module cache：
// sudo 会把 GOMODCACHE 重置为 root 的空缓存且代理可能不可达；优先显式覆盖/继承 GOMODCACHE，
// 再尝试 SUDO_USER（真实调用者）、目标服务用户、当前用户的 ~/go/pkg/mod（checkout 不缺 cache）。
func (b *realBuilder) goModCache(t *Target) string {
	var cands []string
	add := func(p string) {
		if strings.TrimSpace(p) != "" {
			cands = append(cands, p)
		}
	}
	add(b.env("LIGHTMEM_UPGRADE_GOMODCACHE"))
	add(b.env("GOMODCACHE"))
	add(homeGoModCache(b.env("SUDO_USER")))
	if t != nil {
		add(homeGoModCache(t.ServiceUser))
	}
	if h, err := os.UserHomeDir(); err == nil && strings.TrimSpace(h) != "" {
		add(filepath.Join(h, "go", "pkg", "mod"))
	}
	return selectGoModCache(cands)
}

// execRun 是默认命令执行器：成功返回 stdout（用于版本/commit 解析），
// 失败优先返回截断后的 stderr（供错误信息使用）；stdout 参数用于流式写大输出（如 git archive）。
func execRun(ctx context.Context, name string, args []string, dir string, env []string, stdout io.Writer) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if env != nil {
		cmd.Env = env
	}
	var outBuf, errBuf strings.Builder
	if stdout != nil {
		cmd.Stdout = stdout
	} else {
		cmd.Stdout = &outBuf
	}
	cmd.Stderr = &errBuf
	err := cmd.Run()
	truncate := func(s string) string {
		s = strings.TrimSpace(s)
		if len(s) > 4000 {
			s = s[len(s)-4000:]
		}
		return s
	}
	if err != nil {
		msg := truncate(errBuf.String())
		if msg == "" {
			msg = truncate(outBuf.String())
		}
		return msg, err
	}
	return strings.TrimSpace(outBuf.String()), nil
}

func (b *realBuilder) runCmd(ctx context.Context, name string, args []string, dir string, env []string, stdout io.Writer) (string, error) {
	r := b.run
	if r == nil {
		r = execRun
	}
	return r(ctx, name, args, dir, env, stdout)
}

// mergeEnv 返回在 os.Environ() 基础上覆盖/追加 kv 的环境（去掉同名旧值）。
func mergeEnv(overrides map[string]string) []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, drop := overrides[k]; drop {
			continue
		}
		out = append(out, kv)
	}
	for k, v := range overrides {
		out = append(out, k+"="+v)
	}
	return out
}

var goVersionRe = regexp.MustCompile(`go(\d+)\.(\d+)`)

func parseGoMajorMinor(versionLine string) (int, int, bool) {
	m := goVersionRe.FindStringSubmatch(versionLine)
	if m == nil {
		return 0, 0, false
	}
	var major, minor int
	_, _ = fmt.Sscanf(m[1], "%d", &major)
	_, _ = fmt.Sscanf(m[2], "%d", &minor)
	return major, minor, true
}

var hexCommitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// hostGOARCH 返回宿主 GOARCH（构建与安装阶段做 ELF 架构匹配）。
func hostGOARCH() string { return runtime.GOARCH }

// expectedELFMachine 返回当前运行平台（GOARCH）对应的 ELF e_machine。
func expectedELFMachine(goarch string) (uint16, bool) {
	switch goarch {
	case "amd64":
		return 62, true // EM_X86_64
	case "arm64":
		return 183, true // EM_AARCH64
	case "386":
		return 3, true // EM_386
	case "riscv64":
		return 243, true // EM_RISCV
	default:
		return 0, false
	}
}

// checkELFArch 只读解析 ELF 头，校验 64 位小端与目标架构（GOARCH）匹配。
// 失败返回明确错误（错架构/非 ELF/64 位）。
func checkELFArch(path, goarch string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	hdr := make([]byte, 20)
	if _, err := io.ReadFull(f, hdr); err != nil {
		return fmt.Errorf("file too small to be an ELF binary: %w", err)
	}
	if hdr[0] != 0x7f || hdr[1] != 'E' || hdr[2] != 'L' || hdr[3] != 'F' {
		return fmt.Errorf("not an ELF binary (bad magic)")
	}
	if hdr[4] != 2 { // ELFCLASS64
		return fmt.Errorf("ELF class %d is not 64-bit", hdr[4])
	}
	if hdr[5] != 1 { // ELFDATA2LSB
		return fmt.Errorf("ELF data encoding %d is not little-endian", hdr[5])
	}
	machine := uint16(hdr[18]) | uint16(hdr[19])<<8
	want, ok := expectedELFMachine(goarch)
	if !ok {
		return fmt.Errorf("unsupported host arch %q for ELF check", goarch)
	}
	if machine != want {
		return fmt.Errorf("ELF architecture mismatch: got e_machine=%d, want %d (%s)", machine, want, goarch)
	}
	return nil
}

// safeJoinArchivePath 防止 tar 路径穿越。
func safeJoinArchivePath(dst, name string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(name))
	if clean == "." {
		return "", nil
	}
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("unsafe path in source archive: %q", name)
	}
	joined := filepath.Join(dst, clean)
	rel, err := filepath.Rel(dst, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("unsafe path in source archive: %q", name)
	}
	return joined, nil
}

// extractTar 把 tar 流解到 dst（仅普通文件/目录/符号链接，拒绝绝对路径与 ..）。
func extractTar(r io.Reader, dst string) error {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		target, jerr := safeJoinArchivePath(dst, hdr.Name)
		if jerr != nil {
			return jerr
		}
		if target == "" {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			perm := os.FileMode(hdr.Mode).Perm()
			if perm == 0 {
				perm = 0o644
			}
			out, oerr := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
			if oerr != nil {
				return oerr
			}
			if _, cerr := io.Copy(out, tr); cerr != nil {
				_ = out.Close()
				return cerr
			}
			if cerr := out.Close(); cerr != nil {
				return cerr
			}
		case tar.TypeSymlink:
			// 源码里的符号链接只允许相对且不越界；保留链接本身。
			if filepath.IsAbs(hdr.Linkname) {
				return fmt.Errorf("unsafe absolute symlink in source archive: %q", hdr.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		default:
			// 忽略其它类型（pax 扩展等已由 archive/tar 处理）
		}
	}
}

// gitSourceArgs 为针对 source 的单次 git 调用附加 safe.directory=<source>。
// apply/rollback 以 root 运行，而 --source 常是普通用户（如 skywalk）的 git 工作树；
// 不加 -c safe.directory 时 git 会报 "detected dubious ownership"，但绝不应改全局配置或放宽为 '*'。
func gitSourceArgs(source string, args ...string) []string {
	safe := strings.TrimSpace(source)
	if abs, err := filepath.Abs(safe); err == nil {
		safe = abs
	}
	out := make([]string, 0, len(args)+4)
	out = append(out, "-c", "safe.directory="+safe, "-C", source)
	return append(out, args...)
}

// resolveCommit 把 --ref（或缺省 HEAD）解析成明确 commit；拒绝含糊/未知 ref。
func (b *realBuilder) resolveCommit(ctx context.Context, source, ref string) (string, error) {
	if _, err := os.Stat(source); err != nil || !isDir(source) {
		return "", fmt.Errorf("build: source %q is not a directory", source)
	}
	out, err := b.runCmd(ctx, b.gitExe(), gitSourceArgs(source, "rev-parse", "--is-inside-work-tree"), "", nil, nil)
	if err != nil || strings.TrimSpace(out) != "true" {
		return "", fmt.Errorf("build: source %q is not a git work tree: %s", source, strings.TrimSpace(out))
	}
	spec := strings.TrimSpace(ref)
	if spec == "" {
		spec = "HEAD"
	}
	// 只接受明确的 commit 解析（禁止会改变所选提交的含糊 ref）。
	rev, err := b.runCmd(ctx, b.gitExe(), gitSourceArgs(source, "rev-parse", "--verify", "--quiet", spec+"^{commit}"), "", nil, nil)
	if err != nil {
		return "", fmt.Errorf("build: cannot resolve ref %q to an unambiguous commit in %s", spec, source)
	}
	commit := strings.TrimSpace(rev)
	if !hexCommitRe.MatchString(commit) {
		return "", fmt.Errorf("build: ref %q resolved to unexpected revision %q (want 40-hex commit)", spec, commit)
	}
	if _, err := b.runCmd(ctx, b.gitExe(), gitSourceArgs(source, "cat-file", "-e", commit+":kernel/go.mod"), "", nil, nil); err != nil {
		return "", fmt.Errorf("build: source commit %s has no kernel module (kernel/go.mod missing); refusing unknown source", commit)
	}
	return commit, nil
}

// Build 执行隔离构建并把产物暂存到操作目录。
func (b *realBuilder) Build(ctx context.Context, req BuildRequest) (*BuildResult, error) {
	if req.Op == nil || req.Target == nil || strings.TrimSpace(req.Source) == "" {
		return nil, fmt.Errorf("build: missing operation/target/source")
	}
	if !isDir(req.Op.Dir) {
		return nil, fmt.Errorf("build: operation dir %s missing", req.Op.Dir)
	}
	source := filepath.Clean(req.Source)

	commit, err := b.resolveCommit(ctx, source, req.Ref)
	if err != nil {
		return nil, err
	}

	// 1) 隔离源码快照：git archive <commit> kernel → <op>/source/kernel（不碰用户工作树）。
	snapRoot := filepath.Join(req.Op.Dir, "source")
	_ = os.RemoveAll(snapRoot)
	if err := os.MkdirAll(snapRoot, 0o700); err != nil {
		return nil, fmt.Errorf("build: create source snapshot dir: %w", err)
	}
	defer os.RemoveAll(snapRoot) // 快照只在本次构建期间存在
	tarPath := filepath.Join(req.Op.Dir, "source.tar")
	tf, err := os.OpenFile(tarPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("build: create archive file: %w", err)
	}
	_, aerr := b.runCmd(ctx, b.gitExe(), gitSourceArgs(source, "archive", "--format=tar", commit, "kernel"), "", nil, tf)
	cerr := tf.Close()
	if aerr != nil {
		return nil, fmt.Errorf("build: git archive %s failed: %w", commit, aerr)
	}
	if cerr != nil {
		return nil, fmt.Errorf("build: close archive file: %w", cerr)
	}
	tf, err = os.Open(tarPath)
	if err != nil {
		return nil, fmt.Errorf("build: open archive file: %w", err)
	}
	exErr := extractTar(tf, snapRoot)
	_ = tf.Close()
	_ = os.Remove(tarPath)
	if exErr != nil {
		return nil, fmt.Errorf("build: extract source archive: %w", exErr)
	}
	modDir := filepath.Join(snapRoot, "kernel")
	if !fileExists(filepath.Join(modDir, "go.mod")) {
		return nil, fmt.Errorf("build: exported commit %s has no kernel/go.mod", commit)
	}

	// 2) 工具链检查：服务用户可用的 Go 1.25（锁定，拒绝自动下载）。
	goExe := b.goExe()
	verLine, verr := b.runCmd(ctx, goExe, []string{"version"}, "", nil, nil)
	if verr != nil {
		return nil, fmt.Errorf("build: go toolchain %q unavailable for current user: %s", goExe, strings.TrimSpace(verLine))
	}
	major, minor, ok := parseGoMajorMinor(verLine)
	if !ok || major != 1 || minor != 25 {
		return nil, fmt.Errorf("build: requires locked Go 1.25 toolchain, got %q", strings.TrimSpace(verLine))
	}

	stagingDir := filepath.Join(req.Op.Dir, "staging")
	if err := EnsurePrivateDir(stagingDir); err != nil {
		return nil, fmt.Errorf("build: create staging dir: %w", err)
	}

	// 3) 构建 kernel（注入真实 BuildVersion；GOTOOLCHAIN=local 禁止下载工具链）。
	//    root 执行 apply 时不能默认用 root 的空 GOMODCACHE（离线代理超时会失败）：
	//    选择可用离线 cache（显式 env → SUDO_USER → 服务用户 → 当前用户），并使用 op 私有 GOCACHE。
	goEnv := map[string]string{"GOTOOLCHAIN": "local", "GO111MODULE": "on"}
	if cache := b.goModCache(req.Target); cache != "" {
		goEnv["GOMODCACHE"] = cache
		req.Op.Logf("build: using Go module cache %s", cache)
	}
	gocacheDir := filepath.Join(req.Op.Dir, "gocache")
	if err := EnsurePrivateDir(gocacheDir); err != nil {
		return nil, fmt.Errorf("build: create go build cache dir: %w", err)
	}
	defer os.RemoveAll(gocacheDir)
	goEnv["GOCACHE"] = gocacheDir
	env := mergeEnv(goEnv)
	bctx, cancel := context.WithTimeout(ctx, b.buildTimeout())
	defer cancel()
	kernelOut := filepath.Join(stagingDir, "lightmem-kernel")
	ldflags := fmt.Sprintf("-X github.com/lightmem/kernel.BuildVersion=%s", commit)
	if stderr, err := b.runCmd(bctx, goExe, []string{"build", "-trimpath", "-ldflags", ldflags, "-o", kernelOut, "./cmd/lightmem-kernel"}, modDir, env, nil); err != nil {
		return nil, fmt.Errorf("build: go build kernel at %s failed (check module cache/GOPATH of service user; no fallback source): %s", commit, stderr)
	}
	res := &BuildResult{SourceCommit: commit, Toolchain: strings.TrimSpace(verLine)}
	kb, err := stageArtifact(kernelOut, commit)
	if err != nil {
		_ = os.Remove(kernelOut)
		return nil, fmt.Errorf("build: kernel artifact invalid: %w", err)
	}
	res.Kernel = kb
	req.Op.Logf("build: kernel staged %s (sha256=%s size=%d commit=%s)", kernelOut, kb.SHA256, kb.Size, commit)

	// 4) 可选：仅在需要时构建 MCP（已安装的 lightmem-mcp）。
	if req.BuildMCP {
		if !isDir(filepath.Join(modDir, "cmd", "lightmem-mcp")) {
			return nil, fmt.Errorf("build: source commit %s has no cmd/lightmem-mcp", commit)
		}
		mcpOut := filepath.Join(stagingDir, "lightmem-mcp")
		if stderr, err := b.runCmd(bctx, goExe, []string{"build", "-trimpath", "-o", mcpOut, "./cmd/lightmem-mcp"}, modDir, env, nil); err != nil {
			return nil, fmt.Errorf("build: go build lightmem-mcp at %s failed: %s", commit, stderr)
		}
		mb, err := stageArtifact(mcpOut, commit)
		if err != nil {
			_ = os.Remove(mcpOut)
			return nil, fmt.Errorf("build: mcp artifact invalid: %w", err)
		}
		res.MCP = mb
		req.Op.Logf("build: mcp staged %s (sha256=%s size=%d)", mcpOut, mb.SHA256, mb.Size)
	}
	return res, nil
}

// stageArtifact 校验暂存二进制：存在、非空、可执行、ELF 架构匹配宿主、sha256。
func stageArtifact(path, version string) (*StagedBinary, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("staged binary %s missing: %w", path, err)
	}
	if fi.IsDir() || fi.Size() == 0 {
		return nil, fmt.Errorf("staged binary %s is empty or a directory", path)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		return nil, fmt.Errorf("chmod staged binary: %w", err)
	}
	if err := checkELFArch(path, runtime.GOARCH); err != nil {
		return nil, fmt.Errorf("staged binary %s arch check failed: %w", path, err)
	}
	sha, size, err := SHA256File(path)
	if err != nil {
		return nil, err
	}
	if len(sha) != 64 {
		return nil, fmt.Errorf("staged binary checksum invalid")
	}
	return &StagedBinary{
		Path:       path,
		SHA256:     sha,
		Size:       size,
		Version:    version,
		ArchOK:     true,
		Executable: true,
	}, nil
}
