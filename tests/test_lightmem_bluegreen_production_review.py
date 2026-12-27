"""T-1323 守卫：第二层蓝绿上线评审报告的结论、边界、证据数字与只读口径。

只读检查文档与仓库默认值，不联网、不 ssh、不修改任何生产配置。
"""
from pathlib import Path
import re

ROOT = Path(__file__).resolve().parents[1]
DOC = ROOT / "docs" / "plans" / "lightmem-bluegreen-production-review.md"
RESULTS = ROOT / "docs" / "plans" / "lightmem-bluegreen-results.md"
BLUEGREEN_PLAN = ROOT / "docs" / "plans" / "lightmem-bluegreen-20261224.md"
SAFE_UPGRADE_RESULTS = ROOT / "docs" / "plans" / "lightmem-safe-upgrade-results.md"
GATEWAY_MAIN = ROOT / "kernel" / "cmd" / "lightmem-gateway" / "main.go"


def _doc() -> str:
    assert DOC.is_file(), f"缺少评审报告: {DOC}"
    return DOC.read_text(encoding="utf-8")


def test_评审文档存在且包含必需章节():
    text = _doc()
    assert len(text) > 2000, "评审报告内容过短，缺少可执行细节"
    for heading in (
        "决策摘要",
        "前置条件清单",
        "上线步骤",
        "回滚预案",
        "不承诺范围",
        "风险登记表",
        "GO / NO-GO 判定表",
    ):
        assert heading in text, f"缺少章节: {heading}"


def test_决策摘要覆盖上线形式与用户拍板项():
    text = _doc()
    assert "维护窗口" in text and "takeover" in text
    assert "zero_downtime_claim=false" in text
    assert "不建议现在直接上线" in text or "不建议立即上线" in text
    # 必须列出用户拍板点
    for needle in (
        "是否部署 `lightmem-gateway`",
        "维护窗口",
        "task-canvas",
        "loadout-budget",
        "回滚责任人",
    ):
        assert needle in text, f"决策点缺失: {needle}"


def test_引用_T1296_真实数字且保留_T1271_历史_NOGO():
    text = _doc()
    # T-1296 复验数字
    for needle in ("829/829", "367/367", "134", "5xx=0", "production_untouched=true"):
        assert needle in text, f"缺少 T-1296 真实数字: {needle}"
    # T-1271 历史 NO-GO 与 46 次 503 保留
    assert "T-1271" in text
    assert "46 次 `503 E_READ_ONLY`" in text
    assert "NO-GO" in text
    assert "历史 NO-GO 保留" in text or "历史 NO-GO" in text
    # 不能改写历史 NO-GO
    assert re.search(r"T-1271[^\n]{0,80}NO-GO", text), "T-1271 必须明确标为 NO-GO"
    # 与证据文档交叉核对，防止评审文档凭空造数
    results = RESULTS.read_text(encoding="utf-8")
    assert "T-1296" in results and "T-1271" in results
    assert "829 / 829 / 0" in results
    assert "367 / 367 / 0" in results
    assert "134" in results
    assert "503`=46" in results or "46 次 `503 E_READ_ONLY`" in results or "503 E_READ_ONLY" in results


def test_待补与后续证据更新不得夸大():
    lines = _doc().splitlines()
    # 仍待补的三项：必须如实标待补且不得写成已满足
    pending = {
        "监控与告警": ("监控与告警", "待补"),
        "维护窗口与生产基线": ("0.88 维护窗口与生产基线", "待补"),
        "回滚演练与责任人": ("回滚预案演练与责任人", "待补"),
    }
    for name, (keyword, expected_status) in pending.items():
        matched = [ln for ln in lines if keyword in ln]
        assert matched, f"前置条件表缺少: {name}"
        assert any(expected_status in ln for ln in matched), f"{name} 必须如实标 {expected_status}"
        for ln in matched:
            assert "已满足" not in ln, f"{name} 不得写成已满足: {ln}"
    # 2026-12-28 证据更新：soak / 多活边界 / MinIO 三项按后续卡如实更新，且仍不得标已满足
    updated = {
        "长时 soak（72h 级稳定运行）": ("已补证", "T-1345", "120/120"),
        "多活/跨机边界结论": ("已补证", "T-1326", "不支持"),
        "MinIO 远端归档": ("已实现", "T-1327", "0.88 真连"),
    }
    for keyword, needles in updated.items():
        matched = [ln for ln in lines if keyword in ln]
        assert matched, f"前置条件表缺少: {keyword}"
        assert any(all(n in ln for n in needles) for ln in matched), (
            f"{keyword} 缺少 2026-12-28 证据更新标记 {needles}")
        for ln in matched:
            assert "已满足" not in ln, f"{keyword} 不得写成已满足: {ln}"
    text = _doc()
    for task in ("T-1324", "T-1325", "T-1326", "T-1327", "T-1343", "T-1344", "T-1345"):
        assert task in text, f"缺少后续任务引用: {task}"
    assert "历史 NO-GO 保留" in text or "历史 NO-GO" in text
    assert "BLOCKED" in text and "blocked" in text
    assert "不承诺" in text and "不在承诺" in text


