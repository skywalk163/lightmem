# -*- coding: utf-8 -*-
"""T-1469 验收：`fde_memory publish <file> --to <dir>` 原子发布。

覆盖：
  * 首次 publish → written，目标为 <dir>/<series>.memory.json，UTF-8/LF；
  * 再 publish 同内容 → unchanged，不重写；
  * 改源文件后无 --force → exit 1 且目标不变；--force 覆盖；
  * --dry-run 只报告 action=dry_run，不写目标（--force 下亦然）；
  * 目录不存在/不是目录/坏快照/非法 series → exit 1；
  * --json 纯 JSON，字段 {path, action, bytes, sha256}。
"""

from __future__ import annotations

import hashlib
import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


def _snapshot(meaning="备忘录") -> dict:
    data = fm.empty_snapshot("internal-light", now="2026-12-28T21:00:00+08:00")
    data["glossary"] = [{"term": "MOU", "meaning": meaning}]
    data["stakeholders"] = [{"name": "周明", "role": "内部研发负责人"}]
    data["compliance_redlines"] = ["客户敏感信息不得进入演示环境"]
    data["data_quirks"] = ["金额按分存储，展示需除以 100"]
    data["history"] = [{"date": "2026-12-28", "summary": "发现阶段访谈完成"}]
    return data


def _write_source(tmp_path: Path, data: dict, name="internal-light.memory.json") -> Path:
    p = tmp_path / "src" / name
    fm.save_snapshot(p, data)
    return p


def _dest(tmp_path: Path) -> Path:
    d = tmp_path / "view"
    d.mkdir(parents=True, exist_ok=True)
    return d


def _lf(p: Path) -> bytes:
    return p.read_bytes().replace(b"\r\n", b"\n")


def test_publish_written_then_unchanged(tmp_path, capsys):
    src = _write_source(tmp_path, _snapshot("第一版"))
    dest = _dest(tmp_path)
    capsys.readouterr()

    rc = fm.main(["publish", str(src), "--to", str(dest), "--json"])
    assert rc == 0
    report = json.loads(capsys.readouterr().out)
    assert set(report) == {"path", "action", "bytes", "sha256"}
    target = dest / "internal-light.memory.json"
    assert report["path"] == str(target)
    assert report["action"] == "written"
    raw = target.read_bytes()
    assert raw == _lf(src)
    assert b"\r\n" not in raw
    assert report["bytes"] == len(raw)
    assert report["sha256"] == hashlib.sha256(raw).hexdigest()

    rc = fm.main(["publish", str(src), "--to", str(dest), "--json"])
    assert rc == 0
    again = json.loads(capsys.readouterr().out)
    assert again["action"] == "unchanged"
    assert again["sha256"] == report["sha256"]


def test_conflict_without_force_and_force_overwrite(tmp_path, capsys):
    src = _write_source(tmp_path, _snapshot("第一版"))
    dest = _dest(tmp_path)
    assert fm.main(["publish", str(src), "--to", str(dest)]) == 0
    capsys.readouterr()
    target = dest / "internal-light.memory.json"
    first_bytes = target.read_bytes()

    fm.save_snapshot(src, _snapshot("第二版"))
    rc = fm.main(["publish", str(src), "--to", str(dest), "--json"])
    assert rc == 1
    assert target.read_bytes() == first_bytes

    rc = fm.main(["publish", str(src), "--to", str(dest), "--force", "--json"])
    assert rc == 0
    report = json.loads(capsys.readouterr().out)
    assert report["action"] == "written"
    assert target.read_bytes() == _lf(src)
    assert target.read_bytes() != first_bytes


def test_dry_run_does_not_write(tmp_path, capsys):
    src = _write_source(tmp_path, _snapshot())
    dest = _dest(tmp_path)
    capsys.readouterr()

    rc = fm.main(["publish", str(src), "--to", str(dest), "--dry-run", "--json"])
    assert rc == 0
    report = json.loads(capsys.readouterr().out)
    assert report["action"] == "dry_run"
    target = dest / "internal-light.memory.json"
    assert not target.exists()

    # 已存在不同内容 + --dry-run --force：仍不写
    target.write_text("old\n", encoding="utf-8")
    rc = fm.main(["publish", str(src), "--to", str(dest), "--dry-run", "--force", "--json"])
    assert rc == 0
    report = json.loads(capsys.readouterr().out)
    assert report["action"] == "dry_run"
    assert target.read_text(encoding="utf-8") == "old\n"


def test_invalid_dir_and_bad_inputs_exit_1(tmp_path, capsys):
    src = _write_source(tmp_path, _snapshot())

    # 目录不存在
    rc = fm.main(["publish", str(src), "--to", str(tmp_path / "missing")])
    assert rc == 1

    # --to 是文件不是目录
    not_dir = tmp_path / "not-a-dir"
    not_dir.write_text("x", encoding="utf-8")
    rc = fm.main(["publish", str(src), "--to", str(not_dir)])
    assert rc == 1

    # 坏 JSON 快照
    bad = tmp_path / "bad.memory.json"
    bad.write_text("{not json", encoding="utf-8")
    dest = _dest(tmp_path)
    rc = fm.main(["publish", str(bad), "--to", str(dest)])
    assert rc == 1
    assert not (dest / "bad.memory.json").exists()

    # schema 错误
    wrong_schema = tmp_path / "wrong.memory.json"
    wrong_schema.write_text(
        json.dumps({"schema": "fde.memory/v0", "series": "internal-light"}),
        encoding="utf-8",
    )
    rc = fm.main(["publish", str(wrong_schema), "--to", str(dest)])
    assert rc == 1

    # series 非法 slug
    bad_series = tmp_path / "bad-series.memory.json"
    data = _snapshot()
    data["series"] = "Bad_Series"
    bad_series.write_text(json.dumps(data, ensure_ascii=False), encoding="utf-8")
    rc = fm.main(["publish", str(bad_series), "--to", str(dest)])
    assert rc == 1
    assert not (dest / "Bad_Series.memory.json").exists()
    assert sorted(p.name for p in dest.iterdir()) == []


def test_crlf_source_normalized_to_lf(tmp_path, capsys):
    src = tmp_path / "src" / "internal-light.memory.json"
    src.parent.mkdir(parents=True, exist_ok=True)
    text = json.dumps(_snapshot(), ensure_ascii=False, indent=2).replace("\n", "\r\n") + "\r\n"
    src.write_bytes(text.encode("utf-8"))
    dest = _dest(tmp_path)
    rc = fm.main(["publish", str(src), "--to", str(dest), "--json"])
    assert rc == 0
    report = json.loads(capsys.readouterr().out)
    raw = (dest / "internal-light.memory.json").read_bytes()
    assert b"\r\n" not in raw
    assert report["bytes"] == len(raw)
    assert report["sha256"] == hashlib.sha256(raw).hexdigest()
    # 源文件不被修改
    assert b"\r\n" in src.read_bytes()
