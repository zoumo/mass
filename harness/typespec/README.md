---
type: Contract
title: TypeSpec 合同入口
description: MASS 的当前接口版本、模块声明、共享数据类型与绑定。
status: stable
generated:
  by: "codex/group/coder"
  at: "2027-01-01T21:34:41+08:00"
interface_version: v0.3.63
sources:
- id: direction
  resource: 项目负责人在 2026-10-19 关于应用服务与运行时拆分的讨论
  title: 两个模块的职责与依赖
---

# TypeSpec 合同入口

合同版本见本页元数据的 `interface_version`，独立于 [MASS 应用协议版本](../bindings/jsonrpc.md#初始化与版本)。[main.tsp](main.tsp) 汇集下列模块和绑定的声明。

| 模块或绑定 | 声明与语义 |
| --- | --- |
| Service | [资源管理接口](../modules/service/main.tsp)、[Session 生命周期](../modules/service/session.md)、[同步导入](../modules/service/import.md)、[历史存取](../modules/service/history.md) |
| Runtime | [Registry 与 RuntimeCore 接口](../modules/runtime/main.tsp)、[交互](../modules/runtime/interactions.md)、[Session 配置](../modules/runtime/session-config.md)、[Runtime 默认值](../modules/runtime/session-defaults.md) |
| MetaStore | [元数据存储接口](../modules/metastore/main.tsp)、[提交与查询](../modules/metastore/design.md) |
| EventStore | [事件存储接口](../modules/eventstore/main.tsp)、[历史读取与同步](../modules/eventstore/design.md) |
| Events | [实时分发接口](../modules/events/main.tsp)、[事件处理器](../modules/events/event-handlers.tsp)、[订阅](../modules/events/observation.tsp)、[Go 订阅映射](../bindings/go-events.md) |
| JSON-RPC | [消息与方法](../bindings/jsonrpc.tsp)、[协议语义](../bindings/jsonrpc.md)、[v6 可选扩展](../bindings/jsonrpc.md#v6-可选扩展)、[WebSocket 承载](../bindings/websocket.md)、[Go 适配](../bindings/go-jsonrpc.md) |
| v7 Runtime | [方法声明](../bindings/runtime-v7.tsp)、[参数与解析规则](../bindings/jsonrpc.md#v7-runtime-绑定)；尚未启用，不改变 v6 握手 |
| v7 Session | [方法与结构](../bindings/jsonrpc-session-v7.tsp)、[身份与寻址](../bindings/jsonrpc.md#v7-session-身份)、[创建与恢复](../bindings/jsonrpc.md#v7-创建与恢复)、[交接](../bindings/jsonrpc.md#v7-交接)、[独立 Prompt](../bindings/jsonrpc.md#v7-独立-prompt)、[操作回执](../bindings/jsonrpc.md#v7-session-操作回执)；尚未启用，不改变 v6 握手 |
| v7 观察 | [Session 列表、历史与订阅](../bindings/jsonrpc-observe-v7.tsp)、[分页与事件来源规则](../bindings/jsonrpc.md#v7-列表历史与订阅)；尚未启用，不改变 v6 握手 |

共享值包括[状态](../shared/states.tsp)、[配置与接受证据](../shared/types.tsp)、[输入与错误](../shared/models.tsp)、[历史分页](../shared/history-models.tsp)和[内容块](../shared/content-blocks.tsp)。

[结构化能力与工具选项](../modules/runtime/models.tsp)直接采用 [SDK Capabilities、ToolOptions 和 EffectiveTools](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/core.tsp)。

[输入回执](../shared/models.tsp)采用 [SDK InputReceipt](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/core.tsp)，保留 SDK 对提交身份和结果组合的约束。

[SessionEvent](../modules/runtime/session-events.tsp) 将 MASS 寻址加到 [SDK 普通事件联合](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/events.tsp)。[HistoryPage](../shared/history-models.tsp) 使用 `HistoryEvent`，只返回完整业务事实并保留回放来源。参见 [SDK 实时示例](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/event-examples.tsp)和 [MASS 寻址和回放来源示例](../modules/runtime/event-examples.tsp)。
