"""lightmem 蓝绿热替换第二层“修复后真机复验”（T-1295 → T-1296）证据、文档与 fixture 守卫。

背景：T-1271 在 0.88 真机验收中观测到 handoff 窗口 46 次 ``503 E_READ_ONLY``，判 NO-GO；
T-1295 在网关增加写门控（handoff 期间写请求有界排队/放行、排空超时中止）并在 T-1296
真机复验中取得 GO。两类用例：

- 文档 / fixture 守卫：任何环境都可运行。校验结果文档同时保留 T-1271 原始
  NO-GO 历史与 T-1296 修复后复验记录；GO 结论只能依据 T-1296 证据，不允许被
  改写成“生产发布门禁已通过”或“生产入口已切换/已支持生产热替换”。
- 0.88 FreeBSD 真机证据：只在部署主机（存在 ``/usr/local/lightmem/lightmem-kernel``）
  且证据文件可读时运行；读取 ``/var/tmp/lightmem-bluegreen-t1295/evidence.json``，
  做完整不变量断言并与内嵌最终 fixture 逐项比对。缺少 0.88、证据或权限时明确
  ``pytest.skip``，绝不伪造 PASS。
"""

from __future__ import annotations

import json
import re
import stat
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
RESULTS_DOC = ROOT / "docs" / "plans" / "lightmem-bluegreen-results.md"

INSTALL_PREFIX = Path("/usr/local/lightmem")
KERNEL_BIN = INSTALL_PREFIX / "lightmem-kernel"
EVIDENCE_FILE = Path("/var/tmp/lightmem-bluegreen-t1295/evidence.json")
T1271_EVIDENCE_FILE = Path("/var/tmp/lightmem-bluegreen-t1271/evidence.json")

