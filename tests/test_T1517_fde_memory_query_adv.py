# -*- coding: utf-8 -*-
"""T-1517 验收：`fde_memory query` 检索增强（多关键词 / --field / --any / --json）。

覆盖：
  * 多关键词缺省 AND（全部命中）；--any 为 OR（任一命中）；
  * --field term|stakeholder|redline|quirk|history 限定字段；非法字段 exit 2；
  * --json 输出 {"schema":"fde.memory.query/v1","query":[...],"hits":[{"field","key","text","score"}]}，
    score=命中关键词出现次数之和，降序 + 稳定次序；空结果 exit 0；
  * 单关键词既有输出（文本与 --json 的 query/matches/count）保持兼容（T-1437 不断言被破坏）；
  * 空白关键词 / 非法字段报错非零。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


def _snapshot() -> dict:
    data = fm.empty_snapshot("fde-v02", now="2026-12-28T21:00:00+08:00")
    data["glossary"] = [
        {"term": "MOU", "meaning": "备忘录，客户内部立项依据"},
        {"term": "对账日", "meaning": "每月最后一个工作日"},
    ]
    data["stakeholders"] = [
        {"name": "周明", "role": "内部研发负责人"},
        {"name": "李静", "role": "财务负责人"},
    ]
    data["compliance_redlines"] = [
        "客户敏感信息不得进入演示环境",
        "对账差异必须留痕可回溯",
    ]
    data["data_quirks"] = [
        "金额按分存储，展示需除以 100",
        "账单按自然月切分",
    ]
    data["history"] = [
        {"date": "2026-12-28", "summary": "发现阶段访谈完成并签字"},
    ]
    return data


def _write(tmp_path: Path, data=None, name="fde-v02.memory.json") -> Path:
    p = tmp_path / "discovery" / name
    fm.save_snapshot(p, data or _snapshot())
    return p


def _run(capsys, argv) -> tuple:
    capsys.readouterr()
    rc = fm.main(argv)
    out = capsys.readouterr()
    return rc, out


def test_multi_keyword_default_and(tmp_path, capsys):
    p = _write(tmp_path)
    rc, captured = _run(capsys, ["query", "对账", "工作日", "--file", str(p), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report == {
        "schema": "fde.memory.query/v1",
        "query": ["对账", "工作日"],
        "hits": [
            {"field": "glossary", "key": "对账日", "text": "对账日：每月最后一个工作日", "score": 2},
        ],
    }

    # AND：有一个词不命中 → 空结果 exit 0
    rc, captured = _run(capsys, ["query", "对账", "绝不存在的词", "--file", str(p), "--json"])
    assert rc == 0
    assert json.loads(captured.out) == {
        "schema": "fde.memory.query/v1",
        "query": ["对账", "绝不存在的词"],
        "hits": [],
    }
    rc, captured = _run(capsys, ["query", "对账", "绝不存在的词", "--file", str(p)])
    assert rc == 0
    assert "无匹配" in captured.out


def test_any_mode_or(tmp_path, capsys):
    p = _write(tmp_path)
    rc, captured = _run(capsys, ["query", "对账", "签字", "--any", "--file", str(p), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["query"] == ["对账", "签字"]
    assert report["hits"] == [
        {"field": "glossary", "key": "对账日", "text": "对账日：每月最后一个工作日", "score": 1},
        {"field": "compliance_redlines", "key": "对账差异必须留痕可回溯",
         "text": "对账差异必须留痕可回溯", "score": 1},
        {"field": "history", "key": "2026-12-28", "text": "2026-12-28：发现阶段访谈完成并签字", "score": 1},
    ]


def test_score_desc_and_stable_order(capsys):
    data = _snapshot()
    data["data_quirks"] = [
        "对账 对账 对账：每月对账三次",
        "对账只提一次",
    ]
    data["glossary"].append({"term": "MOU2", "meaning": "MOU 的补充 MOU 说明"})
    hits = fm.query_snapshot_adv(data, ["对账"], any_mode=True)
    # score 降序：quirks[0] 命中 4 次（对账 x4? 见下）> 其它 score=1 的条目；并列按字段顺序 + 原序
    scores = [h["score"] for h in hits]
    assert scores == sorted(scores, reverse=True)
    assert hits[0]["field"] == "data_quirks" and hits[0]["key"] == "对账 对账 对账：每月对账三次"
    assert hits[0]["score"] == 4
    order = [(h["field"], h["text"]) for h in hits[1:]]
    assert order == [
        ("glossary", "对账日：每月最后一个工作日"),
        ("compliance_redlines", "对账差异必须留痕可回溯"),
        ("data_quirks", "对账只提一次"),
    ]

    # 多关键词得分 = 各关键词出现次数之和；大写/小写不敏感
    hits2 = fm.query_snapshot_adv(data, ["mou"], any_mode=True)
    mou_hits = [h for h in hits2 if h["field"] == "glossary"]
    assert [h["key"] for h in mou_hits] == ["MOU2", "MOU"]
    assert mou_hits[0]["score"] == 3  # "MOU2 MOU 的补充 MOU 说明" 中 mou 出现 3 次
    assert mou_hits[1]["score"] == 1
    # 两个关键词各出现则求和：mou + 补充 → MOU2 命中 mou×3 + 补充×1
    hits3 = fm.query_snapshot_adv(data, ["mou", "补充"])
    assert hits3 == [{
        "field": "glossary", "key": "MOU2", "text": "MOU2：MOU 的补充 MOU 说明", "score": 4,
    }]


def test_field_filter_aliases(tmp_path, capsys):
    p = _write(tmp_path)
    # stakeholder：两位负责人都命中
    rc, captured = _run(capsys, ["query", "负责人", "--field", "stakeholder",
                                 "--file", str(p), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["schema"] == "fde.memory.query/v1"
    assert report["query"] == ["负责人"]
    assert report["hits"] == [
        {"field": "stakeholders", "key": "周明", "text": "周明（内部研发负责人）", "score": 1},
        {"field": "stakeholders", "key": "李静", "text": "李静（财务负责人）", "score": 1},
    ]

    # term：只查术语表
    rc, captured = _run(capsys, ["query", "对账", "--field", "term", "--file", str(p), "--json"])
    assert rc == 0
    assert [h["field"] for h in json.loads(captured.out)["hits"]] == ["glossary"]

    # redline / quirk / history
    rc, captured = _run(capsys, ["query", "留痕", "--field", "redline", "--file", str(p), "--json"])
    assert rc == 0
    assert json.loads(captured.out)["hits"] == [
        {"field": "compliance_redlines", "key": "对账差异必须留痕可回溯",
         "text": "对账差异必须留痕可回溯", "score": 1},
    ]
    rc, captured = _run(capsys, ["query", "按分", "--field", "quirk", "--file", str(p), "--json"])
    assert rc == 0
    hits = json.loads(captured.out)["hits"]
    assert len(hits) == 1 and hits[0]["field"] == "data_quirks"
    assert hits[0]["key"] == "金额按分存储，展示需除以 100" and hits[0]["score"] == 1

    rc, captured = _run(capsys, ["query", "签字", "--field", "history", "--file", str(p), "--json"])
    assert rc == 0
    assert json.loads(captured.out)["hits"] == [
        {"field": "history", "key": "2026-12-28",
         "text": "2026-12-28：发现阶段访谈完成并签字", "score": 1},
    ]

    # --field 限定后其它字段的同名命中不出现（AND 下被过滤掉则空结果 exit 0）
    rc, captured = _run(capsys, ["query", "对账", "签字", "--field", "term",
                                 "--file", str(p), "--json"])
    assert rc == 0
    assert json.loads(captured.out)["hits"] == []


def test_any_with_field_and_text_mode(tmp_path, capsys):
    p = _write(tmp_path)
    rc, captured = _run(capsys, ["query", "MOU", "签字", "--any", "--field", "history",
                                 "--file", str(p), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["hits"] == [
        {"field": "history", "key": "2026-12-28",
         "text": "2026-12-28：发现阶段访谈完成并签字", "score": 1},
    ]

    # 高级模式文本输出
    rc, captured = _run(capsys, ["query", "对账", "工作日", "--file", str(p)])
    assert rc == 0
    out = captured.out
    assert "[glossary]" in out and "对账日：每月最后一个工作日" in out and "score=2" in out


def test_single_keyword_legacy_output_unchanged(tmp_path, capsys):
    p = _write(tmp_path)
    rc, captured = _run(capsys, ["query", "mou", "--file", str(p), "--json"])
    assert rc == 0
    assert json.loads(captured.out) == {
        "schema": "fde.memory.query/v1",
        "query": "mou",
        "matches": [{"field": "glossary", "index": 0, "text": "MOU：备忘录，客户内部立项依据"}],
        "count": 1,
    }

    rc, captured = _run(capsys, ["query", "绝不存在的关键词", "--file", str(p), "--json"])
    assert rc == 0
    assert json.loads(captured.out) == {
        "schema": "fde.memory.query/v1",
        "query": "绝不存在的关键词",
        "matches": [],
        "count": 0,
    }

    rc, captured = _run(capsys, ["query", "MOU", "--file", str(p)])
    assert rc == 0
    assert captured.out.strip() == "[glossary#0] MOU：备忘录，客户内部立项依据"
    rc, captured = _run(capsys, ["query", "绝不存在的关键词", "--file", str(p)])
    assert rc == 0
    assert "无匹配" in captured.out

    # 纯函数 query_snapshot 既有契约不变
    assert fm.query_snapshot(_snapshot(), "MOU") == [
        {"field": "glossary", "index": 0, "text": "MOU：备忘录，客户内部立项依据"}
    ]


def test_invalid_field_and_blank_keywords(tmp_path, capsys):
    p = _write(tmp_path)
    # --field 非法值 → argparse exit 2
    with pytest.raises(SystemExit) as excinfo:
        fm.main(["query", "MOU", "--field", "bogus", "--file", str(p)])
    assert excinfo.value.code == 2
    capsys.readouterr()
    with pytest.raises(fm.FdeMemoryError):
        fm.query_snapshot_adv(_snapshot(), ["MOU"], field="bogus")

    # 空白关键词（单关键词既有路径 / 多关键词高级路径）
    rc, captured = _run(capsys, ["query", "   ", "--file", str(p)])
    assert rc != 0
    assert "拒绝" in captured.err
    rc, captured = _run(capsys, ["query", "MOU", "   ", "--file", str(p)])
    assert rc != 0
    assert "拒绝" in captured.err

    # 纯函数入参校验
    with pytest.raises(fm.FdeMemoryError):
        fm.query_snapshot_adv(_snapshot(), [])
    with pytest.raises(fm.FdeMemoryError):
        fm.query_snapshot_adv(_snapshot(), "   ")
    with pytest.raises(fm.FdeMemoryError):
        fm.query_snapshot_adv(_snapshot(), ["MOU", ""])


def test_advanced_json_shape_and_default_file_discovery(tmp_path, monkeypatch, capsys):
    _write(tmp_path)
    monkeypatch.chdir(tmp_path)
    rc, captured = _run(capsys, ["query", "MOU", "立项", "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert set(report) == {"schema", "query", "hits"}
    assert report["schema"] == "fde.memory.query/v1"
    assert report["query"] == ["MOU", "立项"]
    assert report["hits"] == [
        {"field": "glossary", "key": "MOU", "text": "MOU：备忘录，客户内部立项依据", "score": 2},
    ]

    # 两份快照时仍要求 --file
    _write(tmp_path, name="other.memory.json")
    rc, captured = _run(capsys, ["query", "MOU", "立项"])
    assert rc != 0
    assert "多份" in captured.err


def test_query_snapshot_adv_and_mode_semantics():
    data = _snapshot()
    # AND：两条都必须命中
    and_hits = fm.query_snapshot_adv(data, ["内部", "立项"])
    assert [h["key"] for h in and_hits] == ["MOU"]
    assert and_hits[0]["score"] == 2
    # OR：任一命中即可（结果多于 AND）
    or_hits = fm.query_snapshot_adv(data, ["内部", "立项"], any_mode=True)
    assert {h["key"] for h in or_hits} == {"MOU", "周明"}
    # 字段过滤（传 schema 字段名亦可）
    assert [h["key"] for h in fm.query_snapshot_adv(data, ["负责人"], field="stakeholders")] == ["周明", "李静"]
    # 空结果
    assert fm.query_snapshot_adv(data, ["不存在"]) == []
    # 不修改入参
    before = json.dumps(data, ensure_ascii=False, sort_keys=True)
    fm.query_snapshot_adv(data, ["对账"], any_mode=True)
    assert json.dumps(data, ensure_ascii=False, sort_keys=True) == before