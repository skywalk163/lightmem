# -*- coding: utf-8 -*-
"""T-1241：异步提炼 / 混合检索离线只读探针的验收测试。

测试原则：
  * 调用探针在隔离临时目录真实运行，读取生成的 JSON 结果并断言判决有据；
  * 不把未测收益写为通过；反证用例确保缺证据时 fail-closed、伪造准入也不自动 continue；
  * 断言默认配置、kernel/、go.mod/go.sum 零改动，且探针未声称实现了异步插件。
"""

from __future__ import annotations

import json
import math
import subprocess
import sys
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parent.parent
PROBE = REPO_ROOT / "scripts" / "probe_lightmem_plugins.py"
REPORT = REPO_ROOT / "docs" / "plans" / "lightmem-upgrade-20261223-async-hybrid.md"
ALLOWED_PATHS = {
    "scripts/probe_lightmem_plugins.py",
    "tests/test_lightmem_plugin_probe.py",
    "docs/plans/lightmem-upgrade-20261223-async-hybrid.md",
}


def run_probe(out_dir: Path, evidence_root: Path | None = None) -> subprocess.CompletedProcess:
    cmd = [sys.executable, str(PROBE), "--out", str(out_dir)]
    if evidence_root is not None:
        cmd += ["--evidence-root", str(evidence_root)]
    return subprocess.run(cmd, capture_output=True, text=True, encoding="utf-8", timeout=120)


def load_result(out_dir: Path) -> dict:
    return json.loads((out_dir / "probe_result.json").read_text(encoding="utf-8"))


def p95(values: list[float]) -> float:
    ordered = sorted(values)
    k = (len(ordered) - 1) * 0.95
    lo = math.floor(k)
    hi = min(lo + 1, len(ordered) - 1)
    return round(ordered[lo] + (ordered[hi] - ordered[lo]) * (k - lo), 3)


def test_probe_runs_in_isolated_tempdir(tmp_path: Path) -> None:
    out = tmp_path / "probe-out"
    proc = run_probe(out)
    assert proc.returncode == 0, proc.stderr
    result_path = out / "probe_result.json"
    assert result_path.is_file()
    assert (out / "t1240_evidence_snapshot.json").is_file()
    assert (out / "async_stub" / "baseline_journal.jsonl").is_file()
    assert (out / "hybrid_index" / "lexical_bm25_index.json").is_file()
    assert (out / "hybrid_index" / "dense_trigram_index.json").is_file()
    # 所有产物必须落在隔离目录内，不污染仓库
    result = load_result(out)
    for rel in result["async_consolidation_probe"]["summary"]["artifacts"].values():
        assert (out / rel).exists()
    for rel in result["hybrid_retrieval_probe"]["summary"]["index_artifacts"].values():
        assert (out / rel).is_file()


def test_verdict_is_evidence_based_not_hardcoded(tmp_path: Path) -> None:
    out = tmp_path / "verdict"
    assert run_probe(out).returncode == 0
    r = load_result(out)
    gate = r["admission_gate"]
    async_benefit = r["async_consolidation_probe"]["summary"]["benefit_over_baseline_demonstrated"]
    hybrid_benefit = r["hybrid_retrieval_probe"]["summary"]["benefit_over_baseline_demonstrated"]
    expected = "continue" if (gate["admission_met"] and (async_benefit or hybrid_benefit)) else "defer"
    assert r["verdict"] == expected
    assert r["verdict"] in ("continue", "defer")
    if r["verdict"] == "defer":
        assert r["verdict_reasons"], "defer 必须写明有据理由"
        gate_reason = next((x for x in r["verdict_reasons"] if "准入条件未满足" in x), "")
        unmet = {name for name, chk in gate["checks"].items() if not chk["met"]}
        listed = set(gate_reason.split("：", 1)[-1].split("（", 1)[0].split(", "))
        if unmet:
            assert listed == unmet


