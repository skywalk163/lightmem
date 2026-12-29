# -*- coding: utf-8 -*-
"""T-1439 验收：lightmem 业务记忆 v0.3 文档 + 样例 + 静态测试（纯静态）。

覆盖：
  * `docs/fde-memory.md` 含 v0.3 章节与关键词 / 输出 schema / 边界；
  * `examples/fde-memory/README.md` 含 v0.3 示例命令；
  * `internal-light.v03.memory.json` 为合法 `fde.memory/v1`（字段合法、无泄漏），
    且与既有 `internal-light.memory.json` 存在差异（可形成 diff）；
  * `redact-rules.sample.json` 为合法 `fde.memory.redact-rules/v1`，regex 可编译；
  * 样例不含真实密钥 / token 样式文本。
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
BASE_MEMORY = EXAMPLES / "internal-light.memory.json"
V03_MEMORY = EXAMPLES / "internal-light.v03.memory.json"
RULES_SAMPLE = EXAMPLES / "redact-rules.sample.json"

SECRET_PATTERNS = (
    re.compile(r"sk-[A-Za-z0-9]{8,}"),
    re.compile(r"gh[pousr]_[A-Za-z0-9]{16,}"),
    re.compile(r"(?i)\bnsec1[0-9a-z]{20,}\b"),
    re.compile(r"(?i)\b(?:api[_-]?key|secret|password|passwd|token|bearer)\b\s*[:=]\s*\S+"),
)


def test_new_sample_files_exist():
    assert DOCS.is_file()
    assert README.is_file()
    assert BASE_MEMORY.is_file()
    assert V03_MEMORY.is_file()
    assert RULES_SAMPLE.is_file()


def test_v03_memory_sample_is_valid_and_diffable():
    data = json.loads(V03_MEMORY.read_text(encoding="utf-8"))
    assert data["schema"] == "fde.memory/v1"
    assert data["series"] == "internal-light"
    fm._check_snapshot_shape(data)
    report = fm.check_snapshot(data)
    assert report["ok"] is True
    assert report["errors"] == [] and report["warnings"] == []
    assert fm.find_leaks(data) == []
    for key in ("glossary", "stakeholders", "compliance_redlines", "data_quirks", "history"):
        assert isinstance(data[key], list) and data[key], f"{key} 样例里不该是空数组"

    base = json.loads(BASE_MEMORY.read_text(encoding="utf-8"))
    assert base["schema"] == data["schema"] == "fde.memory/v1"
    assert base != data
    for key in ("glossary", "stakeholders", "compliance_redlines", "data_quirks", "history"):
        assert base[key] != data[key], f"{key} 应可形成 diff"


def test_rules_sample_is_valid():
    data = json.loads(RULES_SAMPLE.read_text(encoding="utf-8"))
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
    assert "手机号" in names


def test_docs_cover_v03_keywords_and_schemas():
    text = DOCS.read_text(encoding="utf-8")
    for keyword in ("diff", "--merge", "query", "--rules", "--summary"):
        assert keyword in text, keyword
    for schema in (
        "fde.memory.diff/v1",
        "fde.memory.query/v1",
        "fde.memory.redact-rules/v1",
        "fde.memory.redact-summary/v1",
    ):
        assert schema in text, schema
    for word in ("离线", "不编造", "不回显"):
        assert word in text, word


def test_readme_covers_v03_commands():
    text = README.read_text(encoding="utf-8")
    for needle in (
        "fde_memory.py diff",
        "fde_memory.py query",
        "--merge",
        "--rules",
        "--summary",
        "internal-light.v03.memory.json",
        "redact-rules.sample.json",
    ):
        assert needle in text, needle


def test_samples_contain_no_secret_like_text():
    for path in (V03_MEMORY, RULES_SAMPLE):
        text = path.read_text(encoding="utf-8")
        for pattern in SECRET_PATTERNS:
            assert not pattern.search(text), f"{path.name} 疑似含密钥/token 样式文本：{pattern.pattern}"
        # 样例不夹带内部路径 / 内网地址 / 内部机器名
        for bad in ("/home/", "/Users/", "/root/", "192.168.", "doubao-win", "skywalk"):
            assert bad not in text, f"{path.name} 含内部信息字面：{bad}"
