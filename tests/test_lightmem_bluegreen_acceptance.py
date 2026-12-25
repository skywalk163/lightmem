"""lightmem 蓝绿热替换第二层（T-1271）真机证据、文档与 fixture 守卫。

两类用例：

- 文档 / fixture 守卫：任何环境都可运行，校验结果文档、升级手册和本卡最终证据
  必须如实记录 ``go_no_go=NO-GO``、handoff 窗口 46 次 ``503 E_READ_ONLY``、生产未切
  以及未测边界；任何“把 NO-GO 写成 GO”或“去掉 5xx 记录”的改动都会失败。
- 0.88 FreeBSD 真机证据：只在部署主机（存在 ``/usr/local/lightmem/lightmem-kernel``）
  且证据文件可读时运行；读取 ``/var/tmp/lightmem-bluegreen-t1271/evidence.json``，
  对完整字段做不变量断言，并与内嵌最终 fixture 逐项比对。缺少 0.88、证据或权限时
  明确 ``pytest.skip``，绝不伪造 PASS。
"""

from __future__ import annotations

import json
import re
import stat
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
RESULTS_DOC = ROOT / "docs" / "plans" / "lightmem-bluegreen-results.md"
UPGRADE_DOC = ROOT / "docs" / "upgrade.md"
DESIGN_DOC = ROOT / "docs" / "plans" / "lightmem-bluegreen-20261224.md"

INSTALL_PREFIX = Path("/usr/local/lightmem")
KERNEL_BIN = INSTALL_PREFIX / "lightmem-kernel"
EVIDENCE_FILE = Path("/var/tmp/lightmem-bluegreen-t1271/evidence.json")

