# -*- coding: utf-8 -*-
"""T-1514 验收：`fde_memory merge <base> <theirs> --out FILE [--prefer base|theirs] [--force]`。

覆盖：
  * 无冲突合并：列表字段按条目去重合并（保留 base 顺序后追加 theirs 新条目），
    报告 {path,written,action,added,kept_base,kept_theirs,conflicts,sha256}，sha256 与实际文件一致；
  * 有冲突时按 --prefer 取值（缺省 base；theirs 时取 theirs），conflicts 给出 field/base/theirs/chosen；
  * 列表同键不同内容：保留 base 版本，不追加 theirs 冲突条目；
  * --out 已存在且内容不同需 --force；同内容 unchanged；--dry-run 不写文件；
  * 输入非法/缺文件/输出是目录 → 报错非零；非法 --prefer 拒绝；
  * 合并结果可被 `check --strict` 校验通过。
"""

from __future__ import annotations

import hashlib
import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402

T1 = "2026-12-28T21:00:00+08:00"
T2 = "2026-12-29T09:30:00+08:00"


def _base_snapshot(updated_at: str = T1) -> dict:
    data = fm.empty_snapshot("fde-v02", now=updated_at)
    data["glossary"] = [{"term": "MOU", "meaning": "备忘录，客户内部立项依据"}]
    data["stakeholders"] = [{"name": "周明", "role": "内部研发负责人"}]
    data["compliance_redlines"] = ["客户敏感信息不得进入演示环境"]
    data["data_quirks"] = ["金额按分存储，展示需除以 100"]
    data["history"] = [{"date": "2026-12-28", "summary": "发现阶段访谈完成"}]
    return data


def _theirs_snapshot(updated_at: str = T1) -> dict:
    data = _base_snapshot(updated_at)
    data["glossary"] = [
        {"term": "MOU", "meaning": "备忘录，客户内部立项依据"},  # 与 base 完全相同的重复条目
        {"term": "对账日", "meaning": "每月最后一个工作日"},
    ]
    data["stakeholders"] = [
        {"name": "周明", "role": "内部研发负责人"},  # 重复
        {"name": "李静", "role": "财务负责人"},
    ]
    data["compliance_redlines"] = [
        "客户敏感信息不得进入演示环境",  # 重复
        "对账差异必须留痕可回溯",
    ]
    data["data_quirks"] = [
        "金额按分存储，展示需除以 100",  # 重复
        "账单按自然月切分",
    ]
    data["history"] = [
        {"date": "2026-12-28", "summary": "发现阶段访谈完成"},  # 重复
        {"date": "2026-12-29", "summary": "总部补充结算口径"},
    ]
    return data


