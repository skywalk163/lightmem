# -*- coding: utf-8 -*-
"""0.88 真机 60 分钟蓝绿 soak 证据校验（T-1325）。

证据 fixture 落在 `docs/plans/lightmem-bluegreen-soak-results.md` 的标记块里
（单一事实来源，不含任何凭据/密码/token）：

  - `<!-- T-1325-EVIDENCE:START --> ... <!-- T-1325-EVIDENCE:END -->`：
    `scripts/lightmem_bluegreen_soak.py --json --out evidence.json` 落盘 JSON 的
    忠实投影（除 `transitions/transition_errors` 聚合为 `transitions_summary` 外，
    其余字段原值保留；原始 623967 字节 evidence.json 的路径与 sha256 记在 meta 块）。
  - `<!-- T-1325-META:START --> ... <!-- T-1325-META:END -->`：
    运行环境与产物哈希（机器/uname/go 版本/启动与结束 load/命令/起止时间/
    退出码/三个原生二进制 sha256/生产只读探针 sha256/验收结论）。

本文件只解析并校验 fixture，不重新连接 0.88、不触发构建、不占用端口；
在任意 POSIX 环境运行 `python -m pytest -q tests/test_lightmem_bluegreen_soak_results.py`
即可复核这次真机长跑的判据与证据完整性。
"""
from __future__ import annotations

import hashlib
import json
import re
from pathlib import Path

import pytest

REPO_ROOT = Path(__file__).resolve().parents[1]
RESULTS_DOC = REPO_ROOT / "docs" / "plans" / "lightmem-bluegreen-soak-results.md"

_EV_RE = re.compile(
    r"<!--\s*T-1325-EVIDENCE:START\s*-->\s*```json\s*(\{.*?\})\s*```\s*<!--\s*T-1325-EVIDENCE:END\s*-->",
    re.S,
)
_META_RE = re.compile(
    r"<!--\s*T-1325-META:START\s*-->\s*```json\s*(\{.*?\})\s*```\s*<!--\s*T-1325-META:END\s*-->",
    re.S,
)
_HEX64 = re.compile(r"^[0-9a-f]{64}$")


def _load_blocks() -> tuple[dict, dict, str]:
    text = RESULTS_DOC.read_text(encoding="utf-8")
    m_ev = _EV_RE.search(text)
    m_meta = _META_RE.search(text)
    assert m_ev, "文档缺少 T-1325-EVIDENCE 标记块（evidence fixture）"
    assert m_meta, "文档缺少 T-1325-META 标记块（运行元数据）"
    ev = json.loads(m_ev.group(1))
    meta = json.loads(m_meta.group(1))
    return ev, meta, text


@pytest.fixture(scope="module")
def blocks():
    return _load_blocks()


# --------------------------------------------------------------------------- 历史保护
def test_t1324_history_preserved_and_t1325_section_appended(blocks):
    _, _, text = blocks
    # T-1324 历史结论/章节保持原样（只追加，不改历史）
    assert "T-1324" in text and "本机 5 分钟实跑" in text
    assert "python3 -m pytest -q tests/test_lightmem_bluegreen_soak.py" in text
    # T-1325 真机章节已追加，且位于 T-1324 历史章节之后
    idx_hist = text.index("## 本机 5 分钟实跑")
    idx_new = text.index("## 0.88 真机 60 分钟长跑")
    assert idx_new > idx_hist, "T-1325 章节必须追加在 T-1324 历史章节之后"


def test_fixture_contains_no_credentials(blocks):
    ev, meta, _ = blocks
    blob = json.dumps({"evidence": ev, "meta": meta}, ensure_ascii=False).lower()
    for bad in ("lims_pg_password", "ssh_pass", "ssh_password", "password=", "bearer ", "authorization:"):
        assert bad not in blob, f"fixture 疑似包含凭据片段: {bad!r}"
    cmd = (ev.get("command") or "") + " " + (meta.get("soak_command") or "")
    assert "prod_probe.sh" in cmd
    for sql in ("delete ", "update ", "insert "):
        assert sql not in cmd.lower()