# 最终运行的不可变汇总（来自 /tmp/t1271-evidence.json；只含非敏感摘要值）。
# 注意：结论必须保持 NO-GO；当 raw_5xx_total=46 时不允许改成 GO。
FINAL_EVIDENCE_FIXTURE = {
    "schema": 1,
    "task": "T-1271",
    "run_tag": "bga-20261224184447-098f66",
    "generated_at": "2026-12-24T18:44:42+0800",
    "go_no_go": "NO-GO",
    "strict_zero_5xx_observed": False,
    "production_untouched": True,
    "environment": {
        "hostname": "fb98",
        "os": "FreeBSD 0.88 (real host)",
        "python": "Python 3.12.13",
        "go": "go version go1.25.14 freebsd/amd64",
        "uname": "FreeBSD fb98 15.1-RELEASE-p1 FreeBSD 15.1-RELEASE-p1 releng/15.1-n283582-0f691888dc56 GENERIC amd64",
    },
    "binaries": {
        "old_kernel": {
            "commit": "d1171773277fd508fe5ab1012feb6f7ea6fc1914",
            "version": "v1-old-d117177",
            "sha256": "8f84ddf171c76ab9e59edcf1b501a0e65090b3ebdef958a3838a9cee52829124",
            "bytes": 31951826,
        },
        "new_kernel": {
            "commit": "8676bdd",
            "version": "v2-new-8676bdd",
            "sha256": "99c749b65e6c57c1b2b1a3b48fb3c464fdd69426cb31944dac871faf8c700ff8",
            "bytes": 31951826,
        },
        "gateway": {
            "commit": "8676bdd",
            "sha256": "9ed5487234f08883300acf66b634e987685c497e2787e8a15559fa7fcdcf893f",
            "bytes": 10197161,
        },
    },
    "scratch_db": {
        "scratch_db": "lm_t1271_20261224184443_7bdb",
        "dump_bytes": 186067,
        "dump_sha256": "fcc72562899376344834e1e3953eaa929c5f30c8a6fe3e76a63d4ab9d64aaefd",
        "dump_seconds": 0.59,
        "restore_seconds": 1.29,
        "restored_memories": 500,
        "app_table_privilege": "t",
        "final_memories": 685,
        "expected_min_final": 685,
        "final_count_exact": True,
        "dropped": True,
    },
    "first_takeover": {
        "untakeover_entry_status": 503,
        "untakeover_body_has_gateway_not_taken_over": True,
        "maintenance_window_required": True,
        "zero_downtime_claim": False,
        "takeover_status": 200,
        "takeover_ms": 31.4,
    },
    "control_plane": {"status_without_token": 401},
    "pre_switch": {
        "blue_version": "v1-old-d117177",
        "green_version": "v2-new-8676bdd",
        "data_identity_blue": "pgvector:67cc78445f426180",
        "data_identity_green": "pgvector:67cc78445f426180",
        "identity_match": True,
        "blue_writer": True,
        "green_standby_read_only": True,
        "background_tasks_single_writer": True,
    },
    "permission_isolation": {
        "private_visible_to_owner": True,
        "private_not_visible_to_other_same_tenant_user": True,
        "private_not_visible_to_other_tenant_user": True,
        "private_write_owner_mismatch_denied": True,
        "owner_mismatch_status": 403,
    },
    "switch": {
        "status": 200,
        "elapsed_ms": 1237.8,
        "switched": True,
        "traffic_changed": True,
        "old_stopped": True,
        "drain_inflight": 2,
        "warnings": [],
        "handoff_quiesce_seen": True,
        "success": True,
        "state_phase": "switched",
        "active_slot": "green",
        "from_slot": "blue",
        "to_slot": "green",
        "duration_ms": 864,
        "drain_ms": 557,
        "blue_exited": True,
        "green_alive": True,
        "green_version": "v2-new-8676bdd",
        "green_write_mode": "read_write",
        "green_background_tasks": "enabled",
        "green_writer_role": "standby_promoted",
        "green_writer_lease_held": True,
        "green_data_identity": "pgvector:67cc78445f426180",
    },
    "slow_request_selftest": {
        "status": 200,
        "body_bytes": 3956,
        "body_contains_sentinel": True,
        "duration_ms": 349.6,
    },
    "slow_request": {
        "still_pending_before_switch": True,
        "pre_switch_peek": "pending",
        "pre_switch_inflight_blue": 5,
        "handoff_quiesce_seen": True,
        "status": 200,
        "body_contains_sentinel": True,
        "body_bytes": 33217,
        "duration_ms": 1561.0,
        "handoff_seen_rel_switch_ms": 82.5,
        "release_rel_switch_ms": 332.6,
        "release_to_complete_ms": 63.9,
    },
    "traffic": {
        "elapsed_ms": 3356.3,
        "logical_total": 914,
        "logical_ok": 914,
        "logical_fail": 0,
        "raw_status_counts": {"200": 731, "201": 183, "503": 46},
        "raw_5xx_total": 46,
        "raw_5xx_e_read_only": 46,
        "retries_read_only": 46,
        "read_status": {"200": 731},
        "write_status": {"201": 183, "503": 46},
        "connection_errors": 0,
        "write_attempt_success_ids": 183,
        "errors": [],
        "p50_ms": 9.63,
        "p95_ms": 30.39,
        "p99_ms": 188.2,
        "max_ms": 696.92,
        "avg_ms": 17.38,
        "read_p50_ms": 9.47,
        "read_p95_ms": 15.6,
        "read_p99_ms": 120.88,
        "read_max_ms": 517.54,
        "read_avg_ms": 13.75,
        "write_p50_ms": 16.27,
        "write_p95_ms": 134.47,
        "write_p99_ms": 198.23,
        "write_max_ms": 696.92,
        "write_avg_ms": 31.86,
    },
    "writer_samples": {
        "probe_order": "green_then_blue",
        "count": 31,
        "both_lease_true": 0,
        "both_bg_enabled": 0,
        "both_write_mode_rw": 0,
        "first_state": "read_write/active/True -> read_only/standby_read_only/False",
        "last_state": "read_only/active/False -> read_write/standby_promoted/True",
        "errors_count": 1,
    },
    "post_switch": {
        "sentinel_readable_via_gateway": True,
        "existing_memory_readable_via_gateway": True,
        "writes_201": 183,
        "new_writes_persisted_sql": 183,
        "new_write_readable_via_gateway": True,
        "auth_no_token_search": 401,
        "livez": 200,
        "readyz": 200,
        "green_write_mode": "read_write",
        "green_background_tasks": "enabled",
        "green_writer_role": "standby_promoted",
        "green_writer_lease_held": True,
        "green_version": "v2-new-8676bdd",
        "green_data_identity": "pgvector:67cc78445f426180",
        "lease_file_pid_matches_green": True,
    },
    "idle_keepalive_post_status": 200,
    "rollback": {
        "old_binary_running_before_rollback": True,
        "standby_version": "v1-old-d117177",
        "standby_write_mode": "read_only",
        "standby_writer_role": "standby_read_only",
        "standby_lease_held": False,
        "status": 200,
        "elapsed_ms": 770.0,
        "rolled_back": True,
        "traffic_changed": True,
        "target_slot": "blue",
        "old_stopped": True,
        "warnings": [],
        "green_stopped": True,
        "old_program_version": "v1-old-d117177",
        "old_program_role_after": "standby_promoted",
        "old_program_write_mode_after": "read_write",
        "old_program_background_tasks_after": "enabled",
        "old_program_lease_held_after": True,
        "old_program_data_identity": "pgvector:67cc78445f426180",
        "state_phase": "rolled_back",
        "state_active_slot": "blue",
        "sentinel_readable_after_rollback": True,
        "reads_new_binary_written_data": True,
        "old_binary_write_status": 201,
        "old_binary_write_readable": True,
        "rollback_elapsed_ms": 900.0,
        "rollback_logical_total": 358,
        "rollback_logical_ok": 358,
        "rollback_logical_fail": 0,
        "rollback_raw_status_counts": {"200": 358},
        "rollback_raw_5xx_total": 0,
        "rollback_retries_read_only": 0,
        "rollback_connection_errors": 0,
        "rollback_latency_p50_ms": 9.66,
        "rollback_latency_p95_ms": 11.86,
        "rollback_latency_p99_ms": 13.97,
        "rollback_latency_max_ms": 75.26,
        "rollback_latency_avg_ms": 10.01,
        "rollback_write_count": 0,
        "rollback_write_attempt_success_ids": 0,
    },
    "verdict_inputs": {
        "switch_ok": True,
        "old_stopped": True,
        "drain_inflight": 2,
        "slow_request_status": 200,
        "traffic_raw_5xx_total": 46,
        "traffic_unexpected_5xx": 0,
        "traffic_5xx_read_only": 46,
        "traffic_connection_errors": 0,
        "traffic_logical_fail": 0,
        "rollback_5xx": 0,
        "rollback_connection_errors": 0,
        "single_writer_violations": 0,
        "production_untouched": True,
    },
    "production": {
        "prod_version": "99f3c6b77b2a861b34e22c28305e49a3642998c3",
        "kernel_pid": 16254,
        "mcp_pid": 13345,
        "kernel_port": 18443,
        "mcp_port": 18444,
        "healthz": 200,
        "livez": 200,
        "readyz": 200,
        "db_count": 500,
        "kinds": {"event": 120, "fact": 223, "goal": 7, "preference": 4, "procedure": 88},
        "fact_len_stats": "0|1855|422.4980000000000000",
        "profile": "/usr/local/lightmem/profiles/lims-family.profile.yaml",
        "data_identity_text": "pg:10.0.10.10:5432/lims_dsh",
        "search_no_token": 401,
        "search_invalid_token": 401,
        "search_valid_token": 200,
        "search_result_count": 10,
        "tokens_configured": 13,
        "mcp_version": "source_commit=82d31e02833f3cc6f09d8fb31212ade84b6e6262",
        "kernel_version_file": "source_commit=e51dda81148625b667aec66cd68c16fff20bca7c",
    },
}


