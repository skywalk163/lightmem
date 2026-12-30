# -*- coding: utf-8 -*-
"""T-1573 验收：`fde_memory diff <file1> <file2> --format md|html [--out FILE] [--json]`。

覆盖：
  * 默认 md 到 stdout 复用既有 diff 语义（新增/删除/修改）；
  * `--format html` 单文件内联 CSS、无外链、全部转义，完全相同快照显示「无变化」；
  * `--out` 写报告文件；`--json` 既有字段（schema/a/b/五字段 added/removed/changed）兼容；
  * 坏输入 exit 2，且 diff 只读不改输入。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


def _base() -> dict:
    data = fm.empty_snapshot("fde-v02", now="2026-12-28T21:00:00+08:00")
    data["glossary"] = [{"term": "MOU", "meaning": "备忘录"}, {"term": "对账日", "meaning": "每月最后一天"}]
    data["stakeholders"] = [{"name": "周明", "role": "研发"}]
    data["compliance_redlines"] = ["红线一"]
    data["data_quirks"] = ["金额按分存储"]
    data["history"] = [{"date": "2026-12-28", "summary": "访谈完成"}]
    return data


def _changed() -> dict:
    data = _base()
    data["glossary"] = [{"term": "MOU", "meaning": "备忘录，立项依据"}, {"term": "立项纸", "meaning": "内部叫法"}]
    data["stakeholders"] = [{"name": "周明", "role": "项目负责人"}, {"name": "王强", "role": "结算专员"}]
    data["compliance_redlines"] = ["红线一", "红线二"]
    data["data_quirks"] = ["金额按分存储", "时区北京时间"]
    data["history"] = [{"date": "2026-12-28", "summary": "访谈完成"}, {"date": "2026-12-29", "summary": "复核通过"}]
    return data


def _write(tmp_path: Path, data: dict, name: str) -> Path:
    p = tmp_path / name
    fm.save_snapshot(p, data)
    return p


def _run(capsys, argv) -> tuple:
    capsys.readouterr()
    rc = fm.main(argv)
    out = capsys.readouterr()
    return rc, out


def test_diff_report_default_md(tmp_path, capsys):
    a = _write(tmp_path, _base(), "a.memory.json")
    b = _write(tmp_path, _changed(), "b.memory.json")
    rc, captured = _run(capsys, ["diff", str(a), str(b)])
    assert rc == 0
    md = captured.out
    assert "MOU：备忘录 → 备忘录，立项依据" in md
    assert "新增" in md and "删除" in md and "修改" in md
    assert "立项纸" in md and "对账日" in md


def test_diff_report_html_inline_escaped(tmp_path, capsys):
    data_a = _base()
    data_a["data_quirks"].append("<script>alert(1)</script> & <b>raw</b>")
    a = _write(tmp_path, data_a, "a.memory.json")
    b = _write(tmp_path, _changed(), "b.memory.json")
    rc, captured = _run(capsys, ["diff", str(a), str(b), "--format", "html"])
    assert rc == 0
    html = captured.out
    assert html.lstrip().startswith("<!DOCTYPE html>")
    assert "<style>" in html
    for bad in ("http://", "https://", "<link", "src=", "href=", "<script>"):
        assert bad not in html.lower(), bad
    assert "&lt;script&gt;alert(1)&lt;/script&gt; &amp; &lt;b&gt;raw&lt;/b&gt;" in html
    assert "新增" in html and "删除" in html and "修改" in html
    assert "a.memory.json" in html and "glossary" in html


def test_diff_report_same_snapshot_html_no_change(tmp_path, capsys):
    a = _write(tmp_path, _base(), "a.memory.json")
    b = _write(tmp_path, _base(), "b.memory.json")
    rc, captured = _run(capsys, ["diff", str(a), str(b), "--format", "html"])
    assert rc == 0
    assert "无变化" in captured.out


def test_diff_report_out_and_json_compatible(tmp_path, capsys):
    a = _write(tmp_path, _base(), "a.memory.json")
    b = _write(tmp_path, _changed(), "b.memory.json")
    out = tmp_path / "reports" / "diff.html"
    rc, captured = _run(capsys, ["diff", str(a), str(b), "--format", "html", "--out", str(out)])
    assert rc == 0
    assert "已生成差异报告" in captured.out
    assert out.is_file() and "<!DOCTYPE html>" in out.read_text(encoding="utf-8")

    rc, captured = _run(capsys, ["diff", str(a), str(b), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["schema"] == "fde.memory.diff/v1"
    assert report["a"] == str(a) and report["b"] == str(b)
    for field in fm.DIFF_FIELDS:
        assert set(report[field]) == {"added", "removed", "changed"}
    assert report["glossary"]["changed"][0]["old"] == "备忘录"


def test_diff_report_bad_input_exit_2_and_read_only(tmp_path, capsys):
    a = _write(tmp_path, _base(), "a.memory.json")
    b = _write(tmp_path, _changed(), "b.memory.json")
    before = (a.read_bytes(), b.read_bytes())
    bad = tmp_path / "bad.memory.json"
    bad.write_text("{oops", encoding="utf-8")
    rc, captured = _run(capsys, ["diff", str(a), str(bad), "--format", "html"])
    assert rc == 2
    assert "拒绝" in captured.err
    rc, _ = _run(capsys, ["diff", str(a), str(b), "--format", "html", "--out", str(tmp_path / "x.html")])
    assert rc == 0
    assert (a.read_bytes(), b.read_bytes()) == before