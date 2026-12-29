# -*- coding: utf-8 -*-
"""T-1472 验收：LightMem 业务记忆 v0.4 文档 + 样例 + 静态测试。

覆盖：
  * `docs/fde-memory.md` 含 v0.4 关键词（history save / restore / publish /
    prefer-draft / report-only / rules list / --builtin）、输出 schema 与边界；
  * `examples/fde-memory/README.md` 含 v0.4 命令演示；
  * `internal-light.v04.memory.json` 合法 `fde.memory/v1`、无泄漏、可与 v03 形成 diff，
    复制为规范文件名后可被 `fde_memory check --strict` 校验通过；
  * `redact-rules.builtin-sample.json` 为合法 `fde.memory.redact-rules/v1` 且 regex 可编译；
  * 新增样例不含真实密钥 / token 样式文本与内部信息字面。
"""

from __future__ import annotations

import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402

DOCS = ROOT / "docs" / "fde-memory.md"
EXAMPLES = ROOT / "examples" / "fde-memory"
README = EXAMPLES / "README.md"
V03_MEMORY = EXAMPLES / "internal-light.v03.memory.json"
V04_MEMORY = EXAMPLES / "internal-light.v04.memory.json"
BUILTIN_RULES_SAMPLE = EXAMPLES / "redact-rules.builtin-sample.json"

SECRET_PATTERNS = (
    re.compile(r"sk-[A-Za-z0-9]{8,}"),
    re.compile(r"gh[pousr]_[A-Za-z0-9]{16,}"),
    re.compile(r"(?i)\bnsec1[0-9a-z]{20,}\b"),
    re.compile(r"(?i)\b(?:api[_-]?key|secret|password|passwd|token|bearer)\b\s*[:=]\s*\S+"),
)


def test_v04_docs_cover_keywords_schemas_and_boundaries():
    text = DOCS.read_text(encoding="utf-8")
    for keyword in (
        "history save",
        "restore",
        "publish",
        "prefer-draft",
        "report-only",
        "rules list",
        "--builtin",
        "fde.memory.rules/v1",
        "HIVE_FDE_MEMORY_HISTORY",
    ):
        assert keyword in text, keyword
    for word in ("默认行为不变", "离线", "不外发"):
        assert word in text, word


def test_readme_covers_v04_commands():
    text = README.read_text(encoding="utf-8")
    for needle in (
        "history save",
        "history restore",
        "fde_memory.py publish",
        "--strategy prefer-draft",
        "--strategy report-only",
        "rules list",
        "--builtin",
        "internal-light.v04.memory.json",
        "redact-rules.builtin-sample.json",
    ):
        assert needle in text, needle


def test_v04_memory_sample_valid_and_diffable(tmp_path, capsys):
    assert V04_MEMORY.is_file()
    data = json.loads(V04_MEMORY.read_text(encoding="utf-8"))
    assert data["schema"] == "fde.memory/v1"
    assert data["series"] == "internal-light"
    fm._check_snapshot_shape(data)
    report = fm.check_snapshot(data)
    assert report["ok"] is True
    assert report["errors"] == [] and report["warnings"] == []
    assert fm.find_leaks(data) == []
    for key in ("glossary", "stakeholders", "compliance_redlines", "data_quirks", "history"):
        assert isinstance(data[key], list) and data[key], f"{key} 样例里不该是空数组"

    base = json.loads(V03_MEMORY.read_text(encoding="utf-8"))
    assert base != data
    for key in ("glossary", "stakeholders", "compliance_redlines", "data_quirks", "history"):
        assert base[key] != data[key], f"{key} 应可与 v03 形成 diff"

    # 复制为规范文件名后，可被 fde_memory check --strict 校验通过
    canonical = tmp_path / "internal-light.memory.json"
    canonical.write_bytes(V04_MEMORY.read_bytes())
    capsys.readouterr()
    rc = fm.main(["check", str(canonical), "--strict", "--json"])
    assert rc == 0
    out = json.loads(capsys.readouterr().out)
    assert out["ok"] is True
    assert out["errors"] == [] and out["warnings"] == []


def test_builtin_rules_sample_is_valid():
    assert BUILTIN_RULES_SAMPLE.is_file()
    data = json.loads(BUILTIN_RULES_SAMPLE.read_text(encoding="utf-8"))
    assert data["schema"] == "fde.memory.redact-rules/v1"
    patterns = data["patterns"]
    assert isinstance(patterns, list) and patterns
    names = []
    for item in patterns:
        assert isinstance(item, dict)
        assert isinstance(item.get("name"), str) and item["name"].strip()
        assert isinstance(item.get("regex"), str) and item["regex"]
        re.compile(item["regex"])  # 必须可编译
        names.append(item["name"].strip())
    assert len(names) == len(set(names))
    rules = fm.load_redact_rules(BUILTIN_RULES_SAMPLE)
    assert [name for name, _ in rules] == names


def test_new_samples_contain_no_secret_like_text():
    for path in (V04_MEMORY, BUILTIN_RULES_SAMPLE):
        text = path.read_text(encoding="utf-8")
        for pattern in SECRET_PATTERNS:
            assert not pattern.search(text), f"{path.name} 疑似含密钥/token 样式文本：{pattern.pattern}"
        for bad in ("/home/", "/Users/", "/root/", "192.168.", "doubao-win", "skywalk"):
            assert bad not in text, f"{path.name} 含内部信息字面：{bad}"