# 最终运行的不可变汇总（来自 /tmp/t1296-evidence.json；只含非敏感摘要值）。
# 注意：GO 仅在全部严格门槛满足时成立（raw 5xx=0、断连=0、逻辑失败=0、
# 单写者违反=0、幂等重复=0、SQL 精确一致、生产未改）；任何一项不满足都必须 NO-GO。
FINAL_REVERIFY_FIXTURE = json.loads(
    r"""
{
  "schema": 1,
  "task": "T-1296",
  "run_tag": "t1296-20261225082455-7e4d78",
  "generated_at": "2026-12-25T08:24:55+0800",
  "go_no_go": "GO",
  "strict_zero_5xx_observed": true,
  "production_untouched": true,
  "environment": {
    "hostname": "fb98",
    "uname": "FreeBSD fb98 15.1-RELEASE-p1 FreeBSD 15.1-RELEASE-p1 releng/15.1-n283582-0f691888dc56 GENERIC amd64",
    "python": "Python 3.12.13",
    "go": "go version go1.25.14 freebsd/amd64",
    "os": "FreeBSD 0.88 (real host)"
  },
  "t1295_fix": {
    "task": "T-1295",
    "commit": "db0231c4fe46702fb8b036030847f805011807b8",
    "gateway_flags": {
      "drain_timeout": "10s",
      "handoff_timeout": "10s",
      "stop_timeout": "8s",
      "write_hold_timeout": "15s",
      "write_max_queued": 1024
    },
    "old_kernel_reused_from_t1271_sha_match": true
  },
  "binaries": {
    "old_kernel": {
      "commit": "d1171773277fd508fe5ab1012feb6f7ea6fc1914",
      "version": "v1-old-d117177",
      "sha256": "8f84ddf171c76ab9e59edcf1b501a0e65090b3ebdef958a3838a9cee52829124",
      "bytes": 31951826
    },
    "new_kernel": {
      "commit": "db0231c4fe46702fb8b036030847f805011807b8",
      "version": "v2-new-db0231c",
      "sha256": "0e2767b928c0729f0f51fb14c5874b0852d11651521f81d25147c34ab57d86a1",
      "bytes": 31910384
    },
    "gateway": {
      "commit": "db0231c4fe46702fb8b036030847f805011807b8",
      "version": null,
      "sha256": "46cc3972189120029899a3a1e8a1fea4788d34c535bf788d0485bbb1ed9db1c0",
      "bytes": 10223160
    }
  },
  "scope": {
    "production_cutover_performed": false,
    "production_entry_touched": false,
    "production_db_touched": false,
    "scratch_db_clone_used": true,
    "reason": "No production cutover authorization; controlled re-acceptance on real 0.88 host + real PG Family scratch clone + loopback test ports; production 18443/18444 and lims_dsh untouched."
  },
  "scratch_db": {
    "scratch_db": "lm_t1295_20261225082449_ad33",
    "dump_bytes": 186067,
    "dump_sha256": "eef9f9c2760c38369782645b463b98a67b6eb32186fb48d41b48723155b8fb0a",
    "restored_memories": 500,
    "app_table_privilege": "t",
    "drop_result": {
      "dropped": true,
      "stderr": ""
    }
  },
  "first_takeover": {
    "untakeover_entry_status": 503,
    "untakeover_body_has_gateway_not_taken_over": true,
    "maintenance_window_required": true,
    "zero_downtime_claim": false,
    "takeover_status": 200,
    "takeover_ms": 74.6
  },
  "permission_isolation": {
    "private_visible_to_owner": true,
    "private_not_visible_to_other_same_tenant_user": true,
    "private_not_visible_to_other_tenant_user": true,
    "private_write_owner_mismatch_denied": true,
    "owner_mismatch_status": 403
  },
  "control_plane": {
    "status_without_token": 401
  },
  "pre_switch": {
    "blue_version": "v1-old-d117177",
    "green_version": "v2-new-db0231c",
    "data_identity_blue": "pgvector:04c3012b6946c7e8",
    "data_identity_green": "pgvector:04c3012b6946c7e8",
    "identity_match": true,
    "blue_writer": true,
    "green_standby_read_only": true,
    "background_tasks_single_writer": true
  },
  "slow_request_selftest": {
    "status": 200,
    "body_bytes": 3996,
    "body_contains_sentinel": true,
    "duration_ms": 363.3
  },
  "switches": [
    {
      "status": 200,
      "elapsed_ms": 1571.2,
      "success": true,
      "traffic_changed": true,
      "old_stopped": true,
      "warnings": [],
      "from_slot": "blue",
      "to_slot": "green",
      "drain_inflight": 1,
      "state_phase": "switched",
      "active_slot": "green",
      "router_active_slot": "green",
      "last_switch": {
        "kind": "switch",
        "from_slot": "blue",
        "to_slot": "green",
        "version": "v2-new-db0231c",
        "duration_ms": 1203,
        "write_drain_ms": 642,
        "write_held_peak": 6,
        "drain_ms": 227,
        "drain_inflight": 1,
        "old_stopped": true,
        "warnings": null,
        "error": null,
        "rolled_back": null
      },
      "sampler": {
        "probe_order": "candidate_then_old",
        "count": 49,
        "both_lease_true": 0,
        "both_bg_enabled": 0,
        "both_write_mode_rw": 0,
        "violations": 0,
        "errors_count": 1
      }
    },
    {
      "status": 200,
      "elapsed_ms": 1122.2,
      "success": true,
      "traffic_changed": true,
      "old_stopped": true,
      "warnings": [],
      "from_slot": "blue",
      "to_slot": "green",
      "drain_inflight": 0,
      "state_phase": "switched",
      "active_slot": "green",
      "router_active_slot": "green",
      "last_switch": {
        "kind": "switch",
        "from_slot": "blue",
        "to_slot": "green",
        "version": "v2-new-db0231c",
        "duration_ms": 629,
        "write_drain_ms": 32,
        "write_held_peak": 6,
        "drain_ms": 63,
        "drain_inflight": null,
        "old_stopped": true,
        "warnings": null,
        "error": null,
        "rolled_back": null
      },
      "sampler": {
        "probe_order": "candidate_then_old",
        "count": 26,
        "both_lease_true": 0,
        "both_bg_enabled": 0,
        "both_write_mode_rw": 0,
        "violations": 0,
        "errors_count": 1
      }
    }
  ],
  "rollbacks": [
    {
      "status": 200,
      "elapsed_ms": 1477.3,
      "success": true,
      "traffic_changed": true,
      "old_stopped": true,
      "warnings": [],
      "from_slot": "green",
      "to_slot": "blue",
      "drain_inflight": 0,
      "state_phase": "rolled_back",
      "active_slot": "blue",
      "router_active_slot": "blue",
      "last_switch": {
        "kind": "rollback",
        "from_slot": "green",
        "to_slot": "blue",
        "version": "v1-old-d117177",
        "duration_ms": 959,
        "write_drain_ms": 56,
        "write_held_peak": 6,
        "drain_ms": 211,
        "drain_inflight": null,
        "old_stopped": true,
        "warnings": null,
        "error": null,
        "rolled_back": null
      },
      "sampler": {
        "probe_order": "candidate_then_old",
        "count": 44,
        "both_lease_true": 0,
        "both_bg_enabled": 0,
        "both_write_mode_rw": 0,
        "violations": 0,
        "errors_count": 1
      }
    },
    {
      "status": 200,
      "elapsed_ms": 996.9,
      "success": true,
      "traffic_changed": true,
      "old_stopped": true,
      "warnings": [],
      "from_slot": "green",
      "to_slot": "blue",
      "drain_inflight": 0,
      "state_phase": "rolled_back",
      "active_slot": "blue",
      "router_active_slot": "blue",
      "last_switch": {
        "kind": "rollback",
        "from_slot": "green",
        "to_slot": "blue",
        "version": "v1-old-d117177",
        "duration_ms": 765,
        "write_drain_ms": 52,
        "write_held_peak": 6,
        "drain_ms": 53,
        "drain_inflight": null,
        "old_stopped": true,
        "warnings": null,
        "error": null,
        "rolled_back": null
      },
      "sampler": {
        "probe_order": "candidate_then_old",
        "count": 15,
        "both_lease_true": 0,
        "both_bg_enabled": 0,
        "both_write_mode_rw": 0,
        "violations": 0,
        "errors_count": 1
      }
    }
  ],
  "slow_request": {
    "pre_switch_peek": "pending",
    "still_pending_before_switch": true,
    "handoff_seen_rel_switch_ms": 796.3,
    "release_rel_switch_ms": 1046.4,
    "release_to_complete_ms": 52.5,
    "duration_ms": 2324.1,
    "status": 200,
    "body_contains_sentinel": true,
    "body_bytes": 34693
  },
  "slow_write": {
    "blue_not_quiesced_while_slow_write_pending": true,
    "status": 201,
    "completed_rel_switch_ms": 726.0,
    "finish_call_ms": 227.9,
    "body_has_memory_id": true,
    "blue_health_after_slow_write": {
      "write_mode": "read_write",
      "role": "active",
      "lease": true,
      "bg": "enabled"
    },
    "green_health_after_slow_write": {
      "write_mode": "read_only",
      "role": "standby_read_only",
      "lease": false,
      "bg": "disabled"
    }
  },
  "failure_boundaries": {
    "wrong_version_precheck": {
      "status": 409,
      "code": "E_PRECHECK_FAILED",
      "switched": false,
      "traffic_changed": false,
      "state_active_slot": "blue",
      "router_active_slot": "blue",
      "write_after_reject_status": 201
    },
    "write_drain_timeout_abort": {
      "status": 504,
      "code": "E_WRITE_DRAIN_TIMEOUT",
      "elapsed_ms": 1030.0,
      "switched": false,
      "traffic_changed": false,
      "write_drain_ms": 800,
      "state_phase": "failed",
      "state_active_slot": "blue",
      "router_active_slot": "blue",
      "inflight_write_status_after_abort": 201,
      "inflight_write_complete_ms": 52.6,
      "inflight_write_body_has_id": true,
      "fresh_write_after_abort_status": 201
    },
    "rollback_target_missing": {
      "status": 409,
      "code": "E_ROLLBACK_TARGET_UNHEALTHY",
      "rolled_back": false,
      "traffic_changed": false,
      "state_active_slot": "green",
      "router_active_slot": "green",
      "write_after_reject_status": 201
    }
  },
  "idempotent_replay": {
    "memory_id_prefix": "t1296-20261225082455-7e4d78-w-897b0cb7",
    "status": 200,
    "body_status": "idempotent_noop",
    "sql_rows_for_key": 1,
    "noop": true
  },
  "traffic": {
    "elapsed_ms": 7200.7,
    "logical_total": 829,
    "logical_ok": 829,
    "logical_fail": 0,
    "raw_status_counts": {
      "200": 497,
      "201": 332
    },
    "raw_5xx_total": 0,
    "retries": 0,
    "unexpected_status": {},
    "connection_errors": 0,
    "write_attempt_success_ids": 332,
    "kind_status": {
      "read": {
        "200": 497
      },
      "write": {
        "201": 332
      }
    },
    "latency": {
      "count": 829,
      "p50_ms": 11.94,
      "p95_ms": 159.12,
      "p99_ms": 554.35,
      "max_ms": 1190.91,
      "avg_ms": 45.62
    },
    "latency_read": {
      "count": 497,
      "p50_ms": 10.25,
      "p95_ms": 16.98,
      "p99_ms": 49.59,
      "max_ms": 447.65,
      "avg_ms": 12.74
    },
    "latency_write": {
      "count": 332,
      "p50_ms": 44.32,
      "p95_ms": 330.55,
      "p99_ms": 1027.54,
      "max_ms": 1190.91,
      "avg_ms": 94.85
    }
  },
  "rollback_traffic": {
    "elapsed_ms": 2841.9,
    "logical_total": 367,
    "logical_ok": 367,
    "logical_fail": 0,
    "raw_status_counts": {
      "200": 221,
      "201": 146
    },
    "raw_5xx_total": 0,
    "retries": 0,
    "unexpected_status": {},
    "connection_errors": 0,
    "write_attempt_success_ids": 146,
    "kind_status": {
      "read": {
        "200": 221
      },
      "write": {
        "201": 146
      }
    },
    "latency": {
      "count": 367,
      "p50_ms": 12.02,
      "p95_ms": 134.5,
      "p99_ms": 349.9,
      "max_ms": 584.4,
      "avg_ms": 35.0
    },
    "latency_read": {
      "count": 221,
      "p50_ms": 10.85,
      "p95_ms": 16.72,
      "p99_ms": 208.04,
      "max_ms": 352.83,
      "avg_ms": 16.15
    },
    "latency_write": {
      "count": 146,
      "p50_ms": 31.0,
      "p95_ms": 195.3,
      "p99_ms": 491.18,
      "max_ms": 584.4,
      "avg_ms": 63.52
    }
  },
  "idle_keepalive_status_after_all_switches": 200,
  "post_switch2": {
    "sentinel_readable_via_gateway": true,
    "existing_memory_readable_via_gateway": true,
    "sample_write_readable_via_gateway": true,
    "auth_no_token_search": 401,
    "livez": 200,
    "readyz": 200,
    "lease_file_pid_matches_green": true
  },
  "post_final_rollback": {
    "sentinel_readable_after_rollback": true,
    "existing_memory_readable_after_rollback": true,
    "reads_new_binary_written_data": true,
    "old_binary_write_status": 201,
    "old_binary_write_readable": true,
    "auth_no_token_search": 401,
    "old_version": "v1-old-d117177",
    "old_writer_role": "standby_promoted",
    "old_writer_write_mode": "read_write",
    "old_writer_background_tasks": "enabled",
    "old_writer_lease_held": true,
    "lease_file_pid": 56757,
    "old_pid": 56757
  },
  "sql_checks": {
    "rows_with_run_tag": 485,
    "expected_distinct_ids": 485,
    "rows_with_run_tag_exact": true,
    "duplicate_memory_ids": 0,
    "duplicate_idempotency_keys": 0,
    "main_load_rows": 332,
    "main_load_success_ids": 332,
    "main_load_rows_exact": true,
    "rollback_load_rows": 146,
    "rollback_load_success_ids": 146,
    "rollback_load_rows_exact": true,
    "final_memories": 985,
    "expected_final_memories": 985,
    "final_count_exact": true,
    "extra_tracked_ids": [
      "t1296-20261225082455-7e4d78-abortw",
      "t1296-20261225082455-7e4d78-after-abort",
      "t1296-20261225082455-7e4d78-after-precheck-fail",
      "t1296-20261225082455-7e4d78-after-rb-fail",
      "t1296-20261225082455-7e4d78-oldbin-write",
      "t1296-20261225082455-7e4d78-sloww-851eb9"
    ],
    "sentinel_included": true
  },
  "verdict_inputs": {
    "switch1_ok": true,
    "switch2_ok": true,
    "rollback1_ok": true,
    "rollback2_ok": true,
    "slow_recall_status": 200,
    "slow_write_status": 201,
    "traffic_raw_5xx_total": 0,
    "traffic_5xx_read_only_503": 0,
    "traffic_unexpected_status_total": 0,
    "traffic_connection_errors": 0,
    "traffic_logical_fail": 0,
    "traffic_write_success_ids": 332,
    "rollback_traffic_raw_5xx_total": 0,
    "rollback_traffic_connection_errors": 0,
    "rollback_traffic_logical_fail": 0,
    "rollback_traffic_write_success_ids": 146,
    "single_writer_violations": 0,
    "idempotency_duplicates": 0,
    "idempotent_replay_noop": true,
    "sql_final_count_exact": true,
    "sql_all_rows_exact": true,
    "permission_isolation_ok": true,
    "failure_boundaries_ok": true,
    "production_untouched": true
  },
  "production": {
    "before_version": "99f3c6b77b2a861b34e22c28305e49a3642998c3",
    "after_version": "99f3c6b77b2a861b34e22c28305e49a3642998c3",
    "before_pids": {
      "lightmem": [
        16254
      ],
      "lightmem_mcp": [
        13345
      ]
    },
    "after_pids": {
      "lightmem": [
        16254
      ],
      "lightmem_mcp": [
        13345
      ]
    },
    "before_db_count": 500,
    "after_db_count": 500,
    "before_kinds": {
      "event": 120,
      "fact": 223,
      "goal": 7,
      "preference": 4,
      "procedure": 88
    },
    "after_kinds": {
      "event": 120,
      "fact": 223,
      "goal": 7,
      "preference": 4,
      "procedure": 88
    },
    "before_auth_matrix": {
      "search_no_token": 401,
      "search_invalid_token": 401,
      "search_valid_token": 200,
      "search_result_count": 10,
      "tokens_configured": 13
    },
    "after_auth_matrix": {
      "search_no_token": 401,
      "search_invalid_token": 401,
      "search_valid_token": 200,
      "search_result_count": 10,
      "tokens_configured": 13
    },
    "before_profile": "/usr/local/lightmem/profiles/lims-family.profile.yaml",
    "after_profile": "/usr/local/lightmem/profiles/lims-family.profile.yaml",
    "before_data_identity_text": "pg:10.0.10.10:5432/lims_dsh",
    "after_data_identity_text": "pg:10.0.10.10:5432/lims_dsh",
    "before_fact_len_stats": "0|1855|422.4980000000000000",
    "after_fact_len_stats": "0|1855|422.4980000000000000",
    "before_ports": {
      "kernel": 18443,
      "mcp": 18444
    },
    "after_ports": {
      "kernel": 18443,
      "mcp": 18444
    },
    "before_healthz": 200,
    "after_healthz": 200,
    "before_livez": 200,
    "after_livez": 200,
    "before_readyz": 200,
    "after_readyz": 200,
    "before_kernel_version_file": "source_commit=e51dda81148625b667aec66cd68c16fff20bca7c",
    "after_kernel_version_file": "source_commit=e51dda81148625b667aec66cd68c16fff20bca7c",
    "before_mcp_version": "source_commit=82d31e02833f3cc6f09d8fb31212ade84b6e6262",
    "after_mcp_version": "source_commit=82d31e02833f3cc6f09d8fb31212ade84b6e6262"
  },
  "writer_samples": [
    {
      "transition": "switch_1",
      "probe_order": "candidate_then_old",
      "count": 49,
      "both_lease_true": 0,
      "both_bg_enabled": 0,
      "both_write_mode_rw": 0,
      "violations": 0,
      "errors_count": 1
    },
    {
      "transition": "rollback_1",
      "probe_order": "candidate_then_old",
      "count": 44,
      "both_lease_true": 0,
      "both_bg_enabled": 0,
      "both_write_mode_rw": 0,
      "violations": 0,
      "errors_count": 1
    },
    {
      "transition": "switch_2",
      "probe_order": "candidate_then_old",
      "count": 26,
      "both_lease_true": 0,
      "both_bg_enabled": 0,
      "both_write_mode_rw": 0,
      "violations": 0,
      "errors_count": 1
    },
    {
      "transition": "rollback_2",
      "probe_order": "candidate_then_old",
      "count": 15,
      "both_lease_true": 0,
      "both_bg_enabled": 0,
      "both_write_mode_rw": 0,
      "violations": 0,
      "errors_count": 1
    }
  ],
  "resources": {
    "loadavg_after": [
      15.2080078125,
      14.546875,
      13.267578125
    ],
    "gateway_rss_kb": 19324,
    "old_kernel_rss_kb": 31800
  },
  "limitations": [
    "Production entry 18443/18444 and lims_dsh were not cut over/restarted; re-acceptance ran on isolated scratch clone lm_t1295_* and loopback test ports on the real 0.88 FreeBSD host with real PostgreSQL Family backend.",
    "First gateway takeover is an explicit maintenance window (untakeover 503 before takeover); not a zero-downtime first install.",
    "Scope of the zero-5xx promise: routine blue/green switch and rollback of the kernel binary behind the gateway; gateway/MCP binary self-upgrade, schema migration, Solo SQLite and multi-active/cluster setups are out of scope.",
    "Failure-boundary coverage on 0.88: wrong candidate version precheck, write-drain timeout abort before quiesce, missing rollback target; candidate slow/lease-conflict and handoff-failure ownership rely on T-1295 Go + isolated black-box tests (see repo tests) plus this run's drain-abort observation.",
    "Scratch DB was dropped; production data was only read via pg_dump and never modified.",
    "Fixed ~4-15s load window per phase; not a long soak / stress test."
  ]
}"""
)


