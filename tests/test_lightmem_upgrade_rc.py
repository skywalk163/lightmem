"""T-1264 升级 rc.d/MCP 能力开关与鉴权保留契约测试。

分两类：
1. 静态契约：文件存在、shell 语法（POSIX `sh -n`，有 sh 时真跑）、受控键/不得写回 NO 等。
2. 行为契约：在临时 fixture 中把 rc.d 脚本的 `. /etc/rc.subr` 与 `/usr/sbin/daemon` 替换为
   测试桩后由 POSIX sh 实际执行 `lightmem_start`/`lightmem_mcp_start`，检查传给 daemon(8)
   的参数（默认无能力 flag、白名单能力映射、非法值不注入、supervision flags 与 env 保留）。

不读取真实 /etc/rc.conf，不启停真实服务，不写系统目录。缺少 POSIX sh 时行为用例明确 skip，
不冒充执行。
"""

import json
import os
import re
import shutil
import subprocess
import time
from pathlib import Path

import pytest

REPO_ROOT = Path(__file__).resolve().parent.parent
RCD_DIR = REPO_ROOT / "integrations" / "lims-088-rc.d"
KERNEL_RC = RCD_DIR / "lightmem"
MCP_RC = RCD_DIR / "lightmem_mcp"
KERNEL_INSTALLER = RCD_DIR / "install_lims_rc_d.sh"
MCP_INSTALLER = RCD_DIR / "install_lims_mcp_rc_d.sh"
PLATFORM_SH = REPO_ROOT / "deploy" / "platform.sh"

SH = shutil.which("sh")
needs_sh = pytest.mark.skipif(SH is None, reason="POSIX sh not available on this host")


def _read(path):
    return path.read_text(encoding="utf-8")


def _run_sh_syntax(path, tmp_path):
    res = subprocess.run([SH, "-n", str(path)], capture_output=True, text=True, timeout=30)
    assert res.returncode == 0, f"sh -n {path} failed: {res.stderr}"


@needs_sh
@pytest.mark.parametrize(
    "path",
    [KERNEL_RC, MCP_RC, KERNEL_INSTALLER, MCP_INSTALLER, PLATFORM_SH],
    ids=lambda p: p.name,
)
def test_shell_syntax(path, tmp_path):
    assert path.is_file(), f"missing {path}"
    _run_sh_syntax(path, tmp_path)


def test_rc_d_files_never_call_sysrc_or_edit_rc_conf():
    for path in (KERNEL_RC, MCP_RC):
        text = _read(path)
        assert "sysrc" not in text, f"{path} must not mutate rc.conf"
        assert "rc.conf" not in "".join(
            line for line in text.splitlines() if not line.lstrip().startswith("#")
        ), f"{path} must not write rc.conf outside comments"


def test_kernel_rc_d_whitelist_contract():
    text = _read(KERNEL_RC)
    assert '${lightmem_task_canvas:="NO"}' in text
    assert '${lightmem_loadout_budget:="NO"}' in text
    assert "lightmem_truthy()" in text
    # 只有固定 flag，不做任意字符串拼接/ eval。
    assert 'set -- "$@" -task-canvas' in text
    assert 'set -- "$@" -loadout-budget' in text
    assert 'lightmem_truthy "${lightmem_task_canvas}"' in text
    assert 'lightmem_truthy "${lightmem_loadout_budget}"' in text
    # 旧脚本的 eval 只用于 HOME 推导（沿用既有逻辑）；能力值绝不进入 eval。
    for line in text.splitlines():
        if "eval " in line:
            assert "task_canvas" not in line and "loadout_budget" not in line, f"ability value must not be eval-ed: {line}"
    # 旧 flags/env/profile 语义保留。
    for want in (
        "-profile \"${lightmem_profile}\"",
        "-listen \"${lightmem_listen}\"",
        "-embedder \"${lightmem_embedder}\"",
        '"LIMS_AGENT_TOKENS=${_tokens}"',
        "/usr/sbin/daemon -f -H -R",
        "-t \"${lightmem_sup_title}\"",
    ):
        assert want in text, f"kernel rc.d missing preserved behavior: {want}"


def test_mcp_rc_d_preserves_require_auth_enforcement_in_both_branches():
    text = _read(MCP_RC)
    assert '${lightmem_mcp_require_auth:="NO"}' in text
    # 有 token / 无 token 两个启动分支都必须传递 LIMS_REQUIRE_AUTH。
    assert text.count('LIMS_REQUIRE_AUTH=${_reqauth}') >= 2
    assert "lightmem_mcp_tokens_file" in text
    assert "lightmem_mcp_rest_base" in text
    assert "/usr/sbin/daemon -f -H -R" in text


