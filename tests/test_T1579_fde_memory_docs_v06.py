# -*- coding: utf-8 -*-
"""T-1579 验收：LightMem 业务记忆 v0.6 文档 + 样例 + 静态测试。

覆盖：
  * `docs/fde-memory.md` 含 v0.6 七项能力关键词（report、diff 报告、history verify、bundle、
    query --min-score/--limit、rules lint、scan）、输出 schema、错误码与边界；
  * `examples/fde-memory/README.md` 含 v0.6 命令演示；
  * `internal-light.v06.memory.json` 合法 `fde.memory/v1`、无泄漏、五类列表均非空且与 v05 每类都有新增差异，
    复制为规范文件名后 `check --strict` 通过；v0.6 新能力（report / scan / bundle / query 边界）可跑通；
  * 样例不含真实密钥 / token 样式文本与内部信息字面；v0.5 文档关键词不被破坏。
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
V05_MEMORY = EXAMPLES / "internal-light.v05.memory.json"
V06_MEMORY = EXAMPLES / "internal-light.v06.memory.json"

SECRET_PATTERNS = (
    re.compile(r"sk-[A-Za-z0-9]{8,}"),
    re.compile(r"gh[pousr]_[A-Za-z0-9]{16,}"),
    re.compile(r"(?i)\bnsec1[0-9a-z]{20,}\b"),
    re.compile(r"(?i)\b(?:api[_-]?key|secret|password|passwd|token|bearer)\b\s*[:=]\s*\S+"),
)


def _run(capsys, argv) -> tuple:
    capsys.readouterr()
    rc = fm.main(argv)
    out = capsys.readouterr()
    return rc, out


def test_v06_docs_cover_all_new_features_and_boundaries():
    text = DOCS.read_text(encoding="utf-8")
    for keyword in (
        # T-1572 report
        "fde_memory.py report", "--format", "--format md|html", "--redact-builtin",
        "fde.memory.report/v1", "单文件", "内联 CSS", "无外链", "全转义",
        # T-1573 diff 报告
        "fde.memory.diff/v1", "既有 JSON 字段兼容",
        # T-1574 history verify
        "history verify", "--key-file", "fde.memory.history.verify/v1",
        "sha_ok", "mac_checked", "mac_ok", "空态",
        # T-1575 bundle
        "fde_memory.py bundle", "bundle verify", "manifest.json", "sha256",
        "fde.memory.bundle/v1", "不写任何密钥",
        # T-1576 query 边界
        "--min-score", "--limit", "total", "fde.memory.query/v1",
        # T-1577 rules lint
        "rules lint", "fde.redact.rules.lint/v1", "替换串", "重复",
        # T-1578 scan
        "fde_memory.py scan", "fde.memory.scan/v1", "脱敏片段", "绝不输出原文",
        # 样例与边界
        "internal-light.v06.memory.json", "默认行为不变", "离线", "不外发",
    ):
        assert keyword in text, keyword
    assert "exit 2" in text and "exit 1" in text and "exit 0" in text


def test_v06_readme_covers_commands():
    text = README.read_text(encoding="utf-8")
    for needle in (
        "internal-light.v06.memory.json",
        "fde_memory.py report",
        "--format html",
        "--redact-builtin",
        "fde_memory.py diff",
        "history verify",
        "fde.memory.history.verify/v1",
        "fde_memory.py bundle",
        "bundle verify",
        "--min-score",
        "--limit",
        "rules lint",
        "fde_memory.py scan",
        "fde.memory.scan/v1",
    ):
        assert needle in text, needle


def test_v06_sample_valid_strict_and_diffable(tmp_path, capsys):
    assert V06_MEMORY.is_file()
    data = json.loads(V06_MEMORY.read_text(encoding="utf-8"))
    assert data["schema"] == "fde.memory/v1"
    assert data["series"] == "internal-light"
    fm._check_snapshot_shape(data)
    report = fm.check_snapshot(data)
    assert report["ok"] is True
    assert report["errors"] == [] and report["warnings"] == []
    assert fm.find_leaks(data) == []
    for key in ("glossary", "stakeholders", "compliance_redlines", "data_quirks", "history"):
        assert isinstance(data[key], list) and data[key], f"{key} 样例里不该是空数组"

    # 与 v05 每类内容都形成新增差异（v06 是真实增量示意，不是复制）
    base = json.loads(V05_MEMORY.read_text(encoding="utf-8"))
    assert base != data
    diff = fm.diff_snapshots(base, data)
    for key in ("glossary", "stakeholders", "compliance_redlines", "data_quirks", "history"):
        assert base[key] != data[key], f"{key} 应可与 v05 形成 diff"
        assert diff[key]["added"], f"{key} 应有新增条目"
        assert diff[key]["removed"] == []
        assert diff[key]["changed"] == []

    # 复制为规范文件名后，可被 fde_memory check --strict 校验通过
    copy = tmp_path / "internal-light.memory.json"
    copy.write_bytes(V06_MEMORY.read_bytes())
    rc, captured = _run(capsys, ["check", str(copy), "--strict", "--json"])
    assert rc == 0
    out = json.loads(captured.out)
    assert out["ok"] is True
    assert out["errors"] == [] and out["warnings"] == []


def test_v06_sample_works_with_v06_features(tmp_path, capsys):
    # report md/html 跑通
    rc, captured = _run(capsys, ["report", str(V06_MEMORY), "--format", "html"])
    assert rc == 0
    assert "<!DOCTYPE html>" in captured.out and "fde.memory.report/v1" in captured.out

    # scan 默认规则无命中 exit 0
    rc, captured = _run(capsys, ["scan", str(V06_MEMORY), "--json"])
    assert rc == 0
    assert json.loads(captured.out)["ok"] is True

    # bundle + bundle verify 跑通
    bundle = tmp_path / "v06.bundle.zip"
    rc, _captured = _run(capsys, ["bundle", str(V06_MEMORY), "--out", str(bundle), "--json"])
    assert rc == 0
    rc, captured = _run(capsys, ["bundle", "verify", str(bundle), "--json"])
    assert rc == 0
    assert json.loads(captured.out)["ok"] is True

    # query --min-score / --limit 边界
    rc, captured = _run(capsys, ["query", "快照", "--any", "--file", str(V06_MEMORY),
                                 "--min-score", "1", "--limit", "2", "--json"])
    assert rc == 0
    q = json.loads(captured.out)
    assert q["limit"] == 2 and len(q["hits"]) <= 2 and q["total"] >= len(q["hits"])

    # rules lint 对导出规则库通过
    rules_out = tmp_path / "rules.json"
    rc, _ = _run(capsys, ["rules", "export", "--out", str(rules_out), "--library",
                          str(tmp_path / "empty_lib.json"), "--json"])
    assert rc == 0
    rc, captured = _run(capsys, ["rules", "lint", str(rules_out), "--json"])
    assert rc == 0
    assert json.loads(captured.out)["ok"] is True


def test_v06_sample_no_secret_or_internal_text():
    text = V06_MEMORY.read_text(encoding="utf-8")
    for pattern in SECRET_PATTERNS:
        assert not pattern.search(text), f"v06 样例疑似含密钥/token 样式文本：{pattern.pattern}"
    for bad in ("/home/", "/Users/", "/root/", "192.168.", "doubao-win", "skywalk", "C:\\\\"):
        assert bad not in text, f"v06 样例含内部信息字面：{bad}"


def test_v06_docs_do_not_break_v05_keywords():
    docs = DOCS.read_text(encoding="utf-8")
    readme = README.read_text(encoding="utf-8")
    for keyword in (
        "history prune", "history diff", "fde.memory.sig/v1", "HMAC-SHA256",
        "rules export", "rules import", "fde.redact.rules/v1", "--prefer", "--any",
        "history save", "restore", "publish", "--builtin", "HIVE_FDE_MEMORY_HISTORY",
    ):
        assert keyword in docs, keyword
    for needle in (
        "internal-light.v05.memory.json", "internal-light.v04.memory.json",
        "fde_memory.py sign", "fde_memory.py publish", "rules list",
    ):
        assert needle in readme, needle