def _read(path: Path) -> str:
    assert path.is_file(), f"缺少文档：{path.relative_to(ROOT)}"
    text = path.read_text(encoding="utf-8")
    assert text.strip(), f"文档为空：{path.relative_to(ROOT)}"
    return text


def _lat(lat: dict) -> dict:
    return {k: lat[k] for k in ("count", "p50_ms", "p95_ms", "p99_ms", "max_ms", "avg_ms")}


def _transition(item: dict) -> dict:
    ls = item.get("last_switch") or {}
    ws = item.get("writer_samples") or {}
    return {
        "status": item.get("status"),
        "elapsed_ms": item.get("elapsed_ms"),
        "success": item.get("success"),
        "traffic_changed": item.get("traffic_changed"),
        "old_stopped": item.get("old_stopped"),
        "warnings": item.get("warnings"),
        "from_slot": item.get("from_slot"),
        "to_slot": item.get("to_slot") or item.get("target_slot"),
        "drain_inflight": item.get("drain_inflight"),
        "state_phase": item.get("state_phase"),
        "active_slot": item.get("active_slot") or item.get("state_active_slot"),
        "router_active_slot": item.get("router_active_slot"),
        "last_switch": {
            k: ls.get(k)
            for k in (
                "kind",
                "from_slot",
                "to_slot",
                "version",
                "duration_ms",
                "write_drain_ms",
                "write_held_peak",
                "drain_ms",
                "drain_inflight",
                "old_stopped",
                "warnings",
                "error",
                "rolled_back",
            )
        },
        "sampler": {
            k: ws.get(k)
            for k in (
                "probe_order",
                "count",
                "both_lease_true",
                "both_bg_enabled",
                "both_write_mode_rw",
                "violations",
                "errors_count",
            )
        },
    }


