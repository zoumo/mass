---
okf_version: "0.3"
title: MASS Harness
description: 查阅 MASS 的架构、模块职责、接口合同及开发原则。
license: Apache-2.0
---

# MASS Harness

本目录维护 MASS 的设计、合同与开发原则。每个主题链接到定义其行为的主文。

## 开发与维护

- [harness 工作与写入授权](AGENTS.md#harness-写入授权)
- [编码原则](principles/code-principles.md)
- [测试与验收原则](principles/testing.md)

## 架构与模块

- [总体架构](architecture.md)说明模块依赖、资源所有权和端到端协作。
- [Service](modules/service/design.md)负责 Runtime 协调、启动校正和查询。专门合同包括 [Runtime 模型发现](modules/service/design.md#runtime-模型发现)、[Session 生命周期与归档](modules/service/session.md)、[v7 同步导入](modules/service/import.md)、[v6 异步加载](modules/service/load.md)和[历史提交与发布](modules/service/history.md)。
- [Runtime](modules/runtime/design.md)规定 Registry、[RuntimeCore 与 RuntimeSession](modules/runtime/runtime-core.tsp) 的职责及[启动与连接配置](modules/runtime/design.md#配置与恢复)。实时事件源自 [Agent SDK 主干事件合同](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/events.md)。参见 [MASS 事件转发与历史映射](modules/runtime/events.md)、[Session 初始配置与在线单项更新](modules/runtime/session-config.md)和[默认值合并](modules/runtime/session-defaults.md)。
- [Events](modules/events/design.md)规定实时分发、订阅及 Handler 失败的处理。
- [MetaStore](modules/metastore/design.md)管理资源和并发版本。[EventStore](modules/eventstore/design.md)管理事件追加、查询及查询副本的同步。
- [massctl](modules/massctl/design.md)规定客户端的命令、寻址、输出和请求等待。该页标明已确认的命令和待决的交互行为。

## 接口与承载映射

- [TypeSpec 入口](typespec/README.md)记录当前接口版本和声明位置。
- [共享类型](shared/types.md)、[历史查询结构](shared/history-models.tsp)和[事件处理器接口](modules/events/event-handlers.tsp)定义跨模块使用的值与接口。
- [JSON-RPC](bindings/jsonrpc.md)和 [WebSocket](bindings/websocket.md)分别规定业务方法与传输行为。
- [Go JSON-RPC 绑定](bindings/go-jsonrpc.md)和 [Go 订阅映射](bindings/go-events.md)规定 Go 接口可见的行为。
- [存储绑定](bindings/storage.md)规定落盘格式和升级兼容。

## 架构决策

- [ADR-0001：暂不预设业务消息容量限制](adr/0001-defer-http-capacity-limits.md)。
- [ADR-0002：允许 MCP HTTP 请求头使用字面值](adr/0002-mcp-http-header-values.md)。
- [ADR-0003：发现并登记默认 Claude 和 Codex Runtime](adr/0003-register-default-runtimes.md)。
- [ADR-0004：massd 的测试分层与验收边界](adr/0004-massd-test-layers.md)。
- [ADR-0005：Superagent 的测试分层与验收边界](adr/0005-superagent-test-layers.md)。
- [ADR-0006：按 SDK 对象管理运行与会话，按持久身份恢复](adr/0006-runtime-core.md)。
- [ADR-0007：保留每次交付，历史按条目原位更新](adr/0007-history-revisions.md)。
- [ADR-0008：在操作结果未知时继续使用 Session](adr/0008-session-uncertainty.md)。

## 设计历史

[更新记录](log.md)按日期记录设计变化。
