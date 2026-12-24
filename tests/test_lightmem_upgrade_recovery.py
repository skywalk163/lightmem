"""T-1265 契约：重启编排、验证闭环与自动回滚（文档/源码守卫 + 定向 Go 行为测试）。

Go 行为测试在 POSIX + Go 1.25 环境真跑；缺少 Go 工具链时显式 skip（不算 PASS）。
"""

from __future__ import annotations

import os
import re
import shutil
import subprocess
from pathlib import Path

import pytest

REPO_ROOT = Path(__file__).resolve().parents[1]
UPGRADE_DIR = REPO_ROOT / "kernel" / "cmd" / "lightmem-upgrade"
PKG_DIR = UPGRADE_DIR / "internal" / "upgrade"


def _read(path: Path) -> str:
    return path.read_text(encoding="utf-8")


def _code_only(text: str) -> str:
    """去掉整行 // 注释，避免把说明文字误判成代码行为。"""
    return "\n".join(line for line in text.splitlines() if not line.lstrip().startswith("//"))


def test_recovery_source_files_exist():
    for name in (
        "service.go",
        "service_unix.go",
        "service_other.go",
        "verify.go",
        "recovery_test.go",
        "skeleton.go",
        "engine.go",
    ):
        p = PKG_DIR / name
        assert p.is_file(), f"missing {p}"
        assert p.stat().st_size > 100


def test_default_ports_are_real_service_and_verifier():
    text = _read(PKG_DIR / "skeleton.go")
    assert "NewRealService()" in text
    assert "NewRealVerifier()" in text
    assert "stubBackend" not in text, "default ports must not keep stub service/verify"
    assert "ErrNotImplemented" not in _code_only(text)


def test_service_manager_contract():
    text = _read(PKG_DIR / "service.go")
    # 走 service(8) 的 rc.d 语义 stop/start；不使用 kill -9 或 || true 掩盖失败。
    assert "exec.CommandContext(ctx, exe, service, action)" in text
    assert '"service"' in text
    assert '"stop"' in text and '"start"' in text
    assert "kill -9" not in _code_only(text)
    assert "|| true" not in _code_only(text)
    # 等待旧 pid 与端口退出、等待新 pid/端口就绪，且带超时。
    assert "waitStopped" in text
    assert "waitReady" in text
    assert "still running after stop" in text
    assert "did not become ready" in text
    # 未知服务拒绝；pidfile 缺失视为未运行；非法 pidfile 报错。
    assert "unknown service" in text
    assert "os.ErrNotExist" in text
    assert "parsePidFile" in text
    # 支持 kernel 与 lightmem_mcp 两个服务（MCP pidfile 来自 rc.conf 识别）。
    assert "MCP.PIDFile" in text
    assert "mcpServiceName" in text
    # 默认进程存活探测在 unix 用 kill(pid, 0)，不发送真实信号。
    unix = _read(PKG_DIR / "service_unix.go")
    assert "syscall.Kill(pid, 0)" in unix
    assert "//go:build unix" in unix


def test_verifier_contract_health_version_auth_and_sentinel():
    text = _read(PKG_DIR / "verify.go")
    for endpoint in ('"/livez"', '"/readyz"', '"/healthz"'):
        assert endpoint in text, f"missing probe {endpoint}"
    # 版本证据来自 healthz 注入版本，不只是 200/时间戳。
    assert 'stringField(hz, "version")' in text
    assert "observedVersion == expect" in text
    assert "old binary has no injected version" in text  # 回滚旧版用安装文件 sha256 兜底
    assert "installed_binary_sha256" in text
    # 未授权/错 token 应 401，有效 token 应 200；不能只看 200。
    assert "http.StatusUnauthorized" in text
    assert 'probeURL' in text
    assert '"lmupg-invalid-token-000000"' in text
    assert "kernel_auth_required" in text
    assert "kernel_auth_invalid_token" in text
    assert "kernel_auth_authorized" in text
    # 只读既有数据（聚合，不读正文）与临时哨兵写入→读回→硬删除。
    assert '"/metrics/kinds?tenant_id="' in text
    assert '"/tools/memory/save"' in text
    assert '"/api/v1/gdpr/forget"' in text
    assert "sentinel_write" in text and "sentinel_readback" in text and "sentinel_cleanup" in text
    assert "manual cleanup required: memory_id=" in text
    # 不把正文/凭据写进细节：detail 只拼状态、id、计数与 expected identity。
    assert 'Detail: clipDetail' in text
    assert "existing old memory" not in text
    # MCP 仅在纳入服务列表时校验，且必须探上游（readyz/upstream_status）。
    assert 'mcpServiceName(t)' in text
    assert 'containsString(req.Services, mcpName)' in text
    assert 'mcpBase+"/readyz"' in text
    assert 'upstream_status' in text
    assert "mcp_healthz" in text and "mcp_readyz" in text
    # 数据身份漂移检查。
    assert 'add("data_identity"' in text
    assert "identity != t.Digest.DataIdentity" in text