# ---------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------
def _read(path: Path) -> str:
    assert path.is_file(), f"缺少文档：{path.relative_to(ROOT)}"
    text = path.read_text(encoding="utf-8")
    assert text.strip(), f"文档为空：{path.relative_to(ROOT)}"
    return text


def _skip_unless_real_088() -> None:
    if not KERNEL_BIN.is_file():
        pytest.skip(
            "需要 0.88 FreeBSD 真机部署（/usr/local/lightmem/lightmem-kernel 不存在），本机不伪造 PASS"
        )


def _load_live_evidence() -> dict:
    _skip_unless_real_088()
    if not EVIDENCE_FILE.exists():
        pytest.skip(
            "缺少 T-1271 真机验收证据 /var/tmp/lightmem-bluegreen-t1271/evidence.json；"
            "未在 0.88 执行真机验收时明确 skip，不伪造 PASS"
        )
    try:
        raw = EVIDENCE_FILE.read_text(encoding="utf-8")
    except OSError as exc:
        pytest.skip(f"无权读取 0.88 验收证据（{exc.__class__.__name__}），明确 skip 而非伪 PASS")
    try:
        data = json.loads(raw)
    except json.JSONDecodeError as exc:
        pytest.fail(f"0.88 验收证据不是合法 JSON：{exc}")
    assert isinstance(data, dict), "0.88 验收证据不是 JSON 对象"
    return data


