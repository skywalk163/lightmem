# -*- coding: utf-8 -*-
"""T-1578 验收：`fde_memory scan <file> [--rules FILE] [--builtin ...] [--json]`。

覆盖：
  * 无命中 → ok=true、hits=[]、exit 0；
  * 命中 → ok=false、exit 1，hits 含规则/字段/脱敏片段（前 2 后 2），输出不含原文；
  * --builtin 子集筛选；--rules 自定义规则库叠加；
  * 坏规则 / 坏快照 → `拒绝：…` exit 2。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


def _clean_snapshot() -> dict:
    data = fm.empty_snapshot("fde-v02", now="2026-12-30T09:00:00+08:00")
    data["glossary"] = [{"term": "MOU", "meaning": "备忘录，客户立项依据"}]
    data["stakeholders"] = [{"name": "周明", "role": "项目负责人"}]
    data["compliance_redlines"] = ["客户敏感信息不得进入演示环境"]
    data["data_quirks"] = ["金额按分存储"]
    data["history"] = [{"date": "2026-12-29", "summary": "访谈完成"}]
    return data


def _write(tmp_path: Path, data: dict, name="fde-v02.memory.json") -> Path:
    p = tmp_path / "discovery" / name
    fm.save_snapshot(p, data)
    return p


def _run(capsys, argv) -> tuple:
    capsys.readouterr()
    rc = fm.main(argv)
    out = capsys.readouterr()
    return rc, out


def test_scan_clean_snapshot_exit_0(tmp_path, capsys):
    p = _write(tmp_path, _clean_snapshot())
    rc, captured = _run(capsys, ["scan", str(p), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["schema"] == "fde.memory.scan/v1"
    assert report["ok"] is True and report["count"] == 0
    assert report["hits"] == []

    rc, captured = _run(capsys, ["scan", str(p)])
    assert rc == 0 and "[OK]" in captured.out


def test_scan_hits_masked_and_exit_1(tmp_path, capsys):
    data = _clean_snapshot()
    data["data_quirks"].append("联系人手机 13900001111 邮箱 fan.li@example.test")
    data["history"][0]["summary"] = "访谈完成，备用邮箱 ops@example.test"
    p = _write(tmp_path, data)
    rc, captured = _run(capsys, ["scan", str(p), "--json"])
    assert rc == 1
    report = json.loads(captured.out)
    assert report["schema"] == "fde.memory.scan/v1"
    assert report["ok"] is False and report["count"] == 3
    # 原文绝不出现
    assert "13900001111" not in captured.out
    assert "fan.li@example.test" not in captured.out
    assert "ops@example.test" not in captured.out
    by_rule = {}
    for hit in report["hits"]:
        assert set(hit) == {"rule", "field", "snippet"}
        by_rule.setdefault(hit["rule"], []).append(hit)
    phone = by_rule["phone_cn"][0]
    assert phone["field"] == "data_quirks[1]"
    assert phone["snippet"] == "13*******11"
    emails = by_rule["email"]
    assert {h["field"] for h in emails} == {"data_quirks[1]", "history[0].summary"}
    assert all(h["snippet"].startswith("fa") or h["snippet"].startswith("op") for h in emails)
    assert all("*" in h["snippet"] for h in emails)

    rc, captured = _run(capsys, ["scan", str(p)])
    assert rc == 1 and "[HIT]" in captured.out
    assert "13900001111" not in captured.out


def test_scan_builtin_subset_and_custom_rules(tmp_path, capsys):
    data = _clean_snapshot()
    data["data_quirks"].append("手机 13900001111 邮箱 fan.li@example.test 员工号 EMP-1234")
    p = _write(tmp_path, data)
    # 只启用 phone_cn：邮箱不算命中；且用自定义规则叠加
    rules = tmp_path / "rules.json"
    rules.write_text(json.dumps({
        "schema": "fde.redact.rules/v1",
        "rules": [{"name": "emp_no", "description": "员工号", "regex": r"EMP-\d{4}"}],
    }, ensure_ascii=False), encoding="utf-8")
    rc, captured = _run(capsys, ["scan", str(p), "--builtin", "phone_cn",
                                 "--rules", str(rules), "--json"])
    assert rc == 1
    report = json.loads(captured.out)
    rules_hit = {h["rule"] for h in report["hits"]}
    assert rules_hit == {"phone_cn", "emp_no"}
    emp = [h for h in report["hits"] if h["rule"] == "emp_no"][0]
    assert emp["field"] == "data_quirks[1]"
    assert emp["snippet"] == "EM****34"
    assert "EMP-1234" not in captured.out

    # 仅 phone_cn 且无手机号 → exit 0
    clean = _write(tmp_path, _clean_snapshot(), name="clean.memory.json")
    rc, captured = _run(capsys, ["scan", str(clean), "--builtin", "phone_cn", "--json"])
    assert rc == 0 and json.loads(captured.out)["hits"] == []


def test_scan_bad_rules_and_snapshot_exit_2(tmp_path, capsys):
    p = _write(tmp_path, _clean_snapshot())
    bad_rules = tmp_path / "bad_rules.json"
    bad_rules.write_text(json.dumps({"schema": "fde.redact.rules/v1",
                                     "rules": [{"name": "x", "regex": "("}]}), encoding="utf-8")
    rc, captured = _run(capsys, ["scan", str(p), "--rules", str(bad_rules)])
    assert rc == 2 and "拒绝" in captured.err

    bad_snap = tmp_path / "bad.memory.json"
    bad_snap.write_text("{oops", encoding="utf-8")
    rc, captured = _run(capsys, ["scan", str(bad_snap)])
    assert rc == 2 and "拒绝" in captured.err

    rc, captured = _run(capsys, ["scan", str(p), "--builtin", "no_such_rule"])
    assert rc == 2 and "拒绝" in captured.err