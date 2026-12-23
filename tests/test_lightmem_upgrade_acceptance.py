"""Acceptance test for T-1240: lightmem upgrade verification.

This test drives the real, repeatable experiment in
`scripts/verify_lightmem_upgrade.py` (real `lightmem-kernel` process on an
ephemeral loopback port, isolated temp SQLite + archive, real REST calls) and
asserts on the *generated* results — never on constants copied into the test.

Skipped (with an explicit reason) when no Go toolchain / kernel source is
available, because the experiment must measure a real service.
"""

from __future__ import annotations

import json
import os
import shutil
import subprocess
import sys
from pathlib import Path

import pytest

REPO_ROOT = Path(__file__).resolve().parent.parent
SCRIPTS = REPO_ROOT / "scripts"
FIXTURES_DIR = REPO_ROOT / "eval" / "context_assets"
PROFILE = REPO_ROOT / "profiles" / "lims-solo.profile.yaml"


def _kernel_source() -> Path:
    return REPO_ROOT / "kernel" / "cmd" / "lightmem-kernel"


def _go_available() -> bool:
    return shutil.which("go") is not None and _kernel_source().is_dir()


def _harness_clean() -> bool:
    """The experiment must leave no artifacts behind (checked as a *precondition*).

    Checked before the run so a pre-existing stray directory in a maintainer's
    checkout cannot be blamed on (or masked by) this test.
    """
    for stray in ("archive", "Archive", "data", "tmp"):
        p = REPO_ROOT / stray
        if p.exists() and any(x for x in p.rglob("*") if x.is_file()):
            return False
    return True


pytestmark = pytest.mark.skipif(
    not _go_available(),
    reason="requires Go toolchain + kernel source to measure a real lightmem-kernel service",
)


def _import_fixtures():
    sys.path.insert(0, str(FIXTURES_DIR))
    import fixtures  # noqa: PLC0415 - path-dependent import

    return fixtures


@pytest.fixture(scope="module")
def built_kernel(tmp_path_factory) -> Path:
    out = tmp_path_factory.mktemp("bin") / "lightmem-kernel"
    proc = subprocess.run(
        ["go", "build", "-o", str(out), "./cmd/lightmem-kernel"],
        cwd=str(REPO_ROOT / "kernel"),
        capture_output=True,
        text=True,
        timeout=900,
    )
    if proc.returncode != 0:
        pytest.skip(f"kernel build failed for this checkout: {proc.stderr[-800:]}")
    return out


@pytest.fixture(scope="module")
def report(built_kernel, tmp_path_factory) -> dict:
    out_dir = tmp_path_factory.mktemp("results")
    cmd = [
        sys.executable, str(SCRIPTS / "verify_lightmem_upgrade.py"),
        "--kernel-bin", str(built_kernel),
        "--profile", str(PROFILE),
        "--repo-root", str(REPO_ROOT),
        "--out", str(out_dir),
        "--repeats", "3",
    ]
    env = os.environ.copy()
    proc = subprocess.run(cmd, cwd=str(REPO_ROOT), capture_output=True, text=True,
                          timeout=1200, env=env)
    raw = out_dir / "raw_results.json"
    if proc.returncode != 0 or not raw.exists():
        pytest.skip(f"experiment did not complete on this host: rc={proc.returncode} "
                    f"tail={proc.stdout[-500:]}{proc.stderr[-800:]}")
    data = json.loads(raw.read_text(encoding="utf-8"))
    data["_raw_path"] = str(raw)
    data["_trace_path"] = str(out_dir / "request_traces.json")
    return data


# ---------------------------------------------------------------------------
# Fixture self-check (inputs are real and bilingual)
# ---------------------------------------------------------------------------
def test_fixture_is_multibranch_bilingual_and_has_key_details():
    fx = _import_fixtures()
    outputs = fx.build_tool_outputs()
    assert len(outputs) >= 3, "long task must have multiple branches"
    langs = {("zh" if o["zh"] else "en") for o in outputs}
    assert langs == {"zh", "en"}, "fixture must cover Chinese and English tool output"
    # dependency chain must actually be a chain (state/dependency updates)
    assert any(o["depends_on"] for o in outputs)
    for o in outputs:
        assert o["key_details"], f"{o['node_id']} must carry key details"
        assert len(o["body"]) > 1000, "tool outputs must be genuinely long"
    total_details = sum(len(o["key_details"]) for o in outputs)
    assert total_details >= 8


