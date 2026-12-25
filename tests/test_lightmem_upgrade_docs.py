"""文档守卫：lightmem 一键安全重启升级（第一层）文档必须可执行、与实现/边界一致。

不是「文件存在」检查：校验命令/参数/退出码与 Go 实现一致、备份/验证/回滚边界
写清楚、三份旧文档确实接到统一手册并纠正「只看 /healthz」的旧做法。
"""

from __future__ import annotations

import re
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
UPGRADE_DOC = ROOT / "docs" / "upgrade.md"
GETTING_STARTED = ROOT / "GETTING_STARTED.md"
LINUX_SETUP = ROOT / "manuals" / "linux-setup.md"
RC_README = ROOT / "integrations" / "lims-088-rc.d" / "README.md"
CLI_GO = ROOT / "kernel" / "cmd" / "lightmem-upgrade" / "cli.go"
MODEL_GO = ROOT / "kernel" / "cmd" / "lightmem-upgrade" / "internal" / "upgrade" / "model.go"

DOCS = [UPGRADE_DOC, GETTING_STARTED, LINUX_SETUP, RC_README]
README = ROOT / "README.md"
ENTRY_DOCS = [README, GETTING_STARTED, LINUX_SETUP, RC_README]


def _read(path: Path) -> str:
    assert path.is_file(), f"缺少文档：{path.relative_to(ROOT)}"
    text = path.read_text(encoding="utf-8")
    assert text.strip(), f"文档为空：{path.relative_to(ROOT)}"
    return text


def _section(text: str, heading: str) -> str:
    """取出某个 Markdown 标题到下一个同级/更高级标题之间的正文。"""
    m = re.search(rf"^({re.escape(heading)}\s.*)$", text, flags=re.M)
    assert m, f"缺少章节：{heading}"
    level = len(heading)
    rest = text[m.end():]
    nxt = re.search(rf"^#{{1,{level}}}\s", rest, flags=re.M)
    return rest[: nxt.start()] if nxt else rest


def test_upgrade_doc_is_operator_runbook_with_all_commands_and_flags():
    text = _read(UPGRADE_DOC)

    # 三个子命令必须都有可直接复制执行的示例
    assert "lightmem-upgrade plan --source" in text
    assert "lightmem-upgrade apply --source" in text
    assert "lightmem-upgrade rollback" in text
    # 0.88 一条命令操作
    assert "一条命令" in text
    assert "sudo /home/skywalk/bin/lightmem-upgrade apply --source /home/skywalk/dswork/lightmem" in text

    # CLI 参数必须在手册里有解释
    for flag in ("--source", "--ref", "--root", "--profile", "--enable", "--backup-dir", "--dry-run"):
        assert flag in text, f"手册缺少参数说明：{flag}"

    # plan 只读语义
    assert "不建操作目录" in text and "不写任何文件" in text and "不需要 root" in text
    # apply/rollback 需要 root
    assert "必须以 root 运行" in text
    # 白名单与默认安全策略
    for term in ("task-canvas", "loadout-budget", "白名单", "rc.conf.local", "默认不启新能力"):
        assert term in text, f"手册缺少能力/默认策略说明：{term}"
    assert "PG 真机验证" in text


