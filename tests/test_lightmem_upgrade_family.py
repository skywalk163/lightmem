"""lightmem 安全升级第一层（T-1267）真机验收证据与结果文档守卫。

两类用例：
- 文档/夹具守卫：任何环境都可运行，校验 ``docs/plans/lightmem-safe-upgrade-results.md``
  如实记录真机证据、失败修复、未测边界和 GO/NO-GO。
- 0.88 FreeBSD 真机证据：只在部署主机（存在 ``/usr/local/lightmem/lightmem-kernel``）
  运行；读取升级操作报告/备份 manifest、直连 live 服务验证版本/鉴权/数据/哨兵，
  并对结果文档与真机操作目录做一致性交叉校验。缺少 0.88、权限或凭据时明确
  ``pytest.skip``，绝不伪造 PASS。
"""

from __future__ import annotations

import hashlib
import json
import os
import subprocess
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
DOC = ROOT / "docs" / "plans" / "lightmem-safe-upgrade-results.md"

INSTALL_PREFIX = Path("/usr/local/lightmem")
KERNEL_BIN = INSTALL_PREFIX / "lightmem-kernel"
MCP_BIN = INSTALL_PREFIX / "lightmem-mcp"
TOKENS_FILE = INSTALL_PREFIX / "agent-tokens.json"
UPGRADE_DIR = Path("/var/upgrade")
BACKUP_ROOT = Path("/var/backups/lightmem")

KERNEL_BASE = "http://127.0.0.1:18443"
MCP_BASE = "http://127.0.0.1:18444"

OLD_KERNEL_SHA = "0cea65fdfd8d02642b1e7b61f90ead720b3a105207a977030ac5ab91a6a49384"
OLD_MCP_SHA = "3e0f40a72c5108d783fcff62040270ea255d07b86c34cc7e253a1d662f04ae58"
NEW_KERNEL_SHA = "56574ae824c1dddbc1ef88e4cf00c56e4eb8e6719501a80359e39d894220f842"
NEW_MCP_SHA = "92b7f8ad596ab4f282c5aa194fd00a90fa5cf3161ca947b0700fdefda22f8a46"
EXPECTED_VERSION = "99f3c6b77b2a861b34e22c28305e49a3642998c3"
DRILL_OLD_VERSION = "ce6426f30b346277df06add2cf60be901008b730"
DRILL_OLD_KERNEL_SHA = "1e6be4eb4a40e5eb9bbc2ecdb493e769d3fa1dde09509a408b400f24c2b48f69"
DATA_IDENTITY = "pg:10.0.10.10:5432/lims_dsh"

OP_FAILED_BACKUP = "op-20261224t070810z-f17f58"
OP_FAILED_BUILD_GIT = "op-20261224t072553z-016548"
OP_FAILED_BUILD_CACHE = "op-20261224t074200z-406a62"
OP_SUCCESS = "op-20261224t080701z-0d50f3"
OP_ROLLBACK_DRILL = "op-20261224t081331z-e46cdf"

BASELINE_KINDS = {"event": 120, "fact": 223, "goal": 7, "preference": 4, "procedure": 88}
SUCCESS_CHECK_NAMES = {
    "kernel_livez",
    "kernel_readyz",
    "kernel_healthz",
    "kernel_version",
    "installed_binary_sha256",
    "data_identity",
    "kernel_auth_configured",
    "kernel_auth_required",
    "kernel_auth_invalid_token",
    "kernel_auth_authorized",
    "existing_data_readable",
    "sentinel_write",
    "sentinel_readback",
    "sentinel_cleanup",
    "mcp_healthz",
    "mcp_readyz",
}
ROLLBACK_CHECK_NAMES = {
    "kernel_livez",
    "kernel_readyz",
    "kernel_healthz",
    "kernel_version",
    "installed_binary_sha256",
    "data_identity",
    "kernel_auth_configured",
    "kernel_auth_required",
    "kernel_auth_invalid_token",
    "kernel_auth_authorized",
    "existing_data_readable",
    "sentinel_write",
    "sentinel_readback",
    "sentinel_cleanup",
}


# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------
def _read_doc() -> str:
    assert DOC.is_file(), f"缺少结果文档：{DOC.relative_to(ROOT)}"
    text = DOC.read_text(encoding="utf-8")
    assert text.strip(), "结果文档为空"
    return text


def _skip_unless_real_088() -> None:
    if not KERNEL_BIN.is_file():
        pytest.skip(
            "需要 0.88 FreeBSD 真机部署（/usr/local/lightmem/lightmem-kernel 不存在），本机不伪造 PASS"
        )


def _run_root(args: list[str], timeout: int = 20) -> subprocess.CompletedProcess[str]:
    """读取 root 0700 证据目录/文件；缺少免密 sudo 时明确 skip。"""
    cmd = list(args)
    if not (hasattr(os, "geteuid") and os.geteuid() == 0):
        cmd = ["sudo", "-n", "-H", *args]
    try:
        proc = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout)
    except FileNotFoundError:
        pytest.skip("缺少 sudo，无法读取 root 0700 升级证据目录")
    except subprocess.TimeoutExpired:
        pytest.skip(f"执行取证命令超时：{args[0]}")
    if proc.returncode != 0:
        err = (proc.stderr or "").strip()
        low = err.lower()
        if "password" in low or "sudoers" in low or "not allowed" in low:
            pytest.skip(f"缺少免密 sudo 权限读取真机证据：{err[:160]}")
        pytest.fail(f"取证命令失败（rc={proc.returncode}）：{args[0]} -> {err[:300]}")
    return proc


def _list_ops() -> list[str]:
    _skip_unless_real_088()
    try:
        names = os.listdir(UPGRADE_DIR)
    except OSError:
        names = _run_root(["ls", "-1", str(UPGRADE_DIR)]).stdout.splitlines()
    return sorted(n for n in names if n.startswith("op-"))


def _load_json_root(path: Path) -> dict:
    try:
        raw = path.read_text(encoding="utf-8")
    except OSError:
        raw = _run_root(["cat", str(path)]).stdout
    data = json.loads(raw)
    assert isinstance(data, dict), f"{path} 不是 JSON 对象"
    return data


def _report(op_id: str) -> dict:
    return _load_json_root(UPGRADE_DIR / op_id / "report.json")


def _manifest(op_id: str) -> dict:
    return _load_json_root(UPGRADE_DIR / op_id / "manifest.json")


def _mode(path: Path) -> str:
    try:
        if hasattr(os, "geteuid") and os.geteuid() == 0:
            st = os.stat(path)
            return oct(st.st_mode & 0o777)[2:].zfill(3)
        mode = os.stat(path).st_mode & 0o777
        return oct(mode)[2:].zfill(3)
    except OSError:
        pass
    # FreeBSD: stat -f %Lp；GNU: stat -c %a
    proc = _run_root(["stat", "-f", "%Lp", str(path)])
    text = proc.stdout.strip()
    if not text:
        text = _run_root(["stat", "-c", "%a", str(path)]).stdout.strip()
    assert text, f"无法读取权限位：{path}"
    return text


def _read_tokens() -> dict:
    try:
        raw = TOKENS_FILE.read_text(encoding="utf-8")
    except OSError:
        raw = _run_root(["cat", str(TOKENS_FILE)]).stdout
    data = json.loads(raw)
    assert isinstance(data, dict) and data, "agent-tokens.json 不是非空对象"
    return data


def _primary_token(tokens: dict) -> tuple[str, dict]:
    for token, meta in sorted(tokens.items()):
        if isinstance(meta, dict) and meta.get("tenant_id") and meta.get("user_id"):
            return token, meta
    pytest.skip("没有同时含 tenant_id/user_id 的 token，无法验证鉴权/哨兵（不伪造 PASS）")


