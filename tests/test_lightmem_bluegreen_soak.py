"""Tests for the isolated blue/green soak harness (T-1324) and T-1344 criteria fixes.

Covers:
  - the evidence evaluator fails red on every required criterion
    (raw 5xx, disconnect, misroute, single-writer violation, switch/rollback
    count, row count, idempotency duplicate, fd/thread leak, production touch,
    and since T-1344: transition_errors == [] plus planned switch/rollback
    attainment)
  - a real quick soak (>= 20s) with real gateway + old/new kernel binaries on
    loopback ports / temp SQLite: verdict GO, zero raw 5xx / disconnect /
    misroute / single-writer violation, at least one switch and one rollback,
    SQL row count == successful fresh writes, zero idempotency duplicates, no
    fd or thread leak trend, complete evidence JSON fields
  - anti-proof #1: breaking the gateway write-gate queueing (writes are no
    longer held during handoff -> 503 E_READ_ONLY from the quiesced slot) must
    turn the soak verdict NO-GO with raw_5xx > 0
  - anti-proof #2: removing the write gate from the rollback path must turn
    the soak verdict NO-GO with raw_5xx > 0
  - T-1344 anti-proof #3: restoring the legacy evaluator (ignoring
    transition_errors) turns the new transition_errors assertion red
  - T-1344 prod probe parsing: loopback/temp-work-dir entries ignored (T-1325
    false-positive shape becomes unchanged), real changes (port/version/rc/
    sha256) still turn red

If the Go toolchain or build is unavailable the real-binary tests are skipped
explicitly (never a fake PASS).
"""

from __future__ import annotations

import importlib.util
import json
import os
import shutil
import subprocess
import sys
from pathlib import Path

import pytest

REPO_ROOT = Path(__file__).resolve().parents[1]
SCRIPT = REPO_ROOT / "scripts" / "lightmem_bluegreen_soak.py"
KERNEL_DIR = REPO_ROOT / "kernel"

REQUIRED_FIELDS = [
    "duration_s", "workers", "total_requests", "raw_5xx", "disconnects", "misroutes",
    "single_writer_violations", "switch_count", "rollback_count",
    "rss_start", "rss_peak", "rss_end", "fd_start", "fd_peak", "fd_end",
    "threads_start", "threads_peak", "threads_end", "final_rows", "idempotency_dups",
    "limitations",
]


def _load_soak_module():
    spec = importlib.util.spec_from_file_location("lightmem_bluegreen_soak", SCRIPT)
    mod = importlib.util.module_from_spec(spec)
    assert spec and spec.loader
    spec.loader.exec_module(mod)
    return mod


soak = _load_soak_module()


def _find_go():
    return soak.find_go()


@pytest.fixture(scope="session")
def bins(tmp_path_factory):
    go = _find_go()
    if not go:
        pytest.skip("go toolchain not found in PATH; real-binary soak tests skipped")
    out = tmp_path_factory.mktemp("soak-bins")
    try:
        return soak.build_binaries(out)
    except Exception as exc:  # noqa: BLE001
        pytest.skip(f"go build unavailable for real-binary soak tests: {exc}")


def _bin_dir_with(tmp_path: Path, bins: dict, gateway: Path | None = None) -> Path:
    d = tmp_path / "bins"
    d.mkdir(parents=True, exist_ok=True)
    gw = gateway or bins["gateway"]
    (d / "lightmem-gateway").symlink_to(gw)
    (d / "kernel-old").symlink_to(bins["kernel_old"])
    (d / "kernel-new").symlink_to(bins["kernel_new"])
    return d


def _run_soak(bin_dir: Path, out_path: Path, soak_seconds: float, workers: int,
              switch_every: float, op_delay_ms: float = 20.0, timeout: float = 180.0,
              prod_probe_cmd: str | None = None):
    cmd = [
        sys.executable, str(SCRIPT),
        "--bin-dir", str(bin_dir),
        "--soak-seconds", str(soak_seconds),
        "--workers", str(workers),
        "--switch-every", str(switch_every),
        "--op-delay-ms", str(op_delay_ms),
        "--drain-ms", "4000",
        "--handoff-ms", "6000",
        "--out", str(out_path),
        "--json",
    ]
    if prod_probe_cmd:
        cmd += ["--prod-probe-cmd", prod_probe_cmd]
    res = subprocess.run(cmd, cwd=str(REPO_ROOT), capture_output=True, text=True, timeout=timeout)
    evidence = json.loads(out_path.read_text(encoding="utf-8")) if out_path.exists() else None
    return res, evidence


