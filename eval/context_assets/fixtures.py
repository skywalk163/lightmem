"""Fixed, auditable fixtures for the lightmem upgrade acceptance experiment.

No results are hardcoded here: this module only declares the *inputs* (multi-branch
long task, bilingual tool outputs, key details, task state transitions, and a
"remember the procedure" Skill task). Every measurement in the report comes from
real HTTP calls against a real lightmem-kernel process.
"""

from __future__ import annotations

import hashlib
import json
from pathlib import Path

# ---------------------------------------------------------------------------
# Tokenizer disclosure (honest metric policy)
# ---------------------------------------------------------------------------
# No fixed-version tokenizer is bundled with the product or with this harness.
# We therefore DO NOT claim exact tokens: the primary *measurable* metric is
# UTF-8 bytes / Unicode characters of the final injected visible payload, with
# an explicit deterministic "fixture-bpe@v1" *proxy* (whitespace/CJK bigram
# count) reported separately as a lower-bound proxy, never as an exact model
# tokenizer. See docs/plans/lightmem-upgrade-20261223-results.md.
TOKENIZER_NAME = "none (chars/bytes only; optional fixture-bpe@v1 proxy, not a real model tokenizer)"

# ---------------------------------------------------------------------------
# Fixture 1: multi-branch long task (English + Chinese tool outputs)
# ---------------------------------------------------------------------------
# Each tool output is a realistic long log/report containing several *key details*
# that must remain recoverable (via summary + on-demand drilldown) in B/C/D.
# The fillers are ordinary diagnostic noise, not deleted from any arm.

TASK_ID = "eval-upgrade-20261223-longtask"
OWNER = "eval-owner"
TENANT = "eval-tenant"
OTHER_TENANT = "eval-other-tenant"
REVIEWER = "eval-reviewer"
AUTHOR = "eval-author"

SKILL_ASSET_ID = "eval-skill-upgrade-procedure"
SKILL_VERSION = "1.1.0"


def _noise(code: str, count: int, zh: bool) -> str:
    if zh:
        unit = (
            "[{code}] 采样点 {i}：缓存命中率 0.9{hit}，队列深度 {depth}，"
            "检查点校验通过，无异常告警，后台任务保持空闲，磁盘水位在安全区间内，"
            "节点心跳正常，日志轮转按计划执行，网络往返延迟稳定。"
        )
    else:
        unit = (
            "[{code}] sample {i}: cache hit 0.9{hit}, queue depth {depth}, "
            "checksum ok, no alarms, background workers idle, disk watermark healthy, "
            "heartbeat nominal, log rotation on schedule, network RTT stable."
        )
    return "\n".join(unit.format(code=code, i=i, hit=i % 10, depth=i % 7) for i in range(count))