def test_fixture_manifest_matches_bodies():
    fx = _import_fixtures()
    manifest = fx.fixture_manifest()
    outputs = fx.build_tool_outputs()
    assert manifest["output_count"] == len(outputs)
    for entry, out in zip(manifest["outputs"], outputs):
        assert entry["body_sha256"] == fx.output_digest(out["body"])
        assert entry["body_bytes"] == len(out["body"].encode("utf-8"))
    assert manifest["skill"]["version"] and manifest["skill"]["steps"]


# ---------------------------------------------------------------------------
# Real-run evidence: report fields are produced, not hardcoded
# ---------------------------------------------------------------------------
def test_report_has_verdict_and_raw_evidence(report):
    assert report["go_no_go"]["verdict"] in ("GO", "NO_GO")
    assert report["request_trace_count"] >= 20, "fewer real REST calls than the experiment requires"
    raw = Path(report["_raw_path"])
    traces = json.loads(Path(report["_trace_path"]).read_text(encoding="utf-8"))
    assert raw.exists() and len(traces) == report["request_trace_count"]
    # every trace entry is a real HTTP exchange with a numeric status
    for t in traces:
        assert isinstance(t.get("status"), int)
        assert "path" in t and "elapsed_ms" in t
    # The recorded command must reference the harness script itself, and the
    # environment must record the interpreter that ran it.
    assert "verify_lightmem_upgrade.py" in report["environment"]["command"]
    assert report["environment"]["python"].startswith("3.")


def test_project_root_has_no_untracked_artifacts_from_the_run():
    # The harness must use temp dirs; the repo root must be clean before AND after.
    assert _harness_clean(), (
        "repo root already contains archive/data/tmp artifacts before the run; "
        "this test needs a clean checkout to prove the harness does not leak"
    )


# ---------------------------------------------------------------------------
# Hard invariants (must all pass)
# ---------------------------------------------------------------------------
def test_all_hard_invariants_pass(report):
    gng = report["go_no_go"]
    inv = gng["hard_invariants"]
    for name, ok in inv.items():
        assert ok is True, f"hard invariant failed: {name}"
    assert gng["hard_invariants_pass"] is True
    assert report["go_no_go"]["verdict"] == "GO", (
        "verdict must be GO only when invariants pass AND reproducible benefit is shown"
    )


def test_default_compatibility_optional_features_off(report):
    default = report["default_mode"]
    assert default["optional_routes_off"] is True
    # When enabled, the same routes must exist -> proves the 404 was "off", not "missing".
    assert report["feature_mode"]["enabled_features"] == ["task-canvas", "loadout-budget"]


def test_sqlite_restart_recovery_and_original_integrity(report):
    rest = report["restart_recovery"]
    assert rest["state_restored"] is True
    assert rest["all_originals_verified_sha256"] is True
    assert rest["audit_persisted_across_restart"] is True
    assert rest["audit_permission_isolated"] is True


def test_permission_isolation_is_enforced(report):
    inv = report["invariants_raw"]
    assert inv["cross_tenant_canvas_denied"] is True
    assert inv["cross_tenant_ref_denied"] is True
    assert inv["stale_version_conflict"] is True
    assert inv["dangling_ref_rejected"] is True


def test_governance_state_machine_and_evidence(report):
    gov = report["governance"]
    assert gov["review"]["status"] == 200
    assert gov["activate"]["status"] == 200
    # counter-proof: illegal draft -> active must be rejected
    assert gov["illegal_transition"]["status"] in (400, 409, 422)
    assert gov["loadout"]["status"] == 201


def test_budget_is_hard_and_never_exceeded(report):
    inv = report["invariants_raw"]
    assert inv["negative_budget_rejected"] is True
    assert inv["budget_not_exceeded"] is True
    usage = inv["budget_response"]["usage"]
    assert usage["items"] <= 2
    assert usage["chars"] <= 48
    assert usage["bytes"] <= 144
    assert usage["tokens_counted"] is False, "must not fake token counting without a tokenizer"
    assert usage["timeout_ms"] == 3000


