"""T-1233 文档守卫：校验 lightmem 升级计划的关键边界、现状校准、任务地图与量化口径。

只使用 Python 标准库 + pytest，真实读取 docs/plans/lightmem-upgrade-20261223.md 正文；
每一类断言都对正文做语义/结构匹配，不检查文件非空，也不写死 PASS。
"""

from __future__ import annotations

import re
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
PLAN = ROOT / "docs" / "plans" / "lightmem-upgrade-20261223.md"


@pytest.fixture(scope="module")
def plan_text() -> str:
    assert PLAN.is_file(), f"缺少升级计划文档: {PLAN}"
    text = PLAN.read_text(encoding="utf-8")
    assert len(text) >= 5000, "计划文档内容过短，疑似未完整落盘权威草案"
    return text


def assert_patterns(text: str, patterns: list[tuple[str, str]]) -> None:
    missing = [
        label
        for label, pattern in patterns
        if not re.search(pattern, text, flags=re.S | re.I)
    ]
    assert not missing, "计划正文缺少关键内容: " + "；".join(missing)


def test_plan_sections_and_baseline(plan_text: str) -> None:
    assert "lightmem 轻量升级计划" in plan_text
    assert "ec8768abeb21852e5c63b462abb8a00f9b77108d" in plan_text
    assert "lightmem-upgrade-20261223" in plan_text
    assert "lightmem-async-hybrid-probe" in plan_text

    # 0~8 节都必须存在，且每节正文有实质内容（不是只有标题占位）。
    for index in range(0, 9):
        match = re.search(
            rf"^## {index}\..*?$(.*?)(?=^## \d+\.|\Z)",
            plan_text,
            flags=re.M | re.S,
        )
        assert match, f"缺少第 {index} 节"
        assert len(match.group(1).strip()) >= 80, f"第 {index} 节正文过短"


def test_product_boundaries(plan_text: str) -> None:
    assert_patterns(
        plan_text,
        [
            ("Solo 默认起点", r"Solo 是默认起点"),
            ("Go 内核进程 + 已有 SQLite 文件", r"Go 内核进程[^\n]{0,20}SQLite 文件"),
            ("不新增外部数据库/向量库", r"(无需|不能新增)[^\n]{0,80}(PostgreSQL|外部数据库)"),
            ("不新增消息队列/Redis", r"(无需|不能新增)[^\n]{0,80}(Redis|消息队列)"),
            ("不新增常驻提炼 worker", r"(无需|不能新增)[^\n]{0,80}常驻提炼 worker"),
            ("不新增在线/必配 LLM", r"(无需|不能新增)[^\n]{0,80}(在线 LLM|必配 LLM)"),
            ("不新增第三方 Go 依赖", r"(无需|不能新增)[^\n]{0,120}第三方 Go 依赖"),
            ("平台能力可关闭、按需启用", r"平台型能力必须可关闭、按需启用"),
            ("默认关、显式开", r"默认关，显式开"),
            ("轻量是默认路径", r"轻量是默认路径|Solo 是默认起点"),
        ],
    )


def test_current_state_calibration(plan_text: str) -> None:
    assert_patterns(
        plan_text,
        [
            ("八路信号", r"八路信号"),
            ("rank 融合已有", r"rank_fusion|RRF"),
            ("consolidate 已有", r"consolidate"),
            ("scheduler 已有", r"scheduler"),
            ("flush 已有", r"flush"),
            ("drift 已有", r"drift"),
            ("RefStore 已有", r"RefStore"),
            ("ArchiveWithRef 已有", r"ArchiveWithRef"),
            ("摘要外置与摘要校验雏形", r"摘要外置与摘要校验"),
            ("不是完整上下文卸载", r"不是完整的上下文卸载"),
            ("procedure/goal/PkgSkill 边界", r"`?procedure`?[^\n]{0,10}`?goal`?[^\n]{0,10}`?PkgSkill`?"),
            ("不能冒充 Skill 资产", r"不能直接冒充可版本化、可审核的 Skill 资产"),
            ("L0–L3 温度不等于成熟度/可见性", r"L0–L3 温度表示保留/成本，不等于内容成熟度，也不等于可见性"),
            ("已有管道不应重复建设", r"已有维护管道|已有实现|不重复建设"),
        ],
    )


