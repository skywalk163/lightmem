# -*- coding: utf-8 -*-
"""T-1407 验收：FDE 业务记忆快照 fde.memory/v1（scripts/fde_memory.py）。

覆盖：
  * init 创建空快照、已存在不覆盖（--force 才覆盖）、组名非法拒绝；
  * add-term / add-stakeholder / add-redline / add-quirk / add-history 追加并更新 updated_at；
  * 重复追加报错；非法输入报错；坏 JSON / 缺文件报错；
  * export 文本 / --md / --json（互斥）；
  * check：完整快照通过；空数组非 strict 仅 WARN，--strict 失败；
  * series 与文件名不一致报错；schema/类型错误报错；隐私线索 WARN；
  * --json 结构、退出码 0/1/2。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


def _snap_file(tmp_path: Path, series="fde-v02") -> Path:
    return tmp_path / "discovery" / f"{series}.memory.json"


def _init(tmp_path: Path, series="fde-v02", capsys=None) -> Path:
    rc = fm.main(["init", "--series", series, "--out", str(tmp_path / "discovery")])
    assert rc == 0
    return _snap_file(tmp_path, series)


def _full_snapshot(tmp_path: Path) -> Path:
    p = _init(tmp_path)
    assert fm.main(["add-term", str(p), "--term", "MOU", "--meaning", "备忘录，客户内部立项依据"]) == 0
    assert fm.main(["add-stakeholder", str(p), "--name", "周明", "--role", "内部研发负责人"]) == 0
    assert fm.main(["add-redline", str(p), "--text", "客户敏感信息不得进入演示环境"]) == 0
    assert fm.main(["add-quirk", str(p), "--text", "金额单位按分存储，展示需除以 100"]) == 0
    assert fm.main(["add-history", str(p), "--summary", "Discovery 访谈完成并签字", "--date", "2026-12-28"]) == 0
    return p


def test_empty_snapshot_contract():
    data = fm.empty_snapshot("fde-v02", now="2026-12-28T21:00:00+08:00")
    assert data == {
        "schema": "fde.memory/v1",
        "series": "fde-v02",
        "updated_at": "2026-12-28T21:00:00+08:00",
        "glossary": [],
        "stakeholders": [],
        "compliance_redlines": [],
        "data_quirks": [],
        "history": [],
    }
    with pytest.raises(fm.FdeMemoryError):
        fm.empty_snapshot("BAD SERIES")
    with pytest.raises(fm.FdeMemoryError):
        fm.empty_snapshot("../etc")


def test_init_and_no_overwrite(tmp_path, capsys):
    p = _init(tmp_path)
    assert p.is_file()
    data = json.loads(p.read_text(encoding="utf-8"))
    assert data["schema"] == "fde.memory/v1"
    assert data["series"] == "fde-v02"
    assert data["glossary"] == [] and data["history"] == []
    assert "已创建" in capsys.readouterr().out

    # 已存在不覆盖 → 报错非零
    rc = fm.main(["init", "--series", "fde-v02", "--out", str(tmp_path / "discovery")])
    assert rc != 0
    capsys.readouterr()

    # --force 覆盖
    p.write_text(p.read_text(encoding="utf-8") + "\n", encoding="utf-8")
    rc = fm.main(["init", "--series", "fde-v02", "--out", str(tmp_path / "discovery"), "--force"])
    assert rc == 0
    assert json.loads(p.read_text(encoding="utf-8"))["glossary"] == []

    # 非法组名
    rc = fm.main(["init", "--series", "Bad_Series", "--out", str(tmp_path / "discovery")])
    assert rc != 0


def test_add_all_and_updated_at_bumps(tmp_path):
    p = _init(tmp_path)
    before = json.loads(p.read_text(encoding="utf-8"))["updated_at"]
    assert fm.main(["add-term", str(p), "--term", "MOU", "--meaning", "备忘录"]) == 0
    assert fm.main(["add-stakeholder", str(p), "--name", "周明", "--role", "研发负责人"]) == 0
    assert fm.main(["add-redline", str(p), "--text", "数据不出境"]) == 0
    assert fm.main(["add-quirk", str(p), "--text", "金额按分存储"]) == 0
    assert fm.main(["add-history", str(p), "--summary", "完成签字", "--date", "2026-12-28"]) == 0

    data = fm.load_snapshot(p)
    assert data["glossary"] == [{"term": "MOU", "meaning": "备忘录"}]
    assert data["stakeholders"] == [{"name": "周明", "role": "研发负责人"}]
    assert data["compliance_redlines"] == ["数据不出境"]
    assert data["data_quirks"] == ["金额按分存储"]
    assert data["history"] == [{"date": "2026-12-28", "summary": "完成签字"}]
    assert data["updated_at"] != before


def test_duplicates_rejected(tmp_path, capsys):
    p = _full_snapshot(tmp_path)
    capsys.readouterr()
    # 同 term（忽略大小写）
    assert fm.main(["add-term", str(p), "--term", "mou", "--meaning", "另一个含义"]) != 0
    assert fm.main(["add-stakeholder", str(p), "--name", "周明", "--role", "别的角色"]) != 0
    assert fm.main(["add-redline", str(p), "--text", "客户敏感信息不得进入演示环境"]) != 0
    assert fm.main(["add-quirk", str(p), "--text", "金额单位按分存储，展示需除以 100"]) != 0
    assert fm.main(["add-history", str(p), "--summary", "Discovery 访谈完成并签字", "--date", "2026-12-28"]) != 0
    # 重复不落盘：条数仍各为 1
    data = fm.load_snapshot(p)
    assert len(data["glossary"]) == 1
    assert len(data["stakeholders"]) == 1
    assert len(data["compliance_redlines"]) == 1
    assert len(data["data_quirks"]) == 1
    assert len(data["history"]) == 1


def test_invalid_inputs_rejected(tmp_path):
    p = _init(tmp_path)
    assert fm.main(["add-term", str(p), "--term", "", "--meaning", "x"]) != 0
    assert fm.main(["add-term", str(p), "--term", "T", "--meaning", "   "]) != 0
    assert fm.main(["add-stakeholder", str(p), "--name", "", "--role", "r"]) != 0
    assert fm.main(["add-redline", str(p), "--text", "   "]) != 0
    assert fm.main(["add-quirk", str(p), "--text", ""]) != 0
    assert fm.main(["add-history", str(p), "--summary", "s", "--date", "2026/12/28"]) != 0
    assert fm.main(["add-history", str(p), "--summary", "s", "--date", "2026-13-40"]) != 0
    assert fm.main(["add-history", str(p), "--summary", "  "]) != 0
    assert fm.load_snapshot(p)["glossary"] == []  # 都没写进去


def test_bad_json_and_missing_file(tmp_path, capsys):
    bad = tmp_path / "bad.memory.json"
    bad.write_text("{not json", encoding="utf-8")
    with pytest.raises(fm.FdeMemoryError):
        fm.load_snapshot(bad)
    rc = fm.main(["check", str(bad), "--json"])
    assert rc == 1
    rep = json.loads(capsys.readouterr().out)
    assert rep["ok"] is False and rep["errors"]

    missing = tmp_path / "missing.memory.json"
    with pytest.raises(fm.FdeMemoryError):
        fm.load_snapshot(missing)
    assert fm.main(["add-term", str(missing), "--term", "t", "--meaning", "m"]) != 0


def test_export_text_md_json(tmp_path, capsys):
    p = _full_snapshot(tmp_path)
    capsys.readouterr()

    rc = fm.main(["export", str(p), "--md"])
    assert rc == 0
    md = capsys.readouterr().out
    assert "# 业务记忆：fde-v02" in md
    assert "| MOU | 备忘录，客户内部立项依据 |" in md
    assert "合规红线" in md and "客户敏感信息不得进入演示环境" in md
    assert "数据 quirks" in md and "阶段历史" in md

    rc = fm.main(["export", str(p), "--json"])
    assert rc == 0
    out = json.loads(capsys.readouterr().out)
    assert out["schema"] == "fde.memory/v1"
    assert out["glossary"][0]["term"] == "MOU"

    rc = fm.main(["export", str(p)])
    assert rc == 0
    text = capsys.readouterr().out
    assert "业务记忆快照" in text and "周明（内部研发负责人）" in text

    rc = fm.main(["export", str(p), "--md", "--json"])
    assert rc != 0


def test_check_full_snapshot_passes_strict(tmp_path, capsys):
    p = _full_snapshot(tmp_path)
    capsys.readouterr()
    rc = fm.main(["check", str(p), "--strict", "--json"])
    assert rc == 0
    rep = json.loads(capsys.readouterr().out)
    assert rep["ok"] is True
    assert rep["strict"] is True
    assert rep["errors"] == [] and rep["warnings"] == []


def test_check_empty_arrays_warn_and_strict_fails(tmp_path, capsys):
    p = _init(tmp_path)
    capsys.readouterr()

    rc = fm.main(["check", str(p)])
    assert rc == 0
    out = capsys.readouterr().out
    assert "[OK]" in out and "WARN" in out and "glossary" in out

    rc = fm.main(["check", str(p), "--strict", "--json"])
    assert rc == 1
    rep = json.loads(capsys.readouterr().out)
    assert rep["ok"] is False
    assert rep["errors"] == []
    assert any("glossary" in w for w in rep["warnings"])
    assert any("compliance_redlines" in w for w in rep["warnings"])


def test_check_series_must_match_filename(tmp_path, capsys):
    p = _full_snapshot(tmp_path)
    capsys.readouterr()
    data = fm.load_snapshot(p)
    data["series"] = "other-group"
    renamed = tmp_path / "fde-v02.memory.json"
    renamed.write_text(json.dumps(data, ensure_ascii=False), encoding="utf-8")
    rc = fm.main(["check", str(renamed), "--json"])
    assert rc == 1
    rep = json.loads(capsys.readouterr().out)
    assert any("不一致" in e for e in rep["errors"])

    # 文件名不符合 <组>.memory.json
    weird = tmp_path / "foo.json"
    weird.write_text(json.dumps(fm.load_snapshot(p), ensure_ascii=False), encoding="utf-8")
    rc = fm.main(["check", str(weird), "--json"])
    assert rc == 1
    rep = json.loads(capsys.readouterr().out)
    assert any("文件名" in e for e in rep["errors"])


def test_check_structure_errors(tmp_path, capsys):
    p = _full_snapshot(tmp_path)
    data = fm.load_snapshot(p)

    # 终顶 schema 错
    bad = dict(data, schema="fde.memory/v2")
    pts = tmp_path / "fde-v02.memory.json"
    pts.write_text(json.dumps(bad, ensure_ascii=False), encoding="utf-8")
    assert fm.main(["check", str(pts), "--json"]) == 1
    capsys.readouterr()

    # 类型错 + 空项
    bad2 = fm.load_snapshot(p)
    bad2["glossary"].append({"term": "", "meaning": "x"})
    bad2["stakeholders"] = "oops"
    pts.write_text(json.dumps(bad2, ensure_ascii=False), encoding="utf-8")
    rep = fm.check_snapshot(bad2, path=pts)
    assert rep["ok"] is False
    joined = "\n".join(rep["errors"])
    assert "glossary[1].term" in joined
    assert "stakeholders" in joined


def test_check_privacy_warn_and_strict(tmp_path, capsys):
    p = _init(tmp_path)
    assert fm.main(["add-term", str(p), "--term", "路径", "--meaning", "在 /Users/alice/dswork 下"]) == 0
    assert fm.main(["add-quirk", str(p), "--text", "服务在 192.168.1.5 上"]) == 0
    assert fm.main(["add-redline", str(p), "--text", "api_key=abc123"]) == 0
    assert fm.main(["add-stakeholder", str(p), "--name", "周明", "--role", "负责人"]) == 0
    assert fm.main(["add-history", str(p), "--summary", "访谈完成"]) == 0
    capsys.readouterr()

    rc = fm.main(["check", str(p), "--json"])
    assert rc == 0  # 非 strict：隐私只 WARN
    rep = json.loads(capsys.readouterr().out)
    assert rep["ok"] is True
    assert any("内部路径" in w for w in rep["warnings"])
    assert any("内网 IP" in w for w in rep["warnings"])
    assert any("凭据" in w for w in rep["warnings"])

    rc = fm.main(["check", str(p), "--strict"])
    assert rc == 1
    out = capsys.readouterr().out
    assert "[FAIL]" in out