# -*- coding: utf-8 -*-
"""T-1436 验收：`fde_memory from-discovery --merge` 增量合并（保留手工条目）。

覆盖：
  * 已有快照的手工条目原样保留（不覆盖、不重排），Discovery 新条目追加；
  * 自然键去重：glossary term、stakeholders name+role、红线/quirk 文本、history date+summary；
  * `--dry-run` 不写文件；`--json` 输出 `{path, added, skipped, dry_run}`；
  * 目标不存在等价于新建草稿；`--hive-dir` + 组名解析 `discovery/<组>.md`；
  * 坏 Discovery 文档（无字段）报错非零；不带 `--merge` 的既有行为不回归。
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
| MOU | 备忘录 | 立项纸 |
| 对账日 | 每月最后一个工作日 | 关帐日 |
| 跨月退款 | 跨自然月的退款单独记账 | 跨月退 |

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


def _existing_snapshot() -> dict:
    data = fm.empty_snapshot("fde-v02", now="2026-12-28T21:00:00+08:00")
    data["glossary"] = [
        {"term": "MOU", "meaning": "手工维护的 MOU 含义（不得被覆盖）"},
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
    data["history"] = [
        {"date": "2026-12-28", "summary": "手工历史"},
    ]
    return data


def _write_doc(tmp_path: Path, text: str = DOC, name: str = "fde-v02.md") -> Path:
    d = tmp_path / "discovery"
    d.mkdir(parents=True, exist_ok=True)
    p = d / name
    p.write_text(text, encoding="utf-8")
    return p


def _write_snapshot(path: Path, data: dict) -> Path:
    fm.save_snapshot(path, data)
    return path


def test_merge_preserves_manual_and_appends_new(tmp_path, capsys):
    doc = _write_doc(tmp_path)
    target = _write_snapshot(tmp_path / "discovery" / "fde-v02.memory.json", _existing_snapshot())
    capsys.readouterr()

    rc = fm.main(["from-discovery", str(doc), "--merge", "--json"])
    assert rc == 0
    report = json.loads(capsys.readouterr().out)
    assert set(report) == {"path", "added", "skipped", "dry_run"}
    assert report["path"] == str(target)
    assert report["dry_run"] is False
    assert report["added"]["glossary"] == 2  # 对账日 + 跨月退款
    assert report["added"]["stakeholders"] == 1  # 王强
    assert report["added"]["compliance_redlines"] == 1
    assert report["added"]["data_quirks"] == 1
    assert report["added"]["history"] == 1
    assert report["skipped"] == 4  # MOU / 李静 / 红线 / 金额 quirk

    merged = fm.load_snapshot(target)
    # 手工条目原样保留、顺序不变（MOU 含义不被 Discovery 覆盖）
    assert merged["glossary"][0] == {"term": "MOU", "meaning": "手工维护的 MOU 含义（不得被覆盖）"}
    assert merged["glossary"][1] == {"term": "手工术语", "meaning": "只在手工快照里"}
    assert merged["glossary"][2] == {"term": "对账日", "meaning": "每月最后一个工作日"}
    assert merged["glossary"][3] == {"term": "跨月退款", "meaning": "跨自然月的退款单独记账"}
    assert merged["stakeholders"][0] == {"name": "李静", "role": "财务负责人"}
    assert merged["stakeholders"][1] == {"name": "手工干系人", "role": "观察员"}
    assert merged["stakeholders"][2] == {"name": "王强", "role": "结算专员"}
    assert merged["compliance_redlines"][0] == "客户账单不得离开内网结算机房"
    assert merged["compliance_redlines"][1] == "手工红线：不得覆盖"
    assert merged["compliance_redlines"][2] == "对账差异必须留痕可回溯"
    assert merged["data_quirks"] == ["金额按分存储，展示需除以 100", "客户账单按自然月切分"]
    # history 无重复日期+摘要则追加草稿历史
    assert merged["history"][0] == {"date": "2026-12-28", "summary": "手工历史"}
    assert merged["history"][-1]["summary"] == "从 discovery 文档生成草稿"
    assert merged["updated_at"] != "2026-12-28T21:00:00+08:00"

    # 再跑一次：所有条目都已在快照里 → 只可能补当天草稿历史（若日期+摘要已存在则 0 新增）
    capsys.readouterr()
    rc = fm.main(["from-discovery", str(doc), "--merge", "--json"])
    assert rc == 0
    again = json.loads(capsys.readouterr().out)
    assert again["added"] == {
        "glossary": 0,
        "stakeholders": 0,
        "compliance_redlines": 0,
        "data_quirks": 0,
        "history": 0,
    }


def test_dry_run_does_not_write(tmp_path, capsys):
    doc = _write_doc(tmp_path)
    target = _write_snapshot(tmp_path / "discovery" / "fde-v02.memory.json", _existing_snapshot())
    before = target.read_text(encoding="utf-8")
    capsys.readouterr()

    rc = fm.main(["from-discovery", str(doc), "--merge", "--dry-run"])
    assert rc == 0
    out = capsys.readouterr().out
    merged = json.loads(out)  # stdout 是合并后快照 JSON
    assert merged["glossary"][0]["meaning"] == "手工维护的 MOU 含义（不得被覆盖）"
    assert any(g["term"] == "跨月退款" for g in merged["glossary"])
    assert target.read_text(encoding="utf-8") == before

    rc = fm.main(["from-discovery", str(doc), "--merge", "--dry-run", "--json"])
    assert rc == 0
    report = json.loads(capsys.readouterr().out)
    assert report["dry_run"] is True and report["added"]["glossary"] == 2
    assert target.read_text(encoding="utf-8") == before


def test_target_missing_creates_new_draft(tmp_path, capsys):
    doc = _write_doc(tmp_path)
    target = tmp_path / "discovery" / "fde-v02.memory.json"
    assert not target.exists()
    capsys.readouterr()

    rc = fm.main(["from-discovery", str(doc), "--merge", "--into", str(target), "--json"])
    assert rc == 0
    report = json.loads(capsys.readouterr().out)
    assert report["path"] == str(target)
    assert report["skipped"] == 0
    assert report["added"]["glossary"] == 3
    assert report["added"]["stakeholders"] == 2
    data = fm.load_snapshot(target)
    assert data["series"] == "fde-v02"
    assert fm.check_snapshot(data, path=target)["errors"] == []


def test_hive_dir_resolves_group(tmp_path, capsys):
    hive = tmp_path / "hive"
    (hive / "discovery").mkdir(parents=True)
    doc = hive / "discovery" / "fde-v02.md"
    doc.write_text(DOC, encoding="utf-8")
    target = hive / "discovery" / "fde-v02.memory.json"
    capsys.readouterr()

    rc = fm.main(["from-discovery", "fde-v02", "--merge", "--hive-dir", str(hive), "--json"])
    assert rc == 0
    report = json.loads(capsys.readouterr().out)
    assert report["path"] == str(target)
    assert target.is_file()
    assert fm.load_snapshot(target)["glossary"][0]["term"] == "MOU"


def test_bad_discovery_without_fields_rejected(tmp_path, capsys):
    d = tmp_path / "discovery"
    d.mkdir()
    doc = d / "fde-v02.md"
    doc.write_text("# Discovery\n\n## 备注\n\n只有散文，没有字段表。\n", encoding="utf-8")
    target = d / "fde-v02.memory.json"
    capsys.readouterr()

    rc = fm.main(["from-discovery", str(doc), "--merge"])
    assert rc != 0
    assert "缺少字段" in capsys.readouterr().err
    assert not target.exists()

    # 目标已存在时坏文档也不应改动它
    _write_snapshot(target, _existing_snapshot())
    before = target.read_text(encoding="utf-8")
    capsys.readouterr()
    assert fm.main(["from-discovery", str(doc), "--merge"]) != 0
    assert target.read_text(encoding="utf-8") == before


def test_merge_snapshot_pure_does_not_mutate_inputs():
    existing = _existing_snapshot()
    draft = fm.empty_snapshot("fde-v02", now="2026-12-29T10:00:00+08:00")
    draft["glossary"] = [{"term": "mou", "meaning": "大小写不同也算同键"}]
    before_existing = json.dumps(existing, ensure_ascii=False, sort_keys=True)
    before_draft = json.dumps(draft, ensure_ascii=False, sort_keys=True)
    merged, added, skipped = fm.merge_snapshot(existing, draft, now="2026-12-29T10:00:00+08:00")
    assert added["glossary"] == 0 and skipped == 1
    assert merged["glossary"] == existing["glossary"]
    assert json.dumps(existing, ensure_ascii=False, sort_keys=True) == before_existing
    assert json.dumps(draft, ensure_ascii=False, sort_keys=True) == before_draft


def test_series_mismatch_rejected(tmp_path, capsys):
    doc = _write_doc(tmp_path)
    target = _write_snapshot(tmp_path / "discovery" / "other.memory.json", _existing_snapshot())
    # 文件名不一致的既有快照（series 仍是 fde-v02）应能读；改成别的组会拒绝
    data = fm.load_snapshot(target)
    data["series"] = "other-group"
    fm.save_snapshot(target, data)
    capsys.readouterr()
    rc = fm.main(["from-discovery", str(doc), "--merge", "--into", str(target)])
    assert rc != 0
    assert "series 不一致" in capsys.readouterr().err
