# -*- coding: utf-8 -*-
"""T-1408 验收：`fde_memory.py from-discovery` 从 Discovery 文档抽草稿（只抽不编）。

覆盖：
  * 机读行（关联任务组 / 业务负责人签字）与 8 字段表格解析；
  * 无 v0.2 可选节 → glossary / compliance_redlines / data_quirks 为空、stakeholders 含签字人、不报错；
  * 含 v0.2 可选节 → 术语 / 干系人 / 合规红线 / 数据 quirks 正确抽取（关注点列不外扩）；
  * 只抽不编：散文里提到的内容不进数组；模板占位（`<…>`）与「（示例）」行不抽；
  * `--dry-run` 不写文件；已存在不覆盖、`--force` 覆盖；`--out` 生效；
  * 关联任务组缺失 → 用文件名；组名非法 → 非零退出。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


# 与真实 discovery/internal-light.md 同格式（8 字段 + 三行机读行，无 v0.2 可选节）
INTERNAL_LIGHT_DOC = """# Discovery：内部光明记忆服务（internal-light）

## 1. 三行机读行

> 当前状态：已签字（signed）
> 关联任务组：internal-light
> 业务负责人签字：周明（内部研发负责人）

## 2. 8 字段

| 字段 | 内容 |
|---|---|
| 客户原始诉求 | 让团队把日常结论沉淀成可检索的业务记忆，MOU 与报价口径要能对齐 |
| 真实问题假设 | 记忆散落在各人笔记里，交接时反复问同一批问题 |
| 伪需求 / 排除项 | 不接外部向量库；术语表不做自动生成 |
| 最小验证实验 | 一个业务组跑两周：建档、检索、复盘各一次 |
| 成功标准 | 交接问答时间下降一半，术语解释不再各说各话 |
| 业务负责人签字 | 周明（内部研发负责人） |
| 当前状态 | 已签字 |
| 关联任务组 | internal-light |

## 3. 备注

合规红线「客户名单不得进演示环境」已在访谈中确认，但本版模板还没有固定落点。
"""

# 含 T-1395 模板 v0.2 四个可选节
V02_DOC = """# Discovery：合作伙伴结算（fde-v02）

> 当前状态：已签字（signed）
> 关联任务组：fde-v02
> 业务负责人签字：李静（财务负责人）

| 字段 | 内容 |
|---|---|
| 客户原始诉求 | 每月结算对账自动化 |
| 真实问题假设 | 对账靠人工 Excel，错一处全表重来 |
| 伪需求 / 排除项 | 不改客户现有 ERP |
| 最小验证实验 | 拿一个月历史账单跑一遍 |
| 成功标准 | 对账差错为零，月末两天内出表 |
| 业务负责人签字 | 李静（财务负责人） |
| 当前状态 | 已签字 |
| 关联任务组 | fde-v02 |

## 业务术语表

可选：缺失不影响签字门禁与巡检

| 术语 | 含义 | 业务方说法 |
|---|---|---|
| MOU | 备忘录，客户内部立项依据 | 立项纸 |
| 对账日 | 每月最后一个工作日 | 关帐日 |

## 组织与干系人

可选：缺失不影响签字门禁与巡检

| 姓名 | 角色 | 关注点 |
|---|---|---|
| 李静 | 财务负责人 | 月末出表时效 |
| 王强 | 结算专员 | 差错可追溯 |

## 合规红线

可选：缺失不影响签字门禁与巡检

- 客户账单不得离开内网结算机房
- 对账差异必须留痕可回溯

## 数据 quirks

可选：缺失不影响签字门禁与巡检

