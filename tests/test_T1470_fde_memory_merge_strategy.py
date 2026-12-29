# -*- coding: utf-8 -*-
"""T-1470 验收：`from-discovery --merge --strategy` 三种合并策略。

覆盖：
  * keep-existing：默认/显式策略都保留已有条目（含冲突键），只追加新键；
  * prefer-draft：同键内容不同用草稿替换并计入 overwritten，同键同内容跳过，新键追加，
    不删除 existing 独有条目；--dry-run 不写盘；
  * report-only：无论是否带 --force/--dry-run 都不写文件，只输出 conflicts 与 added；
  * --json 旧字段保留（未传 --strategy 时与 T-1436 完全一致），显式策略附带
    strategy / overwritten / conflicts；文本模式打印各计数与冲突摘要；
  * 坏 strategy 报错非零；不传 --merge 时传 --strategy 报错非零。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


DOC = """# Discovery：合作伙伴结算（fde-v02）

> 当前状态：已签字（signed）
> 关联任务组：fde-v02
> 业务负责人签字：李静（财务负责人）

| 字段 | 内容 |
|---|---|
| 客户原始诉求 | 每月结算对账自动化 |
| 真实问题假设 | 对账靠人工 Excel |
| 伪需求 / 排除项 | 不改客户现有 ERP |
| 最小验证实验 | 拿一个月历史账单跑一遍 |
| 成功标准 | 对账差错为零 |
| 业务负责人签字 | 李静（财务负责人） |
| 当前状态 | 已签字 |
| 关联任务组 | fde-v02 |

## 业务术语表

| 术语 | 含义 | 业务方说法 |
|---|---|---|
| MOU | 草稿里的 MOU 含义 | 立项纸 |
| 对账日 | 每月最后一个工作日 | 关帐日 |

## 组织与干系人

| 姓名 | 角色 | 关注点 |
|---|---|---|
| 李静 | 财务负责人 | 月末出表时效 |
| 王强 | 结算专员 | 差错可追溯 |

## 合规红线

- 客户账单不得离开内网结算机房
- 对账差异必须留痕可回溯

## 数据 quirks