def _fixture_view(ev: dict) -> dict:
    """从完整 evidence 抽取与 FINAL_EVIDENCE_FIXTURE 对应的稳定字段。"""
    binaries = ev["binaries"]
    scratch = ev["scratch_db"]
    sw = ev["switch"]
    ls = sw["last_switch"]
    slow = ev["slow_request"]
    traffic = ev["traffic"]
    writer = ev["writer_samples"]
    post = ev["post_switch"]
    rb = ev["rollback"]
    rt = rb["rollback_traffic"]
    prod_before = ev["production_baseline_before"]
    prod_after = ev["production_baseline_after"]
    takeover = ev["first_takeover"]
    pre = ev["pre_switch"]
    perm = ev["permission_isolation"]
    assert prod_before["prod_version"] == prod_after["prod_version"]
    assert prod_before["production_pids"] == prod_after["production_pids"]
    assert prod_before["prod_db_count"] == prod_after["prod_db_count"]
    assert prod_before["prod_kinds"] == prod_after["prod_kinds"]
    assert prod_before["prod_auth_matrix"] == prod_after["prod_auth_matrix"]
    assert prod_before["prod_profile"] == prod_after["prod_profile"]
    assert prod_before["prod_data_identity_text"] == prod_after["prod_data_identity_text"]

    return {
        "schema": ev["schema"],
        "task": ev["task"],
        "run_tag": ev["run_tag"],
        "generated_at": ev["generated_at"],
        "go_no_go": ev["go_no_go"],
        "strict_zero_5xx_observed": ev["strict_zero_5xx_observed"],
        "production_untouched": ev["production_untouched"],
        "environment": ev["environment"],
        "binaries": {
            "old_kernel": {
                "commit": binaries["old_kernel"]["commit"],
                "version": binaries["old_kernel"]["version"],
                "sha256": binaries["old_kernel"]["sha256"],
                "bytes": binaries["old_kernel"]["bytes"],
            },
            "new_kernel": {
                "commit": binaries["new_kernel"]["commit"],
                "version": binaries["new_kernel"]["version"],
                "sha256": binaries["new_kernel"]["sha256"],
                "bytes": binaries["new_kernel"]["bytes"],
            },
            "gateway": {
                "commit": binaries["gateway"]["commit"],
                "sha256": binaries["gateway"]["sha256"],
                "bytes": binaries["gateway"]["bytes"],
            },
        },
        "scratch_db": {
            "scratch_db": scratch["scratch_db"],
            "dump_bytes": scratch["dump_bytes"],
            "dump_sha256": scratch["dump_sha256"],
            "dump_seconds": scratch["dump_seconds"],
            "restore_seconds": scratch["restore_seconds"],
            "restored_memories": scratch["restored_memories"],
            "app_table_privilege": scratch["app_table_privilege"],
            "final_memories": scratch["final_memories"],
            "expected_min_final": scratch["expected_min_final"],
            "final_count_exact": scratch["final_count_exact"],
            "dropped": scratch["drop_result"]["dropped"],
        },
        "first_takeover": {
            "untakeover_entry_status": takeover["untakeover_entry_status"],
            "untakeover_body_has_gateway_not_taken_over": takeover["untakeover_body_has_gateway_not_taken_over"],
            "maintenance_window_required": takeover["maintenance_window_required"],
            "zero_downtime_claim": takeover["zero_downtime_claim"],
            "takeover_status": takeover["takeover_status"],
            "takeover_ms": takeover["takeover_ms"],
        },
        "control_plane": {"status_without_token": ev["control_plane"]["status_without_token"]},
        "pre_switch": {
            "blue_version": pre["blue_version"],
            "green_version": pre["green_version"],
            "data_identity_blue": pre["data_identity_blue"],
            "data_identity_green": pre["data_identity_green"],
            "identity_match": pre["identity_match"],
            "blue_writer": pre["blue_writer"],
            "green_standby_read_only": pre["green_standby_read_only"],
            "background_tasks_single_writer": pre["background_tasks_single_writer"],
        },
        "permission_isolation": {
            "private_visible_to_owner": perm["private_visible_to_owner"],
            "private_not_visible_to_other_same_tenant_user": perm["private_not_visible_to_other_same_tenant_user"],
            "private_not_visible_to_other_tenant_user": perm["private_not_visible_to_other_tenant_user"],
            "private_write_owner_mismatch_denied": perm["private_write_owner_mismatch_denied"],
            "owner_mismatch_status": perm["owner_mismatch_status"],
        },
        "switch": {
            "status": sw["status"],
            "elapsed_ms": sw["elapsed_ms"],
            "switched": sw["switched"],
            "traffic_changed": sw["traffic_changed"],
            "old_stopped": sw["old_stopped"],
            "drain_inflight": sw["drain_inflight"],
            "warnings": sw["warnings"],
            "handoff_quiesce_seen": sw["handoff_quiesce_seen"],
            "success": sw["success"],
            "state_phase": sw["state_phase"],
            "active_slot": sw["active_slot"],
            "from_slot": ls["from_slot"],
            "to_slot": ls["to_slot"],
            "duration_ms": ls["duration_ms"],
            "drain_ms": ls["drain_ms"],
            "blue_exited": sw["blue_exited"],
            "green_alive": sw["green_alive"],
            "green_version": sw["green_health_after"]["version"],
            "green_write_mode": sw["green_health_after"]["write_mode"],
            "green_background_tasks": sw["green_health_after"]["background_tasks"],
            "green_writer_role": sw["green_health_after"]["writer_role"],
            "green_writer_lease_held": sw["green_health_after"]["writer_lease_held"],
            "green_data_identity": sw["green_health_after"]["data_identity"],
        },
        "slow_request_selftest": {
            "status": ev["slow_request_selftest"]["status"],
            "body_bytes": ev["slow_request_selftest"]["body_bytes"],
            "body_contains_sentinel": ev["slow_request_selftest"]["body_contains_sentinel"],
            "duration_ms": ev["slow_request_selftest"]["duration_ms"],
        },
        "slow_request": {
            "still_pending_before_switch": slow["still_pending_before_switch"],
            "pre_switch_peek": slow["pre_switch_peek"],
            "pre_switch_inflight_blue": slow["pre_switch_inflight_blue"],
            "handoff_quiesce_seen": slow["handoff_quiesce_seen"],
            "status": slow["status"],
            "body_contains_sentinel": slow["body_contains_sentinel"],
            "body_bytes": slow["body_bytes"],
            "duration_ms": slow["duration_ms"],
            "handoff_seen_rel_switch_ms": slow["handoff_seen_rel_switch_ms"],
            "release_rel_switch_ms": slow["release_rel_switch_ms"],
            "release_to_complete_ms": slow["release_to_complete_ms"],
        },
        "traffic": {
            "elapsed_ms": traffic["elapsed_ms"],
            "logical_total": traffic["logical_total"],
            "logical_ok": traffic["logical_ok"],
            "logical_fail": traffic["logical_fail"],
            "raw_status_counts": traffic["raw_status_counts"],
            "raw_5xx_total": traffic["raw_5xx_total"],
            "raw_5xx_e_read_only": traffic["raw_5xx_e_read_only"],
            "retries_read_only": traffic["retries_read_only"],
            "read_status": traffic["kind_status"]["read"],
            "write_status": traffic["kind_status"]["write"],
            "connection_errors": traffic["connection_errors"],
            "write_attempt_success_ids": traffic["write_attempt_success_ids"],
            "errors": traffic["errors"],
            "p50_ms": traffic["latency_ms"]["p50_ms"],
            "p95_ms": traffic["latency_ms"]["p95_ms"],
            "p99_ms": traffic["latency_ms"]["p99_ms"],
            "max_ms": traffic["latency_ms"]["max_ms"],
            "avg_ms": traffic["latency_ms"]["avg_ms"],
            "read_p50_ms": traffic["latency_read_ms"]["p50_ms"],
            "read_p95_ms": traffic["latency_read_ms"]["p95_ms"],
            "read_p99_ms": traffic["latency_read_ms"]["p99_ms"],
            "read_max_ms": traffic["latency_read_ms"]["max_ms"],
            "read_avg_ms": traffic["latency_read_ms"]["avg_ms"],
            "write_p50_ms": traffic["latency_write_ms"]["p50_ms"],
            "write_p95_ms": traffic["latency_write_ms"]["p95_ms"],
            "write_p99_ms": traffic["latency_write_ms"]["p99_ms"],
            "write_max_ms": traffic["latency_write_ms"]["max_ms"],
            "write_avg_ms": traffic["latency_write_ms"]["avg_ms"],
        },
        "writer_samples": {
            "probe_order": writer["probe_order"],
            "count": writer["count"],
            "both_lease_true": writer["both_lease_true"],
            "both_bg_enabled": writer["both_bg_enabled"],
            "both_write_mode_rw": writer["both_write_mode_rw"],
            "first_state": writer["states"][0],
            "last_state": writer["states"][-1],
            "errors_count": len(writer.get("errors") or []),
        },
        "post_switch": {
            "sentinel_readable_via_gateway": post["sentinel_readable_via_gateway"],
            "existing_memory_readable_via_gateway": post["existing_memory_readable_via_gateway"],
            "writes_201": post["writes_201"],
            "new_writes_persisted_sql": post["new_writes_persisted_sql"],
            "new_write_readable_via_gateway": post["new_write_readable_via_gateway"],
            "auth_no_token_search": post["auth_no_token_search"],
            "livez": post["livez"],
            "readyz": post["readyz"],
            "green_write_mode": post["green_write_mode"],
            "green_background_tasks": post["green_background_tasks"],
            "green_writer_role": post["green_writer_role"],
            "green_writer_lease_held": post["green_writer_lease_held"],
            "green_version": post["green_version"],
            "green_data_identity": post["green_data_identity"],
            "lease_file_pid_matches_green": post["lease_file_pid_matches_green"],
        },
        "idle_keepalive_post_status": ev["idle_keepalive_post_status"],
        "rollback": {
            "old_binary_running_before_rollback": rb["old_binary_running_before_rollback"],
            "standby_version": rb["old_binary_standby_health"]["version"],
            "standby_write_mode": rb["old_binary_standby_health"]["write_mode"],
            "standby_writer_role": rb["old_binary_standby_health"]["writer_role"],
            "standby_lease_held": rb["old_binary_standby_health"]["writer_lease_held"],
            "status": rb["status"],
            "elapsed_ms": rb["elapsed_ms"],
            "rolled_back": rb["rolled_back"],
            "traffic_changed": rb["traffic_changed"],
            "target_slot": rb["target_slot"],
            "old_stopped": rb["old_stopped"],
            "warnings": rb["warnings"],
            "green_stopped": rb["green_stopped"],
            "old_program_version": rb["old_program_version"],
            "old_program_role_after": rb["old_program_role_after"],
            "old_program_write_mode_after": rb["old_program_write_mode_after"],
            "old_program_background_tasks_after": rb["old_program_background_tasks_after"],
            "old_program_lease_held_after": rb["old_program_lease_held_after"],
            "old_program_data_identity": rb["old_program_data_identity"],
            "state_phase": rb["state_phase"],
            "state_active_slot": rb["state_active_slot"],
            "sentinel_readable_after_rollback": rb["sentinel_readable_after_rollback"],
            "reads_new_binary_written_data": rb["reads_new_binary_written_data"],
            "old_binary_write_status": rb["old_binary_write_status"],
            "old_binary_write_readable": rb["old_binary_write_readable"],
            "rollback_elapsed_ms": rt["elapsed_ms"],
            "rollback_logical_total": rt["logical_total"],
            "rollback_logical_ok": rt["logical_ok"],
            "rollback_logical_fail": rt["logical_fail"],
            "rollback_raw_status_counts": rt["raw_status_counts"],
            "rollback_raw_5xx_total": rt["raw_5xx_total"],
            "rollback_retries_read_only": rt["retries_read_only"],
            "rollback_connection_errors": rt["connection_errors"],
            "rollback_latency_p50_ms": rt["latency_ms"]["p50_ms"],
            "rollback_latency_p95_ms": rt["latency_ms"]["p95_ms"],
            "rollback_latency_p99_ms": rt["latency_ms"]["p99_ms"],
            "rollback_latency_max_ms": rt["latency_ms"]["max_ms"],
            "rollback_latency_avg_ms": rt["latency_ms"]["avg_ms"],
            "rollback_write_count": rt["latency_write_ms"]["count"],
            "rollback_write_attempt_success_ids": rt["write_attempt_success_ids"],
        },
        "verdict_inputs": ev["verdict_inputs"],
        "production": {
            "prod_version": prod_before["prod_version"],
            "kernel_pid": prod_before["production_pids"]["lightmem"][0],
            "mcp_pid": prod_before["production_pids"]["lightmem_mcp"][0],
            "kernel_port": prod_before["prod_ports"]["kernel"],
            "mcp_port": prod_before["prod_ports"]["mcp"],
            "healthz": prod_before["prod_healthz_status"],
            "livez": prod_before["prod_livez"],
            "readyz": prod_before["prod_readyz"],
            "db_count": prod_before["prod_db_count"],
            "kinds": prod_before["prod_kinds"],
            "fact_len_stats": prod_before["prod_fact_len_stats"],
            "profile": prod_before["prod_profile"],
            "data_identity_text": prod_before["prod_data_identity_text"],
            "search_no_token": prod_before["prod_auth_matrix"]["search_no_token"],
            "search_invalid_token": prod_before["prod_auth_matrix"]["search_invalid_token"],
            "search_valid_token": prod_before["prod_auth_matrix"]["search_valid_token"],
            "search_result_count": prod_before["prod_auth_matrix"]["search_result_count"],
            "tokens_configured": prod_before["prod_auth_matrix"]["tokens_configured"],
            "mcp_version": prod_before["mcp_version"],
            "kernel_version_file": prod_before["kernel_version_file"],
        },
    }