- 金额按分存储，展示需除以 100
- 客户账单按自然月切分，跨月退款单独记
"""


def _write_doc(tmp_path: Path, text: str, name="internal-light.md") -> Path:
    d = tmp_path / "discovery"
    d.mkdir(parents=True, exist_ok=True)
    p = d / name
    p.write_text(text, encoding="utf-8")
    return p


def test_parse_machine_lines_and_fields(tmp_path):
    parsed = fm.parse_discovery_doc(INTERNAL_LIGHT_DOC)
    assert parsed["series"] == "internal-light"
    assert parsed["status"] == "已签字（signed）"
    assert parsed["signer_name"] == "周明"
    assert parsed["signer_role"] == "内部研发负责人"
    assert parsed["fields"]["成功标准"].startswith("交接问答时间下降一半")
    assert parsed["fields"]["伪需求 / 排除项"] == "不接外部向量库；术语表不做自动生成"
    # 没有可选节
    assert parsed["has_glossary_section"] is False
    assert parsed["glossary"] == []
    assert parsed["compliance_redlines"] == []
    assert parsed["data_quirks"] == []


def test_draft_without_optional_sections(tmp_path):
    doc = _write_doc(tmp_path, INTERNAL_LIGHT_DOC)
    draft = fm.draft_from_discovery(doc.read_text(encoding="utf-8"), doc_path=doc)
    assert draft["schema"] == "fde.memory/v1"
    assert draft["series"] == "internal-light"
    assert draft["glossary"] == []
    assert draft["compliance_redlines"] == []
    assert draft["data_quirks"] == []
    assert draft["stakeholders"] == [{"name": "周明", "role": "内部研发负责人"}]
    assert len(draft["history"]) == 1
    assert draft["history"][0]["summary"] == "从 discovery 文档生成草稿"
    # 草稿本身结构合法
    assert fm.check_snapshot(draft)["errors"] == []


def test_draft_with_v02_sections(tmp_path):
    doc = _write_doc(tmp_path, V02_DOC, name="fde-v02.md")
    draft = fm.draft_from_discovery(doc.read_text(encoding="utf-8"), doc_path=doc)
    assert draft["series"] == "fde-v02"
    assert draft["glossary"] == [
        {"term": "MOU", "meaning": "备忘录，客户内部立项依据"},
        {"term": "对账日", "meaning": "每月最后一个工作日"},
    ]
    # 签字人 + 表格干系人，关注点不外扩
    assert draft["stakeholders"] == [
        {"name": "李静", "role": "财务负责人"},
        {"name": "王强", "role": "结算专员"},
    ]
    assert draft["compliance_redlines"] == [
        "客户账单不得离开内网结算机房",
        "对账差异必须留痕可回溯",
    ]
    assert draft["data_quirks"] == [
        "金额按分存储，展示需除以 100",
        "客户账单按自然月切分，跨月退款单独记",
    ]
    assert fm.check_snapshot(draft)["errors"] == []


def test_extraction_only_no_fabrication(tmp_path):
    """散文里提到的红线/术语不抽；模板占位与示例行不抽。"""
    text = """# Discovery：只抽不编

> 关联任务组：only-draw
> 业务负责人签字：赵敏（业务负责人）

| 字段 | 内容 |
|---|---|
| 客户原始诉求 | 访谈里说术语「MOU」很关键，红线是不得外传 |
| 真实问题假设 | <待补充> |
| 关联任务组 | only-draw |

## 业务术语表

| 术语 | 含义 | 业务方说法 |
|---|---|---|
| <术语> | <含义> | <业务方说法> |
| 示例术语 | 示例含义（示例） | 示例说法 |

## 合规红线

- <示例红线>
- 真实红线：报价单不得外发

## 数据 quirks

- （无）
"""
    draft = fm.draft_from_discovery(text, doc_path=None)
    assert draft["series"] == "only-draw"
    assert draft["glossary"] == []  # 占位行与示例行都不抽
    assert draft["compliance_redlines"] == ["真实红线：报价单不得外发"]
    assert draft["data_quirks"] == []
    assert draft["stakeholders"] == [{"name": "赵敏", "role": "业务负责人"}]


def test_series_falls_back_to_filename(tmp_path):
    text = """# Discovery：没有关联任务组

> 业务负责人签字：周明（内部研发负责人）

| 字段 | 内容 |
|---|---|
| 客户原始诉求 | 建档 |
"""
    doc = _write_doc(tmp_path, text, name="internal-light.md")
    draft = fm.draft_from_discovery(doc.read_text(encoding="utf-8"), doc_path=doc)
    assert draft["series"] == "internal-light"


def test_invalid_series_rejected(tmp_path, capsys):
    text = """# Discovery：组名不合法