- 金额按分存储，展示需除以 100
- 客户账单按自然月切分
"""


def _existing() -> dict:
    data = fm.empty_snapshot("fde-v02", now="2026-12-28T21:00:00+08:00")
    data["glossary"] = [
        {"term": "MOU", "meaning": "手工维护的 MOU 含义"},
        {"term": "手工术语", "meaning": "只在手工快照里"},
    ]
    data["stakeholders"] = [
        {"name": "李静", "role": "财务负责人"},
        {"name": "手工干系人", "role": "观察员"},
    ]
    data["compliance_redlines"] = [
        "客户账单不得离开内网结算机房",
        "手工红线：不得覆盖",
    ]
    data["data_quirks"] = ["金额按分存储，展示需除以 100"]
    data["history"] = [{"date": "2026-12-28", "summary": "手工历史"}]
    return data


def _setup(tmp_path: Path):
    hive = tmp_path / "hive"
    d = hive / "discovery"
    d.mkdir(parents=True)
    doc = d / "fde-v02.md"
    doc.write_text(DOC, encoding="utf-8")
    target = d / "fde-v02.memory.json"
    fm.save_snapshot(target, _existing())
    return hive, doc, target


def _run(doc: Path, target: Path, *extra: str):
    return fm.main([
        "from-discovery", str(doc), "--merge", "--into", str(target), *extra
    ])


def test_keep_existing_default_same_as_explicit_and_json_compat(tmp_path, capsys):
    hive, doc, target = _setup(tmp_path)
    capsys.readouterr()

    rc = _run(doc, target, "--json")
    assert rc == 0
    legacy = json.loads(capsys.readouterr().out)
    # T-1436 兼容：未传 --strategy 时维持旧 4 字段
    assert set(legacy) == {"path", "added", "skipped", "dry_run"}
    assert legacy["added"]["glossary"] == 1  # 对账日；MOU 冲突保留旧值
    data_default = fm.load_snapshot(target)

    # 显式 keep-existing 等价默认行为（除 updated_at 外一致）
    fm.save_snapshot(target, _existing())
    capsys.readouterr()
    rc = _run(doc, target, "--strategy", "keep-existing", "--json")
    assert rc == 0
    explicit = json.loads(capsys.readouterr().out)
    assert explicit["strategy"] == "keep-existing"
    assert explicit["overwritten"] == 0
    assert explicit["conflicts"] == [{"field": "glossary", "key": "MOU"}]
    assert explicit["skipped"] == legacy["skipped"]
    assert explicit["added"] == legacy["added"]
    data_explicit = fm.load_snapshot(target)

    for key in ("series", "glossary", "stakeholders", "compliance_redlines", "data_quirks", "history"):
        assert data_explicit[key] == data_default[key]
    # 手工冲突值保留、新条目追加、独有条目还在
    assert data_explicit["glossary"][0] == {"term": "MOU", "meaning": "手工维护的 MOU 含义"}
    assert any(g["term"] == "对账日" for g in data_explicit["glossary"])
    assert any(g["term"] == "手工术语" for g in data_explicit["glossary"])


def test_prefer_draft_overwrites_conflict_and_keeps_existing_only(tmp_path, capsys):
    hive, doc, target = _setup(tmp_path)
    capsys.readouterr()

    rc = _run(doc, target, "--strategy", "prefer-draft", "--json")
    assert rc == 0
    report = json.loads(capsys.readouterr().out)
    assert report["strategy"] == "prefer-draft"
    assert report["overwritten"] == 1
    assert report["conflicts"] == [{"field": "glossary", "key": "MOU"}]
    assert report["added"]["glossary"] == 1
    assert report["added"]["stakeholders"] == 1
    assert report["added"]["compliance_redlines"] == 1
    assert report["added"]["data_quirks"] == 1
    assert report["added"]["history"] == 1
    # 同键同内容（李静 / 红线 / quirk）计入 skipped
    assert report["skipped"] == 3

    merged = fm.load_snapshot(target)
    assert merged["glossary"][0] == {"term": "MOU", "meaning": "草稿里的 MOU 含义"}
    assert {"term": "手工术语", "meaning": "只在手工快照里"} in merged["glossary"]
    assert any(g["term"] == "对账日" for g in merged["glossary"])
    assert {"name": "手工干系人", "role": "观察员"} in merged["stakeholders"]
    assert "手工红线：不得覆盖" in merged["compliance_redlines"]
    assert any(h["summary"] == "从 discovery 文档生成草稿" for h in merged["history"])


def test_prefer_draft_dry_run_does_not_write(tmp_path, capsys):
    hive, doc, target = _setup(tmp_path)
    before = target.read_bytes()
    capsys.readouterr()
    rc = _run(doc, target, "--strategy", "prefer-draft", "--dry-run", "--json")
    assert rc == 0
    report = json.loads(capsys.readouterr().out)
    assert report["dry_run"] is True
    assert report["overwritten"] == 1
    assert target.read_bytes() == before


def test_report_only_never_writes_and_reports(tmp_path, capsys):
    hive, doc, target = _setup(tmp_path)
    before = target.read_bytes()
    capsys.readouterr()

    for extra in ((), ("--dry-run",), ("--force",), ("--dry-run", "--force")):
        rc = _run(doc, target, "--strategy", "report-only", "--json", *extra)
        assert rc == 0
        report = json.loads(capsys.readouterr().out)
        assert report["strategy"] == "report-only"
        assert report["conflicts"] == [{"field": "glossary", "key": "MOU"}]
        assert report["overwritten"] == 0
        assert report["added"]["glossary"] == 1
        assert report["added"]["stakeholders"] == 1
        assert report["path"] == str(target)
        assert target.read_bytes() == before

    # 文本模式打印计数与冲突摘要
    rc = _run(doc, target, "--strategy", "report-only")
    assert rc == 0
    out = capsys.readouterr().out
    assert "report-only" in out
    assert "冲突" in out and "MOU" in out
    assert target.read_bytes() == before


def test_bad_strategy_and_strategy_without_merge_rejected(tmp_path, capsys):
    hive, doc, target = _setup(tmp_path)
    before = target.read_bytes()
    capsys.readouterr()

    rc = _run(doc, target, "--strategy", "bogus")
    assert rc != 0
    assert target.read_bytes() == before

    rc = fm.main(["from-discovery", str(doc), "--strategy", "prefer-draft"])
    assert rc != 0
    assert "只能与 --merge" in capsys.readouterr().err


def test_merge_snapshot_legacy_pure_still_works():
    existing = _existing()
    draft = fm.empty_snapshot("fde-v02", now="2026-12-29T10:00:00+08:00")
    draft["glossary"] = [{"term": "mou", "meaning": "大小写不同也算同键"}]
    merged, added, skipped = fm.merge_snapshot(existing, draft, now="2026-12-29T10:00:00+08:00")
    assert added["glossary"] == 0 and skipped == 1
    assert merged["glossary"][0]["meaning"] == "手工维护的 MOU 含义"