def _mutated_gateway_bins(tmp_path: Path, bins: dict, patch_fn) -> Path:
    """Copy the kernel tree, apply patch_fn(kernel_copy_root), rebuild gateway only."""
    go = _find_go()
    assert go, "go toolchain required for anti-proof builds"
    kcopy = tmp_path / "kernel-src"
    shutil.copytree(KERNEL_DIR, kcopy)
    patch_fn(kcopy)
    gw_out = tmp_path / "mutated-gateway"
    env = dict(os.environ)
    env["PATH"] = os.path.dirname(go) + os.pathsep + env.get("PATH", "")
    res = subprocess.run([go, "build", "-o", str(gw_out), "./cmd/lightmem-gateway"],
                         cwd=kcopy, env=env, capture_output=True, text=True, timeout=300)
    assert res.returncode == 0, f"mutated gateway build failed:\n{res.stdout}\n{res.stderr}"
    return _bin_dir_with(tmp_path, bins, gateway=gw_out)


def _good_evidence() -> dict:
    """A minimal synthetic GO evidence dict used for evaluator unit checks.

    T-1344：补齐 transition_errors / 计划切换次数口径字段（soak 120s、每 30s 一次
    周期切换 → 计划 4 次 tick：switch 2 + rollback 2，与 switch_count/rollback_count 吻合）。
    """
    return {
        "raw_5xx": 0,
        "disconnects": 0,
        "misroutes": 0,
        "single_writer_violations": 0,
        "switch_count": 2,
        "rollback_count": 2,
        "soak_seconds_requested": 120.0,
        "switch_every_s": 30.0,
        "planned_transitions": 4,
        "planned_switch_count": 2,
        "planned_rollback_count": 2,
        "transition_errors": [],
        "final_rows": 100,
        "expected_rows": 100,
        "idempotency_dups": 0,
        "total_requests": 1000,
        "fd_start": 20, "fd_peak": 24, "fd_end": 21,
        "threads_start": 10, "threads_peak": 12, "threads_end": 11,
        "isolation_baseline": {"production_touched": False},
        "sentinel_readable_after": True,
    }


def test_evaluate_evidence_green_then_red_on_each_criterion():
    good = _good_evidence()
    verdict, failures = soak.evaluate_evidence(good)
    assert verdict == "GO" and failures == [], (verdict, failures)

    cases = [
        ("raw_5xx", 3),
        ("disconnects", 1),
        ("misroutes", 2),
        ("single_writer_violations", 1),
        ("switch_count", 0),
        ("rollback_count", 0),
        ("transition_errors", ["RuntimeError: switch to green failed: HTTP 409 precheck old_readyz 503"]),
        ("final_rows", 99),
        ("idempotency_dups", 1),
        ("fd_end", 200),
        ("threads_end", 100),
        ("total_requests", 0),
        ("sentinel_readable_after", False),
    ]
    for key, bad_val in cases:
        ev = dict(good)
        ev[key] = bad_val
        verdict, failures = soak.evaluate_evidence(ev)
        assert verdict == "NO-GO" and failures, f"{key}={bad_val!r} should be red"
    ev = dict(good)
    ev["isolation_baseline"] = {"production_touched": True}
    verdict, failures = soak.evaluate_evidence(ev)
    assert verdict == "NO-GO" and failures
    # Missing resource sample is a failure, not silently ignored.
    ev = dict(good)
    ev["fd_start"] = None
    verdict, failures = soak.evaluate_evidence(ev)
    assert verdict == "NO-GO" and failures


# ---------------------------------------------------------------------------
# T-1344：transition_errors / 计划切换次数达成率判据 + 反证
# ---------------------------------------------------------------------------