def test_admission_gate_uses_real_t1240_measurements(tmp_path: Path) -> None:
    out = tmp_path / "gate"
    assert run_probe(out).returncode == 0
    gate = load_result(out)["admission_gate"]
    raw = json.loads((REPO_ROOT / "eval/context_assets/results/raw_results.json").read_text(encoding="utf-8"))
    traces = json.loads((REPO_ROOT / "eval/context_assets/results/request_traces.json").read_text(encoding="utf-8"))
    recall_200 = [
        float(t["elapsed_ms"])
        for t in traces
        if t.get("status") == 200 and (
            str(t.get("path", "")).startswith("/tools/memory/recall/budget")
            or str(t.get("path", "")).startswith("/assets/recall")
        )
    ]
    m = gate["measured"]
    assert m["t1240_verdict"] == "GO"
    assert m["B_vs_A_bytes_reduction"] == raw["go_no_go"]["benefit"]["B_vs_A_bytes_reduction"]
    assert m["C_vs_A_bytes_reduction"] == raw["go_no_go"]["benefit"]["C_vs_A_bytes_reduction"]
    assert m["http_requests_count"] == len(traces)
    assert m["recall_200_count"] == len(recall_200)
    assert m["recall_200_p95_ms"] == p95(recall_200)
    assert m["labeled_recall_gap"] is None
    assert gate["admission_met"] is False
    assert gate["checks"]["online_recall_latency_bottleneck"]["met"] is False
    assert gate["checks"]["labeled_recall_gap"]["met"] is False


def test_no_implemented_plugins_or_default_changes(tmp_path: Path) -> None:
    out = tmp_path / "zero"
    assert run_probe(out).returncode == 0
    r = load_result(out)
    assert r["implemented_plugins"] == []
    assert r["production_default_changed"] is False
    assert r["external_services_added"] == []
    assert r["third_party_dependencies_added"] == []
    assert r["skill_auto_activation_allowed"] is False
    assert r["async_consolidation_probe"]["scenarios"]
    for sc in r["async_consolidation_probe"]["scenarios"]:
        assert sc["skill_auto_activated"] is False
        assert "async_candidate_not_implemented" in sc
    assert r["hybrid_retrieval_probe"]["summary"]["third_party_dependencies"] == 0
    assert r["hybrid_retrieval_probe"]["summary"]["external_index_services"] == 0
    assert all(c["verified"] for c in r["source_existing_capabilities"])


def test_async_fault_injection_evidence_and_idempotency(tmp_path: Path) -> None:
    out = tmp_path / "async"
    assert run_probe(out).returncode == 0
    r = load_result(out)["async_consolidation_probe"]
    names = {s["fault"] for s in r["scenarios"]}
    assert names == {"process_restart", "task_cancelled", "retry", "duplicate_delivery", "concurrent_update"}
    for sc in r["scenarios"]:
        assert sc["input_sha256"] and sc["output_sha256"] and sc["idempotency_key"]
        assert sc["original_evidence_preserved"] is True
        assert sc["baseline"]["state_correct"] is True
        assert sc["async_candidate_not_implemented"]["state_correct"] is True
    s = r["summary"]
    assert s["original_evidence_preserved_all"] is True
    assert s["input_output_idempotency_keys_recorded"] is True
    assert s["baseline_recovery_rate"] == 1.0
    assert s["baseline_queue_backlog_max"] == 0
    assert s["candidate_queue_backlog_max"] >= 1
    assert s["candidate_tail_ms_worst"] > s["baseline_tail_ms_worst"]
    assert s["benefit_over_baseline_demonstrated"] is False


def test_hybrid_probe_checks_baseline_first_and_flags_probe_labels(tmp_path: Path) -> None:
    out = tmp_path / "hybrid"
    assert run_probe(out).returncode == 0
    h = load_result(out)["hybrid_retrieval_probe"]
    s = h["summary"]
    assert s["corpus_size"] >= 8 and s["query_count"] >= 6
    assert s["labels_are_probe_only_synthetic"] is True
    assert s["labels_are_production_human_recall_gaps"] is False
    assert "BM25-formula keyword" in h["baseline"]
    assert h["pluggable_config"]["bm25_k1"] == 1.2 and h["pluggable_config"]["bm25_b"] == 0.75
    assert 0.0 <= s["baseline_recall_at_3"] <= 1.0
    assert 0.0 <= s["hybrid_recall_at_3"] <= 1.0
    assert s["delta_recall_at_3"] == round(s["hybrid_recall_at_3"] - s["baseline_recall_at_3"], 4)
    assert s["benefit_over_baseline_demonstrated"] == (
        s["delta_recall_at_3"] >= s["benefit_threshold_delta_recall_at_3"]
    )
    assert s["hybrid_persistent_index_bytes"] > s["baseline_persistent_index_bytes"]


