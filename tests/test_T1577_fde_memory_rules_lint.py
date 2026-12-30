# -*- coding: utf-8 -*-
"""T-1577 验收：`fde_memory rules lint FILE [--json]`。

覆盖：
  * 合法规则库 → ok=true、errors=[]、schema `fde.redact.rules.lint/v1`、exit 0；
  * 坏正则 / 重复名 / 空 name / 空 regex / 坏替换串（非字符串或非法反向引用）→ error exit 1；
  * 旧 schema `fde.memory.redact-rules/v1`（patterns）兼容并给 warning；缺 description / 匹配空串给 warning；
  * 坏 JSON → 报告 ok=false exit 1；文件不存在 → exit 2；lint 不改规则文件字节。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


def _write(tmp_path: Path, payload, name="rules.json") -> Path:
    p = tmp_path / name
    if isinstance(payload, str):
        p.write_text(payload, encoding="utf-8")
    else:
        p.write_text(json.dumps(payload, ensure_ascii=False), encoding="utf-8")
    return p


def _run(capsys, argv) -> tuple:
    capsys.readouterr()
    rc = fm.main(argv)
    out = capsys.readouterr()
    return rc, out


def test_rules_lint_valid_export_ok(tmp_path, capsys):
    p = _write(tmp_path, {
        "schema": "fde.redact.rules/v1",
        "rules": [
            {"name": "phone_cn", "description": "手机号", "regex": r"(?<!\d)1[3-9]\d{9}(?!\d)"},
            {"name": "emp_no", "description": "员工号", "regex": r"EMP-\d{4}",
             "replacement": "[EMP]"},
        ],
    })
    before = p.read_bytes()
    rc, captured = _run(capsys, ["rules", "lint", str(p), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["schema"] == "fde.redact.rules.lint/v1"
    assert report["ok"] is True
    assert report["errors"] == []
    assert p.read_bytes() == before

    rc, captured = _run(capsys, ["rules", "lint", str(p)])
    assert rc == 0
    assert "[OK]" in captured.out


def test_rules_lint_bad_regex_duplicate_and_replacement(tmp_path, capsys):
    p = _write(tmp_path, {
        "schema": "fde.redact.rules/v1",
        "rules": [
            {"name": "bad_re", "description": "坏正则", "regex": "("},
            {"name": "dup", "description": "一", "regex": r"a\d+"},
            {"name": "dup", "description": "二", "regex": r"b\d+"},
            {"name": "", "description": "空名", "regex": r"c"},
            {"name": "empty_re", "description": "空正则", "regex": ""},
            {"name": "bad_repl_type", "description": "替换串类型", "regex": r"d", "replacement": 123},
            {"name": "bad_backref", "description": "非法反向引用", "regex": r"e", "replacement": r"\9"},
        ],
    })
    before = p.read_bytes()
    rc, captured = _run(capsys, ["rules", "lint", str(p), "--json"])
    assert rc == 1
    report = json.loads(captured.out)
    assert report["schema"] == "fde.redact.rules.lint/v1"
    assert report["ok"] is False
    blob = "\n".join(report["errors"])
    assert "无法编译" in blob and "bad_re" in blob
    assert "重复规则名" in blob and "dup" in blob
    assert "name 不能为空" in blob
    assert "regex 不能为空" in blob
    assert "替换串" in blob
    assert p.read_bytes() == before


def test_rules_lint_warnings_and_legacy_schema(tmp_path, capsys):
    p = _write(tmp_path, {
        "schema": "fde.memory.redact-rules/v1",
        "patterns": [
            {"name": "a", "regex": r"x+"},           # 缺 description → warning
            {"name": "b", "description": "空匹配", "regex": r"z*"},  # 可匹配空串 → warning
        ],
    })
    rc, captured = _run(capsys, ["rules", "lint", str(p), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["ok"] is True and report["errors"] == []
    joined = "\n".join(report["warnings"])
    assert "旧 schema" in joined
    assert "description 为空" in joined
    assert "可匹配空串" in joined


def test_rules_lint_bad_json_and_missing_file(tmp_path, capsys):
    bad = _write(tmp_path, "{not json", name="bad.json")
    rc, captured = _run(capsys, ["rules", "lint", str(bad), "--json"])
    assert rc == 1
    report = json.loads(captured.out)
    assert report["schema"] == "fde.redact.rules.lint/v1"
    assert report["ok"] is False and report["errors"]

    rc, captured = _run(capsys, ["rules", "lint", str(tmp_path / "missing.json")])
    assert rc == 2
    assert "拒绝" in captured.err