def test_mcp_installer_never_resets_require_auth_without_explicit_flag():
    text = _read(MCP_INSTALLER)
    assert 'REQUIRE_AUTH=""' in text
    assert "REQUIRE_AUTH_SET=0" in text
    # sysrc lightmem_mcp_require_auth 只能在显式设置分支里执行。
    lines = text.splitlines()
    hits = [i for i, line in enumerate(lines) if "sysrc lightmem_mcp_require_auth=" in line]
    assert hits, "explicit branch should still allow setting require_auth"
    for i in hits:
        context = "\n".join(lines[max(0, i - 3): i])
        assert "REQUIRE_AUTH_SET" in context, f"sysrc require_auth must be guarded: line {i + 1}"
    # 未传 --tokens-file 时保留既有 token 表。
    assert "保留既有 token 表" in text
    assert 'if [ -n "$TOKENS_FILE" ]; then' in text


def test_kernel_installer_preserves_existing_tokens_and_does_not_force_abilities():
    text = _read(KERNEL_INSTALLER)
    assert "保留既有 token 表" in text
    assert 'if [ -n "$TOKENS_FILE" ]; then' in text
    # 升级能力键默认关闭：安装脚本不得写入/开启白名单能力键。
    assert "lightmem_task_canvas" not in text
    assert "lightmem_loadout_budget" not in text


def test_platform_sh_keeps_six_frozen_interfaces():
    text = _read(PLATFORM_SH)
    for fn in (
        "lm_detect_os()",
        "lm_prefix()",
        "lm_service_restart()",
        "lm_service_install()",
        "lm_probe_port()",
        "lm_logrotate_install()",
    ):
        assert fn in text, f"frozen interface missing: {fn}"


@needs_sh
def test_platform_sh_behavior_unchanged(tmp_path):
    wrapper = tmp_path / "platform_probe.sh"
    wrapper.write_text(
        "#!/bin/sh\n"
        f'. "{PLATFORM_SH}"\n'
        'LM_FAKE_OS=linux; export LM_FAKE_OS\n'
        'lm_detect_os\n'
        'LM_FAKE_OS=freebsd; export LM_FAKE_OS\n'
        'lm_prefix\n',
        encoding="utf-8",
    )
    res = subprocess.run([SH, str(wrapper)], capture_output=True, text=True, timeout=30)
    assert res.returncode == 0, res.stderr
    assert res.stdout.split() == ["linux", "/usr/local/lightmem"]


# ---------------------------------------------------------------------------
# 行为契约：临时 fixture 中真实执行 rc.d 的 start 函数（替身 rc.subr / daemon / fetch）
# ---------------------------------------------------------------------------


def _make_fake_bin(tmp_path):
    bindir = tmp_path / "fakebin"
    bindir.mkdir()
    log = tmp_path / "daemon.log"
    daemon = bindir / "daemon"
    daemon.write_text(
        "#!/bin/sh\n"
        f'LOG="{log}"\n'
        '{ echo "DAEMON_ARGS:"; for a in "$@"; do printf "  %s\\n" "$a"; done; } >> "$LOG"\n'
        "exit 0\n",
        encoding="utf-8",
    )
    daemon.chmod(0o755)
    fetch = bindir / "fetch"
    fetch.write_text(
        "#!/bin/sh\n"
        'printf "%s\\n" \'{"status":"ok"}\'\n'
        "exit 0\n",
        encoding="utf-8",
    )
    fetch.chmod(0o755)
    return bindir, log


def _daemon_arg_blocks(log_path):
    """解析 fake daemon 记录的调用参数块；返回 list[list[str]]。"""
    if not log_path.exists():
        return []
    blocks = []
    cur = None
    for line in log_path.read_text(encoding="utf-8").splitlines():
        if line == "DAEMON_ARGS:":
            cur = []
            blocks.append(cur)
        elif cur is not None:
            if line.startswith("  "):
                cur.append(line[2:])
            else:
                cur.append(line)
    return blocks