def test_upgrade_doc_backup_verification_rollback_and_limits_are_truthful():
    text = _read(UPGRADE_DOC)

    # 备份：程序/配置 + PG/SQLite/归档 + 演练 + 权限 + 余量
    for term in (
        "files/kernel.old",
        "files/profile.yaml",
        "files/rc.conf",
        "files/agent-tokens.json",
        "data/pg_dump.fc",
        "pg_dump",
        "pg_restore",
        "scratch DB",
        "VACUUM INTO",
        "WAL",
        "data/lims.sqlite",
        "data/archive.tar.gz",
        "BLOCKED",
        "backup_manifest.json",
        "隔离恢复演练",
        "0700",
        "20%",
        "256MiB",
    ):
        assert term in text, f"手册缺少备份事实：{term}"

    # 重启编排：逆序停、正序启、不用 kill -9 / || true
    assert "逆序" in text and "正序" in text
    assert "kill -9" in text and "|| true" in text
    assert "service <name> stop" in text and "service <name> start" in text

    # 验证闭环（不能只看 healthz 200）
    for term in (
        "/livez",
        "/readyz",
        "/healthz",
        "status=ok",
        "version",
        "401",
        "200",
        "/metrics/kinds",
        "/tools/memory/save",
        "/search",
        "/api/v1/gdpr/forget",
        "upstream_status",
        "sentinel_cleanup",
        "sha256",
    ):
        assert term in text, f"手册缺少验证项：{term}"
    assert "不能只看 `/healthz` 200" in text or "不能只凭 `/healthz` 200" in text

    # 自动回滚边界：只恢复程序/配置/启动参数，不恢复数据库/归档
    assert "绝不恢复或覆盖数据库/归档" in text
    assert "data_restored=false" in text
    assert "不恢复或覆盖数据库" in text or "绝不恢复或覆盖数据库/归档" in text
    assert "回滚失败" in text and "人工" in text

    # 保留策略：无公开 prune，不自动清理
    assert "PruneOperations" in text
    assert "不会自动删除" in text
    assert "prune" in text

    # 未测/不可宣称边界：第一层已真机验收但有条件；第二层已实现但严格零停机 NO-GO
    for term in ("蓝绿", "NO-GO", "systemd", "预编译", "schema", "未测"):
        assert term in text, f"手册缺少边界声明：{term}"
    assert "0.88 真机升级/回滚演练由 T-1267" in text
    assert "第一层有条件 GO" in text
    assert "不代表 0.88 已启用第二层" in text
    # 明确否定蓝绿/热更新，而不是把「热更新」当能力宣传
    assert "不是蓝绿热更新" in text or "不是**零停机" in text or "不是蓝绿" in text

    # T-1271 历史 NO-GO 与原始数字保留；T-1296 复验 GO 与限定边界同步（T-1297）。
    for term in ("T-1271", "46 次 `503 E_READ_ONLY`", "914/914", "production_untouched=true"):
        assert term in text, f"手册丢失 T-1271 历史 NO-GO 事实：{term!r}"
    for term in (
        "T-1295",
        "T-1296",
        "T-1297",
        "GO（仅限",
        "db0231c",
        "829",
        "367",
        "5xx=0",
        "134 次采样 0 违反",
        "idempotent_noop",
        "34,693",
    ):
        assert term in text, f"手册缺少 T-1296 复验同步事实：{term!r}"
    for term in (
        "首次接管仍是维护窗口",
        "网关/MCP 自身二进制升级不保零停机",
        "Solo SQLite 不承诺严格零中断",
        "schema 迁移不自动执行",
        "多活",
        "soak",
    ):
        assert term in text, f"手册缺少 T-1296 复验适用边界：{term!r}"
    # 生产门禁未放宽。
    assert "禁止用于生产" in text
    assert "0.88 生产未启用" in text
    assert "不得宣称 0.88 当前支持生产热更新" in text
    assert "第二层已通过生产发布门禁" not in text.replace("不宣称第二层已通过生产发布门禁", "")
    assert "可以生产切换" not in text


def test_docs_exit_codes_and_commands_match_go_implementation():
    doc = _read(UPGRADE_DOC)
    model = _read(MODEL_GO)
    cli = _read(CLI_GO)

    # Go 侧退出码集合必须与手册表格一致
    code_consts = {
        name: int(val)
        for name, val in re.findall(r"\b(Exit\w+)\s*=\s*(\d+)", model)
    }
    expected = {"ExitOK": 0, "ExitUsage": 2, "ExitRejected": 3, "ExitApplyFailed": 5,
                "ExitRolledBack": 10, "ExitRollbackFailed": 11}
    for name, val in expected.items():
        assert code_consts.get(name) == val, f"Go 退出码 {name} 变化，需同步 docs/upgrade.md：{code_consts}"
        assert f"| {val} |" in doc, f"手册退出码表缺 {val}"
    assert "| 2 |" in doc and "| 3 |" in doc and "| 5 |" in doc and "| 10 |" in doc and "| 11 |" in doc

    # 三个子命令常量与 CLI help 必须存在
    for cmd in ("plan", "apply", "rollback"):
        assert re.search(rf'Command\w+\s*=\s*"{cmd}"', model), f"Go 缺少子命令常量 {cmd}"
    assert "lightmem-upgrade — lightmem 一键安全重启升级" in cli or "lightmem-upgrade" in cli

    # 手册列出的参数必须是 CLI 真正接受的 value flag（--dry-run 单独布尔 flag）
    for flag in ("--source", "--ref", "--root", "--profile", "--enable", "--backup-dir", "--operation-id"):
        assert f'"{flag}"' in cli, f"手册写了 CLI 不接受的参数：{flag}"
    assert '"--dry-run"' in cli


