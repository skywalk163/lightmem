package upgrade

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// elfHeader 生成最小的 64 位小端 ELF 头（20+ 字节），供架构校验与假工具链使用。
func elfHeader(machine uint16) []byte {
	b := make([]byte, 64)
	copy(b, []byte{0x7f, 'E', 'L', 'F'})
	b[4] = 2  // ELFCLASS64
	b[5] = 1  // ELFDATA2LSB
	b[6] = 1  // EV_CURRENT
	b[7] = 9  // ELFOSABI_FREEBSD
	b[16] = 2 // ET_EXEC
	b[17] = 0
	b[18] = byte(machine & 0xff)
	b[19] = byte(machine >> 8)
	return b
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// makeSourceRepo 创建一个包含 kernel module（含 lightmem-kernel 与 lightmem-mcp）的最小 git 仓库。
func makeSourceRepo(t *testing.T) (dir string, head string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir = t.TempDir()
	write := func(rel, content string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("kernel/go.mod", "module github.com/lightmem/kernel\n\ngo 1.25.0\n")
	write("kernel/buildinfo.go", "package kernel\n\nvar BuildVersion = \"unknown\"\n")
	write("kernel/cmd/lightmem-kernel/main.go", "package main\n\nfunc main() {}\n")
	write("kernel/cmd/lightmem-mcp/main.go", "package main\n\nfunc main() {}\n")
	write("README.md", "fixture repo\n")
	runGit(t, dir, "init", "-q", "-b", "main")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "initial")
	head = runGit(t, dir, "rev-parse", "HEAD")
	return dir, head
}

type fakeGoOpts struct {
	version  string // 缺省 go1.25.14
	exitCode int    // build 失败退出码
	stderr   string // build 失败 stderr
	noOutput bool   // build 成功但不写产物
	machine  *uint16
	elfFile  string // 直接指定产物字节文件
}

// fakeGoToolchain 写一个假的 go 命令脚本（测试工具链），记录调用参数/env/cwd。
func fakeGoToolchain(t *testing.T, opts fakeGoOpts) (scriptPath, logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "go.log")
	elfPath := filepath.Join(dir, "fake-elf.bin")
	machine := uint16(0)
	if m, ok := expectedELFMachine(runtime.GOARCH); ok {
		machine = m
	}
	if opts.machine != nil {
		machine = *opts.machine
	}
	data := elfHeader(machine)
	if opts.elfFile != "" {
		b, err := os.ReadFile(opts.elfFile)
		if err != nil {
			t.Fatal(err)
		}
		data = b
	}
	if err := os.WriteFile(elfPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
	version := opts.version
	if version == "" {
		version = "go version go1.25.14 freebsd/amd64"
	}
	var sb strings.Builder
	sb.WriteString("#!/bin/sh\n")
	sb.WriteString("LOG=" + logPath + "\n")
	sb.WriteString("echo \"PWD=$(pwd)\" >> \"$LOG\"\n")
	sb.WriteString("echo \"ARGS=$*\" >> \"$LOG\"\n")
	sb.WriteString("echo \"GOTOOLCHAIN=$GOTOOLCHAIN\" >> \"$LOG\"\n")
	sb.WriteString("echo \"GOMODCACHE=${GOMODCACHE:-}\" >> \"$LOG\"\n")
	sb.WriteString("echo \"GOCACHE=${GOCACHE:-}\" >> \"$LOG\"\n")
	sb.WriteString("if [ \"$1\" = \"version\" ]; then echo '" + version + "'; exit 0; fi\n")
	sb.WriteString("if [ \"$1\" = \"build\" ]; then\n")
	if opts.exitCode != 0 {
		sb.WriteString("  echo '" + strings.ReplaceAll(opts.stderr, "'", "'\\''") + "' >&2\n")
		sb.WriteString("  exit " + itoa(opts.exitCode) + "\n")
	}
	sb.WriteString("  if [ -n \"$FAKE_GO_NO_OUTPUT\" ]; then exit 0; fi\n")
	sb.WriteString("  out=\"\"; prev=\"\"; for a in \"$@\"; do if [ \"$prev\" = \"-o\" ]; then out=\"$a\"; fi; prev=\"$a\"; done\n")
	sb.WriteString("  if [ -n \"$out\" ]; then cp \"" + elfPath + "\" \"$out\"; chmod 755 \"$out\"; fi\n")
	sb.WriteString("  exit 0\n")
	sb.WriteString("fi\n")
	sb.WriteString("exit 0\n")
	scriptPath = filepath.Join(dir, "go")
	if err := os.WriteFile(scriptPath, []byte(sb.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	if opts.noOutput {
		t.Setenv("FAKE_GO_NO_OUTPUT", "1")
	}
	return scriptPath, logPath
}

func newBuildOp(t *testing.T, root string) *Operation {
	t.Helper()
	dir := filepath.Join(StateRoot(root), testOpID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return &Operation{ID: testOpID, Root: root, Dir: dir, BackupDir: DefaultBackupDir(root)}
}

func TestRealBuilderBuildsIsolatedSnapshotAndInjectsVersion(t *testing.T) {
	repo, head := makeSourceRepo(t)
	// 弄脏用户工作树：修改已跟踪文件 + 新增未跟踪文件；构建不得 reset/clean/checkout。
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("dirty local edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	statusBefore := runGit(t, repo, "status", "--porcelain")

	goExe, logPath := fakeGoToolchain(t, fakeGoOpts{})
	t.Setenv("GOTOOLCHAIN", "auto") // 必须被强制覆盖为 local
	t.Setenv("LIGHTMEM_UPGRADE_GO", goExe)

	root := t.TempDir()
	op := newBuildOp(t, root)
	wantSnapshotDir := filepath.Join(op.Dir, "source", "kernel")
	if resolved, err := filepath.EvalSymlinks(op.Dir); err == nil {
		// macOS /var -> /private/var：pwd 给出物理路径，测试需比较同一形态。
		wantSnapshotDir = filepath.Join(resolved, "source", "kernel")
	}
	tgt := &Target{Root: root}
	res, err := NewRealBuilder().Build(context.Background(), BuildRequest{Op: op, Target: tgt, Source: repo})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if res.SourceCommit != head {
		t.Fatalf("source commit = %q want %q", res.SourceCommit, head)
	}
	if res.Kernel == nil || res.Kernel.Version != head || !res.Kernel.ArchOK || !res.Kernel.Executable {
		t.Fatalf("kernel build result unexpected: %+v", res.Kernel)
	}
	if res.MCP != nil {
		t.Fatalf("mcp must not be built unless BuildMCP requested: %+v", res.MCP)
	}
	sha, size, err := SHA256File(res.Kernel.Path)
	if err != nil || sha != res.Kernel.SHA256 || size != res.Kernel.Size || size == 0 {
		t.Fatalf("staged kernel checksum/size mismatch: sha=%s size=%d err=%v (%+v)", sha, size, err, res.Kernel)
	}
	if !strings.HasPrefix(res.Kernel.Path, filepath.Join(op.Dir, "staging")) {
		t.Fatalf("staged kernel not under op staging dir: %s", res.Kernel.Path)
	}
	fi, err := os.Stat(res.Kernel.Path)
	if err != nil || fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("staged kernel not executable: %v %v", fi, err)
	}
	logData, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read fake go log: %v", err)
	}
	log := string(logData)
	if !strings.Contains(log, "ARGS=build -trimpath -ldflags -X github.com/lightmem/kernel.BuildVersion="+head+" -o "+res.Kernel.Path+" ./cmd/lightmem-kernel") {
		t.Fatalf("go build args missing version injection/output:\n%s", log)
	}
	if !strings.Contains(log, "GOTOOLCHAIN=local") {
		t.Fatalf("GOTOOLCHAIN=local must be enforced:\n%s", log)
	}
	if strings.Contains(log, "PWD="+repo) || !strings.Contains(log, "PWD="+wantSnapshotDir) {
		t.Fatalf("build must run in isolated snapshot dir, not user worktree:\n%s", log)
	}
	// 快照在构建结束后清理；用户工作树原样保留。
	if _, err := os.Stat(filepath.Join(op.Dir, "source")); !os.IsNotExist(err) {
		t.Fatalf("source snapshot dir should be cleaned up after build")
	}
	statusAfter := runGit(t, repo, "status", "--porcelain")
	if statusAfter != statusBefore {
		t.Fatalf("user worktree changed by build:\nbefore=%q\nafter=%q", statusBefore, statusAfter)
	}
	b, err := os.ReadFile(filepath.Join(repo, "README.md"))
	if err != nil || string(b) != "dirty local edit\n" {
		t.Fatalf("dirty tracked file was touched: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(repo, "untracked.txt")); err != nil {
		t.Fatalf("untracked file removed: %v", err)
	}
	if got := runGit(t, repo, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD moved to %s (was %s)", got, head)
	}
}

func TestRealBuilderRefResolutionAndValidation(t *testing.T) {
	repo, head := makeSourceRepo(t)
	ctx := context.Background()

	// 显式短 commit --ref 解析为完整 40 位 commit。
	goExe, logPath := fakeGoToolchain(t, fakeGoOpts{})
	root := t.TempDir()
	op := newBuildOp(t, root)
	b := &realBuilder{GoExe: goExe, Getenv: func(string) string { return "" }}
	res, err := b.Build(ctx, BuildRequest{Op: op, Target: &Target{Root: root}, Source: repo, Ref: head[:10]})
	if err != nil {
		t.Fatalf("build with short ref: %v", err)
	}
	if res.SourceCommit != head {
		t.Fatalf("short ref resolved to %s want %s", res.SourceCommit, head)
	}

	// 未知 ref 拒绝。
	if _, err := b.Build(ctx, BuildRequest{Op: op, Target: &Target{Root: root}, Source: repo, Ref: "no-such-ref"}); err == nil || !strings.Contains(err.Error(), "cannot resolve ref") {
		t.Fatalf("expected ambiguous/unknown ref rejection, got %v", err)
	}
	// 非 commit 对象（blob/tree）拒绝。
	if _, err := b.Build(ctx, BuildRequest{Op: op, Target: &Target{Root: root}, Source: repo, Ref: "HEAD^{tree}"}); err == nil {
		t.Fatalf("expected tree ref rejection")
	}
	// 非 git 目录拒绝。
	plain := t.TempDir()
	if _, err := b.Build(ctx, BuildRequest{Op: op, Target: &Target{Root: root}, Source: plain}); err == nil || !strings.Contains(err.Error(), "not a git work tree") {
		t.Fatalf("expected non-git rejection, got %v", err)
	}
	// 缺少 kernel module 的 commit 拒绝（新提交里删掉 kernel）。
	runGit(t, repo, "rm", "-q", "-r", "kernel")
	runGit(t, repo, "commit", "-q", "-m", "drop kernel")
	noKernel := runGit(t, repo, "rev-parse", "HEAD")
	if _, err := b.Build(ctx, BuildRequest{Op: op, Target: &Target{Root: root}, Source: repo, Ref: noKernel}); err == nil || !strings.Contains(err.Error(), "no kernel module") {
		t.Fatalf("expected missing kernel module rejection, got %v", err)
	}
	// 缺参数。
	if _, err := NewRealBuilder().Build(ctx, BuildRequest{}); err == nil {
		t.Fatalf("expected missing params error")
	}
	_ = logPath
}

func TestRealBuilderMCPBuiltOnlyWhenRequested(t *testing.T) {
	repo, head := makeSourceRepo(t)
	goExe, logPath := fakeGoToolchain(t, fakeGoOpts{})
	root := t.TempDir()
	op := newBuildOp(t, root)
	b := &realBuilder{GoExe: goExe, Getenv: func(string) string { return "" }}
	res, err := b.Build(context.Background(), BuildRequest{Op: op, Target: &Target{Root: root}, Source: repo, Ref: head, BuildMCP: true})
	if err != nil {
		t.Fatalf("build mcp: %v", err)
	}
	if res.MCP == nil || res.MCP.SHA256 == "" || res.MCP.Size == 0 || !res.MCP.Executable || !res.MCP.ArchOK {
		t.Fatalf("mcp build result invalid: %+v", res.MCP)
	}
	if !strings.HasPrefix(res.MCP.Path, filepath.Join(op.Dir, "staging")) {
		t.Fatalf("staged mcp not under op staging: %s", res.MCP.Path)
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "ARGS=build -trimpath -o "+res.MCP.Path+" ./cmd/lightmem-mcp") {
		t.Fatalf("mcp build args unexpected:\n%s", log)
	}
	if strings.Contains(string(log), "BuildVersion") && strings.Count(string(log), "ARGS=build") != 2 {
		t.Fatalf("unexpected build invocations:\n%s", log)
	}
}

func TestRealBuilderToolchainAndArtifactFailures(t *testing.T) {
	repo, head := makeSourceRepo(t)
	ctx := context.Background()

	cases := []struct {
		name  string
		setup func(t *testing.T) (goExe string, b *realBuilder)
		want  string
	}{
		{"missing toolchain", func(t *testing.T) (string, *realBuilder) {
			exe := filepath.Join(t.TempDir(), "no-such-go")
			return exe, &realBuilder{GoExe: exe, Getenv: func(string) string { return "" }}
		}, "unavailable"},
		{"wrong go version", func(t *testing.T) (string, *realBuilder) {
			exe, _ := fakeGoToolchain(t, fakeGoOpts{version: "go version go1.24.7 freebsd/amd64"})
			return exe, &realBuilder{GoExe: exe, Getenv: func(string) string { return "" }}
		}, "requires locked Go 1.25"},
		{"go build fails", func(t *testing.T) (string, *realBuilder) {
			exe, _ := fakeGoToolchain(t, fakeGoOpts{exitCode: 1, stderr: "go: module lookup disabled by GOPROXY=off"})
			return exe, &realBuilder{GoExe: exe, Getenv: func(string) string { return "" }}
		}, "go build kernel"},
		{"no output", func(t *testing.T) (string, *realBuilder) {
			exe, _ := fakeGoToolchain(t, fakeGoOpts{noOutput: true})
			return exe, &realBuilder{GoExe: exe, Getenv: func(string) string { return "" }}
		}, "missing"},
		{"wrong arch", func(t *testing.T) (string, *realBuilder) {
			other := uint16(183)
			if runtime.GOARCH == "arm64" {
				other = 62
			}
			exe, _ := fakeGoToolchain(t, fakeGoOpts{machine: &other})
			return exe, &realBuilder{GoExe: exe, Getenv: func(string) string { return "" }}
		}, "arch"},
		{"not elf", func(t *testing.T) (string, *realBuilder) {
			bad := filepath.Join(t.TempDir(), "not-elf.bin")
			if err := os.WriteFile(bad, []byte("#!/bin/sh\necho hi\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			exe, _ := fakeGoToolchain(t, fakeGoOpts{elfFile: bad})
			return exe, &realBuilder{GoExe: exe, Getenv: func(string) string { return "" }}
		}, "ELF"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			op := newBuildOp(t, root)
			exe, b := tc.setup(t)
			_, err := b.Build(ctx, BuildRequest{Op: op, Target: &Target{Root: root}, Source: repo, Ref: head})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
			_ = exe
			// 失败后不应残留暂存内核二进制。
			if fileExists(filepath.Join(op.Dir, "staging", "lightmem-kernel")) {
				t.Fatalf("failed build left staged kernel behind")
			}
		})
	}
}

func TestCheckELFArchAndGoVersionParsing(t *testing.T) {
	dir := t.TempDir()
	m, ok := expectedELFMachine(runtime.GOARCH)
	if !ok {
		t.Skipf("GOARCH %s unsupported", runtime.GOARCH)
	}
	good := filepath.Join(dir, "good")
	if err := os.WriteFile(good, elfHeader(m), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkELFArch(good, runtime.GOARCH); err != nil {
		t.Fatalf("valid ELF rejected: %v", err)
	}
	// 32 位 class 拒绝。
	b32 := elfHeader(m)
	b32[4] = 1
	p32 := filepath.Join(dir, "b32")
	_ = os.WriteFile(p32, b32, 0o755)
	if err := checkELFArch(p32, runtime.GOARCH); err == nil || !strings.Contains(err.Error(), "64-bit") {
		t.Fatalf("expected 32-bit rejection: %v", err)
	}
	// 错误 magic。
	pBad := filepath.Join(dir, "bad")
	_ = os.WriteFile(pBad, []byte("not elf at all, sorry"), 0o755)
	if err := checkELFArch(pBad, runtime.GOARCH); err == nil || !strings.Contains(err.Error(), "ELF") {
		t.Fatalf("expected non-ELF rejection: %v", err)
	}
	// 截断。
	pShort := filepath.Join(dir, "short")
	_ = os.WriteFile(pShort, []byte{0x7f, 'E'}, 0o755)
	if err := checkELFArch(pShort, runtime.GOARCH); err == nil {
		t.Fatalf("expected truncated ELF rejection")
	}
	// 版本解析。
	for in, want := range map[string][2]int{
		"go version go1.25.14 freebsd/amd64": {1, 25},
		"go version go1.25 linux/amd64":      {1, 25},
		"go version go1.24.1 linux/amd64":    {1, 24},
	} {
		ma, mi, ok := parseGoMajorMinor(in)
		if !ok || ma != want[0] || mi != want[1] {
			t.Fatalf("parse %q = %d.%d ok=%v want %v", in, ma, mi, ok, want)
		}
	}
	if _, _, ok := parseGoMajorMinor("garbage"); ok {
		t.Fatalf("garbage version should not parse")
	}
}

// TestRealBuilderGitCallsPassSafeDirectory 回归守卫（T-1267 0.88 真机：root 调 --source 为普通用户
// 工作树时 git 报 dubious ownership）：每次 git 调用都必须带 -c safe.directory=<绝对 source>，
// 并且在 -C source 之前；不得把配置放宽成 "*" 或改全局 git config。
func TestRealBuilderGitCallsPassSafeDirectory(t *testing.T) {
	repo, head := makeSourceRepo(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	absRepo, err := filepath.Abs(repo)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "git-args.log")
	wrapper := filepath.Join(dir, "git-wrapper")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + logPath + "'\nexec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	goExe, _ := fakeGoToolchain(t, fakeGoOpts{})
	root := t.TempDir()
	op := newBuildOp(t, root)
	b := &realBuilder{GoExe: goExe, GitExe: wrapper, Getenv: func(string) string { return "" }}
	res, err := b.Build(context.Background(), BuildRequest{Op: op, Target: &Target{Root: root}, Source: repo})
	if err != nil {
		t.Fatalf("build through git wrapper: %v", err)
	}
	if res.SourceCommit != head {
		t.Fatalf("source commit = %q want %q", res.SourceCommit, head)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read git wrapper log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 4 {
		t.Fatalf("expected >=4 git calls (rev-parse x2, cat-file, archive), got %d:\n%s", len(lines), data)
	}
	wantPrefix := "-c safe.directory=" + absRepo + " -C "
	for _, line := range lines {
		if strings.Contains(line, " config ") {
			t.Fatalf("builder must not mutate git config: %s", line)
		}
		if strings.Contains(line, "safe.directory=*") {
			t.Fatalf("safe.directory must be narrowed to source, not '*': %s", line)
		}
		if !strings.HasPrefix(line, wantPrefix) {
			t.Fatalf("git call missing per-source safe.directory: got %q want prefix %q", line, wantPrefix)
		}
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "archive --format=tar "+head+" kernel") {
		t.Fatalf("archive call not routed through safe.directory wrapper:\n%s", joined)
	}
	if _, err := b.resolveCommit(context.Background(), repo, ""); err != nil {
		t.Fatalf("resolveCommit through wrapper: %v", err)
	}
}

// TestSelectGoModCachePrefersFirstUsableCandidate：只选含 cache/download 的目录，按候选顺序取第一个，全不可用返回空。
func TestSelectGoModCachePrefersFirstUsableCandidate(t *testing.T) {
	root := t.TempDir()
	noDownload := filepath.Join(root, "only-mod")
	if err := os.MkdirAll(filepath.Join(noDownload, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(root, "plain")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	usable1 := filepath.Join(root, "usable1")
	usable2 := filepath.Join(root, "usable2")
	for _, d := range []string{usable1, usable2} {
		if err := os.MkdirAll(filepath.Join(d, "cache", "download"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := selectGoModCache([]string{"", plain, noDownload, usable1, usable2}); got != usable1 {
		t.Fatalf("selectGoModCache = %q want %q", got, usable1)
	}
	if got := selectGoModCache([]string{"", plain, noDownload}); got != "" {
		t.Fatalf("no usable cache must return empty, got %q", got)
	}
}

// TestRealBuilderUsesSelectedGoModCacheAndPrivateGOCACHE 回归守卫（T-1267 0.88 真机：root 的空
// GOMODCACHE 离线构建失败）：Build 必须把选中的离线 GOMODCACHE 与 op 私有 GOCACHE 传给 go build，并在结束后清理 GOCACHE。
func TestRealBuilderUsesSelectedGoModCacheAndPrivateGOCACHE(t *testing.T) {
	repo, head := makeSourceRepo(t)
	cacheDir := filepath.Join(t.TempDir(), "gomod")
	if err := os.MkdirAll(filepath.Join(cacheDir, "cache", "download"), 0o755); err != nil {
		t.Fatal(err)
	}
	goExe, logPath := fakeGoToolchain(t, fakeGoOpts{})
	root := t.TempDir()
	op := newBuildOp(t, root)
	envMap := map[string]string{"LIGHTMEM_UPGRADE_GOMODCACHE": cacheDir}
	b := &realBuilder{GoExe: goExe, Getenv: func(k string) string { return envMap[k] }}
	res, err := b.Build(context.Background(), BuildRequest{Op: op, Target: &Target{Root: root, ServiceUser: "workbuddy"}, Source: repo})
	if err != nil {
		t.Fatalf("build with offline module cache: %v", err)
	}
	if res.SourceCommit != head {
		t.Fatalf("source commit = %q want %q", res.SourceCommit, head)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read fake go log: %v", err)
	}
	log := string(data)
	wantCache := filepath.Join(op.Dir, "gocache")
	if !strings.Contains(log, "GOMODCACHE="+cacheDir+"\n") {
		t.Fatalf("go build env missing selected GOMODCACHE=%s:\n%s", cacheDir, log)
	}
	if !strings.Contains(log, "GOCACHE="+wantCache+"\n") {
		t.Fatalf("go build env missing private GOCACHE=%s:\n%s", wantCache, log)
	}
	if _, err := os.Stat(wantCache); !os.IsNotExist(err) {
		t.Fatalf("private GOCACHE should be removed after build, stat err=%v", err)
	}
}