def _validate_evidence_invariants(ev: dict) -> None:
    """对最终 evidence 的关键不变量做独立断言（不依赖 fixture 逐项比较）。"""
    assert ev["schema"] == 1
    assert ev["task"] == "T-1271"
    assert ev["go_no_go"] == "NO-GO"
    assert ev["strict_zero_5xx_observed"] is False
    assert ev["production_untouched"] is True

    scope = ev["scope"]
    assert scope["production_cutover_performed"] is False
    assert scope["production_entry_touched"] is False
    assert scope["production_db_touched"] is False
    assert scope["scratch_db_clone_used"] is True

    scratch = ev["scratch_db"]
    assert scratch["scratch_db"].startswith("lm_t1271_")
    assert scratch["restored_memories"] == 500
    assert scratch["app_table_privilege"] == "t"
    assert scratch["final_memories"] == 685
    assert scratch["final_count_exact"] is True
    assert scratch["drop_result"]["dropped"] is True

    pre = ev["pre_switch"]
    assert pre["identity_match"] is True
    assert pre["blue_writer"] is True
    assert pre["green_standby_read_only"] is True
    assert pre["background_tasks_single_writer"] is True
    perm = ev["permission_isolation"]
    assert all(
        perm[k] is True
        for k in (
            "private_visible_to_owner",
            "private_not_visible_to_other_same_tenant_user",
            "private_not_visible_to_other_tenant_user",
            "private_write_owner_mismatch_denied",
        )
    )
    assert perm["owner_mismatch_status"] == 403

    takeover = ev["first_takeover"]
    assert takeover["untakeover_entry_status"] == 503
    assert takeover["untakeover_body_has_gateway_not_taken_over"] is True
    assert takeover["zero_downtime_claim"] is False
    assert takeover["takeover_status"] == 200
    assert ev["control_plane"]["status_without_token"] == 401

    sw = ev["switch"]
    assert sw["status"] == 200 and sw["switched"] is True and sw["success"] is True
    assert sw["traffic_changed"] is True and sw["old_stopped"] is True
    assert sw["drain_inflight"] == 2 and sw["warnings"] == []
    assert sw["handoff_quiesce_seen"] is True
    assert sw["blue_exited"] is True and sw["green_alive"] is True
    assert sw["state_phase"] == "switched" and sw["active_slot"] == "green"
    ls = sw["last_switch"]
    assert ls["kind"] == "switch" and ls["from_slot"] == "blue" and ls["to_slot"] == "green"
    assert ls["drain_inflight"] == 2 and ls["old_stopped"] is True
    assert ls["rolled_back"] is None and ls["error"] is None
    gh = sw["green_health_after"]
    assert gh["version"] == "v2-new-8676bdd"
    assert gh["write_mode"] == "read_write" and gh["background_tasks"] == "enabled"
    assert gh["writer_role"] == "standby_promoted" and gh["writer_lease_held"] is True

    sel = ev["slow_request_selftest"]
    assert sel["status"] == 200 and sel["body_contains_sentinel"] is True
    slow = ev["slow_request"]
    assert slow["status"] == 200 and slow["body_contains_sentinel"] is True
    assert slow["still_pending_before_switch"] is True
    assert slow["pre_switch_peek"] == "pending"
    assert slow["pre_switch_inflight_blue"] == 5
    assert slow["handoff_quiesce_seen"] is True
    assert slow["handoff_seen_rel_switch_ms"] < slow["release_rel_switch_ms"]
    assert slow["release_rel_switch_ms"] < slow["duration_ms"]
    assert slow["release_to_complete_ms"] > 0

    traffic = ev["traffic"]
    assert traffic["logical_fail"] == 0
    assert traffic["connection_errors"] == 0
    assert traffic["errors"] == []
    assert traffic["raw_status_counts"] == {"200": 731, "201": 183, "503": 46}
    assert traffic["raw_5xx_total"] == 46
    assert traffic["raw_5xx_e_read_only"] == 46
    assert traffic["retries_read_only"] == 46
    assert traffic["kind_status"]["read"] == {"200": 731}
    assert traffic["kind_status"]["write"] == {"201": 183, "503": 46}
    assert traffic["write_attempt_success_ids"] == 183

    writer = ev["writer_samples"]
    assert writer["probe_order"] == "green_then_blue"
    assert writer["count"] == 31
    assert writer["both_lease_true"] == 0
    assert writer["both_bg_enabled"] == 0
    assert writer["both_write_mode_rw"] == 0
    assert len(writer["states"]) == writer["count"]
    assert len(writer.get("errors") or []) <= 1
    assert "read_write/active/True -> read_only/standby_read_only/False" == writer["states"][0]
    assert "read_only/active/False -> read_write/standby_promoted/True" == writer["states"][-1]

    post = ev["post_switch"]
    assert post["sentinel_readable_via_gateway"] is True
    assert post["existing_memory_readable_via_gateway"] is True
    assert post["writes_201"] == post["new_writes_persisted_sql"] == 183
    assert post["new_write_readable_via_gateway"] is True
    assert post["auth_no_token_search"] == 401
    assert post["livez"] == 200 and post["readyz"] == 200
    assert post["green_writer_role"] == "standby_promoted"
    assert post["green_writer_lease_held"] is True
    assert post["lease_file_pid_matches_green"] is True

    rb = ev["rollback"]
    assert rb["status"] == 200 and rb["rolled_back"] is True
    assert rb["traffic_changed"] is True and rb["target_slot"] == "blue"
    assert rb["old_stopped"] is True and rb["green_stopped"] is True
    assert rb["warnings"] == []
    assert rb["old_program_version"] == "v1-old-d117177"
    assert rb["old_program_role_after"] == "standby_promoted"
    assert rb["old_program_write_mode_after"] == "read_write"
    assert rb["old_program_background_tasks_after"] == "enabled"
    assert rb["old_program_lease_held_after"] is True
    assert rb["state_phase"] == "rolled_back" and rb["state_active_slot"] == "blue"
    assert rb["sentinel_readable_after_rollback"] is True
    assert rb["reads_new_binary_written_data"] is True
    assert rb["old_binary_write_status"] == 201
    assert rb["old_binary_write_readable"] is True
    rt = rb["rollback_traffic"]
    assert rt["logical_total"] == rt["logical_ok"] == 358 and rt["logical_fail"] == 0
    assert rt["raw_status_counts"] == {"200": 358}
    assert rt["raw_5xx_total"] == 0 and rt["connection_errors"] == 0
    assert rt["latency_write_ms"]["count"] == 0
    assert rt["write_attempt_success_ids"] == 0

    vi = ev["verdict_inputs"]
    assert vi["switch_ok"] is True and vi["old_stopped"] is True
    assert vi["drain_inflight"] == 2 and vi["slow_request_status"] == 200
    assert vi["traffic_raw_5xx_total"] == 46
    assert vi["traffic_5xx_read_only"] == 46
    assert vi["traffic_unexpected_5xx"] == 0
    assert vi["traffic_connection_errors"] == 0 and vi["traffic_logical_fail"] == 0
    assert vi["rollback_5xx"] == 0 and vi["rollback_connection_errors"] == 0
    assert vi["single_writer_violations"] == 0
    assert vi["production_untouched"] is True
    # 严格门槛：只要存在原始 5xx，就不得判 GO。
    if traffic["raw_5xx_total"] > 0:
        assert ev["go_no_go"] == "NO-GO"

    limits = ev["limitations"]
    assert isinstance(limits, list) and limits
    joined = " ".join(limits)
    assert "503 E_READ_ONLY" in joined
    assert "Solo SQLite" in joined
    assert "schema migration" in joined
    assert "Production entry 18443/18444" in joined
    assert "Scratch DB was dropped" in joined


