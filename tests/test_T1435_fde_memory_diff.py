# -*- coding: utf-8 -*-
"""T-1435 验收：`fde_memory diff <a> <b>` 业务记忆快照差异（md/json，只读）。

覆盖：
  * 纯函数 diff_snapshots：五个列表各自 added / removed / changed / 不变；
  * changed 给出旧值 → 新值（glossary 含义、stakeholders 角色）；
  * 相同快照 → 全部空、退出码 0、Markdown 输出「无变化」；
  * --json 结构稳定（schema/a/b/五个列表各含 added/removed/changed）；
  * 坏 JSON / 非 v1 schema / 缺文件 → 非零退出；
  * diff 只读：两个输入文件字节不变。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


def _base() -> dict:
    data = fm.empty_snapshot("fde-v02", now="2026-12-28T21:00:00+08:00")
    data["glossary"] = [
        {"term": "MOU", "meaning": "备忘录"},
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
        {"date": "2026-12-28", "summary": "发现阶段访谈完成"},
        {"date": "2026-12-28", "summary": "业务负责人已签字"},
    ]
    return data


def _changed() -> dict:
    data = _base()
    # glossary：删 对账日、改 MOU 含义、增 立项纸
    data["glossary"] = [
        {"term": "MOU", "meaning": "备忘录，客户内部立项依据"},
        {"term": "立项纸", "meaning": "业务方对 MOU 的日常叫法"},
    ]
    # stakeholders：删 李静、改 周明 角色、增 王强
    data["stakeholders"] = [
        {"name": "周明", "role": "项目负责人"},
        {"name": "王强", "role": "结算专员"},
    ]
    # 红线：删一条、增一条、留一条不变
    data["compliance_redlines"] = [
        "客户敏感信息不得进入演示环境",
        "客户账单不得外发到项目组之外",
    ]
    # quirks：删一条、增一条
    data["data_quirks"] = [
        "金额按分存储，展示需除以 100",
        "时区统一按北京时间",
    ]
    # history：删一条、增一条
    data["history"] = [
        {"date": "2026-12-28", "summary": "发现阶段访谈完成"},
        {"date": "2026-12-29", "summary": "v0.3 复核通过"},
    ]
    return data


def _write(tmp_path: Path, data: dict, name: str) -> Path:
    p = tmp_path / name
    p.parent.mkdir(parents=True, exist_ok=True)
    p.write_text(json.dumps(data, ensure_ascii=False, indent=2), encoding="utf-8")
    return p


def test_diff_snapshots_added_removed_changed():
    a, b = _base(), _changed()
    diff = fm.diff_snapshots(a, b)
    assert diff["schema"] == "fde.memory.diff/v1"
    assert diff["a"] == "fde-v02" and diff["b"] == "fde-v02"

    g = diff["glossary"]
    assert g["added"] == [{"term": "立项纸", "meaning": "业务方对 MOU 的日常叫法"}]
    assert g["removed"] == [{"term": "对账日", "meaning": "每月最后一个工作日"}]
    assert g["changed"] == [
        {"key": "MOU", "old": "备忘录", "new": "备忘录，客户内部立项依据"}
    ]

    s = diff["stakeholders"]
    assert s["added"] == [{"name": "王强", "role": "结算专员"}]
    assert s["removed"] == [{"name": "李静", "role": "财务负责人"}]
    assert s["changed"] == [
        {"key": "周明", "old": "内部研发负责人", "new": "项目负责人"}
    ]

    r = diff["compliance_redlines"]
    assert r["added"] == ["客户账单不得外发到项目组之外"]
    assert r["removed"] == ["对账差异必须留痕可回溯"]
    assert r["changed"] == []

    q = diff["data_quirks"]
    assert q["added"] == ["时区统一按北京时间"]
    assert q["removed"] == ["账单按自然月切分"]
    assert q["changed"] == []

    h = diff["history"]
    assert h["added"] == [{"date": "2026-12-29", "summary": "v0.3 复核通过"}]
    assert h["removed"] == [{"date": "2026-12-28", "summary": "业务负责人已签字"}]
    assert h["changed"] == []


def test_diff_unchanged_items_are_not_reported():
    diff = fm.diff_snapshots(_base(), _base())
    for field in fm.DIFF_FIELDS:
        assert diff[field] == {"added": [], "removed": [], "changed": []}


def test_diff_is_read_only_and_cli_json(tmp_path, capsys):
    a = _write(tmp_path, _base(), "discovery/a.memory.json")
    b = _write(tmp_path, _changed(), "discovery/b.memory.json")
    before_a = a.read_bytes()
    before_b = b.read_bytes()

    capsys.readouterr()
    rc = fm.main(["diff", str(a), str(b), "--json"])
    assert rc == 0
    out = json.loads(capsys.readouterr().out)
    assert out["schema"] == "fde.memory.diff/v1"
    assert out["a"] == str(a) and out["b"] == str(b)
    for field in fm.DIFF_FIELDS:
        assert set(out[field]) == {"added", "removed", "changed"}
    assert out["glossary"]["added"][0]["term"] == "立项纸"
    assert out["glossary"]["changed"][0]["old"] == "备忘录"
    assert out["compliance_redlines"]["added"] == ["客户账单不得外发到项目组之外"]
    assert a.read_bytes() == before_a and b.read_bytes() == before_b


def test_diff_markdown_sections(tmp_path, capsys):
    a = _write(tmp_path, _base(), "discovery/a.memory.json")
    b = _write(tmp_path, _changed(), "discovery/b.memory.json")
    capsys.readouterr()
    rc = fm.main(["diff", str(a), str(b)])
    assert rc == 0
    md = capsys.readouterr().out
    for field in fm.DIFF_FIELDS:
        assert field in md
    assert "MOU：备忘录 → 备忘录，客户内部立项依据" in md
    assert "新增" in md and "删除" in md and "修改" in md
    assert "无变化" not in md


def test_diff_same_snapshot_exit_zero_and_no_change(tmp_path, capsys):
    a = _write(tmp_path, _base(), "discovery/a.memory.json")
    b = _write(tmp_path, _base(), "discovery/b.memory.json")

    capsys.readouterr()
    assert fm.main(["diff", str(a), str(b), "--json"]) == 0
    out = json.loads(capsys.readouterr().out)
    for field in fm.DIFF_FIELDS:
        assert out[field] == {"added": [], "removed": [], "changed": []}

    assert fm.main(["diff", str(a), str(b)]) == 0
    assert "无变化" in capsys.readouterr().out


def test_diff_bad_inputs_rejected(tmp_path, capsys):
    good = _write(tmp_path, _base(), "discovery/a.memory.json")

    bad_json = tmp_path / "bad.memory.json"
    bad_json.write_text("{not json", encoding="utf-8")
    capsys.readouterr()
    assert fm.main(["diff", str(good), str(bad_json)]) != 0
    assert "拒绝" in capsys.readouterr().err

    wrong = _base()
    wrong["schema"] = "fde.memory/v2"
    bad_schema = _write(tmp_path, wrong, "discovery/v2.memory.json")
    capsys.readouterr()
    assert fm.main(["diff", str(good), str(bad_schema)]) != 0
    assert "拒绝" in capsys.readouterr().err

    capsys.readouterr()
    assert fm.main(["diff", str(good), str(tmp_path / "missing.memory.json")]) != 0
    assert "拒绝" in capsys.readouterr().err


def test_diff_snapshots_rejects_bad_shape():
    with pytest.raises(fm.FdeMemoryError):
        fm.diff_snapshots(_base(), {"schema": "fde.memory/v1"})