> 关联任务组：FDE V02
> 业务负责人签字：周明（研发）
"""
    doc = _write_doc(tmp_path, text, name="weird.md")
    rc = fm.main(["from-discovery", str(doc)])
    assert rc != 0
    assert "拒绝" in capsys.readouterr().err


def test_dry_run_does_not_write(tmp_path, capsys):
    doc = _write_doc(tmp_path, INTERNAL_LIGHT_DOC)
    target = doc.with_name("internal-light.memory.json")
    rc = fm.main(["from-discovery", str(doc), "--dry-run"])
    assert rc == 0
    out = capsys.readouterr().out
    draft = json.loads(out)  # stdout 只有草稿 JSON
    assert draft["schema"] == "fde.memory/v1"
    assert draft["series"] == "internal-light"
    assert not target.exists()


def test_writes_default_path_and_refuses_overwrite(tmp_path, capsys):
    doc = _write_doc(tmp_path, INTERNAL_LIGHT_DOC)
    target = doc.with_name("internal-light.memory.json")

    rc = fm.main(["from-discovery", str(doc)])
    assert rc == 0
    assert target.is_file()
    original = target.read_text(encoding="utf-8")
    data = json.loads(original)
    assert data["series"] == "internal-light" and data["schema"] == "fde.memory/v1"

    # 已存在 → 报错且原文件不变
    rc = fm.main(["from-discovery", str(doc)])
    assert rc != 0
    assert target.read_text(encoding="utf-8") == original

    # --force 覆盖
    doc.write_text(INTERNAL_LIGHT_DOC.replace("MOU", "MOU "), encoding="utf-8")
    rc = fm.main(["from-discovery", str(doc), "--force"])
    assert rc == 0


def test_out_path_respected(tmp_path, capsys):
    doc = _write_doc(tmp_path, V02_DOC, name="fde-v02.md")
    out = tmp_path / "custom" / "fde-v02.memory.json"
    rc = fm.main(["from-discovery", str(doc), "--out", str(out)])
    assert rc == 0
    assert out.is_file()
    assert json.loads(out.read_text(encoding="utf-8"))["series"] == "fde-v02"
    # 默认路径未被创建
    assert not doc.with_name("fde-v02.memory.json").exists()


def test_missing_doc_rejected(tmp_path, capsys):
    rc = fm.main(["from-discovery", str(tmp_path / "discovery" / "nope.md")])
    assert rc != 0
    assert "不存在" in capsys.readouterr().err


def test_signer_without_role_not_invented(tmp_path):
    """签字人没写角色 → 不编角色，stakeholders 留空。"""
    text = """# Discovery：只有姓名

> 关联任务组：no-role
> 业务负责人签字：周明
"""
    draft = fm.draft_from_discovery(text)
    assert draft["series"] == "no-role"
    assert draft["stakeholders"] == []
    assert fm.check_snapshot(draft)["errors"] == []


def test_placeholder_signer_skipped(tmp_path):
    text = """# Discovery：占位签字

> 关联任务组：pending-doc
> 业务负责人签字：<姓名>（<角色>）
"""
    draft = fm.draft_from_discovery(text)
    assert draft["series"] == "pending-doc"
    assert draft["stakeholders"] == []


def test_existing_t1407_commands_unaffected(tmp_path, capsys):
    """T-1407 既有命令行为不变（本卡不改它们）。"""
    p = tmp_path / "discovery" / "fde-v02.memory.json"
    assert fm.main(["init", "--series", "fde-v02", "--out", str(tmp_path / "discovery")]) == 0
    assert fm.main(["add-term", str(p), "--term", "MOU", "--meaning", "备忘录"]) == 0
    assert fm.main(["check", str(p), "--strict", "--json"]) == 1  # 空数组 strict 失败
    capsys.readouterr()
    assert fm.main(["add-stakeholder", str(p), "--name", "周明", "--role", "负责人"]) == 0
    assert fm.main(["add-redline", str(p), "--text", "数据不出境"]) == 0
    assert fm.main(["add-quirk", str(p), "--text", "金额按分存储"]) == 0
    assert fm.main(["add-history", str(p), "--summary", "签字完成", "--date", "2026-12-28"]) == 0
    assert fm.main(["check", str(p), "--strict"]) == 0