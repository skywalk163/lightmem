"""T-1708：lightmem 版本号 +0.0.1（0.2.0 → 0.2.1）真源一致性守卫。

锁定 MCP / SDK / OpenAPI 三处版本真源全部为 0.2.1，且 CHANGELOG 顶部有对应条目。
"""
from __future__ import annotations

import re
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
EXPECTED = "0.2.1"


def _text(rel: str) -> str:
    return (ROOT / rel).read_text(encoding="utf-8")


def test_mcp_default_version_constant():
    text = _text("kernel/mcp.go")
    m = re.search(r'MCPDefaultVersion\s*=\s*"([^"]+)"', text)
    assert m, "kernel/mcp.go 找不到 MCPDefaultVersion"
    assert m.group(1) == EXPECTED


def test_mcp_healthz_version():
    text = _text("kernel/mcp_transport.go")
    m = re.search(r'"version"\s*:\s*"([^"]+)"', text)
    assert m, "kernel/mcp_transport.go 找不到 healthz version 字段"
    assert m.group(1) == EXPECTED


def test_mcp_main_set_server_version_and_log():
    text = _text("kernel/cmd/lightmem-mcp/main.go")
    assert f'SetServerVersion("{EXPECTED}")' in text
    assert f"lightmem-mcp v{EXPECTED} base=%s" in text
    assert 'SetServerVersion("0.2.0")' not in text


def test_python_sdk_version():
    text = _text("sdk/python/lightmem_sdk.py")
    m = re.search(r'^__version__\s*=\s*"([^"]+)"', text, re.MULTILINE)
    assert m and m.group(1) == EXPECTED
    doc = text.split('"""', 2)[1]
    assert f"{EXPECTED} —" in doc, "SDK 模块文档版本历史缺少 0.2.1 条目"


def test_openapi_info_version():
    text = _text("docs/api.openapi.yaml")
    m = re.search(r"^info:\s*$.*?^\s+version:\s*(\S+)\s*$", text, re.MULTILINE | re.DOTALL)
    assert m, "docs/api.openapi.yaml 找不到 info.version"
    assert m.group(1) == EXPECTED


def test_changelog_top_entry():
    text = _text("CHANGELOG.md")
    assert text.lstrip().startswith("# Changelog")
    m = re.search(r"^##\s+(\S+)\s+—\s+(\d{4}-\d{2}-\d{2})（(.+?)）", text, re.MULTILINE)
    assert m, "CHANGELOG 顶部找不到正式版本条目"
    assert m.group(1) == EXPECTED
    assert m.group(2) == "2026-12-30"
    assert "FDE v0.8" in m.group(3)
