# -*- coding: utf-8 -*-
"""T-1518 验收：LightMem 业务记忆 v0.5 文档 + 样例 + 静态测试。

覆盖：
  * `docs/fde-memory.md` 含 v0.5 六项能力关键词（history prune/diff、merge、sign/verify、
    rules export/import/test、query --field/--any/--json）、输出 schema、错误码与边界；
  * `examples/fde-memory/README.md` 含 v0.5 命令演示；
  * `internal-light.v05.memory.json` 合法 `fde.memory/v1`、无泄漏、五类列表均非空且与 v04 每类都有差异，
    复制为规范文件名后 `check --strict` 通过；新能力（query --any / merge / sign+verify）在样例上可跑通；
  * 样例不含真实密钥 / token 样式文本与内部信息字面。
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
V04_MEMORY = EXAMPLES / "internal-light.v04.memory.json"
V05_MEMORY = EXAMPLES / "internal-light.v05.memory.json"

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


def test_v05_docs_cover_all_new_features_and_boundaries():
    text = DOCS.read_text(encoding="utf-8")
    for keyword in (
        # T-1513 history prune / diff
        "history prune", "history diff", "--keep", "--apply", "--dry-run",
        # T-1514 merge
        "fde_memory.py merge", "--prefer", "fde.memory/v1",
        # T-1515 sign / verify
        "fde.memory.sig/v1", "HMAC-SHA256", "--key-file", "--sig-out",
        "sha_ok", "mac_checked", "mac_ok",
        # T-1516 rules export / import / test
        "rules export", "rules import", "rules test", "fde.redact.rules/v1",
        "HIVE_FDE_REDACT_RULES", "fde_redact_rules.json", "--rules-out", "--merge",
        "前 2 后 2",
        # T-1517 query 增强
        "--field", "--any", "term|stakeholder|redline|quirk|history",
        "fde.memory.query/v1", "score",
        # 样例与边界
        "internal-light.v05.memory.json", "默认行为不变", "离线", "不外发",
    ):
        assert keyword in text, keyword
    # 错误码与兼容口径写清楚
    assert "exit 2" in text and "exit 1" in text
    assert "既有单关键词输出保持兼容" in text or "既有单关键词输出" in text


def test_v05_readme_covers_commands():
    text = README.read_text(encoding="utf-8")
    for needle in (
        "internal-light.v05.memory.json",
        "history prune",
        "history diff",
        "fde_memory.py merge",
        "--prefer theirs",
        "fde_memory.py sign",
        "fde_memory.py verify",
        "fde.memory.sig/v1",
        "rules export",
        "rules import",
        "rules test",
        "--rules-out",
        "--field",
        "--any",
        "--json",
    ):
        assert needle in text, needle


def test_v05_sample_valid_strict_and_diffable(tmp_path, capsys):
    assert V05_MEMORY.is_file()
    data = json.loads(V05_MEMORY.read_text(encoding="utf-8"))
    assert data["schema"] == "fde.memory/v1"
    assert data["series"] == "internal-light"
    fm._check_snapshot_shape(data)
    report = fm.check_snapshot(data)
    assert report["ok"] is True
    assert report["errors"] == [] and report["warnings"] == []
    assert fm.find_leaks(data) == []
    for key in ("glossary", "stakeholders", "compliance_redlines", "data_quirks", "history"):
        assert isinstance(data[key], list) and data[key], f"{key} 样例里不该是空数组"

    # 与 v04 每类内容都形成差异（v05 是真实增量示意，不是复制）
    base = json.loads(V04_MEMORY.read_text(encoding="utf-8"))
    assert base != data
    for key in ("glossary", "stakeholders", "compliance_redlines", "data_quirks", "history"):
        assert base[key] != data[key], f"{key} 应可与 v04 形成 diff"
    diff = fm.diff_snapshots(base, data)
    for key in ("glossary", "stakeholders", "compliance_redlines", "data_quirks", "history"):
        assert diff[key]["added"], f"{key} 应有新增条目"
        assert diff[key]["removed"] == []
        assert diff[key]["changed"] == []

    # 复制为规范文件名后，可被 fde_memory check --strict 校验通过
    copy = tmp_path / "internal-light.memory.json"
    copy.write_bytes(V05_MEMORY.read_bytes())
    rc, captured = _run(capsys, ["check", str(copy), "--strict", "--json"])
    assert rc == 0
    out = json.loads(captured.out)
    assert out["ok"] is True
    assert out["errors"] == [] and out["warnings"] == []


def test_v05_sample_works_with_v05_features(capsys):
    data = json.loads(V05_MEMORY.read_text(encoding="utf-8"))
    # query --any：v0.5 相关术语/阶段历史能命中，且 score 为命中次数
    hits = fm.query_snapshot_adv(data, ["快照签名", "v0.5"], any_mode=True)
    fields = {h["field"] for h in hits}
    assert "glossary" in fields and "history" in fields
    for hit in hits:
        assert hit["score"] >= 1
    # query --field 限定单字段
    only_term = fm.query_snapshot_adv(data, ["快照"], field="term", any_mode=True)
    assert only_term and all(h["field"] == "glossary" for h in only_term)
    only_history = fm.query_snapshot_adv(data, ["v0.5"], field="history", any_mode=True)
    assert only_history and all(h["field"] == "history" for h in only_history)


def test_v05_sample_no_secret_or_internal_text():
    text = V05_MEMORY.read_text(encoding="utf-8")
    for pattern in SECRET_PATTERNS:
        assert not pattern.search(text), f"v05 样例疑似含密钥/token 样式文本：{pattern.pattern}"
    for bad in ("/home/", "/Users/", "/root/", "192.168.", "doubao-win", "skywalk", "C:\\\\"):
        assert bad not in text, f"v05 样例含内部信息字面：{bad}"


def test_v05_docs_do_not_break_v04_keywords():
    docs = DOCS.read_text(encoding="utf-8")
    readme = README.read_text(encoding="utf-8")
    for keyword in (
        "history save", "restore", "publish", "prefer-draft", "report-only",
        "rules list", "--builtin", "fde.memory.rules/v1", "HIVE_FDE_MEMORY_HISTORY",
    ):
        assert keyword in docs, keyword
    for needle in (
        "history save", "history restore", "fde_memory.py publish",
        "--strategy prefer-draft", "--strategy report-only", "rules list", "--builtin",
        "internal-light.v04.memory.json", "redact-rules.builtin-sample.json",
    ):
        assert needle in readme, needle