# ---------------------------------------------------------------------------
# 文档 / fixture 守卫（任何环境可运行）
# ---------------------------------------------------------------------------
def test_results_doc_records_real_evidence_and_no_go():
    text = _read(RESULTS_DOC)
    required = [
        "T-1271",
        "NO-GO",
        "0.88",
        "FreeBSD 15.1",
        "pg_dump",
        "lm_t1271_20261224184443_7bdb",
        "d117177",
        "8676bdd",
        "99f3c6b",
        "production_untouched=true",
        "strict_zero_5xx_observed=false",
        "46 次",
        "503 E_READ_ONLY",
        "914 / 914",
        "731",
        "183",
        "33217",
        "1237.8",
        "770.0",
        "358",
        "handoff",
        "单写者",
        "回滚",
        "权限隔离",
        "Solo SQLite",
        "schema",
        "首次接管",
        "生产入口未切",
        "后续实现卡",
        "可重复校验入口",
    ]
    for term in required:
        assert term in text, f"结果文档缺少关键事实/边界：{term!r}"
    assert "不宣称 0.88 已支持生产热替换" in text
    assert "不得宣称 0.88 已支持生产热更新" in text or "不宣称 0.88 已支持生产热替换" in text
    assert "第二层（蓝绿热替换）：NO-GO" in text
    # 禁止把结论改写成通过：不得出现“第二层...GO（非 NO-GO）”式宣称。
    assert "第二层已通过生产发布门禁" not in text.replace("不宣称第二层已通过生产发布门禁", "")
    assert "可以生产切换" not in text


