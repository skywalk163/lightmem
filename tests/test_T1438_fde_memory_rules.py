# -*- coding: utf-8 -*-
"""T-1438 验收：可配置脱敏规则 `redact --rules` + `check --summary` 脱敏摘要。

覆盖：
  * 自定义规则文件 `fde.memory.redact-rules/v1` 加载校验（schema/name/regex）；
  * `redact --rules` 在内置规则基础上叠加生效，`--json` 只输出按规则名计数；
  * `check --summary --json` 输出 `fde.memory.redact-summary/v1` 摘要且不回显原敏感值；
  * 坏规则文件（坏 regex / 坏 schema / 空 name）与坏文件报错非零；
  * 默认 redact/check（不加 --rules/--summary）行为不变。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402

PHONE = "13900001111"  # 假号，仅测试用
EMP = "EMP-1234"


def _snapshot(**overrides) -> dict:
    data = fm.empty_snapshot("fde-v02", now="2026-12-28T21:00:00+08:00")
    data["glossary"] = [{"term": "MOU", "meaning": "备忘录"}]
    data["stakeholders"] = [{"name": "周明", "role": "内部研发负责人"}]
    data["compliance_redlines"] = ["客户敏感信息不得进入演示环境"]
    data["data_quirks"] = ["金额按分存储，展示需除以 100"]
    data["history"] = [{"date": "2026-12-28", "summary": "发现阶段访谈完成"}]
    data.update(overrides)
    return data


def _write_snapshot(tmp_path: Path, data: dict, name="fde-v02.memory.json") -> Path:
    p = tmp_path / "discovery" / name
    fm.save_snapshot(p, data)
    return p


def _write_rules(tmp_path: Path, patterns=None, name="rules.json") -> Path:
    if patterns is None:
        patterns = [
            {"name": "手机号", "regex": r"1[3-9]\d{9}"},
            {"name": "员工号", "regex": r"EMP-\d{4}"},
        ]
    p = tmp_path / name
    p.write_text(
        json.dumps(
            {"schema": "fde.memory.redact-rules/v1", "patterns": patterns},
            ensure_ascii=False,
            indent=2,
        ),
        encoding="utf-8",
    )
    return p


def test_load_rules_and_validate(tmp_path):
    rules = fm.load_redact_rules(_write_rules(tmp_path))
    assert [name for name, _ in rules] == ["手机号", "员工号"]
    assert rules[0][1].search("联系 " + PHONE)
    assert not rules[0][1].search("12345")

    with pytest.raises(fm.FdeMemoryError):
        fm.load_redact_rules(tmp_path / "missing.json")

    bad_json = tmp_path / "bad-json.json"
    bad_json.write_text("{not json", encoding="utf-8")
    with pytest.raises(fm.FdeMemoryError):
        fm.load_redact_rules(bad_json)

    bad_schema = tmp_path / "bad-schema.json"
    bad_schema.write_text(
        json.dumps({"schema": "fde.memory.redact-rules/v2", "patterns": []}),
        encoding="utf-8",
    )
    with pytest.raises(fm.FdeMemoryError):
        fm.load_redact_rules(bad_schema)


@pytest.mark.parametrize(
    "patterns",
    [
        [{"name": "坏正则", "regex": "["}],
        [{"name": "", "regex": r"\d+"}],
        [{"name": "缺正则"}],
        [{"name": "空正则", "regex": ""}],
        "not-a-list",
    ],
)
def test_bad_rules_rejected_by_cli(tmp_path, capsys, patterns):
    rules = tmp_path / "bad-rules.json"
    rules.write_text(
        json.dumps({"schema": "fde.memory.redact-rules/v1", "patterns": patterns}, ensure_ascii=False),
        encoding="utf-8",
    )
    p = _write_snapshot(tmp_path, _snapshot())
    capsys.readouterr()

    assert fm.main(["redact", str(p), "--rules", str(rules)]) != 0
    assert "拒绝" in capsys.readouterr().err
    assert fm.main(["check", str(p), "--rules", str(rules), "--summary"]) != 0
    assert "拒绝" in capsys.readouterr().err


def test_redact_rules_and_json_stats(tmp_path, capsys):
    data = _snapshot(
        glossary=[{"term": "联系人", "meaning": f"业务联系人电话 {PHONE}"}],
        data_quirks=["服务在 192.168.1.5 上", f"负责人员工号 {EMP}"],
    )
    p = _write_snapshot(tmp_path, data)
    before = p.read_text(encoding="utf-8")
    rules = _write_rules(tmp_path)
    out = tmp_path / "discovery" / "fde-v02.redacted.json"
    capsys.readouterr()

    rc = fm.main(["redact", str(p), "--rules", str(rules), "--out", str(out), "--json"])
    assert rc == 0
    stdout = capsys.readouterr().out
    report = json.loads(stdout)
    assert report["schema"] == "fde.memory.redact-summary/v1"
    assert report["rules_hit"]["手机号"] == 1
    assert report["rules_hit"]["员工号"] == 1
    assert report["rules_hit"]["内网 IP"] == 1
    assert report["redacted_count"] == sum(report["rules_hit"].values())
    # --json 输出不含原文/敏感值
    for secret in (PHONE, EMP, "192.168.1.5"):
        assert secret not in stdout

    # 原文件一字未改，副本已脱敏
    assert p.read_text(encoding="utf-8") == before
    red = json.loads(out.read_text(encoding="utf-8"))
    assert red["glossary"][0]["meaning"] == "业务联系人电话 [已脱敏]"
    assert red["data_quirks"][0] == "服务在 [已脱敏] 上"
    assert red["data_quirks"][1] == "负责人员工号 [已脱敏]"
    assert fm.find_leaks(red) == []
    dumped = json.dumps(red, ensure_ascii=False)
    for secret in (PHONE, EMP, "192.168.1.5"):
        assert secret not in dumped


def test_default_redact_does_not_apply_custom_rules(tmp_path, capsys):
    data = _snapshot(glossary=[{"term": "联系人", "meaning": f"电话 {PHONE}"}])
    p = _write_snapshot(tmp_path, data)
    capsys.readouterr()

    rc = fm.main(["redact", str(p)])
    assert rc == 0
    out = capsys.readouterr().out
    assert "命中 0 处" in out
    copy = p.with_name("fde-v02.redacted.json")
    red = json.loads(copy.read_text(encoding="utf-8"))
    assert PHONE in red["glossary"][0]["meaning"]  # 默认不叠加自定义规则

    # 加 --rules 才脱敏
    rules = _write_rules(tmp_path)
    capsys.readouterr()
    rc = fm.main(["redact", str(p), "--rules", str(rules), "--out", str(copy), "--force"])
    assert rc == 0
    out = capsys.readouterr().out
    assert "已输出脱敏副本" in out and "规则 手机号：1" in out
    assert PHONE not in out
    red2 = json.loads(copy.read_text(encoding="utf-8"))
    assert red2["glossary"][0]["meaning"] == "电话 [已脱敏]"


def test_check_summary_json_no_sensitive_echo(tmp_path, capsys):
    data = _snapshot(
        glossary=[{"term": "联系人", "meaning": f"电话 {PHONE}，目录 /home/alice/work"}],
        data_quirks=[f"员工号 {EMP}"],
    )
    p = _write_snapshot(tmp_path, data)
    rules = _write_rules(tmp_path)
    capsys.readouterr()

    rc = fm.main(["check", str(p), "--strict", "--rules", str(rules), "--summary", "--json"])
    assert rc == 1  # 内置泄漏（内部路径）让 strict 失败
    stdout = capsys.readouterr().out
    for secret in (PHONE, EMP, "/home/alice/work", "alice"):
        assert secret not in stdout

    payload = json.loads(stdout)
    assert payload["ok"] is False
    assert payload["summary"]["schema"] == "fde.memory.redact-summary/v1"
    assert payload["summary"]["rules_hit"]["手机号"] == 1
    assert payload["summary"]["rules_hit"]["员工号"] == 1
    assert payload["summary"]["rules_hit"]["内部路径"] >= 1
    assert payload["summary"]["redacted_count"] == sum(payload["summary"]["rules_hit"].values())
    # 既有校验结果仍在（strict 错误列字段路径，但不含原样本）
    assert any("glossary[0].meaning" in e for e in payload["errors"])


def test_check_summary_without_builtin_leak_passes(tmp_path, capsys):
    data = _snapshot(glossary=[{"term": "联系人", "meaning": f"电话 {PHONE}"}])
    p = _write_snapshot(tmp_path, data)
    rules = _write_rules(tmp_path)
    capsys.readouterr()

    rc = fm.main(["check", str(p), "--strict", "--rules", str(rules), "--summary", "--json"])
    assert rc == 0
    stdout = capsys.readouterr().out
    assert PHONE not in stdout
    payload = json.loads(stdout)
    assert payload["ok"] is True
    assert payload["summary"]["schema"] == "fde.memory.redact-summary/v1"
    assert payload["summary"]["rules_hit"] == {"手机号": 1}
    assert payload["summary"]["redacted_count"] == 1


def test_check_summary_text_mode(tmp_path, capsys):
    data = _snapshot(glossary=[{"term": "联系人", "meaning": f"电话 {PHONE}"}])
    p = _write_snapshot(tmp_path, data)
    rules = _write_rules(tmp_path)
    capsys.readouterr()

    rc = fm.main(["check", str(p), "--rules", str(rules), "--summary"])
    assert rc == 0
    out = capsys.readouterr().out
    assert PHONE not in out
    assert "脱敏摘要：" in out
    assert "fde.memory.redact-summary/v1" in out
    assert "手机号" in out


def test_default_check_output_unchanged(tmp_path, capsys):
    data = _snapshot(glossary=[{"term": "路径", "meaning": "在 /home/alice/work 下"}])
    p = _write_snapshot(tmp_path, data)
    capsys.readouterr()

    rc = fm.main(["check", str(p), "--json"])
    assert rc == 0
    rep = json.loads(capsys.readouterr().out)
    assert "summary" not in rep
    assert set(rep) == {"ok", "strict", "errors", "warnings", "path"}
    assert any("内部路径" in w for w in rep["warnings"])

    # 默认 redact 文本输出与 v0.2 一致（不含规则统计）
    capsys.readouterr()
    rc = fm.main(["redact", str(p)])
    assert rc == 0
    out = capsys.readouterr().out
    assert "命中 1 处" in out
    assert "规则 " not in out
