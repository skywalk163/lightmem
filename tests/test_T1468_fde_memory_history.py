# -*- coding: utf-8 -*-
"""T-1468 验收：`fde_memory history save / list / restore` 快照版本历史。

覆盖：
  * save 两次生成两个快照（同秒自动加 -1 后缀），--json 字段完整；
  * list 按时间升序输出 {snap, at, bytes, sha256, path}；无历史/目录不存在 → 空列表 exit 0；
  * restore 默认 dry-run 不改目标；--apply 写出；同内容 unchanged；不同需 --force；latest 取最新；
  * 非法 snap 报错非零；坏快照不 save；restore 片段匹配与 latest。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


def _snapshot(marker="第一版") -> dict:
    data = fm.empty_snapshot("fde-v02", now="2026-12-28T21:00:00+08:00")
    data["glossary"] = [{"term": "MOU", "meaning": marker}]
    data["stakeholders"] = [{"name": "周明", "role": "内部研发负责人"}]
    data["compliance_redlines"] = ["客户敏感信息不得进入演示环境"]
    data["data_quirks"] = ["金额按分存储，展示需除以 100"]
    data["history"] = [{"date": "2026-12-28", "summary": "发现阶段访谈完成"}]
    return data


def _write(tmp_path: Path, data: dict, name="fde-v02.memory.json") -> Path:
    p = tmp_path / "discovery" / name
    fm.save_snapshot(p, data)
    return p


def _save(tmp_path: Path, snap_file: Path, capsys) -> dict:
    hist = tmp_path / "history"
    rc = fm.main(["history", "save", str(snap_file), "--history-dir", str(hist), "--json"])
    assert rc == 0
    return json.loads(capsys.readouterr().out)


def test_save_twice_creates_two_snapshots_with_fields(tmp_path, capsys):
    src = _write(tmp_path, _snapshot("第一版"))
    first = _save(tmp_path, src, capsys)
    assert set(first) == {"series", "path", "bytes", "sha256", "at"}
    assert first["series"] == "fde-v02"
    assert first["bytes"] == src.stat().st_size
    assert Path(first["path"]).is_file()
    assert Path(first["path"]).parent == tmp_path / "history" / "fde-v02"
    assert Path(first["path"]).name.startswith("20")
    assert Path(first["path"]).name.endswith("Z.json")
    assert first["at"].endswith("Z")

    # 两次保存生成两个快照
    second = _save(tmp_path, src, capsys)
    assert second["path"] != first["path"]
    assert Path(second["path"]).is_file()
    assert len(fm.history_list("fde-v02", history_dir=tmp_path / "history")) == 2


def test_same_second_save_gets_suffix(tmp_path):
    import datetime as dt

    src = _write(tmp_path, _snapshot())
    hist = tmp_path / "history"
    fixed = dt.datetime(2026, 12, 29, 8, 0, 0, tzinfo=dt.timezone.utc)
    first = fm.history_save(src, history_dir=hist, now=fixed)
    second = fm.history_save(src, history_dir=hist, now=fixed)
    assert Path(first["path"]).name == "20261229T080000Z.json"
    assert Path(second["path"]).name == "20261229T080000Z-1.json"
    assert first["at"] == "2026-12-29T08:00:00Z"


def test_list_ascending_fields_and_empty_state(tmp_path, capsys):
    hist = tmp_path / "history"
    # 无历史目录 → 空列表 exit 0
    rc = fm.main(["history", "list", "fde-v02", "--history-dir", str(hist), "--json"])
    assert rc == 0
    assert json.loads(capsys.readouterr().out) == []
    rc = fm.main(["history", "list", "fde-v02", "--history-dir", str(hist)])
    assert rc == 0
    assert "无历史版本" in capsys.readouterr().out

    src = _write(tmp_path, _snapshot())
    fm.main(["history", "save", str(src), "--history-dir", str(hist)])
    capsys.readouterr()
    fm.main(["history", "save", str(src), "--history-dir", str(hist)])
    capsys.readouterr()

    rc = fm.main(["history", "list", "fde-v02", "--history-dir", str(hist), "--json"])
    assert rc == 0
    entries = json.loads(capsys.readouterr().out)
    assert len(entries) == 2
    assert [e["snap"] for e in entries] == sorted(e["snap"] for e in entries)
    for entry in entries:
        assert set(entry) == {"snap", "at", "bytes", "sha256", "path"}
        assert Path(entry["path"]).is_file()
        assert entry["bytes"] == Path(entry["path"]).stat().st_size
        assert len(entry["sha256"]) == 64


def test_restore_dry_run_apply_force_and_unchanged(tmp_path, capsys):
    hist = tmp_path / "history"
    src = _write(tmp_path, _snapshot("旧版本"))
    saved = _save(tmp_path, src, capsys)
    snap = Path(saved["path"]).stem
    out = tmp_path / "restored" / "fde-v02.memory.json"

    # dry-run 不创建目标
    rc = fm.main([
        "history", "restore", "fde-v02", snap,
        "--out", str(out), "--history-dir", str(hist),
    ])
    assert rc == 0
    assert not out.exists()
    text = capsys.readouterr().out
    assert "dry-run" in text and str(out) in text

    # --apply 写出，内容与原快照一致
    rc = fm.main([
        "history", "restore", "fde-v02", snap,
        "--out", str(out), "--apply", "--history-dir", str(hist),
    ])
    assert rc == 0
    assert out.read_bytes() == src.read_bytes()
    assert "已恢复" in capsys.readouterr().out

    # 同内容：--apply 不传 --force 视为 unchanged exit 0
    rc = fm.main([
        "history", "restore", "fde-v02", snap,
        "--out", str(out), "--apply", "--history-dir", str(hist),
    ])
    assert rc == 0
    assert "未变更" in capsys.readouterr().out

    # 目标被改成不同内容：无 --force 报错且目标不变
    out.write_text('{"changed": true}\n', encoding="utf-8")
    rc = fm.main([
        "history", "restore", "fde-v02", snap,
        "--out", str(out), "--apply", "--history-dir", str(hist),
    ])
    assert rc != 0
    assert out.read_text(encoding="utf-8") == '{"changed": true}\n'

    # --apply --force 覆盖
    rc = fm.main([
        "history", "restore", "fde-v02", snap,
        "--out", str(out), "--apply", "--force", "--history-dir", str(hist),
    ])
    assert rc == 0
    assert out.read_bytes() == src.read_bytes()


def test_restore_latest_and_fragment(tmp_path, capsys):
    import datetime as dt

    hist = tmp_path / "history"
    src = _write(tmp_path, _snapshot("旧版本"))
    first = fm.history_save(
        src, history_dir=hist, now=dt.datetime(2026, 12, 29, 8, 0, 0, tzinfo=dt.timezone.utc)
    )
    fm.save_snapshot(src, _snapshot("新版本"))
    second = fm.history_save(
        src, history_dir=hist, now=dt.datetime(2026, 12, 29, 8, 0, 1, tzinfo=dt.timezone.utc)
    )
    assert first["path"] != second["path"]

    out = tmp_path / "latest.json"
    rc = fm.main([
        "history", "restore", "fde-v02", "latest",
        "--out", str(out), "--apply", "--history-dir", str(hist),
    ])
    assert rc == 0
    restored = json.loads(out.read_text(encoding="utf-8"))
    assert restored["glossary"][0]["meaning"] == "新版本"

    # 片段匹配到第一个版本
    frag = Path(first["path"]).stem[:16]
    out2 = tmp_path / "frag.json"
    rc = fm.main([
        "history", "restore", "fde-v02", frag,
        "--out", str(out2), "--apply", "--history-dir", str(hist),
    ])
    assert rc == 0
    assert json.loads(out2.read_text(encoding="utf-8"))["glossary"][0]["meaning"] == "旧版本"


def test_invalid_snap_and_bad_snapshot(tmp_path, capsys):
    hist = tmp_path / "history"
    src = _write(tmp_path, _snapshot())
    _save(tmp_path, src, capsys)
    out = tmp_path / "out.json"
    rc = fm.main([
        "history", "restore", "fde-v02", "not-a-snap",
        "--out", str(out), "--apply", "--history-dir", str(hist),
    ])
    assert rc != 0
    assert not out.exists()

    # 坏快照（schema 不对 / 坏 JSON）不 save
    bad = tmp_path / "bad.memory.json"
    bad.write_text('{"schema": "fde.memory/v0", "series": "fde-v02"}', encoding="utf-8")
    rc = fm.main(["history", "save", str(bad), "--history-dir", str(hist)])
    assert rc != 0

    broken = tmp_path / "broken.memory.json"
    broken.write_text("{not json", encoding="utf-8")
    rc = fm.main(["history", "save", str(broken), "--history-dir", str(hist)])
    assert rc != 0

    entries = fm.history_list("fde-v02", history_dir=hist)
    assert len(entries) == 1


def test_history_dir_env_and_default_path(tmp_path, monkeypatch):
    hist = tmp_path / "env-history"
    monkeypatch.setenv("HIVE_FDE_MEMORY_HISTORY", str(hist))
    assert fm.default_history_dir() == hist
    src = _write(tmp_path, _snapshot())
    report = fm.history_save(src)
    assert Path(report["path"]).parent == hist / "fde-v02"


@pytest.mark.parametrize("series", ["FDE-v02", "bad/series", ""])
def test_invalid_series_rejected(tmp_path, series):
    with pytest.raises(fm.FdeMemoryError):
        fm.history_list(series, history_dir=tmp_path)