def test_upgrade_doc_keeps_first_layer_and_documents_experimental_second_layer():
    text = _read(UPGRADE_DOC)
    first_layer = [
        "lightmem-upgrade apply",
        "lightmem-upgrade rollback",
        "lightmem-upgrade plan",
        "--enable",
        "备份",
        "自动回滚",
        "退出码",
        "不恢复数据库",
    ]
    for term in first_layer:
        assert term in text, f"升级手册第一层内容缺失：{term!r}"

    second_layer = [
        "NO-GO",
        "禁止用于生产",
        "503 E_READ_ONLY",
        "handoff",
        "lightmem-gateway serve",
        "-writer-role",
        "-writer-lease-file",
        "--bluegreen-config",
        "/control/v1/takeover",
        "/control/v1/switch",
        "/control/v1/rollback",
        "gateway_not_taken_over",
        "Solo SQLite",
        "schema",
        "首次接管",
        "不恢复数据库/归档",
        "0.88 生产当前 `99f3c6b`",
        "46 次",
        "914/914",
        "production_untouched=true",
    ]
    for term in second_layer:
        assert term in text, f"升级手册第二层用法/边界缺失：{term!r}"

    # 旧版“第二层尚未实现”的声明已被实验能力替代，不能再留在文档里误导。
    assert "第二层蓝绿网关/切流尚未实现" not in text
    assert "蓝绿/热替换未实现" not in text
    assert "不得宣称 0.88 当前支持生产热更新" in text or "不得声称 0.88 当前支持生产热更新" in text


def test_docs_do_not_leak_credentials_or_tokens():
    secret_assignment = re.compile(
        r"(?im)^\s*(?:export\s+)?(?:LIMS_PG_PASSWORD|LIGHTMEM_PG_PASSWORD|PGPASSWORD|"
        r"SSH_PASS_WORKBUDDY|CONTROL_TOKEN)\s*=\s*\S+"
    )
    bearer_value = re.compile(r"(?i)Bearer\s+(?!<)[A-Za-z0-9._~+/-]{16,}")
    private_key = re.compile(r"-----BEGIN [A-Z ]*PRIVATE KEY-----")
    for path in (RESULTS_DOC, UPGRADE_DOC, DESIGN_DOC):
        text = _read(path)
        assert not secret_assignment.search(text), f"{path.name} 含疑似口令赋值"
        assert not bearer_value.search(text), f"{path.name} 含疑似真实 Bearer token"
        assert not private_key.search(text), f"{path.name} 含私钥"


