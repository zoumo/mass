---
type: Contract
title: SessionEvent
description: 实时、存储与历史读取共用的事件信封、按 type 绑定的 payload 与顶层扩展 map。
status: stable
generated:
  by: "codex"
  at: "2026-12-18T12:47:50+08:00"
sources:
  - id: direction
    resource: 项目负责人在 2026-10-20 确认统一 SessionEvent、直接保存名称、按 type 绑定 payload 与顶层任意值扩展 map
    title: 本轮事件合同方向
---

# SessionEvent

## 权威声明与范围

SDK 定义单 Session 实时事件的信封、类型、payload、顺序和条目身份。SDK 生成交互结算事件。MASS 在转发时附加应用寻址，历史导入时附加来源。[SDK 实时事件](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/events.md) · [SDK 事件类型](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/events.tsp)

实时订阅使用 [SessionEvent](session-events.tsp)，包含 SDK 实时事件及显式加载的历史事实。历史页使用同一扁平信封的 [HistoryEvent](session-events.tsp)，仅含五类完整业务事实。顶层 `native` 仅用于实时事件，`replay` 仅用于显式加载的历史事实。[^direction]

## 职责归属

Runtime 定义 SessionEvent。每个 Session 有一个 relay。对接收并转发的原生实时事件，relay 保留 `eventId`、`sessionId`、`time`、`itemId`、`work`、`type`、`payload`、`native` 和 `_meta`。它使用打开或恢复时绑定的 SessionAddress 补充 namespace、sessionName 和 MASS Source。`RuntimeSession.events()` 交付身份完整的事件；Service 从已有绑定核对归属，协调持久提交与发布。Runtime 无需读取资源目录。

Runtime 透传 [SDK 工作证据](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/events.md)与[输入回执](../../shared/models.tsp)的 `workId`。`submission` 仅标识提交。只有匹配的 `terminal` 才确认工作完成。子线程、缺少状态的事件和显式回放均不改变根工作。