# --------------------------------------------------------------------------- 运行环境与时长
def test_run_metadata_and_machine(blocks):
    ev, meta, _ = blocks
    assert meta.get("run_id") == "T-1325"
    assert meta.get("host") == "fb98"
    assert "FreeBSD" in meta.get("uname", "") and "15.1" in meta.get("uname", "")
    assert meta.get("ncpu") == 12
    assert meta.get("go_version", "").startswith("go version go1.25"), meta.get("go_version")
    assert meta.get("python_version") == "Python 3.12.13"
    assert "load averages" in meta.get("start_loadavg", "")
    assert "load averages" in meta.get("end_loadavg", "")
    # 本次为 nohup 后台运行，未捕获 shell 退出码：必须显式说明而不是伪造 0
    assert meta.get("exit_code") is None
    assert "NO-GO" in meta.get("exit_code_note", "")
    assert re.match(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$", meta.get("started_at_utc", ""))
    assert re.match(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$", meta.get("finished_at_utc", ""))
    assert meta["finished_at_utc"] > meta["started_at_utc"]
    assert "--soak-seconds 3600" in meta.get("soak_command", "")
    assert "--workers 12" in meta.get("soak_command", "")
    assert "--switch-every 30" in meta.get("soak_command", "")
    assert "--prod-probe-cmd" in meta.get("soak_command", "")
    assert meta.get("artifact_sha256"), "缺少产物哈希"
    for name in ("lightmem-gateway", "kernel-old", "kernel-new"):
        assert _HEX64.match(meta["artifact_sha256"].get(name, "")), (
            f"产物 {name} sha256 非法: {meta['artifact_sha256'].get(name)!r}")
    assert meta.get("raw_evidence_bytes") == 623967
    assert _HEX64.match(meta.get("raw_evidence_sha256", ""))
    assert _HEX64.match(meta.get("soak_log_sha256", ""))


def test_soak_duration_and_parameters(blocks):
    ev, meta, _ = blocks
    assert ev.get("soak_seconds_requested", 0) >= 3600, ev.get("soak_seconds_requested")
    assert ev.get("duration_s", 0) >= 3600.0, f"实际时长不足 60 分钟: {ev.get('duration_s')}"
    assert ev.get("workers") == 12
    assert ev.get("switch_every_s") == 30
    assert ev.get("total_requests", 0) == 32185
    assert ev.get("repo_commit", "").startswith("d120e5c5cecd9d6753779cebc436992cacd4b80d")
    assert ev.get("go_version", "").startswith("go version go1.25")
    assert ev.get("host") == "fb98"
    assert meta["go_version"] == ev["go_version"]
    assert ev.get("elapsed_total_s", 0) >= ev.get("duration_s", 0)


# --------------------------------------------------------------------------- 流量与单写者
def test_zero_5xx_disconnects_misroutes_and_single_writer(blocks):
    ev, _, _ = blocks
    assert ev.get("raw_5xx") == 0, ev.get("raw_5xx")
    assert ev.get("disconnects") == 0, ev.get("disconnects")
    assert ev.get("misroutes") == 0, ev.get("misroutes")
    assert ev.get("single_writer_violations") == 0, ev.get("single_writer_violations")
    sws = ev.get("single_writer_sampling") or {}
    assert sws.get("violations") == 0, sws
    assert sws.get("both_lease_true") == 0, sws
    assert sws.get("both_write_mode_rw") == 0, sws
    assert sws.get("saw_blue_writer") is True and sws.get("saw_green_writer") is True, sws
    # 状态码只有 200/201（无 4xx/5xx）
    for code in (ev.get("raw_status_counts") or {}):
        assert str(code) in ("200", "201"), f"出现非预期状态码 {code}"


def test_switch_failures_and_shortfall_recorded(blocks):
    """本次真机长跑真实失败：48/120 次切换失败，成功 switch/rollback 均低于计划值。"""
    ev, _, _ = blocks
    ts = ev.get("transitions_summary") or {}
    assert ts.get("total_attempts") == 120
    assert ts.get("ok") == {"switch": 36, "rollback": 36}
    assert ts.get("error") == 48
    assert ts.get("errors_by_reason") == {"old_readyz_503": 37, "old_readyz_unreachable": 11}
    assert len(ts.get("success_at_s") or []) == 72
    assert len(ts.get("error_at_s") or []) == 48
    assert min(ts["error_at_s"]) == 1410.0 and max(ts["error_at_s"]) == 3600.0
    # 与顶层计数字段一致
    assert ev.get("switch_count") == 36 and ev.get("rollback_count") == 36
    # 低于 60 分钟 / 每 30 秒计划（各约 60 次）→ 不能判 GO
    assert ev["switch_count"] < 60 and ev["rollback_count"] < 60
    assert ev["switch_count"] + ev["rollback_count"] + ts["error"] == 120


def test_rows_idempotency_and_sentinel(blocks):
    ev, _, _ = blocks
    assert ev.get("fresh_write_success", 0) == 8041
    assert ev.get("final_rows") == ev.get("expected_rows") == ev.get("fresh_write_success")
    ss = ev.get("sql_stats") or {}
    assert ss.get("rows") == ev.get("final_rows")
    assert ss.get("dup_facts_count") == 0 and ss.get("dup_keys_count") == 0, ss
    assert ss.get("duplicate_rows") == 0 and ss.get("idempotency_dups") == 0, ss
    assert ev.get("idempotency_dups") == 0
    assert ev.get("idempotent_replay_bad") == 0
    assert ev.get("idempotent_replay_noop") == 4026
    assert ev.get("sentinel_readable_after") is True
    counts = ev.get("raw_status_counts") or {}
    assert int(counts.get("201", -1)) == ev["fresh_write_success"], counts
    assert int(counts.get("200", -1)) == ev["total_requests"] - ev["fresh_write_success"], counts


def test_resources_no_sustained_leak(blocks):
    ev, meta, _ = blocks
    for name in ("rss", "fd", "threads"):
        for part in ("start", "peak", "end"):
            v = ev.get(f"{name}_{part}")
            assert isinstance(v, int) and v >= 0, f"{name}_{part}={v!r}"
    for name in ("fd", "threads"):
        start, end, peak = ev[f"{name}_start"], ev[f"{name}_end"], ev[f"{name}_peak"]
        limit = max(8, int(start * 0.5))
        assert end - start <= limit, f"{name} 泄漏趋势: start={start} peak={peak} end={end} limit={limit}"
        assert peak >= max(start, end), f"{name}_peak={peak} 应 >= start/end"
    res = meta.get("resources_reported") or {}
    assert res.get("rss_kb") == [ev["rss_start"], ev["rss_peak"], ev["rss_end"]], res
    assert res.get("fds") == [ev["fd_start"], ev["fd_peak"], ev["fd_end"]], res
    assert res.get("threads") == [ev["threads_start"], ev["threads_peak"], ev["threads_end"]], res


# --------------------------------------------------------------------------- 隔离与生产基线
def test_isolation_and_production_baseline_diff_is_probe_self_match(blocks):
    """production_baseline.unchanged=false 的根因是只读探针匹配到 soak 自身临时 gateway；
    生产实际指标前后一致，必须如实保留 unchanged=false 并记录归因与复查。"""
    ev, meta, _ = blocks
    iso = ev.get("isolation_baseline") or {}
    assert iso.get("production_touched") is False, iso
    assert iso.get("ports") == "loopback ephemeral"
    assert iso.get("production_like_paths_before") == iso.get("production_like_paths_after")
    prod = ev.get("production_baseline")
    assert isinstance(prod, dict), "缺少 production_baseline"
    assert prod.get("unchanged") is False, "本次基线前后输出不一致，不得伪造成 true"
    before = prod.get("before") or {}
    after = prod.get("after") or {}
    assert before.get("rc") == 0 and after.get("rc") == 0
    b_lines = before.get("stdout", "").splitlines()
    a_lines = after.get("stdout", "").splitlines()
    assert len(b_lines) == len(a_lines) == 10, (b_lines, a_lines)
    diffs = [(x, y) for x, y in zip(b_lines, a_lines) if x != y]
    assert len(diffs) == 1, f"应仅 ports 行不同: {diffs}"
    x, y = diffs[0]
    assert x.startswith("ports=") and y.startswith("ports=")
    assert "lightmem-k *:18443;lightmem-m *:18444;" in x
    assert "lightmem-g 127.0.0.1:55588" in y and "lightmem-g 127.0.0.1:35119" in y
    assert "lightmem-k *:18443;lightmem-m *:18444;" in y
    for needle in ("healthz=status=ok", "version=99f3c6b77b2a861b34e22c28305e49a3642998c3",
                   "pidfile_kernel_pid=16253", "pidfile_mcp_pid=13344",
                   "rows_total=511", "rows_by_kind="):
        assert needle in before["stdout"]
    assert _HEX64.match(before.get("stdout_sha256", ""))
    assert _HEX64.match(after.get("stdout_sha256", ""))
    assert before["stdout_sha256"] != after["stdout_sha256"]
    # run_prod_probe 对含尾换行的原始 stdout 求 sha256，stdout 字段本身已 strip
    assert hashlib.sha256((before["stdout"] + "\n").encode()).hexdigest() == before["stdout_sha256"]
    assert hashlib.sha256((after["stdout"] + "\n").encode()).hexdigest() == after["stdout_sha256"]
    assert meta.get("prod_probe_before_sha256") == before["stdout_sha256"]
    assert meta.get("prod_probe_after_sha256") == after["stdout_sha256"]
    # 复查记录：soak 结束再采样，ports 行恢复与 before 一致
    recheck = meta.get("prod_probe_recheck_after_soak", "")
    assert "18443" in recheck and "511" in recheck and "99f3c6b77b2a861b34e22c28305e49a3642998c3" in recheck
    assert "未篡改" in meta.get("prod_probe_notes", "") or "sha256sum" in meta.get("prod_probe_notes", "")


def test_verdict_is_honest_no_go_and_harness_gap_documented(blocks):
    ev, meta, text = blocks
    assert ev.get("verdict") == "NO-GO", f"verdict={ev.get('verdict')}"
    assert ev.get("verdict_failures") == [
        "production baseline changed during soak (production_baseline.unchanged != true)"
    ]
    assert meta.get("script_verdict") == "NO-GO"
    assert meta.get("acceptance_verdict") == "NO-GO"
    assert meta.get("verdict") == "NO-GO"
    reasons = meta.get("acceptance_verdict_reasons") or []
    assert len(reasons) >= 2
    joined = " ".join(reasons)
    assert "48/120" in joined and "old_readyz" in joined
    assert "production_baseline.unchanged=false" in joined
    # 文档正文必须明确写出 NO-GO、48/120 切换失败、探针自匹配归因与脚本判据缺口
    assert "**NO-GO**" in text
    assert "48/120 次周期切换失败" in text
    assert "evaluate_evidence` 未把" in text
    assert "非生产实际变更" in text
    harness_gap = meta.get("harness_gap", "")
    assert "evaluate_evidence" in harness_gap and "transition_errors" in harness_gap
    # 独立复核核心判据：流量/幂等/资源通过，但切换失败与基线标记 ⇒ 必为 NO-GO
    failures = []
    for key in ("raw_5xx", "disconnects", "misroutes", "single_writer_violations", "idempotency_dups"):
        if ev.get(key, 1) != 0:
            failures.append(f"{key}={ev.get(key)}")
    if ev.get("final_rows") != ev.get("expected_rows"):
        failures.append("rows mismatch")
    if ev.get("duration_s", 0) < 3600:
        failures.append("duration<3600")
    if (ev.get("production_baseline") or {}).get("unchanged") is not True:
        failures.append("production_baseline changed")
    if ev.get("sentinel_readable_after") is not True:
        failures.append("sentinel unreadable")
    ts = ev.get("transitions_summary") or {}
    if ts.get("error", 0) > 0 or ev.get("switch_count", 0) < 60 or ev.get("rollback_count", 0) < 60:
        failures.append("transitions failed or below plan")
    for name in ("fd", "threads"):
        start, end = ev.get(f"{name}_start"), ev.get(f"{name}_end")
        if start is None or end is None or end - start > max(8, int(start * 0.5)):
            failures.append(f"{name} leak")
    assert failures, "独立复核应至少检出 production_baseline changed 与切换失败"
    assert "production_baseline changed" in failures
    assert "transitions failed or below plan" in failures