def test_target_architecture(plan_text: str) -> None:
    assert_patterns(
        plan_text,
        [
            ("任务画布", r"任务画布|Task / Node / Edge"),
            ("画布/Ref 视图", r"RefStore（内容寻址）|画布/Ref|Ref 视图"),
            ("Skill 资产", r"Skill 资产|skill 资产模型|Skill 身份"),
            ("目录与证据", r"证据目录|目录与证据|证据链"),
            ("召回装配", r"召回装配|Loadout|预算截断"),
            ("状态机", r"draft → reviewed → active →"),
            ("画布是工作上下文而非普通 fact", r"引用/画布是工作上下文，不是一条自动被长期记忆召回的普通 fact"),
            ("新增状态不改存量语义", r"新增状态默认不改存量语义"),
            ("不改既有 SQL 迁移", r"不修改既有 SQL 迁移文件"),
            ("不破坏旧客户端", r"不破坏旧客户端"),
            ("默认关不等于省略持久化/访问控制/迁移说明", r"默认关闭的新能力不等于可以省略持久化、访问控制或迁移说明"),
        ],
    )


def test_task_map_covers_all_cards_and_dependencies(plan_text: str) -> None:
    rows: dict[str, str] = {}
    for card in range(1233, 1242):
        tid = f"T-{card}"
        match = re.search(rf"^\| {tid} \|.*$", plan_text, flags=re.M)
        assert match, f"任务地图缺少 {tid} 的表格行"
        row = match.group(0)
        assert len(row) >= 60, f"{tid} 的表格行信息不足"
        assert "`" in row, f"{tid} 的路径归属应给出具体文件"
        rows[tid] = row

    # 依赖关系必须与任务卡一致。
    assert "无前置" in rows["T-1233"]
    assert "无前置" in rows["T-1234"]
    assert "依赖 T-1234" in rows["T-1235"]
    assert "依赖 T-1235" in rows["T-1236"]
    assert "无前置" in rows["T-1237"]
    assert "依赖 T-1237" in rows["T-1238"]
    assert "依赖 T-1238" in rows["T-1239"]
    for dep in ("T-1236", "T-1238", "T-1239"):
        assert dep in rows["T-1240"], f"T-1240 应依赖 {dep}"
    assert "依赖 T-1240" in rows["T-1241"]
    assert "独立试点系列" in rows["T-1241"]

    # Mermaid 图必须画出主链与汇合边（节点带标签，如 T1233["…"] --> T1234["…"]）。
    for a, b in (
        ("T1233", "T1234"),
        ("T1234", "T1235"),
        ("T1235", "T1236"),
        ("T1237", "T1238"),
        ("T1238", "T1239"),
        ("T1236", "T1240"),
        ("T1238", "T1240"),
        ("T1239", "T1240"),
    ):
        assert re.search(
            rf"(?m)^\s*{a}(?:\[[^\]]*\])?\s*-->\s*{b}(?:\[[^\]]*\])?\s*$", plan_text
        ), (
            f"Mermaid 缺少依赖边 {a} --> {b}"
        )
    assert 'T1240 -. "实测达到瓶颈才评估" .-> T1241' in plan_text

    assert_patterns(
        plan_text,
        [
            ("并行波次/泳道", r"并行推进与冲突规则|工作上下文泳道|做法资产泳道"),
            ("路径 owner", r"每条路径的 owner|路径的 owner"),
            ("可执行判据", r"可执行判据"),
            ("完成定义", r"完成定义"),
            ("退出/回退条件", r"退出/回退条件"),
            ("条件试点不纳入主线", r"不纳入(主线)?完成判定|不纳入主线"),
            ("每卡程度", r"每张卡要做到什么程度"),
        ],
    )