def _fixture_view(ev: dict) -> dict:
    tm, rt = ev["traffic_main"], ev["rollback_traffic"]
    pb, pa = ev["production_baseline_before"], ev["production_baseline_after"]
    return {
        "schema": ev["schema"],
        "task": ev["task"],
        "run_tag": ev["run_tag"],
        "generated_at": ev["generated_at"],
        "go_no_go": ev["go_no_go"],
        "strict_zero_5xx_observed": ev["strict_zero_5xx_observed"],
        "production_untouched": ev["production_untouched"],
        "environment": ev["environment"],
        "t1295_fix": ev["t1295_fix"],
        "binaries": {
            k: {kk: ev["binaries"][k].get(kk) for kk in ("commit", "version", "sha256", "bytes")}
            for k in ("old_kernel", "new_kernel", "gateway")
        },
        "scope": ev["scope"],
        "scratch_db": {
            k: ev["scratch_db"].get(k)
            for k in (
                "scratch_db",
                "dump_bytes",
                "dump_sha256",
                "restored_memories",
                "app_table_privilege",
                "drop_result",
            )
        },
        "first_takeover": ev["first_takeover"],
        "permission_isolation": ev["permission_isolation"],
        "control_plane": ev["control_plane"],
        "pre_switch": ev["pre_switch"],
        "slow_request_selftest": ev["slow_request_selftest"],
        "switches": [_transition(s) for s in ev["switches"]],
        "rollbacks": [_transition(r) for r in ev["rollbacks"]],
        "slow_request": {
            k: ev["slow_request"].get(k)
            for k in (
                "pre_switch_peek",
                "still_pending_before_switch",
                "handoff_seen_rel_switch_ms",
                "release_rel_switch_ms",
                "release_to_complete_ms",
                "duration_ms",
                "status",
                "body_contains_sentinel",
                "body_bytes",
            )
        },
        "slow_write": {
            k: ev["slow_write"].get(k)
            for k in (
                "blue_not_quiesced_while_slow_write_pending",
                "status",
                "completed_rel_switch_ms",
                "finish_call_ms",
                "body_has_memory_id",
                "blue_health_after_slow_write",
                "green_health_after_slow_write",
            )
        },
        "failure_boundaries": {
            "wrong_version_precheck": {
                k: ev["failure_boundaries"]["wrong_version_precheck"].get(k)
                for k in (
                    "status",
                    "code",
                    "switched",
                    "traffic_changed",
                    "state_active_slot",
                    "router_active_slot",
                    "write_after_reject_status",
                )
            },
            "write_drain_timeout_abort": {
                k: ev["failure_boundaries"]["write_drain_timeout_abort"].get(k)
                for k in (
                    "status",
                    "code",
                    "elapsed_ms",
                    "switched",
                    "traffic_changed",
                    "write_drain_ms",
                    "state_phase",
                    "state_active_slot",
                    "router_active_slot",
                    "inflight_write_status_after_abort",
                    "inflight_write_complete_ms",
                    "inflight_write_body_has_id",
                    "fresh_write_after_abort_status",
                )
            },
            "rollback_target_missing": {
                k: ev["failure_boundaries"]["rollback_target_missing"].get(k)
                for k in (
                    "status",
                    "code",
                    "rolled_back",
                    "traffic_changed",
                    "state_active_slot",
                    "router_active_slot",
                    "write_after_reject_status",
                )
            },
        },
        "idempotent_replay": ev["idempotent_replay"],
        "traffic": {
            "elapsed_ms": tm["elapsed_ms"],
            "logical_total": tm["logical_total"],
            "logical_ok": tm["logical_ok"],
            "logical_fail": tm["logical_fail"],
            "raw_status_counts": tm["raw_status_counts"],
            "raw_5xx_total": tm["raw_5xx_total"],
            "retries": tm["retries"],
            "unexpected_status": tm["unexpected_status"],
            "connection_errors": tm["connection_errors"],
            "write_attempt_success_ids": tm["write_attempt_success_ids"],
            "kind_status": tm["kind_status"],
            "latency": _lat(tm["latency_ms"]),
            "latency_read": _lat(tm["latency_read_ms"]),
            "latency_write": _lat(tm["latency_write_ms"]),
        },
        "rollback_traffic": {
            "elapsed_ms": rt["elapsed_ms"],
            "logical_total": rt["logical_total"],
            "logical_ok": rt["logical_ok"],
            "logical_fail": rt["logical_fail"],
            "raw_status_counts": rt["raw_status_counts"],
            "raw_5xx_total": rt["raw_5xx_total"],
            "retries": rt["retries"],
            "unexpected_status": rt["unexpected_status"],
            "connection_errors": rt["connection_errors"],
            "write_attempt_success_ids": rt["write_attempt_success_ids"],
            "kind_status": rt["kind_status"],
            "latency": _lat(rt["latency_ms"]),
            "latency_read": _lat(rt["latency_read_ms"]),
            "latency_write": _lat(rt["latency_write_ms"]),
        },
        "idle_keepalive_status_after_all_switches": ev["idle_keepalive_status_after_all_switches"],
        "post_switch2": {
            k: ev["post_switch2"].get(k)
            for k in (
                "sentinel_readable_via_gateway",
                "existing_memory_readable_via_gateway",
                "sample_write_readable_via_gateway",
                "auth_no_token_search",
                "livez",
                "readyz",
                "lease_file_pid_matches_green",
            )
        },
        "post_final_rollback": ev["post_final_rollback"],
        "sql_checks": ev["sql_checks"],
        "verdict_inputs": ev["verdict_inputs"],
        "production": {
            "before_version": pb["prod_version"],
            "after_version": pa["prod_version"],
            "before_pids": pb["production_pids"],
            "after_pids": pa["production_pids"],
            "before_db_count": pb["prod_db_count"],
            "after_db_count": pa["prod_db_count"],
            "before_kinds": pb["prod_kinds"],
            "after_kinds": pa["prod_kinds"],
            "before_auth_matrix": pb["prod_auth_matrix"],
            "after_auth_matrix": pa["prod_auth_matrix"],
            "before_profile": pb["prod_profile"],
            "after_profile": pa["prod_profile"],
            "before_data_identity_text": pb["prod_data_identity_text"],
            "after_data_identity_text": pa["prod_data_identity_text"],
            "before_fact_len_stats": pb["prod_fact_len_stats"],
            "after_fact_len_stats": pa["prod_fact_len_stats"],
            "before_ports": pb["prod_ports"],
            "after_ports": pa["prod_ports"],
            "before_healthz": pb["prod_healthz_status"],
            "after_healthz": pa["prod_healthz_status"],
            "before_livez": pb["prod_livez"],
            "after_livez": pa["prod_livez"],
            "before_readyz": pb["prod_readyz"],
            "after_readyz": pa["prod_readyz"],
            "before_kernel_version_file": pb["kernel_version_file"],
            "after_kernel_version_file": pa["kernel_version_file"],
            "before_mcp_version": pb["mcp_version"],
            "after_mcp_version": pa["mcp_version"],
        },
        "writer_samples": [
            {
                k: w.get(k)
                for k in (
                    "transition",
                    "probe_order",
                    "count",
                    "both_lease_true",
                    "both_bg_enabled",
                    "both_write_mode_rw",
                    "violations",
                    "errors_count",
                )
            }
            for w in ev["writer_samplers"]
        ],
        "resources": ev["resources"],
        "limitations": ev["limitations"],
    }


