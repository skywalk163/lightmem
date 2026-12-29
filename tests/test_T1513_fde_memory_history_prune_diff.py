# -*- coding: utf-8 -*-
"""T-1513 验收：`fde_memory history prune --keep N` + `history diff <ts1> <ts2>`。

覆盖：
  * prune 默认 dry-run：不改文件，输出 kept/deleted 列表（保留最新 N 个）；
  * prune --apply：实际删除旧版本并输出删除数；保留版本仍可按 list 查到；
  * prune 边界：keep 大于总数 → 不删；N<=0 报错 exit 2；--apply 与 --dry-run 互斥；
  * 坏历史目录（历史目录是文件 / 系列目录是文件 / 含无法识别条目）如实报错且不删任何文件；
  * 无历史时 prune 空态 exit 0；
  * history diff：读取两版快照复用 diff 语义输出 added/removed/changed（--json 与文本）；
    相同版本 → 无变化；时间戳不存在 → 报错非零。
"""

from __future__ import annotations

import datetime as dt
import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


def _snapshot(version: int) -> dict:
    data = fm.empty_snapshot("fde-v02", now="2026-12-28T21:00:00+08:00")
    data["glossary"] = [
        {"term": "MOU", "meaning": f"备忘录（第 {version} 版）"},
    ]
    if version >= 2:
        data["glossary"].append({"term": "对账日", "meaning": "每月最后一个工作日"})
    data["stakeholders"] = [{"name": "周明", "role": "内部研发负责人"}]
    data["compliance_redlines"] = [
        "客户敏感信息不得进入演示环境",
    ]
    if version == 1:
        data["compliance_redlines"].append("旧版临时红线（第 2 版删除）")
    data["data_quirks"] = ["金额按分存储，展示需除以 100"]
    if version >= 2:
        data["data_quirks"].append("账单按自然月切分")
    data["history"] = [{"date": f"2026-12-2{version}", "summary": f"第 {version} 版阶段摘要"}]
    return data


def _make_history(tmp_path: Path, versions: int = 3) -> tuple:
    """写入 versions 个递增时间戳的历史版本，返回 (history_dir, [snap 名...])。"""
    hist = tmp_path / "history"
    src = tmp_path / "discovery" / "fde-v02.memory.json"
    snaps = []
    for index in range(versions):
        fm.save_snapshot(src, _snapshot(index + 1))
        stamp = dt.datetime(2026, 12, 29, 8, 0, index, tzinfo=dt.timezone.utc)
        report = fm.history_save(src, history_dir=hist, now=stamp)
        snaps.append(Path(report["path"]).stem)
    return hist, snaps


def _run(capsys, argv) -> tuple:
    capsys.readouterr()
    rc = fm.main(argv)
    out = capsys.readouterr()
    return rc, out


def test_prune_default_dry_run_keeps_files(tmp_path, capsys):
    hist, snaps = _make_history(tmp_path, 5)
    rc, out = _run(capsys, ["history", "prune", "fde-v02", "--keep", "2",
                            "--history-dir", str(hist), "--json"])
    assert rc == 0
    report = json.loads(out.out)
    assert report["series"] == "fde-v02"
    assert report["keep"] == 2 and report["total"] == 5
    assert report["apply"] is False and report["dry_run"] is True
    assert report["kept"] == snaps[-2:]
    assert report["deleted"] == snaps[:3]
    assert report["kept_count"] == 2
    assert report["deleted_count"] == 0  # dry-run 不删任何文件
    assert report["freed_bytes"] == 0
    # 五个文件原样都在
    assert [e["snap"] for e in fm.history_list("fde-v02", history_dir=hist)] == snaps

    # 显式 --dry-run 文本模式同样不删
    rc, out = _run(capsys, ["history", "prune", "fde-v02", "--keep", "2", "--dry-run",
                            "--history-dir", str(hist)])
    assert rc == 0
    assert "dry-run" in out.out and "将删除 3 个" in out.out
    assert snaps[0] in out.out and snaps[-1] in out.out
    assert len(fm.history_list("fde-v02", history_dir=hist)) == 5