def test_planned_transition_counts_matches_documented_schedule():
    # 与 docs/plans/lightmem-bluegreen-soak-results.md 既有口径一致：
    # T-1324 300s/15s → 20 次 tick（10 switch + 10 rollback，与实测证据一致）；
    # T-1325 3600s/30s → 120 次 tick（switch/rollback 各约 60）；20s/7s → 2 次（1+1）。
    assert soak.planned_transition_counts(
        {"soak_seconds_requested": 300.0, "switch_every_s": 15.0}) == {
        "total": 20, "switch": 10, "rollback": 10}
    assert soak.planned_transition_counts(
        {"soak_seconds_requested": 3600.0, "switch_every_s": 30.0}) == {
        "total": 120, "switch": 60, "rollback": 60}
    assert soak.planned_transition_counts(
        {"soak_seconds_requested": 20.0, "switch_every_s": 7.0}) == {
        "total": 2, "switch": 1, "rollback": 1}
    # 旧证据缺字段 → 不产生计划判据（由既有 switch_count/rollback_count >= 1 兜底）。
    assert soak.planned_transition_counts({}) == {"total": None, "switch": None, "rollback": None}


def test_evaluate_evidence_transition_errors_and_plan_attainment():
    # ① 全绿计数但带 48 次 transition_errors → NO-GO，且唯一失败原因就是 transition_errors。
    ev = _good_evidence()
    ev.update({
        "soak_seconds_requested": 3600.0, "switch_every_s": 30.0,
        "planned_transitions": 120, "planned_switch_count": 60, "planned_rollback_count": 60,
        "switch_count": 60, "rollback_count": 60,
        "transition_errors": ["RuntimeError: switch to green failed: HTTP 409 precheck old_readyz 503"] * 48,
    })
    verdict, failures = soak.evaluate_evidence(ev)
    assert verdict == "NO-GO", "transition_errors 非空必须 NO-GO"
    assert any("transition_errors=48" in f for f in failures), failures
    assert len(failures) == 1, f"除 transition_errors 外应为全绿：{failures}"

    # ② T-1325 形状：48 次切换失败 + 实际成功仅 switch 36 / rollback 36（< 计划 60/60）→
    #    两条新判据都必须报（旧判据此前只报 production_baseline，会漏掉切换失败）。
    t1325 = dict(ev, switch_count=36, rollback_count=36)
    verdict, failures = soak.evaluate_evidence(t1325)
    assert verdict == "NO-GO"
    assert any("transition_errors=48" in f for f in failures), failures
    assert any("switch_count=36 < planned_switch_count=60" in f for f in failures), failures
    assert any("rollback_count=36 < planned_rollback_count=60" in f for f in failures), failures

    # ③ 没有 transition_errors 但次数未达计划（慢切换吞掉 tick / 计数不足）→ 仍 NO-GO。
    ev_short_switch = _good_evidence()
    ev_short_switch["switch_count"] = 1  # 计划 switch=2
    verdict, failures = soak.evaluate_evidence(ev_short_switch)
    assert verdict == "NO-GO"
    assert any("planned_switch_count=2" in f for f in failures), failures
    ev_short_rb = _good_evidence()
    ev_short_rb["rollback_count"] = 1  # 计划 rollback=2
    verdict, failures = soak.evaluate_evidence(ev_short_rb)
    assert verdict == "NO-GO"
    assert any("planned_rollback_count=2" in f for f in failures), failures


def _load_soak_module_from_source(src: str, name: str):
    import types

    mod = types.ModuleType(name)
    mod.__file__ = str(SCRIPT)
    exec(compile(src, str(SCRIPT), "exec"), mod.__dict__)
    return mod