def _validate_evidence_invariants(ev: dict) -> None:
    assert isinstance(ev, dict), "T-1296 验收证据不是 JSON 对象"
    assert ev["schema"] == 1
    assert ev["task"] == "T-1296"
    assert ev["run_tag"].startswith("t1296-")
    assert ev["generated_at"].startswith("2026-12-25T")
    assert ev["production_untouched"] is True

    scope = ev["scope"]
    assert scope["production_cutover_performed"] is False
    assert scope["production_entry_touched"] is False
    assert scope["production_db_touched"] is False
    assert scope["scratch_db_clone_used"] is True

    env = ev["environment"]
    assert env["hostname"] == "fb98"
    assert "FreeBSD 15.1-RELEASE-p1" in env["uname"]
    assert env["python"] == "Python 3.12.13"
    assert env["go"] == "go version go1.25.14 freebsd/amd64"

    fix = ev["t1295_fix"]
    assert fix["task"] == "T-1295"
    assert fix["commit"] == "db0231c4fe46702fb8b036030847f805011807b8"
    assert fix["old_kernel_reused_from_t1271_sha_match"] is True

    b = ev["binaries"]
    assert b["old_kernel"]["commit"] == "d1171773277fd508fe5ab1012feb6f7ea6fc1914"
    assert b["old_kernel"]["version"] == "v1-old-d117177"
    assert b["old_kernel"]["sha256"] == "8f84ddf171c76ab9e59edcf1b501a0e65090b3ebdef958a3838a9cee52829124"
    assert b["new_kernel"]["commit"] == "db0231c4fe46702fb8b036030847f805011807b8"
    assert b["new_kernel"]["version"] == "v2-new-db0231c"
    assert b["new_kernel"]["sha256"] == "0e2767b928c0729f0f51fb14c5874b0852d11651521f81d25147c34ab57d86a1"
    assert b["gateway"]["commit"] == "db0231c4fe46702fb8b036030847f805011807b8"
    assert b["gateway"]["sha256"] == "46cc3972189120029899a3a1e8a1fea4788d34c535bf788d0485bbb1ed9db1c0"

    sc = ev["scratch_db"]
    assert sc["scratch_db"].startswith("lm_t1295_")
    assert sc["restored_memories"] == 500
    assert sc["app_table_privilege"] == "t"
    assert sc["drop_result"]["dropped"] is True

    pre = ev["pre_switch"]
    assert pre["identity_match"] is True and pre["blue_writer"] is True and pre["green_standby_read_only"] is True
    assert pre["background_tasks_single_writer"] is True
    assert ev["blue_initial_health"]["version"] == "v1-old-d117177"
    assert ev["blue_initial_health"]["write_mode"] == "read_write"
    assert ev["blue_initial_health"]["writer_lease_held"] is True
    assert ev["green_initial_health"]["version"] == "v2-new-db0231c"
    assert ev["green_initial_health"]["write_mode"] == "read_only"

    perm = ev["permission_isolation"]
    assert perm["private_visible_to_owner"] is True
    assert perm["private_not_visible_to_other_same_tenant_user"] is True
    assert perm["private_not_visible_to_other_tenant_user"] is True
    assert perm["private_write_owner_mismatch_denied"] is True
    assert perm["owner_mismatch_status"] == 403

    tk = ev["first_takeover"]
    assert tk["untakeover_entry_status"] == 503 and tk["untakeover_body_has_gateway_not_taken_over"] is True
    assert tk["zero_downtime_claim"] is False and tk["maintenance_window_required"] is True
    assert tk["takeover_status"] == 200
    assert ev["control_plane"]["status_without_token"] == 401

    assert len(ev["switches"]) == 2 and len(ev["rollbacks"]) == 2
    for sw in ev["switches"]:
        assert sw["status"] == 200 and sw["switched"] is True and sw["success"] is True
        assert sw["traffic_changed"] is True and sw["old_stopped"] is True and sw["warnings"] == []
        assert sw["old_exited"] is True and sw["candidate_alive"] is True
        assert sw.get("handoff_quiesce_seen", True) is True
        assert sw["state_phase"] == "switched" and sw["active_slot"] == "green" and sw["router_active_slot"] == "green"
        assert sw["from_slot"] == "blue" and sw["to_slot"] == "green"
        assert sw["lease_file_pid_matches_candidate"] is True
        ls = sw["last_switch"]
        assert ls["kind"] == "switch" and ls["error"] is None and ls["rolled_back"] is None
        assert ls["version"] == "v2-new-db0231c"
        assert ls["write_held_peak"] == 6 and ls["write_drain_ms"] > 0 and ls["old_stopped"] is True
        assert ls["warnings"] is None
        ws = sw["writer_samples"]
        assert ws["probe_order"] == "candidate_then_old" and ws["violations"] == 0
        assert ws["both_lease_true"] == 0 and ws["both_bg_enabled"] == 0 and ws["both_write_mode_rw"] == 0
        assert len(ws.get("errors") or []) <= 1
        ch = sw["candidate_health_after"]
        assert ch["write_mode"] == "read_write" and ch["writer_role"] == "standby_promoted"
        assert ch["writer_lease_held"] is True and ch["background_tasks"] == "enabled"

    for rb in ev["rollbacks"]:
        assert rb["status"] == 200 and rb["rolled_back"] is True and rb["success"] is True
        assert rb["traffic_changed"] is True and rb["old_stopped"] is True and rb["previous_exited"] is True
        assert rb["warnings"] == []
        assert rb["from_slot"] == "green" and rb["target_slot"] == "blue"
        assert rb["state_phase"] == "rolled_back" and rb["state_active_slot"] == "blue" and rb["router_active_slot"] == "blue"
        assert rb["old_program_version"] == "v1-old-d117177" and rb["old_program_role_after"] == "standby_promoted"
        assert rb["old_program_write_mode_after"] == "read_write" and rb["old_program_background_tasks_after"] == "enabled"
        assert rb["old_program_lease_held_after"] is True and rb["lease_file_pid_matches_old"] is True
        ls = rb["last_switch"]
        assert ls["kind"] == "rollback" and ls["error"] is None and ls["rolled_back"] is None
        assert ls["version"] == "v1-old-d117177"
        assert ls["write_held_peak"] == 6 and ls["write_drain_ms"] > 0 and ls["old_stopped"] is True
        ws = rb["writer_samples"]
        assert ws["probe_order"] == "candidate_then_old" and ws["violations"] == 0
        assert ws["both_lease_true"] == 0 and ws["both_bg_enabled"] == 0 and ws["both_write_mode_rw"] == 0

    # 最终显式 rollback 必须由持续混合读写流量覆盖（回滚后旧版本唯一可写、无 5xx/断流、幂等不重复）。
    rt = ev["rollback_traffic"]
    assert ev["rollbacks"][1]["rollback_traffic"] == rt
    assert rt["logical_total"] == rt["logical_ok"] == 367 and rt["logical_fail"] == 0
    assert rt["raw_status_counts"] == {"200": 221, "201": 146}
    assert rt["raw_5xx_total"] == 0 and rt["connection_errors"] == 0 and rt["retries"] == 0
    assert rt["unexpected_status"] == {}
    assert rt["kind_status"] == {"read": {"200": 221}, "write": {"201": 146}}
    assert rt["write_attempt_success_ids"] == 146

    tm = ev["traffic_main"]
    assert tm["logical_total"] == tm["logical_ok"] == 829 and tm["logical_fail"] == 0
    assert tm["raw_status_counts"] == {"200": 497, "201": 332}
    assert tm["raw_5xx_total"] == 0 and tm["raw_5xx_503"] == 0 and tm["raw_5xx_other"] == 0
    assert tm["retries"] == 0 and tm["unexpected_status"] == {} and tm["connection_errors"] == 0
    assert tm["kind_status"] == {"read": {"200": 497}, "write": {"201": 332}}
    assert tm["write_attempt_success_ids"] == 332

    sr = ev["slow_request"]
    assert sr["status"] == 200 and sr["body_contains_sentinel"] is True and sr["body_bytes"] == 34693
    assert sr["still_pending_before_switch"] is True and sr["pre_switch_peek"] == "pending"
    assert sr["handoff_seen_rel_switch_ms"] < sr["release_rel_switch_ms"] < sr["duration_ms"]
    assert sr["release_to_complete_ms"] > 0

    sw_slow = ev["slow_write"]
    assert sw_slow["status"] == 201 and sw_slow["body_has_memory_id"] is True
    assert sw_slow["blue_not_quiesced_while_slow_write_pending"] is True
    assert sw_slow["switch_waiting_state"]["thread_alive"] is True
    assert sw_slow["blue_health_after_slow_write"]["write_mode"] == "read_write"
    assert sw_slow["blue_health_after_slow_write"]["role"] == "active"
    assert sw_slow["blue_health_after_slow_write"]["lease"] is True
    assert sw_slow["blue_health_after_slow_write"]["bg"] == "enabled"
    assert sw_slow["green_health_after_slow_write"]["write_mode"] == "read_only"
    assert sw_slow["green_health_after_slow_write"]["role"] == "standby_read_only"

    fb = ev["failure_boundaries"]
    wv = fb["wrong_version_precheck"]
    assert wv["status"] == 409 and wv["code"] == "E_PRECHECK_FAILED"
    assert wv["switched"] is False and wv["traffic_changed"] is False
    assert wv["state_active_slot"] == "blue" and wv["router_active_slot"] == "blue"
    assert wv["blue_health_after"]["write_mode"] == "read_write" and wv["write_after_reject_status"] == 201
    assert wv["blue_health_after"]["role"] == "active" and wv["blue_health_after"]["lease"] is True
    assert wv["green_health_after"]["write_mode"] == "read_only"
    dt = fb["write_drain_timeout_abort"]
    assert dt["status"] == 504 and dt["code"] == "E_WRITE_DRAIN_TIMEOUT"
    assert dt["switched"] is False and dt["traffic_changed"] is False and dt["write_drain_ms"] == 800
    assert dt["state_phase"] == "failed" and dt["state_active_slot"] == "blue" and dt["router_active_slot"] == "blue"
    assert dt["blue_health_after"]["write_mode"] == "read_write" and dt["blue_health_after"]["role"] == "active"
    assert dt["blue_health_after"]["lease"] is True and dt["blue_health_after"]["bg"] == "enabled"
    assert dt["green_health_after"]["write_mode"] == "read_only"
    assert dt["inflight_write_status_after_abort"] == 201 and dt["inflight_write_body_has_id"] is True
    assert dt["fresh_write_after_abort_status"] == 201
    rm = fb["rollback_target_missing"]
    assert rm["status"] == 409 and rm["code"] == "E_ROLLBACK_TARGET_UNHEALTHY"
    assert rm["rolled_back"] is False and rm["traffic_changed"] is False
    assert rm["state_active_slot"] == "green" and rm["router_active_slot"] == "green"
    assert rm["write_after_reject_status"] == 201

    idem = ev["idempotent_replay"]
    assert idem["status"] == 200 and idem["body_status"] == "idempotent_noop"
    assert idem["noop"] is True and idem["sql_rows_for_key"] == 1

    ps = ev["post_switch2"]
    assert ps["sentinel_readable_via_gateway"] is True and ps["existing_memory_readable_via_gateway"] is True
    assert ps["sample_write_readable_via_gateway"] is True and ps["auth_no_token_search"] == 401
    assert ps["livez"] == 200 and ps["readyz"] == 200 and ps["lease_file_pid_matches_green"] is True
    assert ps["green_health"]["version"] == "v2-new-db0231c"

    pf = ev["post_final_rollback"]
    assert pf["sentinel_readable_after_rollback"] is True and pf["existing_memory_readable_after_rollback"] is True
    assert pf["reads_new_binary_written_data"] is True and pf["old_binary_write_status"] == 201
    assert pf["old_binary_write_readable"] is True and pf["auth_no_token_search"] == 401
    assert pf["old_version"] == "v1-old-d117177" and pf["old_writer_role"] == "standby_promoted"
    assert pf["old_writer_write_mode"] == "read_write" and pf["old_writer_background_tasks"] == "enabled"
    assert pf["old_writer_lease_held"] is True and pf["lease_file_pid"] == pf["old_pid"]

    sq = ev["sql_checks"]
    assert sq["rows_with_run_tag"] == sq["expected_distinct_ids"] == 485 and sq["rows_with_run_tag_exact"] is True
    assert sq["main_load_rows"] == sq["main_load_success_ids"] == 332 and sq["main_load_rows_exact"] is True
    assert sq["rollback_load_rows"] == sq["rollback_load_success_ids"] == 146 and sq["rollback_load_rows_exact"] is True
    assert sq["duplicate_memory_ids"] == 0 and sq["duplicate_idempotency_keys"] == 0
    assert sq["final_memories"] == sq["expected_final_memories"] == 985 and sq["final_count_exact"] is True

    assert ev["idle_keepalive_status_after_all_switches"] == 200

    prod_b, prod_a = ev["production_baseline_before"], ev["production_baseline_after"]
    assert set(prod_b) == set(prod_a), "生产基线字段集合前后不一致"
    for key in prod_a:
        if key == "timestamp":
            continue
        assert prod_b[key] == prod_a[key], f"生产基线字段 {key} 在复验前后发生变化"
    assert prod_a["prod_version"] == "99f3c6b77b2a861b34e22c28305e49a3642998c3"
    assert prod_a["production_pids"] == {"lightmem": [16254], "lightmem_mcp": [13345]}
    assert prod_a["prod_db_count"] == 500
    assert prod_a["prod_kinds"] == {"event": 120, "fact": 223, "goal": 7, "preference": 4, "procedure": 88}
    assert prod_a["prod_auth_matrix"]["tokens_configured"] == 13

    samplers = ev["writer_samplers"]
    assert len(samplers) == 4
    assert sum(s["count"] for s in samplers) == 134
    for s in samplers:
        assert s["probe_order"] == "candidate_then_old"
        assert s["violations"] == 0
        assert s["both_lease_true"] == 0 and s["both_bg_enabled"] == 0 and s["both_write_mode_rw"] == 0
        assert len(s.get("errors") or []) <= 1

    vi = ev["verdict_inputs"]
    for k in (
        "switch1_ok",
        "switch2_ok",
        "rollback1_ok",
        "rollback2_ok",
        "idempotent_replay_noop",
        "sql_final_count_exact",
        "sql_all_rows_exact",
        "permission_isolation_ok",
        "failure_boundaries_ok",
    ):
        assert vi[k] is True, k
    for k in (
        "traffic_raw_5xx_total",
        "traffic_5xx_read_only_503",
        "traffic_unexpected_status_total",
        "traffic_connection_errors",
        "traffic_logical_fail",
        "rollback_traffic_raw_5xx_total",
        "rollback_traffic_connection_errors",
        "rollback_traffic_logical_fail",
        "single_writer_violations",
        "idempotency_duplicates",
    ):
        assert vi[k] == 0, k
    assert vi["traffic_write_success_ids"] == 332 and vi["rollback_traffic_write_success_ids"] == 146
    assert vi["slow_recall_status"] == 200 and vi["slow_write_status"] == 201 and vi["production_untouched"] is True

    strict_all = (
        tm["raw_5xx_total"] == 0
        and rt["raw_5xx_total"] == 0
        and tm["connection_errors"] == 0
        and rt["connection_errors"] == 0
        and tm["logical_fail"] == 0
        and rt["logical_fail"] == 0
        and tm["unexpected_status"] == {}
        and rt["unexpected_status"] == {}
        and sr["status"] == 200
        and sw_slow["status"] == 201
        and all(s["violations"] == 0 for s in samplers)
        and sq["duplicate_memory_ids"] == 0
        and sq["duplicate_idempotency_keys"] == 0
        and sq["final_count_exact"] is True
        and ev["production_untouched"] is True
    )
    assert strict_all is True
    assert ev["strict_zero_5xx_observed"] is True
    # 只有严格门槛全满足才允许 GO。
    assert ev["go_no_go"] == ("GO" if strict_all else "NO-GO")

    joined = "\n".join(ev["limitations"])
    for term in (
        "zero-5xx promise",
        "Solo SQLite",
        "schema migration",
        "Production entry 18443/18444",
        "Scratch DB was dropped",
        "maintenance window",
        "not a long soak",
    ):
        assert term in joined, f"T-1296 证据 limitations 缺少边界说明：{term!r}"


