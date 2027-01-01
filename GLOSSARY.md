---
type: Glossary
title: MASS 领域词汇
description: 统一 Runtime、实例、Session、事实与消费的含义。
status: stable
generated:
  by: codex/gpt-6
  at: "2026-12-13T06:25:34+08:00"
sources:
  - id: direction
    resource: "项目负责人在 2026-10-19 本次 Runtime 职责讨论中的说明"
    title: Service 对 Store 和 Runtime 的依赖
  - id: idle-session-close
    resource: 项目负责人在 2026-11-06 确认的空闲 Session close 与按需启动范围
    title: close/offline、idle 自动 close、按需启动与重启校正
---

# MASS 领域词汇

本词汇表定义 MASS 的核心领域术语与边界，具体模块设计、协议与存储合同以 `harness/` 为准。[^direction]

## 运行与会话

**Agent**：实际执行智能工作、提供原生会话和运行事实的外部运行系统。
_Avoid_: 将 MASS 与其控制的 Agent 当成同一个对象。

**Service 模块**：对外提供 Runtime 与 Session 业务操作，协调存储持久化、Runtime 执行与失败补偿。详见 [Service 设计](harness/modules/service/design.md)。

**存储模块**：MetaStore 与 EventStore 两个独立持久化模块的统称，不执行原生运行操作，也不构成跨模块事务。

**MetaStore**：保存 Runtime 与 Session 完整资源元数据及并发控制的权威存储模块。详见 [MetaStore 设计](harness/modules/metastore/design.md)与[接口](harness/modules/metastore/meta-store.tsp)。

**EventStore**：按 `sessionId` 追加并按序分页查询已提交会话事件的持久化存储模块，事件文件为唯一权威。详见 [EventStore 设计](harness/modules/eventstore/design.md)与[接口](harness/modules/eventstore/event-store.tsp)。

**Runtime 模块**：按 Runtime 类型校验配置、构造 RuntimeCore 并封装原生运行与恢复能力的适配层。详见 [Runtime 设计](harness/modules/runtime/design.md)。

**RuntimeRegistry**：按类型校验配置、构造并登记未启动 RuntimeCore 的工厂边界，由 Service 协调启停与移除。详见 [Runtime 设计](harness/modules/runtime/design.md)。

**Runtime（资源类型）**：单个受管理运行实例的 `metadata`/`spec`/`status` 数据结构。

**RuntimeCore**：一次 Runtime 运行对应的 SDK Core 适配对象，由 Service 启停和观察终态。

**RuntimeSession**：一次附着对应的 SDK Session 适配对象。Service 独占消费其事件流，通过原对象执行控制和释放。

**Runtime 类型**：系统提供的一种运行适配能力，决定实例配置规则与运行行为。
_Avoid_: 将类型名、实例名和底层 Agent 产品名混用。

**Runtime 实例**：受管理的命名运行对象，具有稳定身份和类型配置，独立于单次进程或连接的存活。
_Avoid_: 将 Runtime 实例称为应用服务模块，或将重新启动运行资源称为新建实例。

**资源 Metadata**：Runtime 与 Session 共用的身份与版本元数据（`namespace`、`name`、`uid`、`createdAt`、`generation`）。详见 [共享类型](harness/shared/types.md)。
_Avoid_: 用 `generation` 计数全部状态更新，或用同名判断同一资源身份。

**resourceVersion**：MetaStore 分配并持久保存的不透明并发控制版本，用于条件写入，独立于仅表示 spec 变化的 `generation`。详见 [MetaStore 设计](harness/modules/metastore/design.md)。

**运行资源**：Runtime 实例使用的进程或外部连接，可以停止、失联和重建。
_Avoid_: 将本地连接结束视为远端运行资源已经停止。

**Session**：归属于一个稳定 Runtime 实例的持久会话对象，拥有原生会话身份、用户名称、配置与历史，是输入和交互的操作目标。
_Avoid_: 将 Session 等同于当前连接，或将 close 等同于删除。

**sessionId**：MASS 分配的全局唯一 Session 标识，与 `metadata.uid` 相等，用于寻址、订阅和历史查询。
_Avoid_: 根据 ID 格式推断实例归属；归属由持久记录确定。

