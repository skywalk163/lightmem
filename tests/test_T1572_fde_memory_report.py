# -*- coding: utf-8 -*-
"""T-1572 验收：`fde_memory report <file> --format md|html [--out FILE] [--redact-builtin ...] [--json]`。

覆盖：
  * Markdown 报告含五类内容与 `fde.memory.report/v1` schema 标识；
  * HTML 单文件：内联 `<style>`、无外链（无 http(s):// / <link / src= / href=）、全部转义；
  * `--out` 写文件（不打印全文）；`--json` 报告含 schema/series/format/bytes/sha256/content；
  * `--redact-builtin phone_cn,email` 脱敏后再渲染（输出不含原手机号/邮箱）；
  * 坏快照 / 未知内置规则 → exit 2。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


def _snapshot() -> dict:
    data = fm.empty_snapshot("fde-v02", now="2026-12-30T09:00:00+08:00")
    data["glossary"] = [
        {"term": "MOU", "meaning": "备忘录，客户内部立项依据"},
        {"term": "对账日", "meaning": "每月最后一个工作日"},
    ]
    data["stakeholders"] = [{"name": "周明", "role": "内部研发负责人"}]
    data["compliance_redlines"] = ["客户敏感信息不得进入演示环境"]
    data["data_quirks"] = ["金额按分存储，展示需除以 100"]
    data["history"] = [{"date": "2026-12-29", "summary": "发现阶段访谈完成"}]
    return data


def _write(tmp_path: Path, data=None, name="fde-v02.memory.json") -> Path:
    p = tmp_path / "discovery" / name
    fm.save_snapshot(p, data or _snapshot())
    return p


def _run(capsys, argv) -> tuple:
    capsys.readouterr()
    rc = fm.main(argv)
    out = capsys.readouterr()
    return rc, out


def test_report_markdown_sections(tmp_path, capsys):
    p = _write(tmp_path)
    rc, captured = _run(capsys, ["report", str(p)])
    assert rc == 0
    md = captured.out
    assert "fde.memory.report/v1" in md
    for needle in (
        "业务记忆快照报告：fde-v02",
        "业务术语", "MOU", "备忘录，客户内部立项依据",
        "干系人", "周明", "内部研发负责人",
        "合规红线", "客户敏感信息不得进入演示环境",
        "数据 quirks", "金额按分存储，展示需除以 100",
        "历史摘要", "2026-12-29", "发现阶段访谈完成",
    ):
        assert needle in md, needle


def test_report_html_inline_css_no_external_and_escaped(tmp_path, capsys):
    data = _snapshot()
    data["glossary"].append({"term": "<script>alert(1)</script>", "meaning": "A&B <b>x</b> \"q\""})
    p = _write(tmp_path, data)
    rc, captured = _run(capsys, ["report", str(p), "--format", "html"])
    assert rc == 0
    html = captured.out
    assert html.lstrip().startswith("<!DOCTYPE html>")
    assert "<style>" in html and "<style type=" not in html
    for bad in ("http://", "https://", "<link", "src=", "href=", "<script>"):
        assert bad not in html.lower(), bad
    assert "&lt;script&gt;alert(1)&lt;/script&gt;" in html
    assert "A&amp;B &lt;b&gt;x&lt;/b&gt; &quot;q&quot;" in html
    assert "fde.memory.report/v1" in html
    assert "周明" in html and "发现阶段访谈完成" in html


def test_report_out_file_and_json(tmp_path, capsys):
    p = _write(tmp_path)
    out = tmp_path / "out" / "report.html"
    rc, captured = _run(capsys, ["report", str(p), "--format", "html", "--out", str(out), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["schema"] == "fde.memory.report/v1"
    assert report["series"] == "fde-v02"
    assert report["format"] == "html"
    assert report["out"] == str(out)
    assert report["content"].encode("utf-8") == out.read_bytes()
    assert report["bytes"] == out.stat().st_size
    assert len(report["sha256"]) == 64

    # 非 --json 且给了 --out：打印确认信息而非整份报告
    out2 = tmp_path / "out" / "report.md"
    rc, captured = _run(capsys, ["report", str(p), "--out", str(out2)])
    assert rc == 0
    assert "已生成报告" in captured.out and "# 业务记忆快照报告" not in captured.out
    assert out2.read_text(encoding="utf-8").startswith("# 业务记忆快照报告：fde-v02")


def test_report_redact_builtin(tmp_path, capsys):
    data = _snapshot()
    data["data_quirks"].append("联系人手机 13900001111，邮箱 fan.li@example.test")
    p = _write(tmp_path, data)
    rc, captured = _run(capsys, ["report", str(p), "--format", "html",
                                 "--redact-builtin", "phone_cn,email"])
    assert rc == 0
    html = captured.out
    assert "13900001111" not in html
    assert "fan.li@example.test" not in html
    assert fm.REDACTED in html

    # 未知内置规则名 → exit 2
    rc, captured = _run(capsys, ["report", str(p), "--redact-builtin", "no_such_rule"])
    assert rc == 2
    assert "拒绝" in captured.err


def test_report_bad_snapshot_exit_2(tmp_path, capsys):
    bad = tmp_path / "bad.memory.json"
    bad.write_text("{not json", encoding="utf-8")
    rc, captured = _run(capsys, ["report", str(bad)])
    assert rc == 2
    assert "拒绝" in captured.err

    wrong = _snapshot()
    wrong["schema"] = "fde.memory/v9"
    p = tmp_path / "wrong.memory.json"
    p.write_text(json.dumps(wrong, ensure_ascii=False), encoding="utf-8")
    rc, captured = _run(capsys, ["report", str(p), "--format", "html"])
    assert rc == 2

    rc, captured = _run(capsys, ["report", str(tmp_path / "missing.memory.json")])
    assert rc == 2