# ---------------------------------------------------------------------------
# 文档 / fixture 守卫（任何环境可跑）
# ---------------------------------------------------------------------------
def test_results_doc_keeps_t1271_no_go_history_intact():
    text = _read(RESULTS_DOC)
    required = [
        "T-1271",
        "第二层（蓝绿热替换）：NO-GO",
        "46 次 `503 E_READ_ONLY`",
        "strict_zero_5xx_observed=false",
        "914 / 914",
        "lm_t1271_20261224184443_7bdb",
        "bga-20261224184447-098f66",
        "v2-new-8676bdd",
    ]
    for term in required:
        assert term in text, f"结果文档丢失 T-1271 原始 NO-GO 历史：{term!r}"
    assert "不宣称 0.88 已支持生产热替换" in text
    assert "第二层已通过生产发布门禁" not in text.replace("不宣称第二层已通过生产发布门禁", "")
    assert "可以生产切换" not in text
    assert "生产入口已切换" not in text


def test_results_doc_has_fix_reverify_chapter_with_strict_go():
    text = _read(RESULTS_DOC)
    required = [
        "## 10. 修复后真机复验（T-1295 → T-1296；2026-12-25）",
        "T-1295",
        "T-1296",
        "db0231c4fe46702fb8b036030847f805011807b8",
        "d1171773277fd508fe5ab1012feb6f7ea6fc1914",
        "8f84ddf171c76ab9e59edcf1b501a0e65090b3ebdef958a3838a9cee52829124",
        "0e2767b928c0729f0f51fb14c5874b0852d11651521f81d25147c34ab57d86a1",
        "46cc3972189120029899a3a1e8a1fea4788d34c535bf788d0485bbb1ed9db1c0",
        "t1296-20261225082455-7e4d78",
        "lm_t1295_20261225082449_ad33",
        "eef9f9c2760c38369782645b463b98a67b6eb32186fb48d41b48723155b8fb0a",
        "go_no_go=GO",
        "strict_zero_5xx_observed=true",
        "production_untouched=true",
        "dropped=true",
        "829 / 829 / 0",
        "200`=497",
        "201`=332",
        "367 / 367 / 0",
        "200`=221",
        "201`=146",
        "5xx 合计 0",
        "write_held_peak",
        "1571.2ms",
        "1477.3ms",
        "1122.2ms",
        "996.9ms",
        "1203 / 642 / 6 / 227 / 1",
        "959 / 56 / 6 / 211 / 0",
        "p95 `159.12ms`",
        "p99 `554.35ms`",
        "p95 `134.5ms`",
        "p99 `349.9ms`",
        "34693",
        "726.0ms",
        "idempotent_noop",
        "485",
        "985",
        "duplicate_memory_ids=0",
        "duplicate_idempotency_keys=0",
        "56757",
        "E_PRECHECK_FAILED",
        "E_WRITE_DRAIN_TIMEOUT",
        "E_ROLLBACK_TARGET_UNHEALTHY",
    ]
    for term in required:
        assert term in text, f"结果文档缺少 T-1296 复验事实：{term!r}"
    # 适用边界必须写明。
    for term in ("首次接管仍是维护窗口", "网关/MCP 自身二进制升级", "schema 迁移", "Solo SQLite", "多活", "soak"):
        assert term in text, f"结果文档缺少 T-1296 适用边界：{term!r}"
    # GO 必须限定在复验范围，不得外推到生产发布门禁 / 生产入口。
    assert "GO（仅限本次修复后真机复验范围" in text
    assert "第二层已通过生产发布门禁" not in text.replace("不宣称第二层已通过生产发布门禁", "")
    assert "可以生产切换" not in text
    assert "已支持生产热替换" not in text.replace("不宣称 0.88 已支持生产热替换", "")
    assert "生产入口已切换" not in text