def test_不承诺边界齐全():
    text = _doc()
    for needle in (
        "Solo SQLite 不承诺严格零中断",
        "网关/MCP 自身二进制升级不保零停机",
        "schema 迁移不自动",
        "多活 / 多实例 / 跨机负载均衡不在承诺",
        "首次 takeover 仍是维护窗口",
        "T-1271 历史 NO-GO 保留",
    ):
        assert needle in text, f"缺少不承诺边界: {needle}"


def test_不把生产描述成已启用网关():
    text = _doc()
    # 必须明确现状：仍直连、未部署、默认不启用
    assert "0.88 生产仍直连内核" in text
    assert "网关未部署" in text
    assert "第二层默认不启用" in text
    assert ":18443" in text and ":18444" in text
    # 不允许出现肯定式“生产已部署/已启用/已切换/已上线网关”的断言
    forbidden = [
        r"0\.88\s*生产(?:已|已经)(?:部署|启用|切换|上线)",
        r"生产(?:已|已经)启用(?:网关|蓝绿)",
        r"已实现无缝热(?:更新|替换)",
    ]
    for pat in forbidden:
        for m in re.finditer(pat, text):
            ctx = text[max(0, m.start() - 60): m.end() + 20]
            assert re.search(r"不得|不承诺|未|非|禁止|不能|不构成|不宣称", ctx), (
                f"非否定语境出现生产已启用表述: {ctx}")
    # 文档末尾的否定句只能以“不得把本评审表述为…”出现
    for m in re.finditer(r"已部署网关", text):
        ctx = text[max(0, m.start() - 20): m.end() + 10]
        assert "不得" in ctx, f"出现非否定语境的生产已部署表述: {ctx}"


def test_回滚预案含触发条件命令与验证项():
    text = _doc()
    for needle in (
        "触发条件",
        "POST /control/v1/rollback",
        "数据不动",
        "回滚后验证项",
        "data_identity",
        "lease",
    ):
        assert needle in text, f"回滚预案缺少: {needle}"
    assert "503 E_READ_ONLY" in text and "504 E_WRITE_DRAIN_TIMEOUT" in text


def test_代码默认值仍为未部署且不自动启动():
    main_go = GATEWAY_MAIN.read_text(encoding="utf-8")
    assert "NOT deployed or enabled by default" in main_go
    assert "never auto-started" in main_go
    assert "Default direct deployment is untouched" in main_go
    assert "gateway_not_taken_over" in main_go
    assert "--write-hold-timeout 30s" in main_go
    assert "--write-max-queued 1024" in main_go
    assert "zero_downtime_claim=false" not in main_go  # 该字段在验收输出/文档中，不在启动默认承诺里


def test_证据文档存在且互相一致():
    for p in (RESULTS, BLUEGREEN_PLAN, SAFE_UPGRADE_RESULTS):
        assert p.is_file(), f"缺少证据文档: {p}"
    text = _doc()
    results = RESULTS.read_text(encoding="utf-8")
    assert "T-1296" in results and "§10" in results
    assert "db0231c4fe46702fb8b036030847f805011807b8" in text  # T-1295 合入提交
    assert "db0231c4fe46702fb8b036030847f805011807b8" in results
    assert "0.88 生产仍直连内核" in text
    # 可选能力默认 NO 的表述来自第一层证据/计划
    assert "task-canvas" in text and "loadout-budget" in text
    assert "NO" in text


def test_文档不含密钥或令牌形态():
    text = _doc()
    secret_patterns = [
        r"sk-[A-Za-z0-9_-]{16,}",
        r"Bearer\s+[A-Za-z0-9._~+/=-]{16,}",
        r"token\s*[=:]\s*[A-Za-z0-9._~+/=-]{16,}",
        r"password\s*[=:]\s*\S{8,}",
        r"-----BEGIN [A-Z ]*PRIVATE KEY-----",
        r"eyJ[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{10,}",
    ]
    for pat in secret_patterns:
        assert not re.search(pat, text, flags=re.IGNORECASE), f"检测到疑似密钥形态: {pat}"
    assert "0600" in text  # 令牌文件只按文件权限引用
    assert "不在文档/日志记录明文" in text