def _run_start(tmp_path, script_path, func_name, env_overrides, files=None, wait_log=None):
    for rel, content in (files or {}).items():
        p = tmp_path / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(content, encoding="utf-8")
        p.chmod(0o644)

    stub_rcsubr = tmp_path / "rc.subr.stub"
    stub_rcsubr.write_text(
        "#!/bin/sh\n"
        "load_rc_config() { :; }\n"
        "run_rc_command() { :; }\n"
        "status_cmd() { :; }\n",
        encoding="utf-8",
    )
    bindir, log = _make_fake_bin(tmp_path)
    text = _read(script_path)
    text = text.replace(". /etc/rc.subr", f'. "{stub_rcsubr}"')
    text = text.replace("/usr/sbin/daemon", str(bindir / "daemon"))
    text = text.replace('run_rc_command "$1"', ":")
    transformed = tmp_path / (script_path.name + ".test.sh")
    transformed.write_text(text, encoding="utf-8")

    wrapper = tmp_path / f"invoke_{func_name}.sh"
    wrapper.write_text(
        "#!/bin/sh\n"
        f'. "{transformed}"\n'
        f"{func_name}\n",
        encoding="utf-8",
    )
    env = dict(os.environ)
    env["PATH"] = str(bindir) + os.pathsep + env.get("PATH", "")
    env.update(env_overrides)
    res = subprocess.run([SH, str(wrapper)], capture_output=True, text=True, timeout=60, env=env)
    assert res.returncode == 0, f"{func_name} failed rc={res.returncode}\nstdout={res.stdout}\nstderr={res.stderr}"
    log_file = wait_log if wait_log is not None else log
    deadline = time.time() + 5
    while time.time() < deadline:
        blocks = _daemon_arg_blocks(log_file)
        if blocks:
            return blocks
        time.sleep(0.05)
    pytest.fail(f"fake daemon was not invoked\nstdout={res.stdout}\nstderr={res.stderr}")


def _kernel_env(tmp_path, tokens=None):
    env = {
        "lightmem_chdir": str(tmp_path),
        "lightmem_home": str(tmp_path),
        "lightmem_log": str(tmp_path / "lightmem.log"),
        "lightmem_pidfile": str(tmp_path / "lightmem.pid"),
        "lightmem_tokens_file": str(tmp_path / "tokens.json"),
    }
    if tokens is not None:
        p = tmp_path / "tokens.json"
        p.write_text(tokens, encoding="utf-8")
        p.chmod(0o600)
    return env


@needs_sh
def test_kernel_rc_d_default_has_no_ability_flags_and_keeps_supervision(tmp_path):
    env = _kernel_env(tmp_path, tokens=json.dumps({"t-agent": {"agent_id": "a"}}))
    blocks = _run_start(tmp_path, KERNEL_RC, "lightmem_start", env)
    assert len(blocks) == 1
    args = blocks[0]
    assert "-task-canvas" not in args
    assert "-loadout-budget" not in args
    assert "-f" in args and "-H" in args and "-profile" in args and "-listen" in args and ":18443" in args
    assert "-embedder" in args and "hash" in args
    # 监督语义保留：-f -H -R 5 -C 24 -t lightmem-listen-18443 -u workbuddy -P ... -o ...
    joined = " ".join(args)
    for want in ("-f", "-H", "-R 5", "-C 24", "-t lightmem-listen-18443", "-u workbuddy", "-P " + str(tmp_path / "lightmem.pid"), "-o " + str(tmp_path / "lightmem.log")):
        assert want in joined, f"missing supervision arg {want!r} in {args}"
    assert any(a.startswith("HOME=") for a in args)
    assert any(a.startswith("LIMS_AGENT_TOKENS=") for a in args)


@needs_sh
@pytest.mark.parametrize(
    "abilities, want_flags",
    [
        ({"lightmem_task_canvas": "YES"}, ["-task-canvas"]),
        ({"lightmem_loadout_budget": "1"}, ["-loadout-budget"]),
        ({"lightmem_task_canvas": "true", "lightmem_loadout_budget": "YES"}, ["-task-canvas", "-loadout-budget"]),
        ({"lightmem_task_canvas": "NO", "lightmem_loadout_budget": "off"}, []),
    ],
)
def test_kernel_rc_d_maps_whitelisted_abilities_only(tmp_path, abilities, want_flags):
    env = _kernel_env(tmp_path)
    env.update(abilities)
    blocks = _run_start(tmp_path, KERNEL_RC, "lightmem_start", env)
    args = blocks[0]
    for flag in ("-task-canvas", "-loadout-budget"):
        if flag in want_flags:
            assert flag in args, f"missing {flag} in {args}"
        else:
            assert flag not in args, f"unexpected {flag} in {args}"
    # flags 追加在原有参数之后（旧参数顺序/语义不变）。
    assert args.index("-embedder") < args.index("-embedder") + 2
    last_old = args.index("hash")
    for flag in want_flags:
        assert args.index(flag) > last_old, f"{flag} must come after legacy flags: {args}"
    # 无 token 分支（默认）不注入 LIMS_AGENT_TOKENS。
    assert not any(a.startswith("LIMS_AGENT_TOKENS=") for a in args)