def test_prune_apply_deletes_oldest_and_reports_count(tmp_path, capsys):
    hist, snaps = _make_history(tmp_path, 5)
    files_before = {p.name: p.read_bytes() for p in (hist / "fde-v02").glob("*.json")}
    rc, out = _run(capsys, ["history", "prune", "fde-v02", "--keep", "2", "--apply",
                            "--history-dir", str(hist), "--json"])
    assert rc == 0
    report = json.loads(out.out)
    assert report["apply"] is True and report["dry_run"] is False
    assert report["deleted"] == snaps[:3]
    assert report["kept"] == snaps[-2:]
    assert report["deleted_count"] == 3
    assert report["freed_bytes"] == sum(len(files_before[f"{name}.json"]) for name in snaps[:3])
    remaining = fm.history_list("fde-v02", history_dir=hist)
    assert [e["snap"] for e in remaining] == snaps[-2:]
    for name in snaps[:3]:
        assert not (hist / "fde-v02" / f"{name}.json").exists()
    for name in snaps[-2:]:
        assert (hist / "fde-v02" / f"{name}.json").read_bytes() == files_before[f"{name}.json"]

    # 再次 apply：只剩 2 个，keep=2 → 不再删除
    rc, out = _run(capsys, ["history", "prune", "fde-v02", "--keep", "2", "--apply",
                            "--history-dir", str(hist), "--json"])
    assert rc == 0
    again = json.loads(out.out)
    assert again["deleted"] == [] and again["deleted_count"] == 0
    assert len(fm.history_list("fde-v02", history_dir=hist)) == 2


def test_prune_apply_text_mode(tmp_path, capsys):
    hist, snaps = _make_history(tmp_path, 3)
    rc, out = _run(capsys, ["history", "prune", "fde-v02", "--keep", "1", "--apply",
                            "--history-dir", str(hist)])
    assert rc == 0
    assert "实际删除 2 个" in out.out
    assert "已删除" in out.out and snaps[0] in out.out and snaps[2] in out.out
    assert [e["snap"] for e in fm.history_list("fde-v02", history_dir=hist)] == [snaps[-1]]


def test_prune_keep_ge_total_and_empty_history(tmp_path, capsys):
    hist = tmp_path / "empty-history"
    # 无历史目录：空态 exit 0
    rc, out = _run(capsys, ["history", "prune", "fde-v02", "--keep", "3",
                            "--history-dir", str(hist), "--json"])
    assert rc == 0
    empty = json.loads(out.out)
    assert empty["kept"] == [] and empty["deleted"] == [] and empty["total"] == 0
    assert not hist.exists()

    hist, snaps = _make_history(tmp_path, 2)
    rc, out = _run(capsys, ["history", "prune", "fde-v02", "--keep", "9", "--apply",
                            "--history-dir", str(hist), "--json"])
    assert rc == 0
    report = json.loads(out.out)
    assert report["kept"] == snaps and report["deleted"] == []
    assert report["deleted_count"] == 0
    assert len(fm.history_list("fde-v02", history_dir=hist)) == 2


@pytest.mark.parametrize("keep", ["0", "-1"])
def test_prune_non_positive_keep_exit_2(tmp_path, capsys, keep):
    hist, snaps = _make_history(tmp_path, 2)
    rc, out = _run(capsys, ["history", "prune", "fde-v02", "--keep", keep, "--apply",
                            "--history-dir", str(hist)])
    assert rc == 2
    assert "拒绝" in out.err
    assert [e["snap"] for e in fm.history_list("fde-v02", history_dir=hist)] == snaps

    with pytest.raises(fm.FdeMemoryError):
        fm.history_prune("fde-v02", int(keep), history_dir=hist, apply=True)


def test_prune_apply_and_dry_run_conflict(tmp_path, capsys):
    hist, snaps = _make_history(tmp_path, 2)
    rc, out = _run(capsys, ["history", "prune", "fde-v02", "--keep", "1",
                            "--apply", "--dry-run", "--history-dir", str(hist)])
    assert rc != 0
    assert "只能选一个" in out.err
    assert len(fm.history_list("fde-v02", history_dir=hist)) == 2


