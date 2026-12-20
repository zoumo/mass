---
type: Agent Instructions
title: 非 harness 文档维护与归属规则
status: stable
description: "规定 mass 仓库非 harness 文档的目录归属、语种边界、单一事实来源与组件级 ADR 索引。"
tags: [documentation, maintenance, governance]
sources:
  - id: repo-agents
    resource: "../AGENTS.md"
    title: "仓库 Agent 入口"
  - id: harness-agents
    resource: "../harness/AGENTS.md"
    title: "harness 工作与文档维护规则"
---

# 非 harness 文档维护与归属规则

开始任务前先读 [仓库 Agent 入口](../AGENTS.md) 与 [harness 入口](../harness/index.md)。`harness/` 目录的写入授权、OKF 元数据与合同归属继续遵循 [harness 工作与文档维护规则](../harness/AGENTS.md)；本文件规定 `harness/` 之外全部文档的归属与维护边界。

## 文档归属

| 路径 | 归属内容 | 维护约定 |
|---|---|---|
| [`harness/`](../harness/index.md) | 会话服务架构、模块设计、协议与存储合同、TypeSpec、编码与测试原则 | 唯一权威设计来源；任何写入均须人类明确授权 |
| `docs/` | 仓库级非 harness 指南：[快速上手](quick-start.md)、[开发指南](development.md)、[升级指南](upgrading.md) 与本文件 | `docs/development.md` 是工具前置准备与完整 `mise` 任务清单的唯一来源；`docs/upgrading.md` 集中维护历史版本升级与迁移步骤 |
| [`massd/`](../massd/README.md) | `massd` 运维配置、[Go 客户端](../massd/pkg/client/README.md)、[验收](../massd/docs/acceptance.md)、[录制](../massd/docs/recording.md)、[性能](../massd/docs/performance.md) 与组件级 ADR | 描述当前版本运维与验证方式；合同细节直接链接 `harness/` |
| [`superagent/`](../superagent/README.md) | Core 部署与 Compose 运维、[Core HTTP API](../superagent/docs/api/core.md)、[Role MCP 与编排](../superagent/docs/architecture/role-mcp.md)、[OpenAPI](../superagent/docs/api/openapi.json)、[Telemetry](../superagent/docs/operations/telemetry.md)、[Triggers](../superagent/docs/modules/triggers.md)、[验收](../superagent/docs/operations/acceptance.md)、[性能](../superagent/docs/operations/performance.md) 与组件级 ADR | 描述当前版本接口、部署与排障方式；避免与 OpenAPI 或部署指南大段重复 |
| [`extensions/cua/`](../extensions/cua/README.md) | CUA MCP 工具参考 | 仅维护工具调用合同，部署与迁移链接回 `superagent/` 与 `docs/upgrading.md` |
| [`GLOSSARY.md`](../GLOSSARY.md) | 领域术语与 `_Avoid_` 边界 | 保持简洁定义并链接 `harness/` 合同，不复制模块内部实现细节 |
| [`README.md`](../README.md) / [`AGENTS.md`](../AGENTS.md) | 仓库总览、高频命令子集与总导航 | 仅保留高频入口命令与文档导航，不复制完整任务表或历史升级步骤 |

## 语种与维护原则

- **语种边界**：对外用户 README、开发与测试指南、运维与升级文档、API 参考及组件文档统一使用英文；仓库级 Agent 指南（`AGENTS.md`、`docs/AGENTS.md`、`harness/AGENTS.md`）与 `GLOSSARY.md` 保持中文。不在英文目录中保留零散的中文笔记。
- **单一事实来源**：每项配置说明、命令表、前置准备和升级步骤只维护一处，其余位置仅保留必要差异与相对链接。
- **只描述当前行为**：日常 README 与指南聚焦当前版本用法；历史版本升级步骤统一归入 [升级指南](upgrading.md)。实现演变和历史过程由 Git 保存，不在文档中长期保留缺口流水账、过时调研笔记或临时验收清单。
- **链接与源码引用**：非 harness 文档可使用相对路径链接源码、同仓文档和 `harness/` 合同；移动、删除或重命名文档与标题时，须同步检查并更新所有引用（含运行时错误消息引用的文档锚点）。
- **组件级 ADR 原则**：组件级 ADR 就近存放在 `<component>/docs/adr/`，保持历史原文不改写；若后续实现行为相对原决策有演进，在下方索引与对应组件 README 中注明有效结论及当前行为文档链接。仓库级 ADR 归 [`harness/index.md`](../harness/index.md)。

## 组件级 ADR 索引

| 组件 | ADR | 状态与当前说明 |
|---|---|---|
| `massd` | [0001: Give SQLite metadata authority its own layout](../massd/docs/adr/0001-distinguish-sqlite-authority-from-legacy-projection.md) | 现行有效：SQLite 元数据权威库使用独立的 `metadata-authority.sqlite` 与 `.metadata-sqlite.json`，与旧 `metadata.sqlite` 投影隔离。 |
| `superagent` | [0001: Use one MASS RPC boundary in both deployment modes](../superagent/docs/adr/0001-use-one-mass-rpc-boundary.md) | 进程内统一 RPC 边界结论仍有效；默认挂载与使用 `admin.token` 认证的当前行为以 [Superagent 部署指南](../superagent/README.md#running-mass-inside-core) 为准。 |
| `superagent` | [0002: Settle Session input with acceptance evidence](../superagent/docs/adr/0002-settle-session-input-with-evidence.md) | 接受证据与同身份去重原则有效。新输入获准后，旧尝试仅核对历史，重投须经 Operator 确认。跨代隔离见[恢复后的投递规则](../superagent/docs/architecture/role-mcp.md#delivery-after-recovery)。 |