@needs_sh
def test_kernel_rc_d_rejects_injection_and_unknown_values(tmp_path):
    marker = tmp_path / "pwned-marker"
    env = _kernel_env(tmp_path)
    env["lightmem_task_canvas"] = f"YES; touch {marker}"
    env["lightmem_loadout_budget"] = "`touch " + str(marker) + "`"
    blocks = _run_start(tmp_path, KERNEL_RC, "lightmem_start", env)
    args = blocks[0]
    assert "-task-canvas" not in args
    assert "-loadout-budget" not in args
    assert not marker.exists(), "rc.conf value was interpreted as shell code"
    for a in args:
        assert "pwned" not in a and "touch" not in a, f"unexpected arg injection: {a!r}"


@needs_sh
def test_kernel_rc_d_tokens_branch_keeps_abilities_and_env(tmp_path):
    tokens = json.dumps({"t-agent": {"agent_id": "a"}})
    env = _kernel_env(tmp_path, tokens=tokens)
    env["lightmem_task_canvas"] = "YES"
    blocks = _run_start(tmp_path, KERNEL_RC, "lightmem_start", env)
    args = blocks[0]
    assert "-task-canvas" in args
    assert any(a == "LIMS_AGENT_TOKENS=" + tokens for a in args), f"tokens env missing/changed: {args}"
    assert any(a.startswith("HOME=") for a in args)


def _mcp_env(tmp_path, tokens=None):
    env = {
        "lightmem_mcp_chdir": str(tmp_path),
        "lightmem_mcp_home": str(tmp_path),
        "lightmem_mcp_log": str(tmp_path / "lightmem-mcp.log"),
        "lightmem_mcp_pidfile": str(tmp_path / "lightmem-mcp.pid"),
        "lightmem_mcp_tokens_file": str(tmp_path / "tokens.json"),
    }
    if tokens is not None:
        p = tmp_path / "tokens.json"
        p.write_text(tokens, encoding="utf-8")
        p.chmod(0o600)
    return env


@needs_sh
@pytest.mark.parametrize(
    "require_auth, has_tokens, want_auth_env, want_tokens_env",
    [
        ("YES", True, True, True),
        ("NO", True, False, True),
        ("YES", False, True, False),
        ("NO", False, False, False),
    ],
)
def test_mcp_rc_d_auth_env_fail_closed_and_tokens_preserved(
    tmp_path, require_auth, has_tokens, want_auth_env, want_tokens_env
):
    tokens = json.dumps({"t-agent": {"agent_id": "a"}})
    env = _mcp_env(tmp_path, tokens=tokens if has_tokens else None)
    env["lightmem_mcp_require_auth"] = require_auth
    blocks = _run_start(tmp_path, MCP_RC, "lightmem_mcp_start", env)
    args = blocks[0]
    assert ("LIMS_REQUIRE_AUTH=1" in args) == want_auth_env, f"auth env mismatch: {args}"
    assert any(a.startswith("LIMS_AGENT_TOKENS=") for a in args) == want_tokens_env, f"tokens env mismatch: {args}"
    joined = " ".join(args)
    for want in ("-f", "-H", "-R 5", "-C 24", "-u workbuddy", "-P " + str(tmp_path / "lightmem-mcp.pid"), "-o " + str(tmp_path / "lightmem-mcp.log")):
        assert want in joined, f"missing mcp supervision arg {want!r} in {args}"
    for want in ("-transport http", "-listen :18444", "-rest-base http://127.0.0.1:18443"):
        assert want in joined, f"missing mcp arg {want!r} in {args}"
    assert any(a.startswith("HOME=") for a in args)


def test_rc_d_scripts_keep_legacy_default_values():
    ktext = _read(KERNEL_RC)
    for line in (
        ': ${lightmem_listen:=":18443"}',
        ': ${lightmem_embedder:="hash"}',
        ': ${lightmem_restart_delay:="5"}',
        ': ${lightmem_restart_count:="24"}',
        'lightmem_pkill_pattern="${lightmem_binary} -profile ${lightmem_profile}"',
        'lightmem_sup_title="lightmem-listen-$(echo "${lightmem_listen#:}" | tr \':\' \'_\')"',
    ):
        assert line in ktext, f"kernel rc.d legacy default changed/missing: {line}"
    mtext = _read(MCP_RC)
    for line in (
        ': ${lightmem_mcp_listen:=":18444"}',
        ': ${lightmem_mcp_rest_base:="http://127.0.0.1:18443"}',
        ': ${lightmem_mcp_restart_delay:="5"}',
        ': ${lightmem_mcp_restart_count:="24"}',
    ):
        assert line in mtext, f"mcp rc.d legacy default changed/missing: {line}"