def _write(path: Path, data: dict) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(data, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    return path


def _run(capsys, argv) -> tuple:
    capsys.readouterr()
    rc = fm.main(argv)
    out = capsys.readouterr()
    return rc, out


def test_merge_without_conflict_dedupes_and_appends(tmp_path, capsys):
    base = _write(tmp_path / "base" / "fde-v02.memory.json", _base_snapshot())
    theirs = _write(tmp_path / "theirs" / "fde-v02.memory.json", _theirs_snapshot())
    out = tmp_path / "out" / "fde-v02.memory.json"

    rc, captured = _run(capsys, ["merge", str(base), str(theirs), "--out", str(out), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert set(report) == {
        "path", "written", "action", "added", "kept_base", "kept_theirs", "conflicts", "sha256",
    }
    assert report["path"] == str(out)
    assert report["written"] is True and report["action"] == "written"
    assert report["conflicts"] == []
    assert report["added"] == {
        "glossary": 1, "stakeholders": 1, "compliance_redlines": 1, "data_quirks": 1, "history": 1,
    }
    assert report["kept_base"] == {
        "glossary": 1, "stakeholders": 1, "compliance_redlines": 1, "data_quirks": 1, "history": 1,
    }
    assert report["kept_theirs"] == {
        "glossary": 2, "stakeholders": 2, "compliance_redlines": 2, "data_quirks": 2, "history": 2,
    }
    raw = out.read_bytes()
    assert report["sha256"] == hashlib.sha256(raw).hexdigest()

    merged = fm.load_snapshot(out)
    # 保留 base 顺序，再追加 theirs 新条目；重复条目已去重
    assert merged["glossary"] == [
        {"term": "MOU", "meaning": "备忘录，客户内部立项依据"},
        {"term": "对账日", "meaning": "每月最后一个工作日"},
    ]
    assert merged["stakeholders"] == [
        {"name": "周明", "role": "内部研发负责人"},
        {"name": "李静", "role": "财务负责人"},
    ]
    assert merged["compliance_redlines"] == [
        "客户敏感信息不得进入演示环境",
        "对账差异必须留痕可回溯",
    ]
    assert merged["data_quirks"] == [
        "金额按分存储，展示需除以 100",
        "账单按自然月切分",
    ]
    assert merged["history"] == [
        {"date": "2026-12-28", "summary": "发现阶段访谈完成"},
        {"date": "2026-12-29", "summary": "总部补充结算口径"},
    ]
    assert merged["series"] == "fde-v02"

    # 合并结果可直接通过 check --strict
    rc, captured = _run(capsys, ["check", str(out), "--strict", "--json"])
    assert rc == 0
    checked = json.loads(captured.out)
    assert checked["ok"] is True
    assert checked["errors"] == [] and checked["warnings"] == []

    # 文本模式
    out2 = tmp_path / "out2" / "fde-v02.memory.json"
    rc, captured = _run(capsys, ["merge", str(base), str(theirs), "--out", str(out2)])
    assert rc == 0
    assert "已合并" in captured.out and "追加 5 条" in captured.out


def test_merge_list_same_key_keeps_base_version(tmp_path, capsys):
    base_data = _base_snapshot()
    theirs_data = _base_snapshot()
    theirs_data["glossary"] = [
        {"term": "mou", "meaning": "总部口径的另一种解释"},  # 同键（忽略大小写）不同内容
        {"term": "验收口径", "meaning": "以业务负责人签字为准"},
    ]
    theirs_data["compliance_redlines"] = ["客户敏感信息不得进入演示环境"]  # 完全相同 → 去重
    base = _write(tmp_path / "base" / "fde-v02.memory.json", base_data)
    theirs = _write(tmp_path / "theirs" / "fde-v02.memory.json", theirs_data)
    out = tmp_path / "out" / "fde-v02.memory.json"

    rc, captured = _run(capsys, ["merge", str(base), str(theirs), "--out", str(out), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    merged = fm.load_snapshot(out)
    # 同键条目保留 base 版本，不追加 theirs 的冲突版本
    assert merged["glossary"][0] == {"term": "MOU", "meaning": "备忘录，客户内部立项依据"}
    assert {"term": "mou", "meaning": "总部口径的另一种解释"} not in merged["glossary"]
    assert merged["glossary"][1] == {"term": "验收口径", "meaning": "以业务负责人签字为准"}
    assert report["added"]["glossary"] == 1
    assert report["kept_theirs"]["glossary"] == 1  # 仅新增的「验收口径」计入
    # 文本类列表（红线）按文本自然键去重：相同文本不重复追加
    assert merged["compliance_redlines"] == ["客户敏感信息不得进入演示环境"]
    assert report["added"]["compliance_redlines"] == 0
    assert report["kept_theirs"]["compliance_redlines"] == 1
    # 同键条目内容不同的「舍弃」不算标量冲突
    assert report["conflicts"] == []


def test_scalar_conflict_prefer_base_and_theirs(tmp_path, capsys):
    base = _write(tmp_path / "base" / "fde-v02.memory.json", _base_snapshot(updated_at=T1))
    theirs = _write(tmp_path / "theirs" / "fde-v02.memory.json", _theirs_snapshot(updated_at=T2))

    out_base = tmp_path / "out-base" / "fde-v02.memory.json"
    rc, captured = _run(capsys, ["merge", str(base), str(theirs),
                                 "--out", str(out_base), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["conflicts"] == [
        {"field": "updated_at", "base": T1, "theirs": T2, "chosen": T1}
    ]
    assert fm.load_snapshot(out_base)["updated_at"] == T1

    out_theirs = tmp_path / "out-theirs" / "fde-v02.memory.json"
    rc, captured = _run(capsys, ["merge", str(base), str(theirs),
                                 "--out", str(out_theirs), "--prefer", "theirs", "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["conflicts"] == [
        {"field": "updated_at", "base": T1, "theirs": T2, "chosen": T2}
    ]
    assert fm.load_snapshot(out_theirs)["updated_at"] == T2
    # 标量按 prefer 取值，不影响列表合并结果
    assert fm.load_snapshot(out_theirs)["glossary"] == fm.load_snapshot(out_base)["glossary"]

    # series 冲突同样按 prefer；--prefer theirs 后合并结果以 theirs 的组名为准
    other = _theirs_snapshot(updated_at=T1)
    other["series"] = "fde-v03"
    theirs2 = _write(tmp_path / "theirs2" / "fde-v03.memory.json", other)
    out_series = tmp_path / "out-series" / "fde-v03.memory.json"
    rc, captured = _run(capsys, ["merge", str(base), str(theirs2), "--out", str(out_series),
                                 "--prefer", "theirs", "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    fields = [c["field"] for c in report["conflicts"]]
    assert fields == ["series"]
    assert report["conflicts"][0]["chosen"] == "fde-v03"
    assert fm.load_snapshot(out_series)["series"] == "fde-v03"
    rc, captured = _run(capsys, ["check", str(out_series), "--strict", "--json"])
    assert rc == 0


def test_out_exists_requires_force_and_unchanged(tmp_path, capsys):
    base = _write(tmp_path / "base" / "fde-v02.memory.json", _base_snapshot())
    theirs = _write(tmp_path / "theirs" / "fde-v02.memory.json", _theirs_snapshot())
    out = tmp_path / "out" / "fde-v02.memory.json"
    out.parent.mkdir(parents=True)
    out.write_text('{"stale": true}\n', encoding="utf-8")

    # 已存在且内容不同且无 --force → 报错非零，目标不变
    rc, captured = _run(capsys, ["merge", str(base), str(theirs), "--out", str(out)])
    assert rc != 0
    assert "--force" in captured.err
    assert out.read_text(encoding="utf-8") == '{"stale": true}\n'

    # --dry-run 同样不写
    rc, captured = _run(capsys, ["merge", str(base), str(theirs), "--out", str(out), "--dry-run"])
    assert rc != 0
    assert out.read_text(encoding="utf-8") == '{"stale": true}\n'

    # --force 覆盖
    rc, captured = _run(capsys, ["merge", str(base), str(theirs), "--out", str(out),
                                 "--force", "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["written"] is True and report["action"] == "written"
    written = out.read_bytes()
    assert report["sha256"] == hashlib.sha256(written).hexdigest()

    # 再合并一次（同输入）：内容一致 → unchanged，不重写文件
    rc, captured = _run(capsys, ["merge", str(base), str(theirs), "--out", str(out), "--json"])
    assert rc == 0
    again = json.loads(captured.out)
    assert again["action"] == "unchanged" and again["written"] is False
    assert again["sha256"] == report["sha256"]
    assert out.read_bytes() == written
    rc, captured = _run(capsys, ["merge", str(base), str(theirs), "--out", str(out)])
    assert rc == 0
    assert "未变更" in captured.out


def test_dry_run_does_not_write(tmp_path, capsys):
    base = _write(tmp_path / "base" / "fde-v02.memory.json", _base_snapshot())
    theirs = _write(tmp_path / "theirs" / "fde-v02.memory.json", _theirs_snapshot())
    out = tmp_path / "nowhere" / "fde-v02.memory.json"

    rc, captured = _run(capsys, ["merge", str(base), str(theirs), "--out", str(out),
                                 "--dry-run", "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["action"] == "dry_run" and report["written"] is False
    assert len(report["sha256"]) == 64
    assert not out.exists() and not out.parent.exists()

    rc, captured = _run(capsys, ["merge", str(base), str(theirs), "--out", str(out), "--dry-run"])
    assert rc == 0
    assert "[dry-run]" in captured.out
    assert not out.exists()

    # dry-run 报告的 sha256 与真正写入后的内容一致
    rc, captured = _run(capsys, ["merge", str(base), str(theirs), "--out", str(out), "--json"])
    assert rc == 0
    assert json.loads(captured.out)["sha256"] == report["sha256"]


def test_invalid_inputs_and_prefer_rejected(tmp_path, capsys):
    base = _write(tmp_path / "base" / "fde-v02.memory.json", _base_snapshot())
    theirs = _write(tmp_path / "theirs" / "fde-v02.memory.json", _theirs_snapshot())
    out = tmp_path / "out" / "fde-v02.memory.json"

    # 缺文件
    rc, captured = _run(capsys, ["merge", str(tmp_path / "missing.json"), str(theirs),
                                 "--out", str(out)])
    assert rc != 0
    assert "拒绝" in captured.err
    rc, captured = _run(capsys, ["merge", str(base), str(tmp_path / "missing.json"),
                                 "--out", str(out)])
    assert rc != 0
    assert not out.exists()

    # 非法快照：schema 不对 / 坏 JSON
    wrong = _base_snapshot()
    wrong["schema"] = "fde.memory/v0"
    bad_schema = _write(tmp_path / "bad-schema.memory.json", wrong)
    rc, captured = _run(capsys, ["merge", str(base), str(bad_schema), "--out", str(out)])
    assert rc != 0
    assert "schema" in captured.err
    broken = tmp_path / "broken.memory.json"
    broken.write_text("{not json", encoding="utf-8")
    rc, captured = _run(capsys, ["merge", str(broken), str(theirs), "--out", str(out)])
    assert rc != 0
    assert not out.exists()

    # 输出路径是目录
    out.mkdir(parents=True)
    rc, captured = _run(capsys, ["merge", str(base), str(theirs), "--out", str(out)])
    assert rc != 0
    assert "目录" in captured.err

    # 非法 prefer：纯函数抛 FdeMemoryError；CLI argparse 拒绝（SystemExit 2）
    with pytest.raises(fm.FdeMemoryError):
        fm.merge_snapshots(_base_snapshot(), _theirs_snapshot(), prefer="other")
    with pytest.raises(SystemExit) as excinfo:
        fm.main(["merge", str(base), str(theirs), "--out", str(tmp_path / "x.json"),
                 "--prefer", "other"])
    assert excinfo.value.code == 2


def test_pure_merge_snapshots_does_not_mutate_inputs():
    base = _base_snapshot()
    theirs = _theirs_snapshot()
    snapshot = json.dumps([base, theirs], ensure_ascii=False, sort_keys=True)

    merged, stats = fm.merge_snapshots(base, theirs)
    assert json.dumps([base, theirs], ensure_ascii=False, sort_keys=True) == snapshot
    assert merged is not base and merged is not theirs
    assert merged["glossary"] is not base["glossary"]
    assert stats["conflicts"] == []
    assert stats["added"]["glossary"] == 1

    # prefer=theirs 也不改入参
    merged2, _ = fm.merge_snapshots(
        _base_snapshot(updated_at=T1), _theirs_snapshot(updated_at=T2), prefer="theirs"
    )
    assert merged2["updated_at"] == T2