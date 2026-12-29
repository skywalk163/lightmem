# -*- coding: utf-8 -*-
"""T-1437 验收：`fde_memory query <关键词>` 业务记忆检索（只读，空态 exit 0）。

覆盖：
  * 命中 glossary / stakeholders / compliance_redlines / data_quirks / history；
  * 大小写不敏感子串匹配；
  * 无命中 → 空列表、文本「无匹配」、exit 0；
  * 空关键词 / 坏文件 → 非零退出；
  * --json 结构稳定（fde.memory.query/v1）；
  * 纯函数 query_snapshot 与缺省文件自动发现。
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


def _write(tmp_path: Path, data=None, name="fde-v02.memory.json", sub="discovery") -> Path:
    p = tmp_path / sub / name
    fm.save_snapshot(p, data or _snapshot())
    return p


def test_query_hits_each_field():
    data = _snapshot()
    assert fm.query_snapshot(data, "MOU") == [
        {"field": "glossary", "index": 0, "text": "MOU：备忘录，客户内部立项依据"}
    ]
    assert fm.query_snapshot(data, "财务负责人") == [
        {"field": "stakeholders", "index": 1, "text": "李静（财务负责人）"}
    ]
    assert fm.query_snapshot(data, "留痕") == [
        {"field": "compliance_redlines", "index": 1, "text": "对账差异必须留痕可回溯"}
    ]
    assert fm.query_snapshot(data, "按分存储") == [
        {"field": "data_quirks", "index": 0, "text": "金额按分存储，展示需除以 100"}
    ]
    assert fm.query_snapshot(data, "签字") == [
        {"field": "history", "index": 0, "text": "2026-12-28：发现阶段访谈完成并签字"}
    ]


def test_query_case_insensitive_and_multi_match():
    data = _snapshot()
    lower = fm.query_snapshot(data, "mou")
    upper = fm.query_snapshot(data, "MOU")
    mixed = fm.query_snapshot(data, "mOu")
    assert lower == upper == mixed
    assert len(lower) == 1
    # 「对账」同时命中 glossary 对账日、红线 对账差异
    hits = fm.query_snapshot(data, "对账")
    assert [(m["field"], m["index"]) for m in hits] == [
        ("glossary", 1),
        ("compliance_redlines", 1),
    ]


def test_query_cli_json(tmp_path, capsys):
    p = _write(tmp_path)
    capsys.readouterr()
    rc = fm.main(["query", "mou", "--file", str(p), "--json"])
    assert rc == 0
    out = json.loads(capsys.readouterr().out)
    assert out["schema"] == "fde.memory.query/v1"
    assert out["query"] == "mou"
    assert out["count"] == 1
    assert out["matches"] == [
        {"field": "glossary", "index": 0, "text": "MOU：备忘录，客户内部立项依据"}
    ]


def test_query_cli_no_match_exit_zero(tmp_path, capsys):
    p = _write(tmp_path)
    capsys.readouterr()
    rc = fm.main(["query", "不存在的关键词", "--file", str(p)])
    assert rc == 0
    assert "无匹配" in capsys.readouterr().out

    rc = fm.main(["query", "不存在的关键词", "--file", str(p), "--json"])
    assert rc == 0
    out = json.loads(capsys.readouterr().out)
    assert out == {
        "schema": "fde.memory.query/v1",
        "query": "不存在的关键词",
        "matches": [],
        "count": 0,
    }


def test_query_empty_keyword_rejected(tmp_path, capsys):
    p = _write(tmp_path)
    capsys.readouterr()
    assert fm.main(["query", "   ", "--file", str(p)]) != 0
    assert "拒绝" in capsys.readouterr().err

    with pytest.raises(fm.FdeMemoryError):
        fm.query_snapshot(_snapshot(), "")
    with pytest.raises(fm.FdeMemoryError):
        fm.query_snapshot(_snapshot(), None)


def test_query_bad_file_rejected(tmp_path, capsys):
    bad = tmp_path / "bad.memory.json"
    bad.write_text("{not json", encoding="utf-8")
    capsys.readouterr()
    assert fm.main(["query", "MOU", "--file", str(bad)]) != 0
    assert "拒绝" in capsys.readouterr().err

    wrong = _snapshot()
    wrong["schema"] = "fde.memory/v2"
    p = tmp_path / "discovery" / "v2.memory.json"
    p.parent.mkdir(parents=True, exist_ok=True)
    p.write_text(json.dumps(wrong, ensure_ascii=False), encoding="utf-8")
    capsys.readouterr()
    assert fm.main(["query", "MOU", "--file", str(p)]) != 0
    assert "拒绝" in capsys.readouterr().err


def test_query_default_file_discovery(tmp_path, monkeypatch, capsys):
    _write(tmp_path)
    monkeypatch.chdir(tmp_path)
    capsys.readouterr()
    rc = fm.main(["query", "MOU", "--json"])
    assert rc == 0
    out = json.loads(capsys.readouterr().out)
    assert out["count"] == 1

    # 两份快照时要求明确 --file
    _write(tmp_path, name="other.memory.json")
    capsys.readouterr()
    assert fm.main(["query", "MOU"]) != 0
    assert "多份" in capsys.readouterr().err