**nativeId**：Agent 分配并由 MASS 保存的原生会话标识。v7 公共协议称之为 `sessionId`；同步导入用该值读取未绑定的原生历史，返回新的离线 MASS Session。同一库内非空原生号跨 Runtime 排重，离线和归档记录仍占号。
_Avoid_: 用原生 ID 访问已登记的 MASS Session。

**sessionName**：`metadata.name`，与 `namespace` 共同构成 Session 唯一键，和 `sessionId` 寻址同一 MASS Session。
_Avoid_: 用名称相同证明实例归属或会话身份相同。

**Runtime 名称归属**：Session 通过 `spec.runtimeRef` 按名称归属 Runtime，解析、路由和恢复均基于该名称。

**显式恢复**：按 S 查询持久原生 ID，以原生 ID、目录、权限和本次选项请求 SDK 恢复。核对原生身份后建立新附着，S 不变。详见 [Session 恢复](harness/modules/service/session.md#恢复)。

**inputId**：一次输入意图的调用方标识；同一 S 上的同一请求重试沿用原 ID。不同于 SDK 提交回执，也不同于 JSON-RPC 请求 ID。

**原生历史覆盖**：由可核验的原生范围与持久交付共同证明的连续区间。多个事实已保存、SQL 已追平或原生响应成功，都不单独证明覆盖。

**RuntimeState**：受管理实例拥有的运行资源的当前状态，包括停止、启动中、运行、停止中和未知。

**Session close**：将 Session 从在线运行释放并结算为 `offline` 的业务操作，保留身份和历史；未确认结算时保持 `closing` 供显式重试。详见 [Session 生命周期](harness/modules/service/session.md)。[^idle-session-close]
_Avoid_: 将 close 用作删除或 Runtime 停止，或从调用者断线推断 close 失败。

**SessionState**：持久会话的统一资源状态，包括离线、打开中、空闲、执行中、需要行动、关闭中和未知。
_Avoid_: 将取消确认视为空闲，将断线视为 `offline`，将 close 失败视为 `unknown`，或将未知视为已释放。

**前台工作状态**：Agent 前台工作正在进行、被用户操作阻塞或已经结束的观察状态。
_Avoid_: 将前台空闲等同于后台活动全部结束，或与单次输入一一对应。

## 事实与历史

**SessionEvent**：MASS 对外发布和写入历史所共用的统一会话事件信封。详见 [MASS 事件合同](harness/modules/runtime/events.md#mass-信封与持久化)。

**思考（thinking）**：与消息（message）采用相同身份与内容块规则、仅以事件类型区分思考语义的会话内容。

**会话条目**：会话中有独立身份、可以持续更新的一份消息、思考、工具调用或计划。
_Avoid_: 将每次增量更新视为一个新条目。

**条目完成**：某一条目结束生成、可以确定其完整内容的时点。
_Avoid_: 将条目完成等同于整个前台工作结束。

**完整事实**：适配方依据 Agent 实际观察提供的完整内容或明确状态事实。
_Avoid_: 用本地输入副本、增量拼接或连接退出推断完整事实。

**预览**：用于实时展示的内容更新，不承担完整历史记录的职责。
_Avoid_: 将预览缓存当成已提交内容。

**已提交事件**：通过持久化屏障的公共事件，以 UUID `eventId` 唯一标识一次交付。
_Avoid_: 将输入接受回执或实时预览当成提交证明。

**私有事实证据**：适配方用于验证原生观察与公共事实对应关系的不透明材料。
_Avoid_: 将私有证据字段当成通用事件字段。

**会话历史**：按条目首次出现顺序排列的[最新完整投影](harness/modules/eventstore/design.md#追加查询与同步进度)。同一 Session 内，`type` 和 `itemId` 共同标识条目。
_Avoid_: 将历史查询称为实时流重放。

**实时事件流**：发送给当前订阅者的会话变化通知。
_Avoid_: 将实时事件流等同于完整会话历史或可靠消费进度。

## Superagent

**Supervisor**：持有一个部署的独占锁与稳定 HTTP 入口，保存启停意图并调和受管组件。Core 持有业务数据。共享与外接 massd 都不受部署停止操作影响。

**组件代次**：一次受管进程启动的身份。就绪、退出和清理证据只适用于对应代次；未确认清理时不启动替代进程。

**Superagent Web**：Superagent 面向用户的 Web 应用，涵盖工作状态查看、诊断和经授权的业务操作。
_Avoid_: Observer（应用名称）

**工作项（WorkItem）**：Issue 与 Ticket 共享的工作记录。Issue 是根项，Ticket 的父项必须为 Issue。两种类型共用编号序列，Ticket 的父归属以记录的 `issueId` 为准。

**SessionBinding**：记录 Router、Issue 或 Ticket 某一代执行安排与角色授权。绑定可先于 MASS Session 建立。当前绑定管理 Runtime、模型、推理强度和输入投递，退役绑定保留历史归属。

**待派发（unassigned）**：Ticket 已有当前绑定，等待首条工作指令触发 Session 准备的执行状态。待派发与工作项状态分别管理。

**Router Session**：全局 Router 的 MASS Session，负责判断入站 Message 的路由目标。

**Issue**：有标题、工作区和可选摘要的工作项。Issue 可直接回答咨询，按成果委派 Ticket 并验收，完成或取消后仍能收信。

**Ticket**：归属于单个 Issue 的执行任务。Issue 通过事件交付要求、补充上下文并记录验收结论。

**Issue Session**：代表 Issue 协调工作、选择模板、安排独立验收并向外部渠道回复的 MASS Session。

**Ticket Session**：代表 Ticket 接收工作并用 `reply_issue` 回复进展、结果或求助的 MASS Session。

**回复提醒**：Core 确认当前 Ticket 会话空闲且尚未收到对应派发的有效回复时，向该会话发送的单次提示。

**Trigger 实例**：Supervisor 部署中以实例 ID 标识的一个 Trigger 槽位；同类适配器可拥有多个实例，各自管理启停、配置版本和本地投递状态。见 [Trigger 实例管理](superagent/docs/api/supervisor.md#trigger-instances)。

**Thread**：Trigger 标识的讨论串，按路由策略交给 Router 或直达订阅者。

**Subscription**：一个 Issue 对一个 Thread 的关注关系，多个 Issue 可独立订阅和退订。

**ScheduledTask（定时任务）**：Core 保存的单次或周期调度定义，每次激活产生一条 Trigger Message；可归属 Issue 或由 Operator 独立管理。

**Internal Event（内部事件）**：Core 按序记录的协作事实，具有稳定 ID、发送方和单个接收方。事件类型决定是否投递以及是否等待回复。

## 消费与观察

**Events 模块**：负责每个 Session 的实时事件广播与订阅分发，不管理历史存储或运行关联。详见 [Events 设计](harness/modules/events/design.md)。

**EventBroadcast**：单 Session 对应的实时事件广播对象，跨 Session close 与恢复保持存在并串行驱动已登记处理器。详见 [Events 设计](harness/modules/events/design.md)。

**EventHandler**：接收统一 `SessionEvent` 的实时事件处理器接口，按必选/可选属性决定失败是否中断当前事件分发。详见 [Events 设计](harness/modules/events/design.md)。

**EventSubscription**：由 `EventBroadcast` 创建的可取消异步实时事件流，仅投递订阅后的实时事件、不补历史。详见 [Events 设计](harness/modules/events/design.md)。

**会话元信息**：描述会话身份、配置及相关信息的记录；当前观察值与持久身份具有不同有效期。
_Avoid_: 将所有会话信息统称为运行状态。

**可用能力**：系统已实现、实际连接支持且当前生命周期允许的功能范围。
_Avoid_: 将 Agent 宣告的全部能力或未来设计能力当成当前可用能力。

[^direction]: 当前讨论确定 Service 依赖 Store 持久化资源、依赖 Runtime 执行运行操作；HTTP 只做协议映射，具体接口由负责人定义。

[^idle-session-close]: 负责人在 2026-11-06 确认 close/offline、空闲自动 close、按需启动和重启状态校正的终态范围。
