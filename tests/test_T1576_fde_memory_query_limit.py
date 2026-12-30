# -*- coding: utf-8 -*-
"""T-1576 验收：`fde_memory query --min-score N --limit N`。

覆盖：
  * 结果按 score 降序后筛阈值（--min-score，缺省 1）并截断（--limit，缺省不限）；
  * JSON 增 `total`（筛阈值后、截断前总数）与 `limit`（未给为 null），仅在显式给边界参数时附带，
    默认调用保持 T-1517 既有 JSON 形状兼容（无 total/limit）；
  * 单关键词旧路径同样支持 --min-score/--limit，matches 仍为 {field,index,text}；
  * 负值/非法 --limit/--min-score → `拒绝：…` exit 2。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


def _snapshot() -> dict:
    data = fm.empty_snapshot("fde-v02", now="2026-12-30T09:00:00+08:00")
    data["glossary"] = [
        {"term": "对账日", "meaning": "每月最后一个工作日对账"},
        {"term": "对账口径", "meaning": "对账 对账 对账 以银行流水为准"},
    ]
    data["stakeholders"] = [{"name": "周明", "role": "对账负责人"}]
    data["compliance_redlines"] = ["对账差异必须留痕可回溯"]
    data["data_quirks"] = ["对账只提一次"]
    data["history"] = [{"date": "2026-12-29", "summary": "对账流程访谈完成"}]
    return data


def _write(tmp_path: Path) -> Path:
    p = tmp_path / "discovery" / "fde-v02.memory.json"
    fm.save_snapshot(p, _snapshot())
    return p


def _run(capsys, argv) -> tuple:
    capsys.readouterr()
    rc = fm.main(argv)
    out = capsys.readouterr()
    return rc, out


def test_query_min_score_and_limit_advanced(tmp_path, capsys):
    p = _write(tmp_path)
    # --any 让全部含「对账」的都命中；score 最高的是 glossary[1]（score=4）
    rc, captured = _run(capsys, ["query", "对账", "--any", "--file", str(p),
                                 "--min-score", "1", "--limit", "2", "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["schema"] == "fde.memory.query/v1"
    assert report["total"] == 6 and report["limit"] == 2
    assert len(report["hits"]) == 2
    assert report["hits"][0]["key"] == "对账口径" and report["hits"][0]["score"] == 4
    scores = [h["score"] for h in report["hits"]]
    assert scores == sorted(scores, reverse=True)

    # --min-score 2 只留下 score>=2 的条目
    rc, captured = _run(capsys, ["query", "对账", "--any", "--file", str(p),
                                 "--min-score", "2", "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["limit"] is None
    assert report["total"] == len(report["hits"])
    assert report["hits"] and all(h["score"] >= 2 for h in report["hits"])
    assert all(h["key"] != "对账只提一次" for h in report["hits"])

    # --limit 0 → 0 条但 total 保留
    rc, captured = _run(capsys, ["query", "对账", "--any", "--file", str(p),
                                 "--limit", "0", "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["hits"] == [] and report["total"] == 6 and report["limit"] == 0

    # 只给 --limit：min-score 默认 1
    rc, captured = _run(capsys, ["query", "对账", "--any", "--file", str(p),
                                 "--limit", "1", "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["total"] == 6 and len(report["hits"]) == 1
    assert report["hits"][0]["score"] == 4


def test_query_default_shape_unchanged(tmp_path, capsys):
    p = _write(tmp_path)
    rc, captured = _run(capsys, ["query", "对账", "工作日", "--file", str(p), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert set(report) == {"schema", "query", "hits"}
    rc, captured = _run(capsys, ["query", "对账", "--file", str(p), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert set(report) == {"schema", "query", "matches", "count"}


def test_query_legacy_single_keyword_with_bounds(tmp_path, capsys):
    p = _write(tmp_path)
    rc, captured = _run(capsys, ["query", "对账", "--file", str(p),
                                 "--min-score", "1", "--limit", "1", "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["total"] == 6 and report["limit"] == 1
    assert report["count"] == 1 and len(report["matches"]) == 1
    # score 降序：最高分条目（对账口径 meaning 含 4 次）排第一
    assert report["matches"][0]["field"] == "glossary"
    assert report["matches"][0]["text"].startswith("对账口径")
    assert set(report["matches"][0]) == {"field", "index", "text"}


def test_query_invalid_bounds_exit_2(tmp_path, capsys):
    p = _write(tmp_path)
    for argv in (
        ["query", "对账", "--file", str(p), "--limit", "-1"],
        ["query", "对账", "--file", str(p), "--min-score", "-2"],
        ["query", "对账", "--file", str(p), "--limit", "abc"],
        ["query", "对账", "口径", "--file", str(p), "--min-score", "x.y"],
    ):
        rc, captured = _run(capsys, argv)
        assert rc == 2, argv
        assert "拒绝" in captured.err, argv