def test_getting_started_links_unified_runbook_and_drops_cp_and_healthz_only():
    text = _read(GETTING_STARTED)
    assert "docs/upgrade.md" in text
    assert "lightmem-upgrade apply --source" in text
    assert "lightmem-upgrade plan --source" in text
    assert "lightmem-upgrade rollback" in text
    assert "不要手工 `cp` 后就上线" in text or "不要只凭 `/healthz`" in text
    assert "不恢复数据库" in text
    assert "--enable task-canvas,loadout-budget" in text
    assert "蓝绿" in text and "NO-GO" in text and "不用于生产" in text
    # 链接目标存在
    assert (ROOT / "docs" / "upgrade.md").is_file()


def test_linux_setup_section_14_1_links_runbook_and_marks_systemd_untested():
    text = _read(LINUX_SETUP)
    # 找到 14.1 标题后的正文
    m = re.search(r"^### 14\.1 .*$", text, flags=re.M)
    assert m, "manuals/linux-setup.md 缺少 §14.1"
    start = m.end()
    nxt = re.search(r"^#{2,3} ", text[start:], flags=re.M)
    body = text[start: start + nxt.start()] if nxt else text[start:]

    assert "docs/upgrade.md" in body
    assert "尚未在 Linux systemd 上真机验收" in body
    assert "systemctl stop" in body and "systemctl start" in body
    # 不再保留「只看 healthz 200」的旧单行验收
    assert "curl -s -o /dev/null -w '%{http_code}\\n' http://127.0.0.1:7443/healthz" not in body
    for term in ("VACUUM INTO", "pg_dump", "version", "401", "200", "/api/v1/gdpr/forget", "蓝绿"):
        assert term in body, f"§14.1 缺少安全升级说明：{term}"
    assert "不自动恢复数据库" in body or "不覆盖数据库或归档" in body
    # 链接可解析
    assert (LINUX_SETUP.parent / "../docs/upgrade.md").resolve() == UPGRADE_DOC.resolve()


def test_rc_readme_links_runbook_and_documents_rc_auth_ability_contracts():
    text = _read(RC_README)
    assert "../../docs/upgrade.md" in text
    assert "lightmem-upgrade plan --source" in text
    assert "lightmem-upgrade apply --source" in text
    assert "lightmem-upgrade rollback" in text

    # MCP 鉴权默认与 fail-closed 语义
    assert "lightmem_mcp_require_auth" in text
    assert "--require-auth" in text
    assert "install_lims_mcp_rc_d.sh" in text
    assert "fail-closed" in text
    assert "LIMS_REQUIRE_AUTH=1" in text
    assert "不会把既有 `YES` 覆盖成 `NO`" in text

    # 能力开关默认 NO、白名单、rc.d 配套
    assert "lightmem_task_canvas" in text and "lightmem_loadout_budget" in text
    assert "--enable task-canvas,loadout-budget" in text
    assert "默认仍是 `NO`" in text
    assert "-task-canvas" in text and "-loadout-budget" in text
    assert "PG 真机验证" in text
    assert "rc.d 脚本体不由升级器自动改写" in text

    # 回滚/清理/蓝绿边界
    assert "data_restored=false" in text
    assert "绝不自动还原数据库或归档" in text
    assert "prune" in text
    assert "不是蓝绿热更新" in text
    assert "NO-GO" in text and "不用于生产" in text
    assert "T-1267" in text
    # 相对链接目标存在
    assert (RC_README.parent / "../../docs/upgrade.md").resolve() == UPGRADE_DOC.resolve()