def test_prune_bad_history_dir_reports_error(tmp_path, capsys):
    # 1) 历史目录本身是文件
    base_file = tmp_path / "history-file"
    base_file.write_text("not a dir", encoding="utf-8")
    rc, out = _run(capsys, ["history", "prune", "fde-v02", "--keep", "1",
                            "--history-dir", str(base_file), "--apply"])
    assert rc != 0
    assert "不是目录" in out.err

    # 2) 系列目录是文件
    bad_series = tmp_path / "hist2" / "fde-v02"
    bad_series.parent.mkdir(parents=True)
    bad_series.write_text("oops", encoding="utf-8")
    rc, out = _run(capsys, ["history", "prune", "fde-v02", "--keep", "1",
                            "--history-dir", str(tmp_path / "hist2"), "--apply"])
    assert rc != 0
    assert "不是目录" in out.err

    # 3) 系列目录含无法识别条目：如实报错，且不误删任何合法历史
    hist, snaps = _make_history(tmp_path, 3)
    (hist / "fde-v02" / "unexpected.txt").write_text("stray", encoding="utf-8")
    rc, out = _run(capsys, ["history", "prune", "fde-v02", "--keep", "1", "--apply",
                            "--history-dir", str(hist)])
    assert rc != 0
    assert "坏历史目录" in out.err and "unexpected.txt" in out.err
    assert len(list((hist / "fde-v02").glob("*.json"))) == 3


def test_history_diff_json_and_text(tmp_path, capsys):
    hist, snaps = _make_history(tmp_path, 2)
    v1, v2 = snaps[0], snaps[1]

    rc, out = _run(capsys, ["history", "diff", "fde-v02", v1, v2,
                            "--history-dir", str(hist), "--json"])
    assert rc == 0
    diff = json.loads(out.out)
    assert diff["schema"] == "fde.memory.diff/v1"
    assert diff["a"] == v1 and diff["b"] == v2
    assert diff["series"] == "fde-v02"
    # glossary: 新增「对账日」，MOU 释义修改
    assert diff["glossary"]["added"] == [{"term": "对账日", "meaning": "每月最后一个工作日"}]
    assert diff["glossary"]["changed"] == [
        {"key": "MOU", "old": "备忘录（第 1 版）", "new": "备忘录（第 2 版）"}
    ]
    # compliance_redlines: 旧临时红线被删
    assert diff["compliance_redlines"]["removed"] == ["旧版临时红线（第 2 版删除）"]
    assert diff["compliance_redlines"]["added"] == []
    # data_quirks: 新增一条
    assert diff["data_quirks"]["added"] == ["账单按自然月切分"]
    # history: 日期+摘要都变了 → 旧删新增
    assert diff["history"]["added"] == [{"date": "2026-12-22", "summary": "第 2 版阶段摘要"}]
    assert diff["history"]["removed"] == [{"date": "2026-12-21", "summary": "第 1 版阶段摘要"}]
    assert diff["stakeholders"] == {"added": [], "removed": [], "changed": []}

    # 复用既有 diff 语义：与直接对两份快照跑 diff_snapshots 的列表部分一致
    direct = fm.diff_snapshots(_snapshot(1), _snapshot(2))
    for field in fm.DIFF_FIELDS:
        assert diff[field] == direct[field], field

    # 文本模式输出 Markdown 差异
    rc, out = _run(capsys, ["history", "diff", "fde-v02", v1, v2, "--history-dir", str(hist)])
    assert rc == 0
    assert "## glossary" in out.out and "新增" in out.out and "修改" in out.out
    assert "备忘录（第 1 版） → 备忘录（第 2 版）" in out.out

    # 相同版本 → 无变化
    rc, out = _run(capsys, ["history", "diff", "fde-v02", v1, v1, "--history-dir", str(hist)])
    assert rc == 0
    assert out.out.strip() == "无变化"

    # latest 与唯一片段可用
    rc, out = _run(capsys, ["history", "diff", "fde-v02", v1[:16] + "", "latest",
                            "--history-dir", str(hist), "--json"])
    assert rc == 0
    assert json.loads(out.out)["b"] == v2


def test_history_diff_missing_timestamp_rejected(tmp_path, capsys):
    hist, snaps = _make_history(tmp_path, 2)
    rc, out = _run(capsys, ["history", "diff", "fde-v02", "19990101T000000Z", snaps[-1],
                            "--history-dir", str(hist)])
    assert rc != 0
    assert "拒绝" in out.err

    # 没有任何历史版本时同样报错非零
    rc, out = _run(capsys, ["history", "diff", "fde-v02", snaps[0], snaps[1],
                            "--history-dir", str(tmp_path / "no-such-history")])
    assert rc != 0
    assert "拒绝" in out.err

    # 历史版本文件被写坏 → 如实报错
    (hist / "fde-v02" / f"{snaps[1]}.json").write_text("{broken", encoding="utf-8")
    rc, out = _run(capsys, ["history", "diff", "fde-v02", snaps[0], snaps[1],
                            "--history-dir", str(hist)])
    assert rc != 0
    assert "不是合法 JSON" in out.err