def test_anti_proof_legacy_evaluator_ignores_transition_errors_turns_red():
    """反证：还原旧判据（删掉 transition_errors 判据块）后，同一份 48 次切换失败、
    计数全绿（60/60）的 evidence 会被旧判据判 GO —— 即新断言（必须 NO-GO）在旧实现上必红。"""
    src = SCRIPT.read_text(encoding="utf-8")
    begin_marker = "    # T-1344 anti-proof anchor: transition_errors criterion -- BEGIN"
    end_marker = "    # T-1344 anti-proof anchor: transition_errors criterion -- END"
    assert src.count(begin_marker) == 1 and src.count(end_marker) == 1, "anti-proof 锚点缺失"
    begin = src.index(begin_marker)
    end = src.index(end_marker)
    end_line = src.index("\n", end) + 1
    mutated = (src[:begin]
               + "    pass  # [T-1344 anti-proof] legacy evaluator ignores transition_errors\n"
               + src[end_line:])
    legacy = _load_soak_module_from_source(mutated, "lightmem_bluegreen_soak_legacy_t1344")

    ev = _good_evidence()
    ev.update({
        "soak_seconds_requested": 3600.0, "switch_every_s": 30.0,
        "switch_count": 60, "rollback_count": 60,
        "transition_errors": ["RuntimeError: switch to green failed: HTTP 409"] * 48,
    })
    legacy_verdict, legacy_failures = legacy.evaluate_evidence(ev)
    assert legacy_verdict == "GO" and legacy_failures == [], (
        "反证前提不成立：旧判据应当漏报 transition_errors", legacy_verdict, legacy_failures)
    new_verdict, new_failures = soak.evaluate_evidence(ev)
    assert new_verdict == "NO-GO" and any("transition_errors=48" in f for f in new_failures), new_failures


# ---------------------------------------------------------------------------
# T-1344：prod probe 端口/进程过滤口径（loopback 临时 gateway 不算生产变化）
# ---------------------------------------------------------------------------

_T1325_PROBE_BEFORE = "\n".join([
    "kernel_sha256=",
    "mcp_sha256=",
    "pidfile_kernel_pid=16253",
    "pidfile_mcp_pid=13344",
    "procs=workbuddy:13345:/usr/local/lightmem/lightmem-mcp;workbuddy:16254:/usr/local/lightmem/lightmem-kernel;",
    "ports=lightmem-k *:18443;lightmem-m *:18444;",
    "healthz=status=ok version=99f3c6b77b2a861b34e22c28305e49a3642998c3 backend=pgvector profile=family started_at=2026-12-24T08:19:01Z",
    "mcp_healthz=service=lightmem-mcp status=ok upstream_status=ok version=0.2.0",
    "rows_total=511",
    "rows_by_kind==10,event=132,fact=253,goal=9,lesson=12,preference=4,procedure=91,",
])
# after 复刻 T-1325 现场：旧探针把 soak 自身临时 gateway 的 loopback 端口与临时
# work-dir 进程也计入了（生产端口/版本/行数本身未变）。
_T1325_PROBE_AFTER = "\n".join([
    "kernel_sha256=",
    "mcp_sha256=",
    "pidfile_kernel_pid=16253",
    "pidfile_mcp_pid=13344",
    "procs=workbuddy:13345:/usr/local/lightmem/lightmem-mcp;workbuddy:16254:/usr/local/lightmem/lightmem-kernel;"
    "workbuddy:7777:/tmp/lims-soak-t1344/work/bin/lightmem-gateway;",
    "ports=lightmem-g 127.0.0.1:35119;lightmem-g 127.0.0.1:55588;lightmem-k *:18443;lightmem-m *:18444;",
    "healthz=status=ok version=99f3c6b77b2a861b34e22c28305e49a3642998c3 backend=pgvector profile=family started_at=2026-12-24T08:19:01Z",
    "mcp_healthz=service=lightmem-mcp status=ok upstream_status=ok version=0.2.0",
    "rows_total=511",
    "rows_by_kind==10,event=132,fact=253,goal=9,lesson=12,preference=4,procedure=91,",
])


