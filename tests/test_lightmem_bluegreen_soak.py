"""Tests for the isolated blue/green soak harness (T-1324).

Covers:
  - the evidence evaluator fails red on every required criterion
    (raw 5xx, disconnect, misroute, single-writer violation, switch/rollback
    count, row count, idempotency duplicate, fd/thread leak, production touch)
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
              switch_every: float, op_delay_ms: float = 20.0, timeout: float = 180.0):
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
    """A minimal synthetic GO evidence dict used for evaluator unit checks."""
    return {
        "raw_5xx": 0,
        "disconnects": 0,
        "misroutes": 0,
        "single_writer_violations": 0,
        "switch_count": 2,
        "rollback_count": 2,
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


def test_quick_soak_real_binaries_is_green_and_evidence_complete(bins, tmp_path):
    bin_dir = _bin_dir_with(tmp_path, bins)
    out = tmp_path / "soak-evidence.json"
    res, ev = _run_soak(bin_dir, out, soak_seconds=20, workers=6, switch_every=7,
                        op_delay_ms=25.0, timeout=180.0)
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