def _http(
    method: str,
    path: str,
    token: str | None = None,
    body: dict | None = None,
    base: str = KERNEL_BASE,
    timeout: float = 15.0,
) -> tuple[int, object]:
    data = json.dumps(body, ensure_ascii=False).encode("utf-8") if body is not None else None
    headers = {"Accept": "application/json"}
    if data is not None:
        headers["Content-Type"] = "application/json"
    if token:
        headers["Authorization"] = "Bearer " + token
    req = urllib.request.Request(base + path, data=data, method=method, headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            status = resp.status
    except urllib.error.HTTPError as exc:
        raw = exc.read().decode("utf-8", errors="replace")
        status = exc.code
    except (urllib.error.URLError, TimeoutError) as exc:
        pytest.fail(f"无法访问 {base}{path}：{exc}")
    try:
        parsed: object = json.loads(raw) if raw else None
    except json.JSONDecodeError:
        parsed = raw
    return status, parsed


def _check_map(checks: list[dict], expected: set[str]) -> dict[str, dict]:
    assert isinstance(checks, list) and checks, "verification/rollback checks 为空"
    by_name = {c.get("name"): c for c in checks}
    assert set(by_name) == expected, f"检查项集合不匹配：{sorted(set(by_name) ^ expected)}"
    for name, check in by_name.items():
        assert check.get("ok") is True, f"检查项 {name} 未通过：{check.get('detail')}"
    return by_name


def _search_ids(marker: str, tenant: str, token: str) -> tuple[bool, str, set[str]]:
    query = urllib.parse.urlencode({"tenant_id": tenant, "q": marker, "top_k": 5})
    status, body = _http("GET", f"/search?{query}", token)
    if status != 200 or not isinstance(body, list):
        return False, f"status={status}", set()
    ids = {m.get("memory_id") for m in body if isinstance(m, dict)}
    return True, f"status={status} matches={len(ids)}", ids


def _poll_search(marker: str, tenant: str, token: str, sentinel_id: str, want: bool, timeout: float = 5.0):
    deadline = time.monotonic() + timeout
    last = "no attempt"
    while time.monotonic() < deadline:
        ok_call, detail, ids = _search_ids(marker, tenant, token)
        last = detail
        if ok_call and ((sentinel_id in ids) is want):
            return True, last
        time.sleep(0.15)
    return False, last


# ---------------------------------------------------------------------------
# 文档 / 隔离守卫（无 0.88 也可运行）
# ---------------------------------------------------------------------------
def test_results_doc_records_real_evidence_and_go_no_go():
    text = _read_doc()
    required_terms = [
        "T-1267",
        "0.88",
        "FreeBSD 15.1",
        "T-1261～T-1267",
        "第一层",
        "第二层",
        "有条件 GO",
        "NO-GO",
        "不是蓝绿",
        "第二层不属于本报告的验收范围",
        "MinIO",
        "BLOCKED",
        "data_restored=false",
        "Linux systemd",
        "残留风险",
        "scratch",
        "memories=500",
        "sentinel=match",
        "T-1276",
        "T-1277",
        "T-1278",
        "0e55dc6",
        "d6445f2",
        "99f3c6b",
        "op-20261224t080701z-0d50f3",
        "op-20261224t081331z-e46cdf",
        "op-20261224t070810z-f17f58",
        "op-20261224t072553z-016548",
        "op-20261224t074200z-406a62",
        OLD_KERNEL_SHA,
        OLD_MCP_SHA,
        NEW_KERNEL_SHA,
        NEW_MCP_SHA,
        DATA_IDENTITY,
        "tests/test_lightmem_upgrade_family.py",
        "go test ./cmd/lightmem-upgrade/... -count=1",
        "81 passed",
        "0.88 真机",
    ]
    for term in required_terms:
        assert term in text, f"结果文档缺少真机证据/结论项：{term}"

    # 明确区分真机、单元/隔离、未测，且不能把一次成功等同蓝绿
    for term in (
        "## 2. 真机已测",
        "## 3. 单元 / 隔离测试",
        "## 4. 未测、失败与限制",
        "一次成功升级不等于蓝绿已实现",
        "数据库恢复与 schema 迁移未测",
        "不提供预编译包",
        "旧基线二进制无 livez/readyz 鉴权豁免",
        "MCP 仅验证健康/就绪/上游状态",
        "不拿本地 tar 冒充",
        "回滚只恢复程序/配置，永不自动恢复数据",
    ):
        assert term in text, f"结果文档缺少诚实边界说明：{term}"


def test_results_doc_covers_all_five_operations_and_fixes():
    text = _read_doc()
    for op in (OP_FAILED_BACKUP, OP_FAILED_BUILD_GIT, OP_FAILED_BUILD_CACHE, OP_SUCCESS, OP_ROLLBACK_DRILL):
        assert op in text, f"结果文档缺少操作记录：{op}"
    for term in (
        'column "data" does not exist',
        "dubious ownership",
        "proxy.golang.org",
        "scratch 库",
        "不恢复数据",
        "0700",
        "0600",
        "PGPASSFILE",
        "/livez",
        "/readyz",
        "/healthz",
        "401",
        "200",
        "/tools/memory/save",
        "/search",
        "/api/v1/gdpr/forget",
        "upstream_status=ok",
        "13 token",
    ):
        assert term in text, f"结果文档缺少真机验证细节：{term}"


# ---------------------------------------------------------------------------
# 0.88 真机证据（缺部署/权限时 skip）
# ---------------------------------------------------------------------------
def test_live_kernel_matches_successful_operation_version_and_hash():
    _skip_unless_real_088()
    ops = _list_ops()
    assert OP_SUCCESS in ops, f"缺少真机成功操作 {OP_SUCCESS}，现有：{ops}"
    rep = _report(OP_SUCCESS)
    assert rep.get("status") == "succeeded"
    assert rep.get("exit_code") == 0
    assert rep.get("message") in {"ok", "upgrade applied and verified"}

    verification = rep.get("verification") or {}
    assert verification.get("ok") is True
    assert verification.get("mode") == "new"
    assert verification.get("version") == EXPECTED_VERSION
    assert verification.get("data_identity") == DATA_IDENTITY

    status, health = _http("GET", "/healthz")
    assert status == 200 and isinstance(health, dict), f"/healthz 返回 {status}"
    assert health.get("status") == "ok"
    assert health.get("backend") == "pgvector"
    assert health.get("embedder") == "hash"
    assert health.get("profile") == "family"
    assert health.get("version") == EXPECTED_VERSION

    installed_kernel = hashlib.sha256(KERNEL_BIN.read_bytes()).hexdigest()
    installed_mcp = hashlib.sha256(MCP_BIN.read_bytes()).hexdigest()
    new_state = ((rep.get("changes") or {}).get("new")) or {}
    assert installed_kernel == NEW_KERNEL_SHA == new_state.get("binary_sha256")
    assert installed_mcp == NEW_MCP_SHA == new_state.get("mcp_binary_sha256")
    assert new_state.get("version") == EXPECTED_VERSION


def test_live_endpoints_auth_matrix_and_existing_data_retention():
    _skip_unless_real_088()
    for path, expected_status in (("/livez", "alive"), ("/readyz", "ok"), ("/healthz", "ok")):
        status, body = _http("GET", path)
        assert status == 200, f"{path} status={status}"
        assert isinstance(body, dict), f"{path} 响应不是 JSON 对象"
        assert body.get("status") == expected_status, f"{path} status 字段异常：{body}"
    assert _http("GET", "/healthz")[1].get("version") == EXPECTED_VERSION

    tokens = _read_tokens()
    primary_token, meta = _primary_token(tokens)
    tenant = meta["tenant_id"]
    assert len(tokens) >= 13, f"token 条数少于验收基线 13：{len(tokens)}"

    probe = urllib.parse.urlencode({"tenant_id": tenant, "q": "lmupg-auth-probe", "top_k": 1})
    status, _ = _http("GET", f"/search?{probe}")
    assert status == 401, f"无 token /search 应为 401，实际 {status}"
    status, _ = _http("GET", f"/search?{probe}", "lmupg-invalid-token-000000")
    assert status == 401, f"错误 token /search 应为 401，实际 {status}"
    status, body = _http("GET", f"/search?{probe}", primary_token)
    assert status == 200 and isinstance(body, list), f"有效 token /search 应 200，实际 {status}"

    # 旧记忆只读聚合：既有五类数据仍可读，数量不低于升级前基线
    kinds_query = urllib.parse.urlencode({"tenant_id": tenant})
    status, kinds = _http("GET", f"/metrics/kinds?{kinds_query}", primary_token)
    assert status == 200 and isinstance(kinds, dict), f"/metrics/kinds 返回 {status}"
    for kind, minimum in BASELINE_KINDS.items():
        assert kind in kinds, f"缺少既有 kind：{kind}"
        assert isinstance(kinds[kind], int) and kinds[kind] >= minimum, (
            f"kind {kind} 计数低于升级前基线 {minimum}：{kinds}"
        )

    # MCP 健康/就绪必须探通上游内核
    status, mcp_health = _http("GET", "/healthz", base=MCP_BASE)
    assert status == 200 and isinstance(mcp_health, dict)
    assert mcp_health.get("service") == "lightmem-mcp"
    assert mcp_health.get("status") == "ok"
    assert mcp_health.get("upstream_status") == "ok"
    status, mcp_ready = _http("GET", "/readyz", base=MCP_BASE)
    assert status == 200 and isinstance(mcp_ready, dict)
    assert mcp_ready.get("service") == "lightmem-mcp"
    assert mcp_ready.get("status") == "ok"


def test_live_sentinel_write_readback_cleanup_leaves_no_garbage():
    _skip_unless_real_088()
    tokens = _read_tokens()
    token, meta = _primary_token(tokens)
    tenant = meta["tenant_id"]
    uid = meta["user_id"]
    agent = meta.get("agent_id", "pytest-family")
    suffix = uuid.uuid4().hex
    marker = f"lmupg-pytest-{suffix}"
    sentinel_id = f"lmupg-pytest-{suffix}"
    payload = {
        "memory_id": sentinel_id,
        "idempotency_key": marker,
        "tenant_id": tenant,
        "user_id": uid,
        "agent_id": agent,
        "memory_kind": "fact",
        "fact": "lightmem-upgrade pytest temporary sentinel " + marker,
        "confidence": 0.9,
        "visibility": "tenant",
        "permission": {"owner": uid},
        "source": "lightmem-upgrade-pytest",
    }
    try:
        status, _ = _http("POST", "/tools/memory/save", token, payload)
        assert status in (200, 201), f"哨兵写入失败 status={status}"
        read_ok, detail = _poll_search(marker, tenant, token, sentinel_id, want=True)
        assert read_ok, f"哨兵未被 /search 读回：{detail}"
    finally:
        cleanup_status, _ = _http(
            "POST",
            "/api/v1/gdpr/forget",
            token,
            {"memory_id": sentinel_id, "actor": "pytest-lightmem-upgrade-family"},
        )
    assert 200 <= cleanup_status < 300, f"哨兵 GDPR 清理失败 status={cleanup_status}"
    gone, detail = _poll_search(marker, tenant, token, sentinel_id, want=False)
    assert gone, f"哨兵清理后仍可检索到：{detail} (memory_id={sentinel_id})"


def test_successful_operation_has_full_backup_and_restore_drill_evidence():
    _skip_unless_real_088()
    assert OP_SUCCESS in _list_ops()
    rep = _report(OP_SUCCESS)
    man = _manifest(OP_SUCCESS)

    assert rep.get("status") == "succeeded" and rep.get("exit_code") == 0
    phases = rep.get("phases") or []
    assert [(p.get("phase"), p.get("status")) for p in phases] == [
        ("preflight", "ok"),
        ("plan", "ok"),
        ("backup", "ok"),
        ("build", "ok"),
        ("install", "ok"),
        ("restart", "ok"),
        ("verify", "ok"),
    ]
    assert man.get("status") == "succeeded"

    changes = rep.get("changes") or {}
    assert changes.get("no_changes") is False
    changed = changes.get("changes") or []
    assert {c.get("path") for c in changed} == {
        str(KERNEL_BIN),
        str(MCP_BIN),
    }, f"成功升级变更范围不符（只应替换两个二进制）：{[c.get('path') for c in changed]}"
    assert all(c.get("kind") == "binary" for c in changed)
    assert sorted(changes.get("services_to_restart") or []) == ["lightmem", "lightmem_mcp"]
    assert changes.get("detail")

    new_state = changes.get("new") or {}
    assert new_state.get("version") == EXPECTED_VERSION
    assert new_state.get("binary_sha256") == NEW_KERNEL_SHA
    assert new_state.get("mcp_binary_sha256") == NEW_MCP_SHA
    assert new_state.get("data_identity") == DATA_IDENTITY
    assert rep.get("target", {}).get("digest", {}).get("binary_sha256") == OLD_KERNEL_SHA
    assert rep.get("target", {}).get("mcp", {}).get("binary_sha256") == OLD_MCP_SHA

    verification = rep.get("verification") or {}
    assert verification.get("ok") is True
    assert verification.get("version") == EXPECTED_VERSION
    assert verification.get("mode") == "new"
    assert verification.get("data_identity") == DATA_IDENTITY
    checks = _check_map(verification.get("checks") or [], SUCCESS_CHECK_NAMES)
    auth_detail = checks["kernel_auth_configured"].get("detail", "")
    assert "loaded 13 token entries" in auth_detail

    backups = rep.get("backups") or {}
    entries = backups.get("entries") or []
    assert len(entries) == 8, f"备份条目应为 8 项：{len(entries)}"
    by_path = {e.get("path"): e for e in entries}
    expected_paths = {
        "files/kernel.old",
        "files/profile.yaml",
        "files/rc.d/lightmem",
        "files/rc.conf",
        "files/agent-tokens.json",
        "files/mcp.old",
        "files/rc.d/lightmem_mcp",
        "data/pg_dump.fc",
    }
    assert set(by_path) == expected_paths
    assert by_path["files/kernel.old"].get("sha256") == OLD_KERNEL_SHA
    assert by_path["files/mcp.old"].get("sha256") == OLD_MCP_SHA
    for secret_path in ("files/agent-tokens.json", "data/pg_dump.fc"):
        assert by_path[secret_path].get("mode") == "0600", f"{secret_path} 必须 0600"
    pg = by_path["data/pg_dump.fc"]
    assert pg.get("size") == 186067
    assert str(pg.get("sha256", "")).startswith("e30e7cd7439f")
    assert len(str(pg.get("sha256", ""))) == 64

    drill = backups.get("restore_drill") or {}
    assert drill.get("performed") is True and drill.get("ok") is True
    drill_detail = drill.get("detail", "")
    for term in ("scratch db", "dropped", "tables=1", "memories=500", "sentinel=match"):
        assert term in drill_detail, f"restore_drill 缺少：{term}"

    notes = " ".join(backups.get("notes") or [])
    for term in ("BLOCKED", "minio", "no remote archive backup", "PGPASSFILE", "program/config only", "never data"):
        assert term in notes, f"备份边界 notes 缺少：{term}"
    assert rep.get("target", {}).get("archive", {}).get("backend") == "minio"

    # 磁盘备份 manifest 与报告一致，且操作/备份目录为 0700
    backup_manifest = _load_json_root(BACKUP_ROOT / OP_SUCCESS / "backup_manifest.json")
    assert len(backup_manifest.get("entries") or []) == 8
    assert (backup_manifest.get("restore_drill") or {}).get("ok") is True
    assert _mode(UPGRADE_DIR / OP_SUCCESS) == "700"
    assert _mode(BACKUP_ROOT / OP_SUCCESS) == "700"


def test_explicit_rollback_drill_restores_old_program_and_never_data():
    _skip_unless_real_088()
    assert OP_ROLLBACK_DRILL in _list_ops()
    rep = _report(OP_ROLLBACK_DRILL)
    man = _manifest(OP_ROLLBACK_DRILL)

    assert rep.get("status") == "rolled_back"
    assert rep.get("exit_code") == 0
    assert rep.get("message") == "rollback succeeded and verified old version"

    rollback = rep.get("rollback") or {}
    for key in ("triggered", "explicit", "restored", "verified"):
        assert rollback.get(key) is True, f"rollback.{key} 应为 true"
    assert rollback.get("data_restored") is False, "回滚绝不能恢复/覆盖数据库"
    assert rollback.get("reason") == "explicit rollback request"
    assert rollback.get("started_at") and rollback.get("finished_at")
    _check_map(rollback.get("checks") or [], ROLLBACK_CHECK_NAMES)

    verification = rep.get("verification") or {}
    assert verification.get("ok") is True
    assert verification.get("mode") == "rollback"
    assert verification.get("version") == EXPECTED_VERSION
    assert verification.get("data_identity") == DATA_IDENTITY
    _check_map(verification.get("checks") or [], ROLLBACK_CHECK_NAMES)

    phases = [(p.get("phase"), p.get("status")) for p in (rep.get("phases") or [])]
    assert phases[-1] == ("rollback", "ok")
    assert all(status == "ok" for _, status in phases)

    # manifest 保留被回滚演练的 old/new 版本，证明回到已验证的旧程序
    assert man.get("status") == "rolled_back" and man.get("phase") == "rollback"
    assert (man.get("old") or {}).get("version") == EXPECTED_VERSION
    assert (man.get("old") or {}).get("binary_sha256") == NEW_KERNEL_SHA
    assert (man.get("new") or {}).get("version") == DRILL_OLD_VERSION
    assert (man.get("new") or {}).get("binary_sha256") == DRILL_OLD_KERNEL_SHA
    assert (man.get("rollback") or {}).get("data_restored") is False
    assert _mode(UPGRADE_DIR / OP_ROLLBACK_DRILL) == "700"
    assert _mode(BACKUP_ROOT / OP_ROLLBACK_DRILL) == "700"

    # 先前成功操作仍为 succeeded；最终线上状态回到 99f3c6b
    success_rep = _report(OP_SUCCESS)
    assert success_rep.get("status") == "succeeded"
    assert success_rep.get("verification", {}).get("version") == EXPECTED_VERSION
    status, health = _http("GET", "/healthz")
    assert status == 200 and health.get("version") == EXPECTED_VERSION
    assert hashlib.sha256(KERNEL_BIN.read_bytes()).hexdigest() == NEW_KERNEL_SHA
    assert hashlib.sha256(MCP_BIN.read_bytes()).hexdigest() == NEW_MCP_SHA


def test_failed_attempts_were_rejected_before_install_and_kept_as_evidence():
    _skip_unless_real_088()
    ops = set(_list_ops())
    cases = {
        OP_FAILED_BACKUP: ('column "data" does not exist', "backup"),
        OP_FAILED_BUILD_GIT: ("dubious ownership", "build"),
        OP_FAILED_BUILD_CACHE: ("proxy.golang.org", "build"),
    }
    for op_id, (needle, last_phase) in cases.items():
        assert op_id in ops, f"缺少失败证据操作目录：{op_id}"
        rep = _report(op_id)
        man = _manifest(op_id)
        assert rep.get("status") == "failed" and rep.get("exit_code") == 5
        msg = f"{rep.get('message', '')}\n{rep.get('error', '')}"
        assert needle in msg, f"{op_id} 错误缺少根因 {needle!r}"
        phases = [(p.get("phase"), p.get("status")) for p in (rep.get("phases") or [])]
        assert phases[-1] == (last_phase, "failed"), f"{op_id} 最后阶段不符：{phases}"
        phase_names = [name for name, _ in phases]
        for forbidden in ("install", "restart", "verify", "rollback"):
            assert forbidden not in phase_names, f"{op_id} 不应进入 {forbidden}: {phases}"
        assert "verification" not in rep and "rollback" not in rep and "changes" not in rep
        assert man.get("status") == "failed"
        assert _mode(UPGRADE_DIR / op_id) == "700"


def test_results_doc_matches_real_operation_inventory():
    _skip_unless_real_088()
    text = _read_doc()
    ops = _list_ops()
    assert len(ops) >= 5, f"真机操作目录数量异常：{ops}"
    for op_id in ops:
        assert op_id in text, f"真机存在操作 {op_id} 但结果文档未记录"
    # 真机最新成功/回滚状态与文档结论一致
    latest = sorted(ops)[-1]
    assert latest == OP_ROLLBACK_DRILL, f"最新操作不是回滚演练：{latest}"
    assert _report(OP_ROLLBACK_DRILL).get("status") == "rolled_back"
    assert _report(OP_SUCCESS).get("status") == "succeeded"