def test_report_matches_probe_measurements(tmp_path: Path) -> None:
    out = tmp_path / "report"
    assert run_probe(out).returncode == 0
    r = load_result(out)
    text = REPORT.read_text(encoding="utf-8")
    assert "defer" in text
    assert "尚未实现" in text
    assert "零默认变更" in text
    assert str(r["admission_gate"]["measured"]["recall_200_p95_ms"]) in text
    assert str(r["async_consolidation_probe"]["summary"]["candidate_tail_ms_worst"]) in text
    assert str(r["hybrid_retrieval_probe"]["summary"]["delta_recall_at_3"]) in text
    assert "已实测" in text and "源码已有" in text and "未测" in text


def test_counter_evidence_missing_files_fails_closed(tmp_path: Path) -> None:
    empty_root = tmp_path / "no-evidence"
    empty_root.mkdir()
    out = tmp_path / "fail-closed"
    proc = run_probe(out, evidence_root=empty_root)
    assert proc.returncode != 0
    assert not (out / "probe_result.json").exists()
    assert "缺少 T-1240 实测证据" in proc.stderr


def test_counter_evidence_fabricated_gate_does_not_auto_continue(tmp_path: Path) -> None:
    """反证：即便人为喂入满足准入阈值的证据，未证明候选收益也不得写 continue。"""
    fake_root = tmp_path / "fake-evidence"
    (fake_root / "eval/context_assets/results").mkdir(parents=True)
    raw = json.loads(
        (REPO_ROOT / "eval/context_assets/results/raw_results.json").read_text(encoding="utf-8")
    )
    raw["labeled_recall_gap"] = 0.35
    raw["runtime_audit"]["memory_count"] = 5000
    (fake_root / "eval/context_assets/results/raw_results.json").write_text(
        json.dumps(raw, ensure_ascii=False), encoding="utf-8"
    )
    traces = [
        {"status": 200, "path": "/tools/memory/recall/budget", "elapsed_ms": 250.0},
        {"status": 200, "path": "/tools/memory/recall/budget", "elapsed_ms": 260.0},
    ]
    (fake_root / "eval/context_assets/results/request_traces.json").write_text(
        json.dumps(traces, ensure_ascii=False), encoding="utf-8"
    )
    out = tmp_path / "fake-gate"
    assert run_probe(out, evidence_root=fake_root).returncode == 0
    r = load_result(out)
    assert r["admission_gate"]["admission_met"] is True
    assert r["verdict"] == "defer", "准入满足但未证明候选收益时仍不得自动 continue"
    assert any("未降低尾延迟" in x or "recall@3 提升" in x for x in r["verdict_reasons"])


def test_only_allowed_paths_modified() -> None:
    diff = subprocess.run(
        ["git", "diff", "--name-only", "HEAD"],
        cwd=REPO_ROOT, capture_output=True, text=True, encoding="utf-8", timeout=30,
    )
    assert diff.returncode == 0, diff.stderr
    untracked = subprocess.run(
        ["git", "ls-files", "--others", "--exclude-standard"],
        cwd=REPO_ROOT, capture_output=True, text=True, encoding="utf-8", timeout=30,
    )
    assert untracked.returncode == 0, untracked.stderr
    changed = {
        p.strip() for p in (diff.stdout + "\n" + untracked.stdout).splitlines()
        if p.strip() and not p.strip().startswith(".hive/")
    }
    assert changed <= ALLOWED_PATHS, f"出现越界改动：{changed - ALLOWED_PATHS}"
    assert (REPO_ROOT / "kernel" / "rank_fusion.go").is_file()
    assert "go.mod" not in changed and "go.sum" not in changed


def test_probe_repeatable(tmp_path: Path) -> None:
    a, b = tmp_path / "a", tmp_path / "b"
    assert run_probe(a).returncode == 0 and run_probe(b).returncode == 0
    ra, rb = load_result(a), load_result(b)
    for r in (ra, rb):
        r["hybrid_retrieval_probe"]["summary"].pop("measured_local_ms_informational")
    assert ra == rb