取消由当前绑定的 Codex 或 Claude Session 使用 [SDK 按目标复用中断](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#中断回执)（`oncePerTarget=true`）。SDK 执行中断时选定当前工作，选定后禁止把旧控制重放给其他目标。Runtime 不从事件与回执的到达顺序推断当前目标。输入等待回复期间允许取消。SDK 已选定新目标时，即使旧目标的 `inactive` 和新输入回执均未送达，也立即控制新目标。旧回执不能覆盖后续工作。

同轮追加、未接纳的输入、迟到的初始空闲和迟到的旧工作失活不能导致重复控制。明确未发送允许重试。已发送或结果未知时，同一目标复用已有证据，包括写失败导致 SDK 关闭的情况。Runtime 开始关闭后拒绝新操作。控制确认不证明工作已停止。

同一事件在发布、持久保存与失败重试时沿用原 UUID。MASS 透传 SDK 的条目身份与业务关联。每个增量有独立 `itemId`，会话级事件省略该字段。客户端可按 `payload.messageId` 和 `payload.toolCallId` 关联消息与工具活动。审批中的 `request.toolCallId` 只引用工具，回答仍使用当前 `interaction`。

URL 接受回执送达后，交互保持待决。SDK 将原生完成观察关联到原流程，生成 `session.interaction_closed`，分配该事件的 UUID 和时间，并按实时事件合同交付相关原文。原生 Session 确认释放时，SDK 为仍待完成的流程生成 `expired` 结算事件。MASS 转发结算事件时保留 SDK 分配的 UUID 和时间。详见 [交互结算合同](interactions.md#请求与结束)。

## Session 事件流

每个在线对象提供独立的 [RuntimeSession.events()](runtime-core.tsp)。Service 在打开对象前启动唯一的[流读取者](event-stream.tsp)，没有订阅者时也持续消费。重复取流不能产生第二个消费者、连接或回放。单次读取等待取消不影响对象和 Agent 工作。

### 顺序与来源

同一对象按接纳顺序交付事实、加载控制与实时观察。不同对象间没有业务顺序。原生身份确定前由适配器有界暂存，完整事件由 Service 按[原绑定核验](../service/session.md#事件路由)。SDK 自愈期间保留对象和来源，不能重放已提交的命令。

多个客户端共享同一原生 Session 时，即使本地从未提交输入或已观察到 `idle`，当前来源交付的其他客户端新 Turn 仍按序转发。收到有效的前台活动通知时，按[状态投影](#状态投影)处理并撤销旧空闲期限。该观察不能补作本地[输入回执](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#回执)，也不授予[交互回答权](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#交互与回答权限)。

### 背压与公平性

每个会话独立限流、排队和排空。队列满时，保留原会话已经取出的事实并等待交接，或明确报告失败并保留责任。完整事实不能静默丢弃。预览可按有界策略丢弃。慢会话不得暂停其他对象的读取或关闭。外部订阅由 Broadcast 隔离。

独立原生观察与业务事件共用按序交付的有界队列。独立原生观察占用队列容量，业务过载只计入业务事件和加载控制。队列已满时，若下一条是独立原生观察，或队列中的业务事件和加载控制尚未达到过载阈值，原绑定暂存这一条事件并暂停读取。队列腾位后先按原顺序交付该事件，再继续读取。此规则也适用于没有订阅者的会话。关闭会话时由原绑定继续排空。

### 生命周期

关闭期间继续读取至尾部交付完毕。正常结束只表示流已结束。异常终止单独报告，禁止伪造业务事件、推断工作完成或释放对象。流结束后再次读取保持终止结果。Session 与 Core 的终态分别通过各自的 wait 观察，取消等待只影响等待者。原操作仍须完成已接纳事实的持久化和发布，旧流不能向新绑定交付。

## 事件身份与历史顺序

统一事件不包含 seq，无需恢复连续计数器。eventId 是 UUID 字符串，仅用于唯一标识事件，不表示大小、时间或顺序；即使 UUID 实现含时间信息，消费者也不能据此排序。time 同样不是历史分页键。TypeSpec 使用 format(uuid) 标注格式，不限定 UUID 版本。

普通打开和 resume 不要求 Agent 向 MASS 发送历史；显式 [load](../service/load.md)另行异步导入保留事实。不提供跨 load 的原生事实去重：不按原生 ID、itemId、内容 hash 或时间窗口合并通知。重新接收相同原生通知时，若 adapter 创建了新的统一事件，可以获得新的 UUID；不承诺跨重放生成相同身份。因此“不主动接收历史”不等于上游不会重复通知。

EventStore 对同一 sessionId/eventId 的相同事件执行写入幂等，不重复追加；这是应用内同一事件的写入重试保证，不是原生事件去重。重启后读取已持久保存的事件时原样保留文件中的 UUID；若仍需重试一个未确定结果的事件，必须保留该事件及原 UUID，不能仅凭原生通知重新生成后声称是同一次重试。显式 load 首版只允许新空目标，拒绝重复导入和部分自动重试，不承诺跨回放稳定 UUID；本次不引入原生映射去重算法。

Service 串行协调同一 Session 的追加责任，保证输入顺序符合已接纳的源事件顺序。EventStore 按输入顺序追加 WAL，按[条目首次出现的顺序](../eventstore/design.md#追加查询与同步进度)读取最新完整投影。

EventStore 使用不透明游标分页，getSyncProgress 返回最后同步的 syncedEventId，尚无历史时为 null。ID 不可比较大小，不能计算差值或据此推断已追平。分页游标独立于 eventId，不能互相代用。

## MASS 信封与持久化

| 字段 | MASS 的责任 |
| --- | --- |
| `namespace`、`sessionName` | 使用原运行绑定中的名称，随事件发布和保存。 |
| `replay` | 显式 load 的来源，包含 loadId 和可证明的原生记录身份。 |
| `eventId`、`time` | 转发时沿用 SDK 分配的事件 UUID 与时间，包括交互结算事件。 |
| `_meta` | 实时及历史内容分支使用 SDK 的 JSON 对象。编码遵循 [JSON-RPC 编码](../../bindings/jsonrpc.md#基础规则)和[存储绑定](../../bindings/storage.md)。Store 将元数据与事件一起读写。 |

EventStore 接收五种完整事实：`user.message`、`agent.message`、`agent.thinking`、`agent.tool_call`、`agent.tool_result`。`session.native_event` 只参与实时交付，不改变工作状态、空闲截止时间或历史游标。完整事实带有 `native` 时，Service 在估算批次字节和追加前清除持久化副本中的该字段。实时订阅保留 SDK 原始顺序和每条原文。历史保留业务 payload、条目身份及显式加载的 Replay 证据，一次工具调用和结果可有相同的 itemId，仍按各自的 eventId 追加。[历史提交与发布](../service/history.md)

Chat 订阅按当前工作筛选可操作的交互。订阅开始时发送未结算交互的业务快照。实时交互经筛选后没有业务投影时，以 `session.native_event` 和 `consumed` 原因交付原文。

relay 按序转发内容块和分块。MASS 使用有界交付队列，只有收到完整事实才写入历史。显示端可自行累积预览。工具身份、输出可用性、截断和诊断原始数据的解释见 [SDK 实时事件](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/events.md)。

## 状态投影

Runtime 转发 [SDK 状态更新](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/events.tsp)的完整 payload，包括同一前台状态下变化的 `background`。读取旧事件时，SDK 将 `state: null` 解释为 `unknown`，将缺少的 `background` 解释为空数组。Service 将前台观察与打开、关闭等操作结合，投影为 [MASS Session 状态](../../shared/states.tsp)。[自动回收](../service/session.md#session-空闲自动-close)读取当前 RuntimeSession 快照。

| 事实 | 状态投影与生命周期限制 |
|---|---|
| 打开/恢复接纳 | opening；成功后依据实际观察决定工作状态，缺少观察时 unknown |
| 原生工作确实开始 | running；输入接受回执和消息 delta 不能单独替代开始证据 |
| 当前工作有阻塞交互 | requires_action；多个请求独立结算 |
| 原生工作结束 | 连接有效且前台已空闲时为 idle；stopReason/error 解释结果，不等于成功 |
| 交互回答被接受 | 结算对应请求，不自动宣称工作开始或结束 |
| 工作级错误 | 记录错误；只有工作结束证据才能结束该工作，不能直接宣告全会话失效 |
| 原运行失联或原生状态未知 | unknown；不推断为 idle/offline，不解除原操作责任 |
| Session close 接纳或 Runtime 停止进入关闭 | closing；运行通知不得越过关闭栅栏重开准入，SDK close 成功后为 offline，失败保持 closing |

Service 在交付前完成上游来源与业务路由校验。实时 Broadcast 和 Handler 都只接收 SessionEvent，私有 Source 不进入 JSON。状态 Handler 可以按 Session 身份自行异步更新 MetaStore，依据当前资源版本、当前运行身份和 closing 保护写入。失败诊断并继续，通知可早于查询状态，不保证最终追上。工作证据不证明运行释放或授予控制权限。closing 不能由运行通知重开准入，offline 只有显式 resume 接纳才能进入 opening，业务生命周期写入仍由 Service 同步协调。

## 配置与交互

会话更新只提供对应 type 的字段，不通过一个更新清空其他观察值。配置选项按 [ACP 风格模型](session-config.md) 支持 select、分组 select 与 boolean；configOptions 是完整列表快照，空数组表示清空。交互使用[独立请求与关闭事件](interactions.md)，通过原 InteractionRef 回答；不以 requires_action 字符串代替请求内容。事件类型存在不代表具体 Runtime 已支持全部原生能力。

断线后查询待决交互的合同仍待确认。持久格式版本和兼容边界见[存储绑定](../../bindings/storage.md)。

## 事件示例

[SDK 示例](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/event-examples.tsp)覆盖实时类型与内容块。[MASS 示例](event-examples.tsp)给出事件寻址和保留消息的回放来源。

[^direction]: 项目负责人确认实时与历史共用事件信封，事件名称及元数据随事件保存。

## 显式回放来源

显式 [load](../service/load.md)的历史事实保留 replay 来源；不包装 SessionEvent 或另建事件流。回放只投递原生可证明的完整持久内容，历史工作状态、权限和旧交互不成为当前通知。客户端通过 `session/get` 的 `status.historyLoad` 查询加载进度。内部开始和终止信号的顺序、输入门禁与资源归属见[加载合同](../service/load.md#接纳原生结束与可继续输入)。

SDK 将原生记录转换为完整内容事件。MASS 沿用 SDK 的 `eventId`、`itemId`、`time` 和
`_meta.timeSource`。同一原生记录可以产生多条事实，每条使用独立的 `eventId`。
MASS 在 `replay.nativeRecordId` 和 `replay.nativeParentId` 中保存原生记录身份，
在 `_meta.native` 中保存原生记录。Claude 的原始 JSONL 行同时保存在 `_meta.nativeRaw`。
Runtime 将 SDK 回放完成标记转换为内部加载信号。公共 SessionEvent 使用 SDK 的普通事件集合。
已废弃的旧事件格式（例如已移除的 `agent.plan`，以及缺失 `provider`/`toolName` 或使用 `payload.id` 且无 `toolCallId` 的旧 `agent.tool_call` / `agent.tool_result` 记录）不再按原格式兼容读取，而是在解码前分类为不支持的旧 schema（`legacy_event_schema`），与有效新格式记录及损坏 WAL 数据明确区分（不得仅因缺失或无效的 `toolCallId` 将其他合法结构误判为旧 schema）。
[SDK 历史回放](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#恢复并读取历史)