def test_prod_probe_filter_ignores_loopback_temp_ports_and_keeps_real_changes_red():
    before = {"rc": 0, "stdout": _T1325_PROBE_BEFORE}
    after = {"rc": 0, "stdout": _T1325_PROBE_AFTER}
    # 先确认 fixture 真的还原了 T-1325 的原始差异（否则测试无意义）。
    assert before["stdout"] != after["stdout"]

    norm = soak.normalize_prod_probe_stdout(after["stdout"])
    assert "127.0.0.1" not in norm["ports"], norm["ports"]
    assert "lightmem-g" not in norm["ports"], norm["ports"]
    assert "lightmem-k *:18443" in norm["ports"], norm["ports"]
    assert "/tmp/" not in norm["procs"], norm["procs"]
    assert norm["procs"] == (
        "workbuddy:13345:/usr/local/lightmem/lightmem-mcp;"
        "workbuddy:16254:/usr/local/lightmem/lightmem-kernel"), norm["procs"]

    # 修正过滤后：before/after 规范形一致 → unchanged（T-1325 的误判被消除）。
    cmp = soak.compare_prod_probe(before, after)
    assert cmp["unchanged"] is True, cmp
    assert cmp["changed_fields"] == [], cmp
    assert cmp["normalized_before"]["ports"] == "lightmem-k *:18443;lightmem-m *:18444"
    assert cmp["normalized_after"]["ports"] == cmp["normalized_before"]["ports"]

    # 与 evaluate_evidence 联动：production_baseline（规范化后 unchanged=True）不再挡 GO。
    ev = _good_evidence()
    ev["production_baseline"] = {"unchanged": cmp["unchanged"], "changed_fields": cmp["changed_fields"]}
    verdict, failures = soak.evaluate_evidence(ev)
    assert verdict == "GO" and failures == [], (verdict, failures)

    # 真变化必须红：生产端口变化
    real_port = {"rc": 0, "stdout": after["stdout"].replace("lightmem-m *:18444", "lightmem-m *:18446")}
    c_port = soak.compare_prod_probe(before, real_port)
    assert c_port["unchanged"] is False and "ports" in c_port["changed_fields"], c_port
    ev_bad = dict(ev, production_baseline={"unchanged": c_port["unchanged"]})
    verdict, failures = soak.evaluate_evidence(ev_bad)
    assert verdict == "NO-GO" and any("production baseline changed" in f for f in failures), failures

    # 真变化必须红：健康检查版本变化
    real_ver = {"rc": 0, "stdout": after["stdout"].replace("version=99f3c6b77b2a", "version=deadbeef0000")}
    c_ver = soak.compare_prod_probe(before, real_ver)
    assert c_ver["unchanged"] is False and "healthz" in c_ver["changed_fields"], c_ver

    # 真变化必须红：二进制 sha256 变化
    real_hash = {"rc": 0, "stdout": after["stdout"].replace("kernel_sha256=\n", "kernel_sha256=abc123\n")}
    c_hash = soak.compare_prod_probe(before, real_hash)
    assert c_hash["unchanged"] is False and "kernel_sha256" in c_hash["changed_fields"], c_hash

    # 真变化必须红：探针自身失败（rc != 0）
    c_rc = soak.compare_prod_probe(before, {"rc": 1, "stdout": after["stdout"], "error": "boom"})
    assert c_rc["unchanged"] is False and "rc" in c_rc["changed_fields"], c_rc
    c_missing = soak.compare_prod_probe(before, None)
    assert c_missing["unchanged"] is False, c_missing


