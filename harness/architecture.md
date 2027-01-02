---
type: Architecture
title: MASS 总体架构
description: MASS 整体逻辑架构：外部入口、模块职责与依赖、资源与运行、事件与持久化及跨模块生命周期。
status: stable
generated:
  by: "antigravity/gemini-4-neon"
  at: "2026-12-13T18:42:00+08:00"
sources:
- id: direction
  resource: 项目负责人在 2026-10-19 本次 Runtime 职责讨论中的说明
  title: Service、Store 与 Runtime 的职责和协作
---

# MASS 总体架构

本文描述 MASS 的整体逻辑架构：CLI 与客户端如何通过 JSON-RPC 进入 Service，Service 如何依赖 Store 与 Runtime，以及资源、原生运行、事件和历史如何协作。模块内部职责与不变量分别由各模块的 design.md 维护；具体 API、数据结构和错误由 TypeSpec 合同维护。

## 模块职责与依赖

| 模块 | 职责 | 接口 |
|---|---|---|
| [Service](modules/service/design.md) | 输入输出、业务校验、资源状态与操作编排 | RuntimeService、SessionService |
| [MetaStore](modules/metastore/design.md) | 资源 CRUD、generation、版本与唯一性；配置选择权威后端 | MetaStore |
| [EventStore](modules/eventstore/design.md) | 文件权威的事件追加与 SQL 查询投影 | EventStore |
| [Events](modules/events/design.md) | 每 Session 一个 Broadcast，统一管理 Handler，订阅封装队列 Handler | EventBroadcast、EventHandler、EventSubscription |
| [Runtime](modules/runtime/design.md) | 类型配置、Core 构造、实际运行与原生会话 | RuntimeRegistry、RuntimeCore、RuntimeSession |

```text
CLI / 客户端 → JSON-RPC over WebSocket
          │
          ▼
Service：RuntimeService / SessionService
       ├─ MetaStore：元数据；配置选择 sqlite（默认）或 file 权威
       ├─ EventStore：事件历史查询；文件权威 → 可重建 SQL 查询副本
       ├─ Events：每 Session 一个 EventBroadcast → 统一 Handler（订阅为队列 Handler）
       └─ Runtime：RuntimeRegistry → RuntimeCore → RuntimeSession
```

Service 独占 Runtime 名称到当前运行绑定的映射，并装配每个 Session 的实时 Handler。Events 核心只接收事件，不反向依赖 Service 或存储实现。两个 Store 各自打开、提交和恢复，跨 Store 的操作由 Service 协调。Runtime 接受运行合同和共享值，持久目录与分页只由 Service 和存储解释。[^direction]

## 外部入口与服务实例

公共业务入口统一为 [JSON-RPC 2.0](bindings/jsonrpc.md)。独立部署的 massd 使用 [WebSocket](bindings/websocket.md)。Superagent Core 可连接独立实例，也可在进程内启动 MASS，再用独立的逻辑连接调用同一 JSON-RPC 分发器。每个实例独占一个 MASS 数据目录。

客户端默认以一条连接发送普通 RPC，每个订阅使用独立连接；它们使用相同认证、initialize 和方法集，不增加连接角色协议。连接被驱逐只影响该连接的观察和响应，已接纳业务仍由 Service 结算。数据目录保持单 writer，先取得存储所有权再执行启动校正和业务接纳。

Service 不引用传输对象，JSON-RPC 方法数据不依赖 WebSocket 帧或路径。未来可增加 HTTP JSON-RPC 或重新映射为 REST/SSE，需另行定义认证、通知承载和订阅归属；不预建多传输框架，业务身份与持久格式不因传输替换而改变。

## 资源与运行的区别

Runtime 资源保存期望 spec 与可观察状态，停止后仍可查询。RuntimeRegistry 校验类型配置，按类型、实例名与配置构造并原子登记未启动的 Core，并在确认释放后由 Service 调用 remove 移除登记。Service 独占当前运行绑定映射，保留原 Core、配置快照与在途操作。启动成功后，Service 记录 appliedGeneration。期望配置变化只影响后续运行；版本一致也不能证明健康。

Session 以全局 sessionId 标识，或按 namespace/name 寻址。它通过 Runtime 名称确定归属。Session 初始值、当前运行的单项变更和打开时解析的默认值各有自己的生效时间。见[配置合同](modules/runtime/session-config.md)与[默认值合同](modules/runtime/session-defaults.md)。

## 创建与恢复

1. Service 在开放业务接口前[校正持久状态](modules/service/design.md#服务重启与状态校正)，应用实例按部署模式[发现并登记缺失的默认 Runtime](modules/service/design.md#runtimeconfig-与实例登记)。查询资源、历史或订阅只读已有身份。
2. 创建或恢复 Session 时，Service 预留目标并按需协调 Runtime 启动；启动成功后通过 RuntimeCore.newSession 构造本次附着的 RuntimeSession，先启动其唯一事件流消费，再调用 RuntimeSession.open 提交本次打开或恢复配置。打开时由该对象返回原生 ID，Service 原子登记 ID、名称与归属后才公开成功。持久化失败由原操作清理自己的资源，结果未知时继续承担责任。
3. [恢复](modules/service/session.md#恢复)先验证持久身份、原归属、公共历史与 SDK 返回的会话身份，再连接同一原生会话。[同步导入](modules/service/import.md)验证并提交已知原生会话的历史，返回离线 Session；调用时 Runtime 须已启动。

## 事件、历史与名称通道

Service 持有每个在线 RuntimeSession，独立消费其唯一事件流，核对原运行及 Session 身份，按会话有界排队并串行处理。对持久事实，Service 等 EventStore 提交成功后向该 Session 的 Broadcast 发布同一事件；临时通知直接发布。历史查询与副本重建不广播。顺序、失败结算及订阅与历史的交接见[会话历史](modules/service/history.md)。

每个持久 Session 对应一个 [Broadcast](modules/events/design.md)。它向 Handler 分发实时事件；订阅者读取队列 Handler 接纳的事件。状态 Handler 可以异步更新元数据。Service 按实际运行证据决定操作准入，同步完成生命周期必需的元数据写入。

## 停止协调

[Session close](modules/service/session.md#session-close) 只关闭一个 Session。[停止 Runtime](modules/service/design.md#停止-runtime-的协调职责) 由 Service 封闭实例准入、排空操作与事实、协调原 Core.stop 并移除原绑定。未知结果保留栅栏与原操作责任。Session 的 Broadcast、健康 Handler 及订阅跨 close 和 Runtime 停止保留。

应用 shutdown 才关闭各 Broadcast。Service 先结算最终事件和已接纳发布，Events 再关闭 Handler 和订阅，组装层在 Handler 不再使用存储后关闭存储连接。关闭失败或超时须如实报告。

## 合同入口

[TypeSpec 入口](typespec/README.md)维护接口版本与声明导航。[JSON-RPC](bindings/jsonrpc.md)、[WebSocket](bindings/websocket.md)、[Go](bindings/go-jsonrpc.md) 和[存储绑定](bindings/storage.md)规定各自接口可见的保证。待决行为在所属模块和绑定中标记。

[^direction]: Service 负责业务编排，Runtime 执行原生操作，Store 负责持久化，协议入口负责传输映射。
