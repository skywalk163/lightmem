# Changelog

## 0.2.1 — 2026-12-30（FDE v0.8 收官发布）

> 第十轮收官小版本（patch +0.0.1），版本号在 MCP / SDK / OpenAPI 三处真源统一为 0.2.1。

### Changed

- **MCP 服务端**：`kernel/mcp.go` 的 `MCPDefaultVersion`、`kernel/mcp_transport.go` `/healthz` 的 `version`、
  `kernel/cmd/lightmem-mcp/main.go` 的 `SetServerVersion` 与 stdio 启动日志统一为 `0.2.1`。
- **Python SDK**：`sdk/python/lightmem_sdk.py` 的 `__version__` 与版本历史更新为 `0.2.1`。
- **OpenAPI 契约**：`docs/api.openapi.yaml` 的 `info.version` 更新为 `0.2.1`。

### Tests

- 新增 `tests/test_T1708_version_bump.py` 断言上述真源全部为 `0.2.1`；历史文档/报告中的旧版本记录不改。
