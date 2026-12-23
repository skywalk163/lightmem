#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""T-1241 lightmem P4 条件试点：异步提炼 / 混合检索的离线只读探针。

定位（严格按 T-1241 卡面）：
  * 这是**评估/探索**探针，不是异步插件、不是外部索引服务的实现；
  * 只读现有生产默认（kernel/、profiles/、go.mod 均不修改），实验产物只落在 --out
    指定的隔离临时目录；
  * 用确定性 stub 替代在线 LLM 与外部向量服务；所有标量与判决来自实测/可复算数据，
    禁止为了拿 continue 而伪造「已实现异步插件」或未测收益；
  * 准入证据未满足（T-1240 未观测到真实召回延迟分位超标或人工标注的召回缺口）时，
    判决为 defer 是合格结论。

用法：
  python3 scripts/probe_lightmem_plugins.py --out <临时目录>
  python3 scripts/probe_lightmem_plugins.py            # 自动建临时目录并打印路径

依赖：Python 标准库（零第三方依赖）。
"""

from __future__ import annotations

import argparse
import hashlib
import json
import math
import statistics
import sys
import tempfile
import time
from pathlib import Path

PROBE_VERSION = "1.0.0"
K1 = 1.2
B = 0.75
RRF_K = 60

# 与 kernel/rank_fusion.go defaultWeightSpecs 逐项对齐（占位默认权重，非调优结论）。
DEFAULT_SIGNAL_WEIGHTS = {
    "semantic": 1.0,
    "keyword": 0.8,
    "entity": 0.7,
    "value": 0.6,
    "freshness": 0.5,
    "source_trust": 0.4,
    "reference_frame": 0.6,
    "feedback": 0.5,
}

# 声明式准入阈值（事前固定，不随结果调整）：
#   - 线上召回 p95 延迟 > 100 ms 才认为存在规模/延迟瓶颈；
#   - 人工标注的召回缺口 >= 0.10（recall@3 绝对差）才认为单靠现有融合无法解决；
#   - 语料规模 >= 1000 条记忆才进入「规模压力」讨论。
GATE_ONLINE_RECALL_P95_EXCEED_MS = 100.0
GATE_LABELED_RECALL_GAP = 0.10
GATE_SCALE_MEMORY_COUNT = 1000
# 混合候选要被认为「可信收益」所需的固定小样本 recall@3 提升。
HYBRID_MIN_DELTA_RECALL_AT_3 = 0.10


# --------------------------------------------------------------------------- #
# 通用工具
# --------------------------------------------------------------------------- #
def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha256_text(text: str) -> str:
    return sha256_bytes(text.encode("utf-8"))


def percentile(values: list[float], p: float) -> float:
    if not values:
        return 0.0
    ordered = sorted(values)
    k = (len(ordered) - 1) * p / 100.0
    lo = int(math.floor(k))
    hi = min(lo + 1, len(ordered) - 1)
    return round(ordered[lo] + (ordered[hi] - ordered[lo]) * (k - lo), 3)


def idempotency_key(op_id: str, input_digest: str) -> str:
    """确定性输入幂等键：同一 (op_id, input_sha256) 必得同一键。"""
    return sha256_text(f"{op_id}|{input_digest}")[:16]


def write_json(path: Path, payload: object) -> int:
    text = json.dumps(payload, ensure_ascii=False, indent=2, sort_keys=True) + "\n"
    path.write_text(text, encoding="utf-8")
    return len(text.encode("utf-8"))


# --------------------------------------------------------------------------- #
# 1) 准入证据核对：只读 T-1240 的真实实测结果
# --------------------------------------------------------------------------- #
def evaluate_admission_gate(repo_root: Path, out_dir: Path) -> dict:
    results_path = repo_root / "eval" / "context_assets" / "results" / "raw_results.json"
    traces_path = repo_root / "eval" / "context_assets" / "results" / "request_traces.json"
    if not results_path.is_file() or not traces_path.is_file():
        raise FileNotFoundError(
            "缺少 T-1240 实测证据文件（需 eval/context_assets/results/ 下的 raw_results.json "
            "与 request_traces.json）；没有证据不得写通过"
        )

    raw = json.loads(results_path.read_text(encoding="utf-8"))
    traces = json.loads(traces_path.read_text(encoding="utf-8"))
    gov = raw["go_no_go"]
    benefit = gov["benefit"]

    all_latencies = [float(t["elapsed_ms"]) for t in traces if isinstance(t.get("elapsed_ms"), (int, float))]
    # 严格只看 200 的召回端点，排除画布节点更新路径中的 "recall" 字样与 404/422。
    recall_200_latencies = [
        float(t["elapsed_ms"])
        for t in traces
        if t.get("status") == 200
        and (
            str(t.get("path", "")).startswith("/tools/memory/recall/budget")
            or str(t.get("path", "")).startswith("/assets/recall")
        )
    ]

    # T-1240 的证据里没有人工标注的召回缺口字段；显式以 None 记录，不猜数字。
    labeled_recall_gap = raw.get("labeled_recall_gap")
    scale_memory_count = raw.get("runtime_audit", {}).get("memory_count")
    # 语料规模用画布节点 + ref + skill 的可核对下界代替（T-1240 实测值）。
    corpus_lower_bound = (
        raw.get("arm_details", {}).get("key_details_total", 0)
        + len(raw.get("restart_recovery", {}).get("ref_details", []))
        + len(raw.get("invariants_raw", {}).get("budget_response", {}).get("items", []))
    )

    measured = {
        "t1240_verdict": gov.get("verdict"),
        "t1240_hard_invariants_pass": bool(gov.get("hard_invariants_pass")),
        "B_vs_A_bytes_reduction": benefit.get("B_vs_A_bytes_reduction"),
        "C_vs_A_bytes_reduction": benefit.get("C_vs_A_bytes_reduction"),
        "exact_tokens": benefit.get("exact_tokens"),
        "exact_token_target_verified": benefit.get("exact_token_target_verified"),
        "http_requests_count": len(all_latencies),
        "http_p50_ms": percentile(all_latencies, 50),
        "http_p95_ms": percentile(all_latencies, 95),
        "http_p99_ms": percentile(all_latencies, 99),
        "http_max_ms": max(all_latencies) if all_latencies else 0.0,
        "recall_200_count": len(recall_200_latencies),
        "recall_200_p50_ms": percentile(recall_200_latencies, 50),
        "recall_200_p95_ms": percentile(recall_200_latencies, 95),
        "recall_200_max_ms": max(recall_200_latencies) if recall_200_latencies else 0.0,
        "labeled_recall_gap": labeled_recall_gap,
        "corpus_lower_bound_items": corpus_lower_bound,
        "scale_memory_count": scale_memory_count,
        "key_details_total": raw.get("arm_details", {}).get("key_details_total"),
        "key_details_recoverable_C": raw.get("arm_details", {}).get("key_details_recoverable_C"),
        "governed_recall_entries": raw.get("arm_details", {}).get("governed_recall_entries"),
        "runtime_audit": raw.get("runtime_audit", {}),
        "t1240_untested": gov.get("untested", []),
    }
    measured_copy = dict(measured)
    measured_copy["runtime_audit"] = dict(measured["runtime_audit"])
    write_json(out_dir / "t1240_evidence_snapshot.json", measured_copy)

    p95 = measured["recall_200_p95_ms"]
    latency_met = bool(recall_200_latencies) and p95 > GATE_ONLINE_RECALL_P95_EXCEED_MS
    gap_met = isinstance(labeled_recall_gap, (int, float)) and labeled_recall_gap >= GATE_LABELED_RECALL_GAP
    scale_met = isinstance(scale_memory_count, (int, float)) and scale_memory_count >= GATE_SCALE_MEMORY_COUNT

    checks = {
        "online_recall_latency_bottleneck": {
            "measured_ms": p95,
            "threshold": f"> {GATE_ONLINE_RECALL_P95_EXCEED_MS} ms (recall 200 p95)",
            "met": latency_met,
            "basis": "T-1240 request_traces.json 中 200 召回端点实测分位；小样本回环，非生产负载",
        },
        "labeled_recall_gap": {
            "measured": labeled_recall_gap,
            "threshold": f">= {GATE_LABELED_RECALL_GAP}",
            "met": gap_met,
            "basis": "T-1240 无人工标注召回缺口；C 组 16/16 关键细节可恢复、预算召回命中 active Skill",
        },
        "production_scale_corpus": {
            "measured": scale_memory_count if scale_memory_count is not None else corpus_lower_bound,
            "measured_kind": "reported_memory_count" if scale_memory_count is not None else "canvas_lower_bound_only",
            "threshold": f">= {GATE_SCALE_MEMORY_COUNT} memories",
            "met": scale_met,
            "basis": "T-1240 为 4 节点 / 4 ref / 1 Skill 的小规模夹具，无生产规模统计",
        },
    }
    return {
        "source": "eval/context_assets/results/{raw_results.json,request_traces.json} (T-1240, read-only)",
        "thresholds": {
            "online_recall_p95_exceed_ms": GATE_ONLINE_RECALL_P95_EXCEED_MS,
            "labeled_recall_gap": GATE_LABELED_RECALL_GAP,
            "scale_memory_count": GATE_SCALE_MEMORY_COUNT,
        },
        "measured": measured,
        "checks": checks,
        "admission_met": all(c["met"] for c in checks.values()),
    }


# --------------------------------------------------------------------------- #
# 2) 异步提炼候选：确定性故障注入 stub（NOT 生产内核）
# --------------------------------------------------------------------------- #
FAULT_SCENARIOS = [
    {"name": "process_restart", "description": "提交后进程重启，重放持久化日志"},
    {"name": "task_cancelled", "description": "写入/执行中途取消任务"},
    {"name": "retry", "description": "同一操作带同一幂等键重试"},
    {"name": "duplicate_delivery", "description": "同一输入重复投递两次"},
    {"name": "concurrent_update", "description": "同一证据项并发更新两次"},
]

# 各故障下确定性、可核对的模拟步骤耗时（ms）；用于说明尾延迟结构，非生产性能数据。
SYNC_STEP_MS = {"journal_fsync": 1.2, "lock_wait": 0.8, "cancel_retry": 0.6}
ASYNC_STEP_MS = {"enqueue": 0.4, "worker_poll": 5.0, "apply": 1.2, "lease_recover": 20.0, "lock_wait": 0.8}


def run_async_consolidation_probe(out_dir: Path) -> dict:
    """比较「现有同步写 + 已有 consolidate」基线与「假设的异步 worker」候选。"""
    stub_dir = out_dir / "async_stub"
    evidence_dir = stub_dir / "evidence"
    evidence_dir.mkdir(parents=True, exist_ok=True)
    baseline_journal = stub_dir / "baseline_journal.jsonl"
    candidate_queue = stub_dir / "candidate_queue.jsonl"
    candidate_done = stub_dir / "candidate_done.jsonl"

    for p in (baseline_journal, candidate_queue, candidate_done):
        p.write_text("", encoding="utf-8")

    results = []
    input_text = "原始证据：lightmem T-1236 ref 下钻逐字节原文，禁止提炼时丢弃。"
    input_sha = sha256_text(input_text)
    output_text = "确定性 stub 输出：保留原文 sha256 与幂等键，不自动激活 Skill。"
    output_sha = sha256_text(output_text)

    for idx, scenario in enumerate(FAULT_SCENARIOS, start=1):
        name = scenario["name"]
        op_id = f"op-{idx:02d}-{name}"
        key = idempotency_key(op_id, input_sha)
        (evidence_dir / f"{op_id}.txt").write_text(input_text, encoding="utf-8")
        saved_sha = sha256_bytes((evidence_dir / f"{op_id}.txt").read_bytes())

        # --- 基线：同步写先落 journal 再 ack；重启重放、重复键去重 ---
        record = {
            "op_id": op_id,
            "input_sha256": input_sha,
            "output_sha256": output_sha,
            "idempotency_key": key,
            "evidence_sha256": saved_sha,
            "skill_lifecycle": "draft",  # 不允许 confidence 自动越过审核状态机
            "fault": name,
        }
        with baseline_journal.open("a", encoding="utf-8") as fh:
            fh.write(json.dumps(record, ensure_ascii=False, sort_keys=True) + "\n")
        # 模拟故障后的重放/去重/串行化
        committed = {}
        for line in baseline_journal.read_text(encoding="utf-8").splitlines():
            rec = json.loads(line)
            committed.setdefault(rec["idempotency_key"], rec)
        baseline_state_correct = committed.get(key, {}).get("evidence_sha256") == input_sha
        baseline_recovery = 1.0 if baseline_state_correct else 0.0
        baseline_backlog = 0  # 同步写无后台待处理队列
        baseline_tail_ms = SYNC_STEP_MS["journal_fsync"]
        if name in ("process_restart", "retry", "duplicate_delivery"):
            baseline_tail_ms += SYNC_STEP_MS["journal_fsync"]  # 重放/去重成本
        if name == "task_cancelled":
            baseline_tail_ms += SYNC_STEP_MS["cancel_retry"]
        if name == "concurrent_update":
            baseline_tail_ms += SYNC_STEP_MS["lock_wait"]

        # --- 候选（假设存在、本卡未实现）：持久化任务表 + 独立异步 worker ---
        with candidate_queue.open("a", encoding="utf-8") as fh:
            fh.write(json.dumps({"op_id": op_id, "key": key, "input_sha256": input_sha,
                                 "attempt": 1}, ensure_ascii=False, sort_keys=True) + "\n")
        candidate_tail_ms = (
            ASYNC_STEP_MS["enqueue"] + ASYNC_STEP_MS["worker_poll"] + ASYNC_STEP_MS["apply"]
        )
        candidate_backlog = 0
        if name == "process_restart":
            # 重启时未 ack 的任务需等待租约恢复；队列出现可观测积压
            candidate_backlog = 1
            candidate_tail_ms += ASYNC_STEP_MS["lease_recover"]
        elif name == "task_cancelled":
            candidate_backlog = 1
            candidate_tail_ms += ASYNC_STEP_MS["worker_poll"] + ASYNC_STEP_MS["apply"]
        elif name == "concurrent_update":
            candidate_tail_ms += ASYNC_STEP_MS["lock_wait"]
        # worker 按幂等键落盘（仅实验文件，不写生产状态）
        done = {
            "op_id": op_id,
            "input_sha256": input_sha,
            "output_sha256": output_sha,
            "idempotency_key": key,
            "evidence_sha256": saved_sha,
            "skill_lifecycle": "draft",
            "fault": name,
            "queue_backlog": candidate_backlog,
        }
        with candidate_done.open("a", encoding="utf-8") as fh:
            fh.write(json.dumps(done, ensure_ascii=False, sort_keys=True) + "\n")
        candidate_state_correct = done["evidence_sha256"] == input_sha and saved_sha == input_sha
        candidate_recovery = 1.0 if candidate_state_correct else 0.0

        results.append({
            "fault": name,
            "description": scenario["description"],
            "idempotency_key": key,
            "input_sha256": input_sha,
            "output_sha256": output_sha,
            "original_evidence_sha256": saved_sha,
            "original_evidence_preserved": saved_sha == input_sha,
            "skill_auto_activated": False,
            "baseline": {
                "state_correct": baseline_state_correct,
                "recovery_rate": baseline_recovery,
                "queue_backlog": baseline_backlog,
                "simulated_tail_ms": round(baseline_tail_ms, 3),
                "extra_processes": 0,
            },
            "async_candidate_not_implemented": {
                "state_correct": candidate_state_correct,
                "recovery_rate": candidate_recovery,
                "queue_backlog": candidate_backlog,
                "simulated_tail_ms": round(candidate_tail_ms, 3),
                "extra_processes": 1,
                "durable_task_table_required": True,
            },
        })

    base_tail = max(r["baseline"]["simulated_tail_ms"] for r in results)
    cand_tail = max(r["async_candidate_not_implemented"]["simulated_tail_ms"] for r in results)
    cand_backlog = max(r["async_candidate_not_implemented"]["queue_backlog"] for r in results)
    base_processes = 0
    cand_processes = 1
    summary = {
        "scenarios": len(results),
        "stub_only_not_production_kernel": True,
        "original_evidence_preserved_all": all(r["original_evidence_preserved"] for r in results),
        "input_output_idempotency_keys_recorded": all(
            r["idempotency_key"] and r["input_sha256"] and r["output_sha256"] for r in results
        ),
        "skill_auto_activated": any(r["skill_auto_activated"] for r in results),
        "baseline_state_correct": sum(1 for r in results if r["baseline"]["state_correct"]),
        "baseline_recovery_rate": round(statistics.mean(r["baseline"]["recovery_rate"] for r in results), 3),
        "baseline_queue_backlog_max": 0,
        "baseline_tail_ms_worst": base_tail,
        "baseline_extra_processes": 0,
        "candidate_state_correct": sum(
            1 for r in results if r["async_candidate_not_implemented"]["state_correct"]
        ),
        "candidate_recovery_rate": round(
            statistics.mean(r["async_candidate_not_implemented"]["recovery_rate"] for r in results), 3
        ),
        "candidate_queue_backlog_max": cand_backlog,
        "candidate_tail_ms_worst": cand_tail,
        "candidate_extra_processes": 1,
        # 收益定义（事前固定）：尾延迟下降 AND 无新增积压 AND 不增运维进程。
        "benefit_over_baseline_demonstrated": bool(
            cand_tail < base_tail
            and cand_backlog == 0
            and cand_processes <= base_processes
        ),
        "artifacts": {
            "baseline_journal": baseline_journal.relative_to(out_dir).as_posix(),
            "candidate_queue": candidate_queue.relative_to(out_dir).as_posix(),
            "candidate_done": candidate_done.relative_to(out_dir).as_posix(),
            "evidence_dir": evidence_dir.relative_to(out_dir).as_posix(),
        },
    }
    return {
        "kind": "deterministic-offline-stub-simulation (NOT production kernel)",
        "baseline": "sync write + existing in-process consolidate/scheduler",
        "candidate": "hypothetical durable task table + async worker (NOT implemented by T-1241)",
        "simulated_step_costs_ms": {"sync": SYNC_STEP_MS, "async": ASYNC_STEP_MS},
        "scenarios": results,
        "summary": summary,
    }


# --------------------------------------------------------------------------- #
# 3) 混合检索候选：固定多语言小样本 + 探针专用标注
# --------------------------------------------------------------------------- #
CORPUS = [
    ("m01", "zh", "SQLite 重启恢复：单进程 lightmem-kernel 重启后画布状态与 4 条 ref 逐字节 sha256 校验一致"),
    ("m02", "zh", "Solo 档零外部服务：一个 Go 内核进程加 SQLite 文件与本地归档目录即可运行"),
    ("m03", "zh", "task canvas DAG 支持节点展开与按需下钻，ref 权限跨租户返回 403 或 404"),
    ("m04", "en", "recall budget max_chars=48 max_bytes=144 max_items=2 hard cap enforced, negative budget rejected"),
    ("m05", "zh", "Loadout 角色装配按 active 状态与证据链过滤，draft 到 active 被 409 拒绝"),
    ("m06", "zh", "Skill 资产不可变版本与治理审计：reviewed 到 active 需 reviewer 与真实 memory 证据"),
    ("m07", "en", "Eight-signal RRF rank fusion: semantic keyword BM25 entity value freshness source_trust reference_frame feedback"),
    ("m08", "en", "SQLite vector BLOB plus Go brute-force cosine for personal scale up to 100000 memories, no sqlite-vec"),
    ("m09", "en", "Char n-gram TF-IDF embedder produces deterministic trigram vectors without online LLM"),
    ("m10", "zh", "后台整合器默认 5 分钟间隔，维护调度器默认关，窗口预算单飞退避已就位"),
    ("m11", "en", "BM25 keyword signal ranks exact terms over candidates with k1=1.2 and b=0.75"),
    ("m12", "en", "PostgreSQL and Qdrant cross-backend real instances are untested in T-1240"),
]

# 探针专用固定标注（非生产人工标注的召回缺口；仅用于检验现有信号是否已覆盖简单词/语义需求）。
QUERIES = [
    ("q01", "zh", "SQLite 重启恢复", {"m01"}),
    ("q02", "mix", "max_chars 预算 硬上限", {"m04"}),
    ("q03", "en", "governance evidence reviewer", {"m06", "m05"}),
    ("q04", "zh", "进程重启后还能续上任务吗", {"m01"}),
    ("q05", "en", "BM25 keyword exact terms", {"m11", "m07"}),
    ("q06", "en", "vector cosine SQLite", {"m08", "m09"}),
    ("q07", "zh", "后台整合 调度器 单飞", {"m10"}),
    ("q08", "en", "Qdrant cross-backend real", {"m12"}),
]


def tokenize(text: str) -> list[str]:
    """与 kernel/rank_fusion.go:tokenize 对齐：ASCII 词 + 汉字单字/二元组。"""
    s = " ".join(text.lower().split())
    toks: list[str] = []
    ascii_buf: list[str] = []
    cjk_buf: list[str] = []

    def flush_ascii() -> None:
        if ascii_buf:
            toks.append("".join(ascii_buf))
            ascii_buf.clear()

    def flush_cjk() -> None:
        for i, ch in enumerate(cjk_buf):
            toks.append(ch)
            if i + 1 < len(cjk_buf):
                toks.append("".join(cjk_buf[i:i + 2]))
        cjk_buf.clear()

    for ch in s:
        if ord(ch) < 128 and (ch.isalpha() or ch.isdigit()):
            if cjk_buf:
                flush_cjk()
            ascii_buf.append(ch)
        elif "\u4e00" <= ch <= "\u9fff":
            if ascii_buf:
                flush_ascii()
            cjk_buf.append(ch)
        else:
            flush_ascii()
            flush_cjk()
    flush_ascii()
    flush_cjk()
    return toks


def trigrams(text: str) -> list[str]:
    s = " ".join(text.lower().split())
    return ([s[i:i + 3] for i in range(max(0, len(s) - 2))] or [s]) if s else []


def bm25_scores(query: str, docs: dict[str, str]) -> dict[str, float]:
    """可核验的 BM25 公式（k1=1.2, b=0.75），对全语料独立打分。"""
    q_terms = tokenize(query)
    ids = sorted(docs)
    doc_terms = {doc_id: tokenize(docs[doc_id]) for doc_id in ids}
    n = float(len(ids))
    if not q_terms or n == 0:
        return {doc_id: 0.0 for doc_id in ids}
    avgdl = sum(len(t) for t in doc_terms.values()) / n
    df: dict[str, float] = {}
    for terms in doc_terms.values():
        for w in set(terms):
            df[w] = df.get(w, 0.0) + 1.0
    out = {}
    for doc_id in ids:
        terms = doc_terms[doc_id]
        tf: dict[str, float] = {}
        for w in terms:
            tf[w] = tf.get(w, 0.0) + 1.0
        dl = float(len(terms))
        score = 0.0
        for q in set(q_terms):
            f = tf.get(q, 0.0)
            if f == 0:
                continue
            idf = math.log(1.0 + (n - df.get(q, 0.0) + 0.5) / (df.get(q, 0.0) + 0.5))
            score += idf * (f * (K1 + 1.0)) / (f + K1 * (1.0 - B + B * dl / avgdl))
        out[doc_id] = score
    return out


def trigram_tfidf_vectors(docs: dict[str, str]) -> dict[str, dict[str, float]]:
    """确定性字符 trigram TF-IDF 向量（对齐 kernel/embedder_tfidf.go 思路，非在线 embedding）。"""
    ids = sorted(docs)
    doc_tf = {doc_id: trigrams(docs[doc_id]) for doc_id in ids}
    vocab = sorted({g for terms in doc_tf.values() for g in terms})
    n = float(len(ids))
    df: dict[str, float] = {g: 0.0 for g in vocab}
    for terms in doc_tf.values():
        for g in set(terms):
            df[g] += 1.0
    vectors = {}
    for doc_id in ids:
        tf: dict[str, float] = {}
        for g in doc_tf[doc_id]:
            tf[g] = tf.get(g, 0.0) + 1.0
        vec = {g: tf[g] * math.log(1.0 + n / (df[g] + 1e-9)) for g in vocab if g in tf}
        norm = math.sqrt(sum(v * v for v in vec.values())) or 1.0
        vectors[doc_id] = {g: v / norm for g, v in vec.items()}
    return vectors


def cosine(vec_a: dict[str, float], vec_b: dict[str, float]) -> float:
    if not vec_a or not vec_b:
        return 0.0
    small, large = (vec_a, vec_b) if len(vec_a) <= len(vec_b) else (vec_b, vec_a)
    return sum(v * large.get(k, 0.0) for k, v in small.items())


def dense_scores(query: str, vectors: dict[str, dict[str, float]]) -> dict[str, float]:
    q_vec_list = trigrams(query)
    tf: dict[str, float] = {}
    for g in q_vec_list:
        tf[g] = tf.get(g, 0.0) + 1.0
    n = float(len(vectors))
    # 用语料维度近似 IDF，保证与文档向量同一词表语义。
    doc_freq: dict[str, float] = {}
    for vec in vectors.values():
        for g in vec:
            doc_freq[g] = doc_freq.get(g, 0.0) + 1.0
    q_vec = {g: tf[g] * math.log(1.0 + n / (doc_freq.get(g, 0.0) + 1e-9)) for g in tf}
    norm = math.sqrt(sum(v * v for v in q_vec.values())) or 1.0
    q_vec = {g: v / norm for g, v in q_vec.items()}
    return {doc_id: cosine(q_vec, vec) for doc_id, vec in vectors.items()}


def rrf_fuse(signal_scores: dict[str, dict[str, float]], weights: dict[str, float]) -> list[str]:
    ids = sorted(next(iter(signal_scores.values())))
    fused = {doc_id: 0.0 for doc_id in ids}
    for name, scores in signal_scores.items():
        ranked = sorted(ids, key=lambda d: (-scores.get(d, 0.0), d))
        for rank, doc_id in enumerate(ranked, start=1):
            fused[doc_id] += weights.get(name, 0.0) / (RRF_K + rank)
    return sorted(ids, key=lambda d: (-fused[d], d))


def normalize_max(scores: dict[str, float]) -> dict[str, float]:
    hi = max(scores.values()) if scores else 0.0
    if hi <= 0.0:
        return {k: 0.0 for k in scores}
    return {k: v / hi for k, v in scores.items()}


def recall_at_k(ranking: list[str], gold: set[str], k: int) -> float:
    return len(set(ranking[:k]) & gold) / len(gold) if gold else 0.0


def mrr(ranking: list[str], gold: set[str]) -> float:
    for i, doc_id in enumerate(ranking, start=1):
        if doc_id in gold:
            return 1.0 / i
    return 0.0


def run_hybrid_retrieval_probe(out_dir: Path) -> dict:
    docs = {doc_id: text for doc_id, _lang, text in CORPUS}
    langs = {doc_id: lang for doc_id, lang, _text in CORPUS}
    vectors = trigram_tfidf_vectors(docs)
    index_dir = out_dir / "hybrid_index"
    index_dir.mkdir(parents=True, exist_ok=True)
    # 独立候选的两个可插拔索引文件（ lexical + dense ），量化额外索引磁盘成本。
    lexical_bytes = write_json(
        index_dir / "lexical_bm25_index.json",
        {doc_id: tokenize(text) for doc_id, text in docs.items()},
    )
    dense_bytes = write_json(
        index_dir / "dense_trigram_index.json",
        {doc_id: vec for doc_id, vec in vectors.items()},
    )
    hybrid_index_bytes = lexical_bytes + dense_bytes

    # 基线：8 路信号 RRF 代理（keyword=BM25, semantic=char trigram cosine, 其余 6 路为
    # 确定性静态元数据信号，不含标注信息），对应 kernel/rank_fusion.go 的既有信号结构。
    weights = DEFAULT_SIGNAL_WEIGHTS
    query_results = []
    t0 = time.perf_counter()
    for qid, qlang, query, gold in QUERIES:
        bm25 = bm25_scores(query, docs)
        dense = dense_scores(query, vectors)
        q_toks = set(tokenize(query))
        # 6 路非文本信号：确定性静态值，避免用标注作弊。
        entity = {doc_id: len(q_toks & set(tokenize(text))) for doc_id, text in docs.items()}
        value = {doc_id: (int(sha256_text(doc_id)[:2], 16) % 100) / 100.0 for doc_id in docs}
        freshness = {doc_id: 1.0 / (1.0 + int(sha256_text(doc_id)[2:4], 16) % 30) for doc_id in docs}
        source_trust = {doc_id: 0.5 + (int(sha256_text(doc_id)[4:6], 16) % 50) / 100.0 for doc_id in docs}
        reference_frame = {doc_id: 1.0 if langs[doc_id] == qlang or qlang == "mix" else 0.0 for doc_id in docs}
        feedback = {doc_id: (int(sha256_text(doc_id)[6:8], 16) % 100) / 100.0 for doc_id in docs}

        baseline_ranking = rrf_fuse(
            {
                "semantic": dense,
                "keyword": bm25,
                "entity": entity,
                "value": value,
                "freshness": freshness,
                "source_trust": source_trust,
                "reference_frame": reference_frame,
                "feedback": feedback,
            },
            weights,
        )
        # 独立候选：可插拔 lexical BM25 + dense trigram 余弦混合（独立索引，非外部服务）。
        lex_n = normalize_max(bm25)
        den_n = normalize_max(dense)
        hybrid_scores = {
            doc_id: 0.5 * lex_n[doc_id] + 0.5 * den_n[doc_id]
            for doc_id in docs
        }
        hybrid_ranking = sorted(docs, key=lambda d: (-hybrid_scores[d], d))
        query_results.append({
            "query_id": qid,
            "language": qlang,
            "query": query,
            "gold_probe_labels": sorted(gold),
            "baseline_top3": baseline_ranking[:3],
            "hybrid_top3": hybrid_ranking[:3],
            "baseline_recall_at_3": round(recall_at_k(baseline_ranking, gold, 3), 3),
            "hybrid_recall_at_3": round(recall_at_k(hybrid_ranking, gold, 3), 3),
            "baseline_recall_at_5": round(recall_at_k(baseline_ranking, gold, 5), 3),
            "hybrid_recall_at_5": round(recall_at_k(hybrid_ranking, gold, 5), 3),
            "baseline_mrr": round(mrr(baseline_ranking, gold), 3),
            "hybrid_mrr": round(mrr(hybrid_ranking, gold), 3),
        })
    elapsed_ms = round((time.perf_counter() - t0) * 1000.0, 3)

    def mean(field: str, key: str) -> float:
        return round(statistics.mean(r[f"{key}_{field}"] for r in query_results), 4)

    base_r3 = mean("recall_at_3", "baseline")
    hyb_r3 = mean("recall_at_3", "hybrid")
    delta_r3 = round(hyb_r3 - base_r3, 4)
    summary = {
        "corpus_size": len(docs),
        "query_count": len(query_results),
        "labels_are_probe_only_synthetic": True,
        "labels_are_production_human_recall_gaps": False,
        "baseline_recall_at_3": base_r3,
        "hybrid_recall_at_3": hyb_r3,
        "delta_recall_at_3": delta_r3,
        "baseline_recall_at_5": mean("recall_at_5", "baseline"),
        "hybrid_recall_at_5": mean("recall_at_5", "hybrid"),
        "baseline_mrr": mean("mrr", "baseline"),
        "hybrid_mrr": mean("mrr", "hybrid"),
        "baseline_persistent_index_bytes": 0,
        "hybrid_persistent_index_bytes": hybrid_index_bytes,
        "measured_local_ms_informational": elapsed_ms,
        "third_party_dependencies": 0,
        "external_index_services": 0,
        "benefit_threshold_delta_recall_at_3": HYBRID_MIN_DELTA_RECALL_AT_3,
        "benefit_over_baseline_demonstrated": bool(delta_r3 >= HYBRID_MIN_DELTA_RECALL_AT_3),
        "index_artifacts": {
            "lexical": (index_dir / "lexical_bm25_index.json").relative_to(out_dir).as_posix(),
            "dense": (index_dir / "dense_trigram_index.json").relative_to(out_dir).as_posix(),
        },
    }
    return {
        "kind": "fixed-small-multilingual-labeled-offline-probe (probe-only labels, NOT production recall gaps)",
        "baseline": "8-signal RRF proxy (kernel/rank_fusion.go: BM25-formula keyword + char trigram semantic + 6 static signals)",
        "candidate": "pluggable independent lexical BM25 + dense trigram cosine hybrid (stdlib only, NOT external vector service)",
        "pluggable_config": {"lexical_weight": 0.5, "dense_weight": 0.5, "rrf_k": RRF_K,
                             "bm25_k1": K1, "bm25_b": B, "signal_weights": weights},
        "queries": query_results,
        "summary": summary,
    }


# --------------------------------------------------------------------------- #
# 4) 源码既有能力静态核对（只读，不修改）
# --------------------------------------------------------------------------- #
SOURCE_CHECKS = [
    ("kernel/consolidate.go", "DefaultConsolidateInterval = 5 * time.Minute",
     "已有进程内后台整合 worker（默认 5 分钟间隔）"),
    ("kernel/scheduler.go", "single-flight",
     "已有维护调度器：窗口 / 预算 / 单飞 / 退避，默认关"),
    ("kernel/rank_fusion.go", "signalKeywordBM25",
     "已有八路信号 RRF，keyword 采用 BM25 公式对候选打分（非全库独立索引）"),
    ("kernel/sqlite_vector.go", "Go 侧暴力余弦",
     "已有 SQLite BLOB + Go 余弦，个人档 <=10 万条，拒绝 C 扩展 sqlite-vec"),
    ("kernel/embedder_tfidf.go", "char n-gram TF-IDF",
     "已有确定性字符 n-gram TF-IDF embedder，不调在线 LLM"),
]


def verify_source_capabilities(repo_root: Path) -> list[dict]:
    out = []
    for rel, needle, claim in SOURCE_CHECKS:
        path = repo_root / rel
        found = path.is_file() and needle in path.read_text(encoding="utf-8", errors="replace")
        out.append({"file": rel, "needle": needle, "capability": claim, "verified": found})
    return out


# --------------------------------------------------------------------------- #
# 主流程
# --------------------------------------------------------------------------- #
def run_probe(out_dir: Path, evidence_root: Path) -> dict:
    out_dir.mkdir(parents=True, exist_ok=True)
    gate = evaluate_admission_gate(evidence_root, out_dir)
    async_probe = run_async_consolidation_probe(out_dir)
    hybrid_probe = run_hybrid_retrieval_probe(out_dir)
    source_caps = verify_source_capabilities(evidence_root)

    reasons = []
    if not gate["admission_met"]:
        unmet = [name for name, chk in gate["checks"].items() if not chk["met"]]
        reasons.append(
            "T-1240 准入条件未满足：" + ", ".join(unmet)
            + f"（200 召回 p95={gate['measured']['recall_200_p95_ms']} ms，"
            "无人工标注召回缺口，无生产规模数据）"
        )
    if not async_probe["summary"]["benefit_over_baseline_demonstrated"]:
        reasons.append("异步候选在确定性故障注入下未降低尾延迟，反而增加 1 个 worker 进程与队列积压")
    if not hybrid_probe["summary"]["benefit_over_baseline_demonstrated"]:
        reasons.append(
            "混合候选在固定小样本上 recall@3 提升 "
            f"{hybrid_probe['summary']['delta_recall_at_3']:+.4f} < "
            f"{HYBRID_MIN_DELTA_RECALL_AT_3}，且需额外持久化索引 "
            f"{hybrid_probe['summary']['hybrid_persistent_index_bytes']} B"
        )

    verdict = "continue" if (
        gate["admission_met"]
        and (
            async_probe["summary"]["benefit_over_baseline_demonstrated"]
            or hybrid_probe["summary"]["benefit_over_baseline_demonstrated"]
        )
    ) else "defer"

    result = {
        "probe_version": PROBE_VERSION,
        "mode": "offline-readonly-exploration",
        "deterministic": True,
        "implemented_plugins": [],
        "production_default_changed": False,
        "external_services_added": [],
        "third_party_dependencies_added": [],
        "skill_auto_activation_allowed": False,
        "verdict": verdict,
        "verdict_reasons": reasons,
        "admission_gate": gate,
        "async_consolidation_probe": async_probe,
        "hybrid_retrieval_probe": hybrid_probe,
        "source_existing_capabilities": source_caps,
        "claim_classification": {
            "measured_numbers": [
                "T-1240 raw_results.json / request_traces.json 中的实测数字（45 请求、召回 200 分位、压缩比例、磁盘与耗时）",
                "本探针故障注入的幂等键、证据 sha256、模拟步骤尾延迟与队列积压",
                "本探针固定多语言小样本的 recall@k、MRR、索引文件字节数与本地耗时",
            ],
            "source_existing_capabilities": [
                "kernel/consolidate.go、scheduler.go、rank_fusion.go、sqlite_vector.go、embedder_tfidf.go 的只读静态核对",
            ],
            "untested_hypotheses": [
                "真实生产规模（>=1000 记忆）与在线召回延迟分布",
                "人工标注的真实召回缺口与精确 token 降幅",
                "真实在线 LLM 端到端成功率与异步提炼的正确性/成本",
                "真实 dense embedding 模型质量与外部向量索引（PG/Qdrant）收益/运维成本",
                "真实并发写下的后台 worker 崩溃恢复与积压表现",
            ],
        },
    }
    write_json(out_dir / "probe_result.json", result)
    return result


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="T-1241 lightmem 异步/混合检索离线只读探针")
    parser.add_argument("--out", default="", help="隔离输出目录；为空时自动创建临时目录")
    parser.add_argument("--evidence-root", default="", help="lightmem 仓库根目录；默认由脚本位置推断")
    parser.add_argument("--quiet", action="store_true", help="只打印结果文件路径")
    args = parser.parse_args(argv)

    repo_root = Path(args.evidence_root).resolve() if args.evidence_root else Path(__file__).resolve().parent.parent
    if args.out:
        out_dir = Path(args.out).resolve()
    else:
        out_dir = Path(tempfile.mkdtemp(prefix="lightmem-plugin-probe-")).resolve()

    try:
        result = run_probe(out_dir, repo_root)
    except Exception as exc:  # noqa: BLE001
        print(f"[probe error] {type(exc).__name__}: {exc}", file=sys.stderr)
        return 2

    result_path = out_dir / "probe_result.json"
    if args.quiet:
        print(result_path)
    else:
        print(json.dumps({
            "verdict": result["verdict"],
            "admission_met": result["admission_gate"]["admission_met"],
            "recall_200_p95_ms": result["admission_gate"]["measured"]["recall_200_p95_ms"],
            "async_benefit": result["async_consolidation_probe"]["summary"]["benefit_over_baseline_demonstrated"],
            "hybrid_delta_recall_at_3": result["hybrid_retrieval_probe"]["summary"]["delta_recall_at_3"],
            "implemented_plugins": result["implemented_plugins"],
            "result_path": str(result_path),
        }, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