def test_measurement_and_token_accounting(plan_text: str) -> None:
    assert_patterns(
        plan_text,
        [
            ("token 为主指标", r"以 token 数为主要指标|以 token 数为主"),
            ("字符数", r"字符数"),
            ("UTF-8 字节数", r"UTF-8 字节"),
            ("token 数", r"token 数"),
            ("三者分开报告", r"三者分开"),
            ("不能以字节/字符冒充 token", r"不得互相冒充|字节/字符不等于 token"),
            ("固定中文/英文夹具", r"中文/英文"),
            ("长工具输出/多分支", r"长工具输出/多分支|长输出和多分支"),
            ("不同 tokenizer", r"tokenizer"),
            ("全文 vs 画布摘要 vs 画布+引用注入", r"原始工具全文 vs 画布摘要 vs 画布\+引用注入"),
            ("端到端用量", r"端到端用量"),
            ("成功率", r"成功率"),
            ("状态恢复", r"状态恢复"),
            ("读取延迟", r"读取延迟|延迟"),
            ("磁盘开销", r"磁盘开销|磁盘"),
            ("预算", r"预算"),
            ("对照", r"对照"),
            ("停止线", r"停止线"),
            ("明确阈值", r"30%"),
            ("字符预算服务端确定性执行", r"字符预算可由服务端确定性执行"),
            ("token 预算真实计数或误差上界", r"误差上界"),
            ("未知不得假装精确", r"未知时不得假装精确"),
            ("不把腾讯数字当已获收益", r"不把自报的 61% 或 31–33% 节省写成 lightmem 已实现|不要把腾讯公开宣传的 61% 或 31–33% 直接填入 lightmem 的结果表"),
        ],
    )

    # 宣传数字只能以“否定/降级”口径出现，不能被写成 lightmem 的成果。
    for marker in ("61%", "31–33%"):
        lines = [line for line in plan_text.splitlines() if marker in line]
        assert lines, f"计划应显式提及并降级 {marker} 口径"
        assert any(
            ("不" in line) and ("已实现" in line or "直接填入" in line or "当作" in line)
            for line in lines
        ), f"{marker} 只能作为被否定的外部宣传口径出现"


def test_phased_delivery_and_operations(plan_text: str) -> None:
    assert_patterns(
        plan_text,
        [
            ("先在 SQLite + Solo 小闭环验证", r"先在 SQLite \+ Solo 的小闭环"),
            ("再叠加治理与装配", r"再叠加治理与装配"),
            ("PG/Qdrant 同口径测试", r"PG/Qdrant[^\n]{0,40}同口径测试"),
            ("缺环境显式标注覆盖边界", r"缺环境时显式标注覆盖边界"),
            ("外部依赖不列入场券", r"不把外部依赖或完整平台列为第一阶段的入场券"),
            ("每阶段可独立发布", r"每阶段可独立发布"),
            ("不引入强制迁移", r"不引入强制迁移"),
            ("默认不召回非 active 资产", r"默认不召回草稿、已弃用、归档资产"),
            ("备份恢复纳入交付", r"备份恢复"),
            ("GDPR 删除纳入交付", r"GDPR 删除"),
            ("而非留到最终宣传", r"而非留到最终宣传"),
            ("关闭时旧行为不变", r"关闭时旧行为不变"),
        ],
    )


def test_verification_boundary(plan_text: str) -> None:
    assert_patterns(
        plan_text,
        [
            ("Go 1.25", r"Go 1\.25"),
            ("POSIX 真跑", r"POSIX"),
            ("Windows 不能冒充 PASS", r"Windows 可编辑但不能把「未运行 Go」当 PASS"),
            ("未实测后端/平台须标注", r"未实测的后端/平台须显式标注|PG/Qdrant 未实测不得标全档通过"),
            ("不报假 PASS", r"不报假 PASS|不提交假 PASS"),
            ("默认关的旧行为验证", r"默认关的旧行为都测|关闭时旧行为不变"),
        ],
    )