def test_final_evidence_fixture_is_strict_no_go_and_self_consistent():
    ev = FINAL_EVIDENCE_FIXTURE
    assert ev["schema"] == 1 and ev["task"] == "T-1271"
    assert ev["go_no_go"] == "NO-GO"
    assert ev["strict_zero_5xx_observed"] is False
    assert ev["production_untouched"] is True
    traffic = ev["traffic"]
    assert traffic["raw_5xx_total"] == 46
    assert traffic["raw_5xx_e_read_only"] == 46
    assert traffic["logical_fail"] == 0 and traffic["connection_errors"] == 0
    assert traffic["raw_status_counts"] == {"200": 731, "201": 183, "503": 46}
    assert ev["verdict_inputs"]["traffic_raw_5xx_total"] == 46
    assert ev["verdict_inputs"]["single_writer_violations"] == 0
    assert ev["slow_request"]["status"] == 200
    assert ev["slow_request"]["body_contains_sentinel"] is True
    assert ev["writer_samples"]["both_lease_true"] == 0
    assert ev["writer_samples"]["both_bg_enabled"] == 0
    assert ev["writer_samples"]["both_write_mode_rw"] == 0
    assert ev["rollback"]["rolled_back"] is True
    assert ev["rollback"]["rollback_raw_5xx_total"] == 0
    assert ev["production"]["prod_version"] == "99f3c6b77b2a861b34e22c28305e49a3642998c3"
    assert ev["production"]["db_count"] == 500
    # 生产基线在验收前后必须一致（由 _fixture_view 交叉断言）。
    assert ev["production"]["kernel_pid"] == 16254
    assert ev["production"]["mcp_pid"] == 13345


def test_fixture_numbers_match_results_doc():
    text = _read(RESULTS_DOC)
    fixture = FINAL_EVIDENCE_FIXTURE
    checks = {
        "run_tag": fixture["run_tag"],
        "old_sha": fixture["binaries"]["old_kernel"]["sha256"],
        "new_sha": fixture["binaries"]["new_kernel"]["sha256"],
        "gateway_sha": fixture["binaries"]["gateway"]["sha256"],
        "scratch": fixture["scratch_db"]["scratch_db"],
        "dump_sha": fixture["scratch_db"]["dump_sha256"],
        "body_bytes": str(fixture["slow_request"]["body_bytes"]),
        "rollback_ms": str(fixture["rollback"]["elapsed_ms"]),
        "switch_ms": str(fixture["switch"]["elapsed_ms"]),
        "prod_version": fixture["production"]["prod_version"],
    }
    for name, value in checks.items():
        assert value in text, f"结果文档未记录 fixture 值 {name}={value!r}"


def test_upgrade_doc_and_design_doc_sync_t1296_reverify_status():
    """T-1297：用户手册与设计文档同步 T-1296 限定范围 GO，同时保留 T-1271 历史 NO-GO；生产门禁不放宽。"""
    upgrade = _read(UPGRADE_DOC)
    design = _read(DESIGN_DOC)

    # 升级手册：保留 T-1271 历史事实与原始数字，同时写入 T-1296 复验结论与边界。
    for term in (
        "T-1271",
        "46 次 `503 E_READ_ONLY`",
        "914/914",
        "production_untouched=true",
        "0.88 生产当前 `99f3c6b`",
        "T-1295",
        "T-1296",
        "T-1297",
        "GO（仅限",
        "db0231c",
        "d117177",
        "829",
        "367",
        "5xx=0",
        "134 次采样 0 违反",
        "idempotent_noop",
        "34,693",
        "1571.2ms",
        "1477.3ms",
        "996.9ms",
    ):
        assert term in upgrade, f"升级手册缺少 T-1296 复验同步事实：{term!r}"

    # 适用边界必须写明（GO 不得被写成无条件/生产启用）。
    for term in (
        "首次接管仍是维护窗口",
        "网关/MCP 自身二进制升级不保零停机",
        "Solo SQLite 不承诺严格零中断",
        "schema 迁移不自动执行",
        "多活",
        "soak",
        "回滚要求旧二进制 standby 就绪",
        "不恢复数据库/归档",
    ):
        assert term in upgrade, f"升级手册缺少 T-1296 复验适用边界：{term!r}"

    # 生产门禁未放宽：手册仍禁止用于生产、仍要求生产未启用、仍保留否定式声明。
    assert "禁止用于生产" in upgrade
    assert "0.88 生产未启用" in upgrade
    assert "不得宣称 0.88 当前支持生产热更新" in upgrade
    assert "不代表 0.88 已启用第二层" in upgrade
    assert "第二层已通过生产发布门禁" not in upgrade.replace("不宣称第二层已通过生产发布门禁", "")
    assert "可以生产切换" not in upgrade

    # 设计文档：状态块与 §11 与 T-1296 结果一致，且保留 T-1271 历史与边界。
    for term in (
        "T-1271 隔离真机验收历史结论为 NO-GO",
        "46 次 `503 E_READ_ONLY`",
        "T-1295",
        "T-1296",
        "T-1297",
        "GO（仅限常规 switch/rollback 范围",
        "5xx=0",
        "134 次写者采样 0 违反",
        "production_untouched=true",
        "lm_t1295_20261225082449_ad33",
        "dropped=true",
        "首次接管仍是维护窗口",
        "Solo SQLite 严格零中断",
        "schema 迁移",
        "多活",
        "soak",
        "不恢复数据库/归档",
        "不做 schema 降级",
        "0.88 生产未启用",
    ):
        assert term in design, f"设计文档缺少 T-1296 同步事实/边界：{term!r}"
    assert "禁止用于生产" in design
    assert "第二层已通过生产发布门禁" not in design.replace("不宣称第二层已通过生产发布门禁", "")
    assert "可以生产切换" not in design


# ---------------------------------------------------------------------------
# 0.88 真机证据断言（缺真机/证据/权限明确 skip）
# ---------------------------------------------------------------------------
def test_real_088_evidence_is_0600_and_matches_fixture():
    ev = _load_live_evidence()
    mode = stat.S_IMODE(EVIDENCE_FILE.stat().st_mode)
    assert mode == 0o600, f"验收证据权限应为 0600，实际 {oct(mode)}"
    _validate_evidence_invariants(ev)
    view = _fixture_view(ev)
    assert view == FINAL_EVIDENCE_FIXTURE, "0.88 真机 evidence 与内嵌最终 fixture 不一致"