def test_quick_soak_real_binaries_is_green_and_evidence_complete(bins, tmp_path):
    bin_dir = _bin_dir_with(tmp_path, bins)
    out = tmp_path / "soak-evidence.json"
    # T-1344 集成：只读 prod probe 的 loopback 临时端口 / 临时 work-dir 进程在
    # before/after 间带 $$ 变化（模拟 T-1325 现场），规范化比对后应判 unchanged=True。
    probe = tmp_path / "fake_prod_probe.sh"
    probe.write_text(
        "#!/bin/sh\n"
        "echo 'kernel_sha256=abc123'\n"
        "echo 'mcp_sha256=def456'\n"
        "echo \"procs=workbuddy:1:/usr/local/lightmem/lightmem-kernel;"
        "workbuddy:2:/usr/local/lightmem/lightmem-mcp;"
        "workbuddy:$$:/tmp/lims-soak-tmp/work/bin/lightmem-gateway;\"\n"
        "echo \"ports=lightmem-k *:18443;lightmem-m *:18444;lightmem-g 127.0.0.1:$$;\"\n"
        "echo 'healthz=status=ok version=test'\n"
        "echo 'rows_total=7'\n", encoding="utf-8")
    os.chmod(probe, 0o755)
    res, ev = _run_soak(bin_dir, out, soak_seconds=20, workers=6, switch_every=7,
                        op_delay_ms=25.0, timeout=180.0,
                        prod_probe_cmd=f"sh {probe}")
    assert res.returncode == 0, (
        f"soak rc={res.returncode}\nstdout={res.stdout[-3000:]}\nstderr={res.stderr[-4000:]}\n"
        f"evidence={json.dumps(ev, ensure_ascii=False)[:3000] if ev else None}")
    assert ev is not None, "soak did not write evidence JSON"

    for field in REQUIRED_FIELDS:
        assert field in ev, f"evidence missing required field {field}"
    assert ev["limitations"], "limitations must be non-empty"

    # Hard zero-failure criteria.
    assert ev["raw_5xx"] == 0, f"raw 5xx observed: {ev['raw_status_counts']}"
    assert ev["disconnects"] == 0, f"disconnects: {ev.get('transitions')}"
    assert ev["misroutes"] == 0, f"misroutes: {ev['op_counts']} {ev['raw_status_counts']}"
    assert ev["single_writer_violations"] == 0, ev.get("single_writer_sampling")
    sw = ev["single_writer_sampling"]
    assert sw["both_lease_true"] == 0 and sw["both_write_mode_rw"] == 0
    assert sw["samples"] >= 10, f"too few valid single-writer samples: {sw}"
    assert sw["saw_blue_writer"] and sw["saw_green_writer"], sw

    # Transitions really happened and write-hold evidence exists.
    assert ev["switch_count"] >= 1 and ev["rollback_count"] >= 1, ev["transitions"]
    assert not ev["transition_errors"], ev["transition_errors"]
    # T-1344：计划切换次数口径（20s / 7s → 2 tick：1 switch + 1 rollback）与达成率。
    assert ev["planned_transitions"] == 2, ev["planned_transitions"]
    assert ev["planned_switch_count"] == 1 and ev["planned_rollback_count"] == 1, ev
    assert ev["switch_count"] >= ev["planned_switch_count"], ev["switch_count"]
    assert ev["rollback_count"] >= ev["planned_rollback_count"], ev["rollback_count"]
    kinds = [t["kind"] for t in ev["transitions"]]
    assert "switch" in kinds and "rollback" in kinds, kinds
    held_peaks = [(t.get("evidence") or {}).get("write_held_peak", 0) for t in ev["transitions"]]
    assert max(held_peaks) >= 1, f"no write_held_peak evidence: {ev['transitions']}"

    # Duration and traffic volume are genuine (not a stub).
    assert ev["duration_s"] >= 20.0, ev["duration_s"]
    assert ev["total_requests"] >= 200, ev["total_requests"]
    assert ev["fresh_write_success"] > 0 and ev["idempotent_replay_noop"] > 0, (
        ev["fresh_write_success"], ev["idempotent_replay_noop"])
    assert ev["idempotent_replay_bad"] == 0
    assert int(ev["raw_status_counts"].get("200", 0)) > 0
    assert int(ev["raw_status_counts"].get("201", 0)) == ev["fresh_write_success"]

    # SQLite consistency and idempotency.
    assert ev["final_rows"] == ev["expected_rows"] == ev["fresh_write_success"], ev["sql_stats"]
    assert ev["idempotency_dups"] == 0, ev["sql_stats"]
    assert ev["sql_stats"]["dup_facts_count"] == 0 and ev["sql_stats"]["dup_keys_count"] == 0

    # No sustained fd / thread leak trend (end vs start, with small tolerance).
    for name in ("fd", "threads"):
        start, end, peak = ev[f"{name}_start"], ev[f"{name}_end"], ev[f"{name}_peak"]
        assert start is not None and end is not None and peak is not None, (name, ev)
        assert peak >= min(start, end), (name, start, peak, end)
        limit = max(8, int(start * 0.5))
        assert end - start <= limit, f"{name} leak trend: start={start} peak={peak} end={end}"

    # Isolation and final state.
    assert ev["isolation_baseline"]["production_touched"] is False
    assert ev["sentinel_readable_after"] is True
    # T-1344：prod probe 原始输出因 loopback/临时进程不同 → raw 不等，但规范化后 unchanged=True。
    pb = ev["production_baseline"]
    assert pb is not None, "evidence 缺少 production_baseline"
    assert pb["raw_stdout_equal"] is False, pb
    assert pb["changed_fields"] == [], pb
    assert pb["unchanged"] is True, pb
    assert "127.0.0.1" not in (pb["normalized_before"]["ports"] + pb["normalized_after"]["ports"]), pb
    assert "/tmp/" not in (pb["normalized_before"]["procs"] + pb["normalized_after"]["procs"]), pb
    assert ev["verdict"] == "GO" and ev["verdict_failures"] == [], ev["verdict_failures"]
    v, f = soak.evaluate_evidence(ev)
    assert v == "GO" and f == [], (v, f)