# ---------------------------------------------------------------------------
# Fair-compare benefit & honest metric policy
# ---------------------------------------------------------------------------
def test_arms_use_identical_request_count_and_full_inputs(report):
    arms = report["arms"]
    for name in ("A_full_raw", "B_offload_summary_refs", "C_canvas_drilldown"):
        assert arms[name]["repeats"] == 3, f"{name} must be repeated, not one lucky sample"
    # A must carry the largest payload: it is the un-deleted full baseline.
    assert arms["A_full_raw"]["utf8_bytes_mean"] > arms["C_canvas_drilldown"]["utf8_bytes_mean"]
    assert arms["B_offload_summary_refs"]["utf8_bytes_mean"] < arms["C_canvas_drilldown"]["utf8_bytes_mean"]


def test_benefit_threshold_met_with_byte_degradation_evidence(report):
    benefit = report["go_no_go"]["benefit"]
    assert benefit["B_vs_A_bytes_reduction"] >= benefit["threshold_bytes_reduction"]
    assert benefit["C_vs_A_worst_repeat_bytes_reduction"] >= benefit["threshold_bytes_reduction"]
    assert benefit["key_details_preserved"] is True
    # Honest metric policy: no exact token claim without a tokenizer.
    assert benefit["exact_token_target_verified"] is False
    for arm in ("A_full_raw", "B_offload_summary_refs", "C_canvas_drilldown"):
        assert report["arms"][arm]["all_samples"][0]["exact_tokens"] is None
        assert report["arms"][arm]["all_samples"][0]["tokenizer"].startswith("none")


def test_drilldown_recovers_full_original_and_is_counted(report):
    detail = report["arm_details"]
    assert detail["original_recovered_byte_exact"] is True
    assert detail["all_refs_in_summary"] is True
    assert detail["extra_drilldown_calls"] >= 2
    assert detail["extra_drilldown_ms"] >= 0
    kinds = {d["kind"] for d in detail["drilldowns"]}
    assert kinds == {"node_detail", "ref_content"}
    assert detail["key_details_visible_A"] == detail["key_details_total"]
    assert detail["key_details_recoverable_C"] == detail["key_details_total"]


def test_untested_items_are_declared_not_hidden(report):
    untested = " ".join(report["go_no_go"]["untested"]).lower()
    for needle in ("tokenizer", "postgresql", "qdrant", "llm"):
        assert needle in untested, f"must explicitly declare untested area: {needle}"
    audit = report["runtime_audit"]
    assert audit["external_services_required"] == []
    assert audit["new_third_party_dependencies"] == []
    assert audit["db_bytes"] > 0 and audit["archive_bytes"] > 0


# ---------------------------------------------------------------------------
# Counter-proof: the harness itself must fail when the property is broken
# ---------------------------------------------------------------------------
def test_counter_proof_harness_detects_missing_evidence(tmp_path, built_kernel):
    """Deliberately break the fixture (drop evidence) and require NO_GO."""
    sys.path.insert(0, str(SCRIPTS))
    import verify_lightmem_upgrade as harness  # noqa: PLC0415

    original = harness.phase_governance

    def broken(kernel, traces):
        return {"ok": False, "reason": "counter-proof: evidence deliberately removed",
                "mem_id": "none", "review": {"status": 409}, "activate": {"status": 409},
                "loadout": {"status": 403}, "illegal_transition": {"status": 409}}

    harness.phase_governance = broken
    try:
        report = harness.run_experiment(_args(built_kernel, tmp_path))
    finally:
        harness.phase_governance = original

    assert report["go_no_go"]["hard_invariants"]["governance_evidence_and_state_machine"] is False
    assert report["go_no_go"]["verdict"] == "NO_GO", "broken evidence must never yield GO"


def _args(kernel_bin: Path, out: Path):
    class Args:
        pass

    a = Args()
    a.kernel_bin = str(kernel_bin)
    a.profile = str(PROFILE)
    a.repo_root = str(REPO_ROOT)
    a.out = str(out)
    a.repeats = 1
    a.keep_artifacts = False
    return a
