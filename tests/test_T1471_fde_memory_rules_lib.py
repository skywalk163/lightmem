# -*- coding: utf-8 -*-
"""T-1471 验收：内置脱敏规则库 + `rules list` + `redact --builtin`。

覆盖：
  * builtin_redact_patterns() ≥6 条（phone_cn/email/id_card_cn/bank_card/private_ip/url_token），
    每条含 name/description/regex 且 regex 可编译；
  * `rules list --json` 输出 `fde.memory.rules/v1` 结构；文本模式列出规则；
  * 每条内置规则至少一正例命中并替换为 `[已脱敏]`，--json 含 rules_hit 计数且不含原文；
  * 普通业务文本不误伤（rules_hit 为空、无 [已脱敏]）；
  * 未知内置规则名报错非零且不写副本；
  * `--builtin` 与 `--rules` 叠加；不传 `--builtin` 默认行为不变；
  * `check --builtin ... --summary` 叠加且摘要不回显原文。
"""

from __future__ import annotations

import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402

REQUIRED_RULES = {
    "phone_cn",
    "email",
    "id_card_cn",
    "bank_card",
    "private_ip",
    "url_token",
}

# (规则名, 假样本, 必须消失的敏感核心)
POSITIVE_CASES = [
    ("phone_cn", "13900001111", "13900001111"),
    ("email", "fan.li@example.test", "fan.li@example.test"),
    ("id_card_cn", "110101199003071234", "110101199003071234"),
    ("bank_card", "6222 0212 3456 7890", "6222 0212 3456 7890"),
    ("private_ip", "192.168.1.10", "192.168.1.10"),
    ("url_token", "https://example.test/api?token=FAKE_TOKEN_ABC123", "FAKE_TOKEN_ABC123"),
]


def _snapshot(meaning: str, extra_glossary=None) -> dict:
    data = fm.empty_snapshot("fde-v02", now="2026-12-28T21:00:00+08:00")
    data["glossary"] = [{"term": "示例", "meaning": meaning}]
    if extra_glossary:
        data["glossary"].extend(extra_glossary)
    data["stakeholders"] = [{"name": "周明", "role": "内部研发负责人"}]
    data["compliance_redlines"] = ["客户敏感信息不得进入演示环境"]
    data["data_quirks"] = ["金额按分存储，展示需除以 100"]
    data["history"] = [{"date": "2026-12-28", "summary": "发现阶段访谈完成"}]
    return data


def _write(tmp_path: Path, data: dict, name="fde-v02.memory.json") -> Path:
    p = tmp_path / "discovery" / name
    fm.save_snapshot(p, data)
    return p


def _write_rules(tmp_path: Path) -> Path:
    p = tmp_path / "custom-rules.json"
    p.write_text(
        json.dumps(
            {
                "schema": "fde.memory.redact-rules/v1",
                "patterns": [{"name": "员工号", "regex": r"EMP-\d{4}"}],
            },
            ensure_ascii=False,
            indent=2,
        ),
        encoding="utf-8",
    )
    return p


def test_builtin_redact_patterns_structure_and_compile():
    rules = fm.builtin_redact_patterns()
    assert len(rules) >= 6
    names = {r["name"] for r in rules}
    assert REQUIRED_RULES <= names
    for rule in rules:
        assert set(rule) == {"name", "description", "regex"}
        assert isinstance(rule["name"], str) and rule["name"]
        assert isinstance(rule["description"], str) and rule["description"]
        assert isinstance(rule["regex"], str) and rule["regex"]
        re.compile(rule["regex"])  # 可编译，不抛异常
    # 返回副本，外部修改不影响下次调用
    rules[0]["name"] = "mutated"
    assert fm.builtin_redact_patterns()[0]["name"] != "mutated"


def test_rules_list_json_and_text(capsys):
    rc = fm.main(["rules", "list", "--json"])
    assert rc == 0
    payload = json.loads(capsys.readouterr().out)
    assert set(payload) == {"schema", "rules"}
    assert payload["schema"] == "fde.memory.rules/v1"
    names = {r["name"] for r in payload["rules"]}
    assert REQUIRED_RULES <= names
    for rule in payload["rules"]:
        assert set(rule) == {"name", "description", "regex"}

    rc = fm.main(["rules", "list"])
    assert rc == 0
    text = capsys.readouterr().out
    for name in REQUIRED_RULES:
        assert name in text