def test_fixture_is_strict_go_and_self_consistent():
    ev = FINAL_REVERIFY_FIXTURE
    assert ev["schema"] == 1 and ev["task"] == "T-1296"
    assert ev["run_tag"] == "t1296-20261225082455-7e4d78"
    assert ev["production_untouched"] is True
    assert ev["t1295_fix"]["commit"] == "db0231c4fe46702fb8b036030847f805011807b8"
    b = ev["binaries"]
    assert b["old_kernel"]["version"] == "v1-old-d117177"
    assert b["old_kernel"]["sha256"] == "8f84ddf171c76ab9e59edcf1b501a0e65090b3ebdef958a3838a9cee52829124"
    assert b["new_kernel"]["version"] == "v2-new-db0231c"
    assert b["new_kernel"]["commit"] == "db0231c4fe46702fb8b036030847f805011807b8"
    assert b["gateway"]["commit"] == "db0231c4fe46702fb8b036030847f805011807b8"

    tm, rt = ev["traffic"], ev["rollback_traffic"]
    assert tm["raw_5xx_total"] == 0 and tm["connection_errors"] == 0 and tm["logical_fail"] == 0
    assert tm["unexpected_status"] == {} and tm["retries"] == 0
    assert tm["raw_status_counts"] == {"200": 497, "201": 332}
    assert rt["raw_5xx_total"] == 0 and rt["connection_errors"] == 0 and rt["logical_fail"] == 0
    assert rt["unexpected_status"] == {} and rt["retries"] == 0
    assert rt["raw_status_counts"] == {"200": 221, "201": 146}

    assert ev["slow_request"]["status"] == 200 and ev["slow_request"]["body_contains_sentinel"] is True
    assert ev["slow_write"]["status"] == 201 and ev["slow_write"]["blue_not_quiesced_while_slow_write_pending"] is True

    assert [s["status"] for s in ev["switches"]] == [200, 200]
    assert [r["status"] for r in ev["rollbacks"]] == [200, 200]
    assert [s["last_switch"]["write_held_peak"] for s in ev["switches"]] == [6, 6]
    assert [r["last_switch"]["write_held_peak"] for r in ev["rollbacks"]] == [6, 6]
    for t in ev["switches"] + ev["rollbacks"]:
        assert t["success"] is True and t["traffic_changed"] is True and t["old_stopped"] is True
        assert t["warnings"] == []
        assert t["sampler"]["violations"] == 0
        assert t["sampler"]["both_lease_true"] == 0
        assert t["sampler"]["both_bg_enabled"] == 0
        assert t["sampler"]["both_write_mode_rw"] == 0
        assert t["sampler"]["errors_count"] <= 1
    assert sum(s["sampler"]["count"] for s in ev["switches"] + ev["rollbacks"]) == 134

    fb = ev["failure_boundaries"]
    assert fb["wrong_version_precheck"]["status"] == 409 and fb["wrong_version_precheck"]["code"] == "E_PRECHECK_FAILED"
    assert fb["write_drain_timeout_abort"]["status"] == 504 and fb["write_drain_timeout_abort"]["code"] == "E_WRITE_DRAIN_TIMEOUT"
    assert fb["write_drain_timeout_abort"]["switched"] is False
    assert fb["rollback_target_missing"]["status"] == 409 and fb["rollback_target_missing"]["code"] == "E_ROLLBACK_TARGET_UNHEALTHY"

    sq = ev["sql_checks"]
    assert sq["duplicate_memory_ids"] == 0 and sq["duplicate_idempotency_keys"] == 0
    assert sq["rows_with_run_tag"] == sq["expected_distinct_ids"] == 485
    assert sq["final_memories"] == sq["expected_final_memories"] == 985 and sq["final_count_exact"] is True
    assert ev["idempotent_replay"]["noop"] is True and ev["idempotent_replay"]["sql_rows_for_key"] == 1
    assert ev["post_final_rollback"]["lease_file_pid"] == ev["post_final_rollback"]["old_pid"] == 56757

    prod = ev["production"]
    for k in (
        "version",
        "pids",
        "db_count",
        "kinds",
        "auth_matrix",
        "profile",
        "data_identity_text",
        "fact_len_stats",
        "ports",
        "healthz",
        "livez",
        "readyz",
        "kernel_version_file",
        "mcp_version",
    ):
        assert prod[f"before_{k}"] == prod[f"after_{k}"], f"生产基线 {k} 前后不一致"
    assert prod["after_version"] == "99f3c6b77b2a861b34e22c28305e49a3642998c3"
    assert prod["after_pids"] == {"lightmem": [16254], "lightmem_mcp": [13345]}
    assert prod["after_db_count"] == 500

    # 结论一致性：GO 只有在所有门槛严格为 0/通过时才成立；fixture 不允许被改成带 5xx 的 GO。
    strict_all = (
        tm["raw_5xx_total"] == 0
        and rt["raw_5xx_total"] == 0
        and tm["connection_errors"] == 0
        and rt["connection_errors"] == 0
        and tm["logical_fail"] == 0
        and rt["logical_fail"] == 0
        and sq["duplicate_memory_ids"] == 0
        and sq["duplicate_idempotency_keys"] == 0
        and ev["production_untouched"] is True
        and all(s["sampler"]["violations"] == 0 for s in ev["switches"] + ev["rollbacks"])
    )
    assert strict_all is True, "fixture 声称 GO，但严格门槛未全部满足"
    assert ev["go_no_go"] == "GO"
    assert ev["strict_zero_5xx_observed"] is True
    joined = "\n".join(ev["limitations"])
    for term in ("zero-5xx promise", "Solo SQLite", "schema migration", "Production entry 18443/18444", "Scratch DB was dropped", "maintenance window"):
        assert term in joined, term