def build_tool_outputs() -> list[dict]:
    """Return the fixed tool outputs (never truncated per arm)."""
    specs = [
        {
            "node_id": "branch-a-build",
            "summary": "Branch A (EN): build log pinpoints commit 7f3a91c and timeout 180s in job build-core.",
            "status": "done",
            "depends_on": [],
            "key_details": [
                "ROOT_CAUSE=missing symbol lightmem_canvas_ref in libkernel.so",
                "FIX_COMMIT=7f3a91c",
                "TIMEOUT=180s",
                "ARTIFACT=build-core-7f3a91c.tar.zst",
            ],
            "code": "BUILD-A",
            "lines": 26,
            "zh": False,
        },
        {
            "node_id": "branch-b-migrate",
            "summary": "分支 B（中文）：SQLite 迁移日志指出 task_canvas_nodes 索引 idx_task_canvas_nodes_task 与旧事务冲突。",
            "status": "done",
            "depends_on": ["branch-a-build"],
            "key_details": [
                "关键结论=先在事务外执行 PRAGMA busy_timeout=5000",
                "冲突索引=idx_task_canvas_nodes_task",
                "回退点=snapshot-2026-12-23-0400",
                "复核人=eval-reviewer",
            ],
            "code": "MIGRATE-B",
            "lines": 28,
            "zh": True,
        },
        {
            "node_id": "branch-c-recall",
            "summary": "Branch C (EN): recall benchmark flags max_chars=48 budget and 3 dropped low-priority items.",
            "status": "done",
            "depends_on": ["branch-a-build", "branch-b-migrate"],
            "key_details": [
                "DROPPED=mem-1,mem-3,mem-4",
                "KEPT=skill-release@1.1.0,mem-2@2",
                "BUDGET=max_chars:48,max_bytes:144",
                "NEXT_ACTION=re-run with loadout coder-budget",
            ],
            "code": "RECALL-C",
            "lines": 30,
            "zh": False,
        },
        {
            "node_id": "branch-d-verify",
            "summary": "分支 D（中文）：端到端验收确认重启后 SQLite 原文 sha256 一致，跨租户访问被 403 拒绝。",
            "status": "done",
            "depends_on": ["branch-c-recall"],
            "key_details": [
                "关键结论=重启后摘要逐字节一致且 ref 原文 sha256 可核验",
                "隔离证据=跨租户读取返回 403",
                "峰值磁盘=<=2MiB",
                "签名=eval-upgrade-signoff-20261223",
            ],
            "code": "VERIFY-D",
            "lines": 24,
            "zh": True,
        },
    ]
    outputs = []
    for spec in specs:
        header = "KEY DETAILS (must survive offload):\n" + "\n".join(spec["key_details"])
        body = header + "\n" + _noise(spec["code"], spec["lines"], spec["zh"])
        outputs.append({**spec, "body": body})
    return outputs


def output_digest(body: str) -> str:
    return hashlib.sha256(body.encode("utf-8")).hexdigest()


# ---------------------------------------------------------------------------
# Fixture 2: "remember the procedure" Skill task
# ---------------------------------------------------------------------------
SKILL_SUMMARY_ZH = (
    "做法：升级 lightmem 时先在 Solo + SQLite 启停一次，核对画布摘要与 ref 原文 sha256，"
    "再以 reviewer 审核带真实 memory 证据的 Skill 版本。"
)
SKILL_STEPS = [
    {"order": 1, "title": "start Solo kernel", "instruction": "start solo kernel with -task-canvas -loadout-budget"},
    {"order": 2, "title": "offload tool body", "instruction": "write tool body to refstore and attach ref to canvas node"},
    {"order": 3, "title": "review governed procedure", "instruction": "review governed skill draft with valid memory evidence"},
]
SKILL_EVIDENCE_DOC = (
    "EVIDENCE-DOC: 做法留痕 evidence for eval-skill-upgrade-procedure v1.1.0; "
    "verified by restart recovery + reviewer transition."
)


def fixture_manifest() -> dict:
    outputs = build_tool_outputs()
    return {
        "fixture_version": "1.0.0",
        "task_id": TASK_ID,
        "tenant": TENANT,
        "owner": OWNER,
        "reviewer": REVIEWER,
        "other_tenant": OTHER_TENANT,
        "output_count": len(outputs),
        "outputs": [
            {
                "node_id": o["node_id"],
                "status": o["status"],
                "depends_on": o["depends_on"],
                "summary": o["summary"],
                "key_details": o["key_details"],
                "body_chars": len(o["body"]),
                "body_bytes": len(o["body"].encode("utf-8")),
                "body_sha256": output_digest(o["body"]),
                "language": "zh" if o["zh"] else "en",
            }
            for o in outputs
        ],
        "skill": {
            "asset_id": SKILL_ASSET_ID,
            "version": SKILL_VERSION,
            "summary": SKILL_SUMMARY_ZH,
            "steps": SKILL_STEPS,
            "evidence_doc": SKILL_EVIDENCE_DOC,
        },
    }


def write_manifest(path: Path) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(fixture_manifest(), ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