def test_each_builtin_rule_hits_and_redacts(tmp_path, capsys):
    for name, sample, secret in POSITIVE_CASES:
        src = _write(tmp_path, _snapshot(f"联系信息：{sample} 仅演示用"), name=f"{name}.memory.json")
        # 文件名不匹配 series 也没关系：redact 只 load_snapshot（不强制文件名）
        out = tmp_path / f"{name}.redacted.json"
        capsys.readouterr()
        rc = fm.main([
            "redact", str(src), "--builtin", name, "--out", str(out), "--json",
        ])
        assert rc == 0, name
        stdout = capsys.readouterr().out
        summary = json.loads(stdout)
        assert summary["schema"] == "fde.memory.redact-summary/v1"
        assert summary["rules_hit"].get(name, 0) >= 1, (name, summary)
        assert secret not in stdout
        text = out.read_text(encoding="utf-8")
        assert fm.REDACTED in text
        assert secret not in text


def test_plain_business_text_not_misredacted(tmp_path, capsys):
    src = _write(
        tmp_path,
        _snapshot("业务方约定每月最后一个工作日对账，金额按分存储，编号 20261228。"),
    )
    out = tmp_path / "plain.redacted.json"
    all_names = "phone_cn,email,id_card_cn,bank_card,private_ip,url_token"
    rc = fm.main(["redact", str(src), "--builtin", all_names, "--out", str(out), "--json"])
    assert rc == 0
    summary = json.loads(capsys.readouterr().out)
    assert summary["rules_hit"] == {}
    assert summary["redacted_count"] == 0
    text = out.read_text(encoding="utf-8")
    assert fm.REDACTED not in text
    assert "每月最后一个工作日对账" in text


def test_unknown_builtin_rule_rejected(tmp_path, capsys):
    src = _write(tmp_path, _snapshot("联系 13900001111"))
    out = tmp_path / "out.json"
    rc = fm.main([
        "redact", str(src), "--builtin", "phone_cn,no_such_rule", "--out", str(out), "--json",
    ])
    assert rc != 0
    assert not out.exists()
    err = capsys.readouterr().err
    assert "no_such_rule" in err


def test_builtin_stacks_with_custom_rules(tmp_path, capsys):
    src = _write(tmp_path, _snapshot("电话 13900001111，员工号 EMP-1234"))
    rules = _write_rules(tmp_path)
    out = tmp_path / "stacked.json"
    rc = fm.main([
        "redact", str(src), "--builtin", "phone_cn", "--rules", str(rules),
        "--out", str(out), "--json",
    ])
    assert rc == 0
    summary = json.loads(capsys.readouterr().out)
    assert summary["rules_hit"].get("phone_cn") == 1
    assert summary["rules_hit"].get("员工号") == 1
    assert summary["redacted_count"] >= 2
    text = out.read_text(encoding="utf-8")
    assert "13900001111" not in text and "EMP-1234" not in text
    assert text.count(fm.REDACTED) >= 2


def test_default_behavior_unchanged_without_builtin(tmp_path, capsys):
    src = _write(tmp_path, _snapshot("电话 13900001111，普通业务描述"))
    out = tmp_path / "default.json"
    rc = fm.main(["redact", str(src), "--out", str(out), "--json"])
    assert rc == 0
    summary = json.loads(capsys.readouterr().out)
    assert "phone_cn" not in summary["rules_hit"]
    text = out.read_text(encoding="utf-8")
    # 默认规则不脱敏手机号（内置规则必须显式启用）
    assert "13900001111" in text
    assert fm.REDACTED not in text


def test_check_builtin_summary_and_strict(tmp_path, capsys):
    src = _write(tmp_path, _snapshot("邮箱 fan.li@example.test 仅演示"))
    # 非 strict：命中记为 warning，exit 0
    rc = fm.main(["check", str(src), "--builtin", "email", "--summary", "--json"])
    assert rc == 0
    report = json.loads(capsys.readouterr().out)
    assert any("email" in w for w in report["warnings"])
    assert report["summary"]["rules_hit"].get("email", 0) >= 1

    # strict + summary：失败 exit 1，摘要与报告都不回显原文邮箱
    capsys.readouterr()
    rc = fm.main(["check", str(src), "--builtin", "email", "--strict", "--summary", "--json"])
    assert rc == 1
    out = capsys.readouterr().out
    report = json.loads(out)
    assert report["ok"] is False
    assert any("email" in e for e in report["errors"])
    assert report["summary"]["rules_hit"].get("email", 0) >= 1
    assert "fan.li@example.test" not in out

    # 未知内置规则名
    rc = fm.main(["check", str(src), "--builtin", "bogus"])
    assert rc != 0