def test_fixture_numbers_match_results_doc():
    text = _read(RESULTS_DOC)
    fixture = FINAL_REVERIFY_FIXTURE
    checks = {
        "run_tag": fixture["run_tag"],
        "old_sha": fixture["binaries"]["old_kernel"]["sha256"],
        "new_sha": fixture["binaries"]["new_kernel"]["sha256"],
        "gateway_sha": fixture["binaries"]["gateway"]["sha256"],
        "scratch": fixture["scratch_db"]["scratch_db"],
        "dump_sha": fixture["scratch_db"]["dump_sha256"],
        "switch1_ms": str(fixture["switches"][0]["elapsed_ms"]),
        "switch2_ms": str(fixture["switches"][1]["elapsed_ms"]),
        "rollback1_ms": str(fixture["rollbacks"][0]["elapsed_ms"]),
        "rollback2_ms": str(fixture["rollbacks"][1]["elapsed_ms"]),
        "slow_read_bytes": str(fixture["slow_request"]["body_bytes"]),
        "slow_write_rel_ms": str(fixture["slow_write"]["completed_rel_switch_ms"]),
        "final_memories": str(fixture["sql_checks"]["final_memories"]),
        "old_pid": str(fixture["post_final_rollback"]["old_pid"]),
        "prod_version": fixture["production"]["after_version"],
    }
    for name, value in checks.items():
        assert value in text, f"结果文档未记录 fixture 值 {name}={value!r}"


def test_reverify_docs_do_not_leak_credentials_or_tokens():
    secret_assignment = re.compile(
        r"(?im)^\s*(?:export\s+)?(?:LIMS_PG_PASSWORD|LIGHTMEM_PG_PASSWORD|PGPASSWORD|"
        r"SSH_PASS_WORKBUDDY|CONTROL_TOKEN)\s*=\s*\S+"
    )
    bearer_value = re.compile(r"(?i)Bearer\s+(?!<)[A-Za-z0-9._~+/-]{16,}")
    private_key = re.compile(r"-----BEGIN [A-Z ]*PRIVATE KEY-----")
    text = _read(RESULTS_DOC)
    assert not secret_assignment.search(text), f"{RESULTS_DOC.name} 含疑似口令赋值"
    assert not bearer_value.search(text), f"{RESULTS_DOC.name} 含疑似真实 Bearer token"
    assert not private_key.search(text), f"{RESULTS_DOC.name} 含私钥"


# ---------------------------------------------------------------------------
# 0.88 真机证据断言（缺真机/证据/权限明确 skip）
# ---------------------------------------------------------------------------
def _load_live_evidence() -> dict:
    if not KERNEL_BIN.is_file():
        pytest.skip("非 0.88 部署主机（缺少 /usr/local/lightmem/lightmem-kernel），跳过真机证据断言")
    if not EVIDENCE_FILE.is_file():
        pytest.skip(f"缺少 0.88 真机证据：{EVIDENCE_FILE}")
    try:
        raw = EVIDENCE_FILE.read_text(encoding="utf-8")
    except PermissionError as exc:  # pragma: no cover - 权限不足时明确 skip
        pytest.skip(f"无权读取 0.88 真机证据：{exc}")
    try:
        ev = json.loads(raw)
    except json.JSONDecodeError as exc:
        pytest.fail(f"0.88 真机证据不是合法 JSON：{exc}")
    return ev


def test_real_088_t1296_evidence_is_0600_and_matches_fixture():
    ev = _load_live_evidence()
    mode = stat.S_IMODE(EVIDENCE_FILE.stat().st_mode)
    assert mode == 0o600, f"验收证据权限应为 0600，实际 {oct(mode)}"
    _validate_evidence_invariants(ev)
    view = _fixture_view(ev)
    assert view == FINAL_REVERIFY_FIXTURE, "0.88 真机证据与内嵌 T-1296 fixture 不一致"
    # T-1271 的原始证据保持原样、未被本次复验覆盖（只读核对，若不存在则 skip）。
    if T1271_EVIDENCE_FILE.is_file():
        try:
            old = json.loads(T1271_EVIDENCE_FILE.read_text(encoding="utf-8"))
        except PermissionError:
            pytest.skip("无权读取 T-1271 历史证据")
        assert old["task"] == "T-1271" and old["go_no_go"] == "NO-GO"
        assert old["strict_zero_5xx_observed"] is False
        assert old["run_tag"] == "bga-20261224184447-098f66"
        old_traffic = old.get("traffic") or old.get("traffic_main") or {}
        if old_traffic:
            assert old_traffic["raw_status_counts"].get("503") == 46
            assert old_traffic["raw_5xx_total"] == 46