def test_entry_docs_sync_t1296_reverify_status_and_drop_stale_claims():
    """T-1297：README/GETTING_STARTED/linux-setup/rc.d README 与升级手册的第二层状态口径一致。"""
    for path in ENTRY_DOCS + [UPGRADE_DOC]:
        text = _read(path)
        rel = path.relative_to(ROOT)
        for term in ("T-1271", "NO-GO", "46 次", "503 E_READ_ONLY", "T-1296", "GO（仅限", "不部署"):
            assert term in text, f"{rel} 未同步第二层状态：缺少 {term!r}"
        assert ("不用于生产" in text) or ("禁止用于生产" in text), (
            f"{rel} 未写明第二层不用于生产/禁止用于生产"
        )
        # 过期措辞不得残留
        for stale in (
            "第二层蓝绿网关/切流尚未实现",
            "蓝绿/热替换未实现",
            "第二层尚未实现",
            "第二层尚未上线",
            "第二层蓝绿未实现",
            "第二层尚未上线验收",
        ):
            assert stale not in text, f"{rel} 仍含过期措辞：{stale!r}"
        # 不得把 T-1296 限定范围复验写成生产门禁通过或可切生产。
        assert "第二层已通过生产发布门禁" not in text.replace("不宣称第二层已通过生产发布门禁", "")
        assert "可以生产切换" not in text

    # 主要入口还需写明 T-1296 适用边界（GO 限定范围）。
    for path in (README, GETTING_STARTED, UPGRADE_DOC):
        text = _read(path)
        for term in ("首次接管", "Solo SQLite", "schema", "多活", "soak"):
            assert term in text, f"{path.relative_to(ROOT)} 缺少 T-1296 适用边界：{term!r}"


def test_write_gate_docs_match_actual_bounded_hold_semantics():
    """T-1295 写门控按方法/路径挂起所有写，不识别幂等键；失败后已 quiesce 的槽不自动恢复写权。"""
    design = ROOT / "docs" / "plans" / "lightmem-bluegreen-20261224.md"
    for path in (UPGRADE_DOC, design):
        text = _read(path)
        for wrong in ("仅幂等写", "只对带幂等语义的写放行", "放行/重试"):
            assert wrong not in text, f"{path.relative_to(ROOT)} 误述写门控为只放行幂等写或自动重试：{wrong!r}"
        for term in (
            "不检查幂等键",
            "不自动重放",
            "派发一次",
            "E_WRITE_HANDOFF_QUEUE_FULL",
            "E_WRITE_HANDOFF_TIMEOUT",
            "E_WRITE_DRAIN_TIMEOUT",
            "E_ROLLBACK_HANDOFF_FAILED",
            "E_READ_ONLY",
            "人工",
        ):
            assert term in text, f"{path.relative_to(ROOT)} 缺少写门控真实语义/失败边界：{term!r}"
    upgrade = _read(UPGRADE_DOC)
    assert "在当前 T-1271 **NO-GO** 状态下" not in upgrade
    assert "T-1296 已在 0.88 隔离真机复验取得限定范围 GO" in upgrade


@pytest.mark.parametrize("path", DOCS, ids=lambda p: str(p.relative_to(ROOT)))
def test_no_overclaim_of_automatic_data_restore_or_zero_downtime(path: Path):
    text = _read(path)
    # 不允许出现「自动恢复数据库」这样的承诺
    assert "自动恢复数据库" not in text.replace("不自动恢复数据库", "").replace("不自动还原数据库", "")
    # 不允许把第一层宣称为蓝绿热更新/零停机已支持
    for bad in ("支持蓝绿热更新", "已支持蓝绿", "零停机热更新已上线", "0.88 已完成上线验收"):
        assert bad not in text, f"{path.relative_to(ROOT)} 出现越界宣称：{bad}"
    # 文档中的每个指向 docs/upgrade.md 的相对链接都必须真实存在
    for target in re.findall(r"\]\(([^)]*docs/upgrade\.md[^)]*)\)", text):
        target_clean = target.split("#", 1)[0]
        if target_clean.startswith("http"):
            continue
        assert (path.parent / target_clean).resolve().is_file(), (
            f"{path.relative_to(ROOT)} 中链接 {target} 指向不存在的文件"
        )