def test_engine_restart_order_and_verify_request_fields():
    text = _read(PKG_DIR / "engine.go")
    # 逆序停止（MCP 先于 kernel）、正序启动（kernel 先于 MCP）。
    assert text.count("for i := len(services) - 1; i >= 0; i--") >= 2
    assert "ExpectBinarySHA256: cs.New.BinarySHA256" in text
    assert "ExpectBinarySHA256: m.Old.BinarySHA256" in text
    assert "OperationID:        op.ID" in text
    assert "OperationID:        m.OperationID" in text
    # 回滚只恢复程序与配置，数据永不自动恢复。
    assert "DataRestored: false" in text
    assert "DataRestored" in text and "true" not in text.split("DataRestored:")[1][:10]
    # 回滚阶段记录与退出码（仅回滚成功=10，回滚失败=11）由 model/cli 常量维持。
    model = _read(PKG_DIR / "model.go")
    assert "StatusRolledBack" in model and "StatusRollbackFailed" in model
    cli = _read(UPGRADE_DIR / "cli.go")
    assert "10  升级失败但自动回滚成功" in cli
    assert "11  回滚失败，需要人工介入" in cli


def test_mcp_pidfile_detected_and_used():
    model = _read(PKG_DIR / "model.go")
    assert "PIDFile" in model and 'json:"pidfile,omitempty"' in model
    detect = _read(PKG_DIR / "detect.go")
    assert re.search(r"PIDFile:\s+mcpPidPath", detect), "detect must record MCP pidfile"
    ports = _read(PKG_DIR / "ports.go")
    assert "ExpectBinarySHA256" in ports
    assert "OperationID" in ports


def test_no_kill9_or_double_pipe_in_upgrade_runtime():
    runtime_files = [p for p in PKG_DIR.glob("*.go") if not p.name.endswith("_test.go")]
    for p in runtime_files:
        text = _read(p)
        assert "kill -9" not in _code_only(text), f"kill -9 forbidden in {p.name}"
        assert "|| true" not in _code_only(text), f"|| true forbidden in {p.name}"


def test_go_recovery_behavior_tests():
    go = shutil.which("go")
    if not go:
        pytest.skip("Go toolchain not available on this host (POSIX Go 1.25 required)")
    pattern = (
        "TestRealService|TestRealVerifier|TestEngineRestartsMCP|TestEngineRollbackRestartOrder"
    )
    cmd = [
        go,
        "test",
        "./cmd/lightmem-upgrade/internal/upgrade",
        "-run",
        pattern,
        "-count=1",
        "-v",
    ]
    env = os.environ.copy()
    env.setdefault("GOTOOLCHAIN", "local")
    proc = subprocess.run(
        cmd,
        cwd=str(REPO_ROOT / "kernel"),
        env=env,
        capture_output=True,
        text=True,
        timeout=600,
    )
    out = proc.stdout + "\n" + proc.stderr
    assert proc.returncode == 0, f"go test failed ({proc.returncode}):\n{out[-4000:]}"
    for required in (
        "TestRealServiceStopStartKernelAndMCP",
        "TestRealVerifierSuccessCleansSentinelAndRedacts",
        "TestRealVerifierMCPChecksOnlyWhenIncluded",
        "TestEngineRestartsMCPBeforeKernelAndStartsKernelFirst",
        "TestEngineRollbackRestartOrderAndDataUntouched",
    ):
        assert re.search(rf"--- PASS: {re.escape(required)}\b", out), (
            f"expected Go test {required} to PASS; output:\n{out[-4000:]}"
        )