def test_anti_proof_broken_write_gate_queue_turns_red(bins, tmp_path):
    """Drop the gateway write-gate hold: held writes must no longer be queued,
    so writes during the handoff hit the quiesced slot -> 5xx -> NO-GO."""

    def break_gate(kcopy: Path):
        p = kcopy / "cmd" / "lightmem-gateway" / "internal" / "proxy" / "proxy.go"
        src = p.read_text(encoding="utf-8")
        needle = "if isWrite && r.writeGateClosed {"
        assert src.count(needle) == 1, f"write gate condition not found exactly once: {src.count(needle)}"
        src = src.replace(needle, "if false && isWrite && r.writeGateClosed { // [T-1324 anti-proof] gate queue broken")
        p.write_text(src, encoding="utf-8")

    bin_dir = _mutated_gateway_bins(tmp_path, bins, break_gate)
    out = tmp_path / "soak-anti-gate.json"
    res, ev = _run_soak(bin_dir, out, soak_seconds=12, workers=6, switch_every=4,
                        op_delay_ms=5.0, timeout=150.0)
    assert ev is not None, f"anti-proof soak wrote no evidence; stderr={res.stderr[-2000:]}"
    assert res.returncode != 0, "anti-proof soak must not exit 0 when the write gate is broken"
    assert ev["verdict"] == "NO-GO", ev
    assert ev["raw_5xx"] > 0, (
        f"broken write gate should surface 5xx during handoff; got {ev['raw_status_counts']} / "
        f"transitions={ev['transitions']}")
    assert any("raw_5xx" in f for f in ev["verdict_failures"]), ev["verdict_failures"]


def test_anti_proof_removed_rollback_write_gate_turns_red(bins, tmp_path):
    """Remove the write gate from the rollback path only: the first switch is
    still gated, but writes during rollback hit the old-read-only slot -> NO-GO."""

    def remove_rollback_gate(kcopy: Path):
        p = kcopy / "cmd" / "lightmem-gateway" / "internal" / "control" / "switch_b3.go"
        src = p.read_text(encoding="utf-8")
        marker = "s.Router.CloseWriteGate()"
        first = src.index(marker)
        second = src.index(marker, first + 1)
        rollback_fn = src.index("func (s *Server) handleLiveRollback")
        assert rollback_fn < second, "second CloseWriteGate is not inside the rollback path"
        assert src.index("func (s *Server) handleSwitch") < first < rollback_fn
        # Strip only the rollback-path gate call.
        src = (src[:second] + "// [T-1324 anti-proof] rollback write gate removed\n" +
               src[second + len(marker):])
        p.write_text(src, encoding="utf-8")

    bin_dir = _mutated_gateway_bins(tmp_path, bins, remove_rollback_gate)
    out = tmp_path / "soak-anti-rollback.json"
    res, ev = _run_soak(bin_dir, out, soak_seconds=14, workers=6, switch_every=4,
                        op_delay_ms=5.0, timeout=150.0)
    assert ev is not None, f"anti-proof soak wrote no evidence; stderr={res.stderr[-2000:]}"
    assert res.returncode != 0, "anti-proof soak must not exit 0 when rollback gate is removed"
    assert ev["verdict"] == "NO-GO", ev
    assert ev["rollback_count"] >= 1, f"rollback did not happen: {ev['transitions']}"
    assert ev["raw_5xx"] > 0, (
        f"removed rollback gate should surface 5xx during rollback; got {ev['raw_status_counts']} / "
        f"transitions={ev['transitions']}")
    assert any("raw_5xx" in f for f in ev["verdict_failures"]), ev["verdict_failures"]