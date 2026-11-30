---
type: Contract
title: SessionEvent
description: 实时、存储与历史读取共用的事件信封、按 type 绑定的 payload 与顶层扩展 map。
status: stable
generated:
  by: "codex/gpt-6"
  at: "2026-11-30T14:11:56+00:00"
sources:
  - id: direction
    resource: 项目负责人在 2026-10-20 确认统一 SessionEvent、直接保存名称、按 type 绑定 payload 与顶层任意值扩展 map
    title: 本轮事件合同方向
---

# SessionEvent

## 权威声明与范围

SDK 定义单 Session 实时事件的信封、类型、payload、顺序和条目身份。MASS 在转发时附加应用寻址，并为历史导入和交互结算产生自己的事件。[SDK 实时事件](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/events.md) · [SDK 事件类型](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/events.tsp)

实时发布、EventStore 存储与历史读取共用 [MASS SessionEvent](session-events.tsp)。该联合直接使用 SDK 的事件类型，在每个分支平铺原运行的 namespace、sessionName 及可选历史来源。MASS 另加历史控制分支。[^direction]

## 职责归属

Runtime 定义 SessionEvent。每个 Session 有一个 relay。对接收并转发的原生实时事件，relay 保留 `eventId`、`sessionId`、`time`、`itemId`、`type`、`payload` 和 `_meta`。它使用打开或恢复时绑定的 DriverSessionAddress 补充 namespace、sessionName 和 MASS Source。Driver.events() 交付身份完整的事件；Service 从已有绑定核对归属，协调持久提交与发布。Runtime 无需读取资源目录。

同一事件在发布、持久保存与失败重试时沿用原 UUID。MASS 在显式 load 时生成 `session.history_replay` 控制事件，每个控制事件分配自己的 UUID。

URL 交互的外部流程由 Runtime 维护。SDK 仅确认已回复 URL 接受时，Runtime 保持交互待决。原生完成观察能关联到原流程时，Runtime 发布独立的 `session.interaction_closed`，使用新 UUID 和支持该结算的 SDK 观察时间。Runtime 在内部消费已用于结算的 SDK 未映射诊断、URL 接受回复的关闭通知，以及同一已完成交互随后到达的 SDK 关闭通知。原生 Session 确认释放时，仍待完成的流程用独立事件报告 `expired`。其余 SDK 事件按原样交付。详见 [交互结算合同](interactions.md#请求与结束)。

## Driver 事件流

[RuntimeDriver.events()](runtime-driver.tsp) 返回一个 [EventStream<SessionEvent>](event-stream.tsp)。每个 Driver 对象只有一条流，其全部 Session 共用；Service 是唯一消费者，按 sessionId 路由，Runtime 不为各 Session 暴露单独事件流，也不为每个外部订阅者创建流。

EventStream.next 是语言无关的异步读取操作：返回下一事件、正常结束 void 或异常终止 OperationError。同一流不允许并发 next，终止后的读取保持原终止结果；等待取消由语言绑定表达，不等于取消 Agent 工作、关闭 Session 或解除 Service 的消费责任。Driver 级失败没有合法 sessionId 时通过流错误表达，不能伪造会话事件；Session 级错误只影响对应会话，不能无依据终止健康共享流。

### 顺序与来源

Runtime 保持同一 Session 内已接纳事件的交付顺序，Service 在路由与后续异步处理时继续保持该顺序；即使预览按过载策略丢弃，也不能重排保留的事件。不同 Session 的事件可以交错，不定义跨 Session 的业务顺序，eventId/time 均不能替代顺序保证。

Service 接收时固定 Driver、Runtime 名称及事件的原运行关联，按 sessionId 查已有会话绑定并核对 adapter 已补齐的名称。不需要每条事件查询 MetaStore；但未知 Session、创建早期事件和旧运行事件必须按[事件路由](../service/session.md#事件路由)处理，不能重新归属到当前同名运行。共享流的内部队列必须保留原来源关联，不能因多路汇聚而丢掉旧运行隔离。

### 背压与公平性

Runtime 的交付缓冲和 Service 的分会话路由队列都必须有界；不指定未经确认的容量或超时默认值。Runtime 应避免一个高流量 Session 长期独占全部接纳容量；Service 接收并验证后在自己的分会话队列中串行结算历史与实时发布，再把统一 SessionEvent 交给该 Session 的 Broadcast，不能在公共读取循环内等待某个 Session 的慢存储、处理器或外部订阅者。

完整持久事实不能静默丢弃，容量不足时等待接纳或明确失败，保留原操作和未知结果责任；实时预览可按明确的有界策略丢弃。隔离不等于无限接收：所有队列或共享传输持续耗尽时，仍可能形成 Driver 级背压或明确失败，不能同时承诺有界内存、永久不阻塞和完整事实永不失败。外部订阅者的慢消费由 Service 隔离，不直接成为 Driver 的新消费者。

### 生命周期

1. Service 取得未启动 Driver 后调用一次 events()，建立唯一接收循环，再调用 start；取得流不启动 Agent。重复 events() 返回错误，不建立新连接、不重放或重新分发已消费事件。
2. Session 创建、恢复和关闭都复用该流。关闭一个 Session 不关闭 Driver 流，也不影响其他 Session；新 Session 无需重新订阅。尚无真实 sessionId 的原生通知由 adapter 有界暂存，补齐后交付；已经完整但目录尚未提交的事件由 Service 按原创建操作有界暂存。
3. Driver 存活期间，Service 持续接收，即使没有外部订阅者。Service 消费循环故障或停止接收时必须显式协调停止接纳、恢复处理或停止 Driver，不能静默丢流后继续宣称健康；不通过第二次 events() 建立竞争消费者。
4. 停止时 Service 先封闭新工作并排空会话及已接纳事实；整个排空与 Driver.stop 期间继续消费，不能先撤掉读取循环。Driver 正常停止确认资源释放、已接纳事件完成交付后才正常结束流；Service 仍需完成已接收事实的持久提交与结算。
5. 意外断流以 OperationError 明确表达，不能当作全部 Session 空闲、工作完成、历史提交成功或资源已释放。已经接纳的完整事实仍须结算，不因流失败而丢弃。终止流不自动重连或补历史；后续显式重建 Driver 使用新流，旧流和旧运行责任不得转移到新流。

事件交付结束只描述流的生命周期；Driver.stop 的成功、EventStore.append 的成功和业务执行成功分别依据自己的证据判断。Service 对外的 subscribeEvents 解析 Session 身份后只委托同一 Session Broadcast.subscribe，由其内部登记队列 Handler 并返回可取消的异步 Subscription；每个订阅者有自己的有界队列与过载处理，不直接读取 Driver.events()。

## 事件身份与历史顺序

统一事件不包含 seq，无需恢复连续计数器。eventId 是 UUID 字符串，仅用于唯一标识事件，不表示大小、时间或顺序；即使 UUID 实现含时间信息，消费者也不能据此排序。time 同样不是历史分页键。TypeSpec 使用 format(uuid) 标注格式，不限定 UUID 版本。

普通打开和 resume 不要求 Agent 向 MASS 发送历史；显式 [load](../service/load.md)另行异步导入保留事实。不提供跨 load 的原生事实去重：不按原生 ID、itemId、内容 hash 或时间窗口合并通知。重新接收相同原生通知时，若 adapter 创建了新的统一事件，可以获得新的 UUID；不承诺跨重放生成相同身份。因此“不主动接收历史”不等于上游不会重复通知。

EventStore 对同一 sessionId/eventId 的相同事件执行写入幂等，不重复追加；这是应用内同一事件的写入重试保证，不是原生事件去重。重启后读取已持久保存的事件时原样保留文件中的 UUID；若仍需重试一个未确定结果的事件，必须保留该事件及原 UUID，不能仅凭原生通知重新生成后声称是同一次重试。显式 load 首版只允许新空目标，拒绝重复导入和部分自动重试，不承诺跨回放稳定 UUID；本次不引入原生映射去重算法。

EventStore 按成功持久追加顺序读取，同一批按输入顺序追加。Service 串行协调同一 Session 的追加责任，保证输入顺序符合已接纳的源事件顺序；Store 无法仅凭 eventId 推断遗漏或乱序。已存在的相同事件不重复追加，也不移动其位置。

EventStore 使用不透明游标分页，getSyncProgress 返回最后同步的 syncedEventId，尚无历史时为 null。ID 不可比较大小，不能计算差值或据此推断已追平；需要判断某个目标是否同步时必须核对该事件是否存在。分页游标独立于 eventId，不能互相代用。

## MASS 信封与持久化

| 字段 | MASS 的责任 |
| --- | --- |
| `namespace`、`sessionName` | 使用原运行绑定中的名称，随事件发布和保存。 |
| `replay` | 显式 load 的来源，包含 loadId 和可证明的原生记录身份。 |
| `eventId`、`time` | 转发时沿用 SDK 身份与时间。MASS 产生的控制或结算事件使用独立 UUID 和对应的观察时间。 |
| `_meta` | 实时及历史内容分支使用 SDK 的 JSON 对象。MASS 历史控制分支的宿主扩展允许任意值，编码遵循 [JSON-RPC 编码](../../bindings/jsonrpc.md#基础规则)和[存储绑定](../../bindings/storage.md)。Store 将元数据与事件一起读写。 |

EventStore 接收五种完整事实：`user.message`、`agent.message`、`agent.thinking`、`agent.tool_call`、`agent.tool_result`。所有其他类型只参与实时交付或内部结算，包括 `session.unsupported_native_event` 和 `session.history_replay`。历史保存与发布时保留完整原始 payload 和条目身份，一次工具调用和结果可有相同的 itemId，仍按各自的 eventId 追加。[历史提交与发布](../service/history.md)

relay 按序转发内容块和分块。MASS 使用有界交付队列，只有收到完整事实才写入历史。显示端可自行累积预览。工具身份、输出可用性、截断和诊断原始数据的解释见 [SDK 实时事件](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/events.md)。

## 状态投影

Session 状态取值见[共享状态](../../shared/states.tsp)。Runtime 不依赖 Service 资源模型。SDK Provider 将原生工作开始、结束和需要行动的事实统一为 session.state_update；relay 原样保留该 payload。state/previousState 只取 idle、running、requires_action 或 null（未知），不直接报告 Service 拥有的 opening 或 closing。

| 事实 | 状态投影与生命周期限制 |
|---|---|
| 打开/恢复接纳 | opening；成功后依据实际观察决定工作状态，缺少观察时 unknown |
| 原生工作确实开始 | running；输入接受回执和消息 delta 不能单独替代开始证据 |
| 当前工作有阻塞交互 | requires_action；多个请求独立结算 |
| 原生工作结束 | 连接有效且无未结算工作/阻塞交互时为 idle；stopReason/error 解释结果，不等于成功 |
| 交互回答被接受 | 结算对应请求，不自动宣称工作开始或结束 |
| 工作级错误 | 记录错误；只有工作结束证据才能结束该工作，不能直接宣告全会话失效 |
| 原运行失联或原生状态未知 | unknown；不推断为 idle/offline，不解除原操作责任 |
| Session close 接纳或 Runtime 停止进入关闭 | closing；运行通知不得越过关闭栅栏重开准入，SDK close 成功后为 offline，失败保持 closing |

Service 在交付前完成上游来源与业务路由校验；实时 Broadcast 和 Handler 都只接收 SessionEvent，不携带 Runtime/Driver/run/work 上下文。状态 Handler 可以按 Session 身份自行异步更新 MetaStore，依据当前资源版本、当前运行身份和 closing 保护写入；失败诊断并继续，通知可早于查询状态，不保证最终追上。实时通知不能单独证明当前工作结束、运行释放或授予控制权限。closing 不能由运行通知重开准入；offline 只有显式 resume 接纳才能进入 opening；业务生命周期写入仍由 Service 同步协调。

## 配置与交互

会话更新只提供对应 type 的字段，不通过一个更新清空其他观察值。配置选项按 [ACP 风格模型](session-config.md) 支持 select、分组 select 与 boolean；configOptions 是完整列表快照，空数组表示清空。交互使用[独立请求与关闭事件](interactions.md)，通过原 InteractionRef 回答；不以 requires_action 字符串代替请求内容。事件类型存在不代表具体 Driver 已支持全部原生能力。

断线后查询待决交互的合同仍待确认。持久格式版本和兼容边界见[存储绑定](../../bindings/storage.md)。

## 事件示例

[SDK 示例](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/event-examples.tsp)覆盖实时类型与内容块。[MASS 示例](event-examples.tsp)给出 `session.history_replay` 的 load 来源和阶段。

[^direction]: 项目负责人确认实时与历史共用事件信封，事件名称及元数据随事件保存。

## 显式回放来源

显式 [load](../service/load.md)的历史事实保留 replay 来源；不包装 SessionEvent 或另建事件流。回放只投递原生可证明的完整持久内容，历史工作状态、权限和旧交互不成为当前通知。session.history_replay 是本次恢复及回放的控制事件；started 确认原生身份和同一会话恢复，native_completed 确认上游穷尽并携带保留的恢复会话及真实当前观察，failed/canceled 明确结束原因。终止标记排在本 load 内容之后；Service 结算提交与 publish 后才保存本地完成并开放同一会话输入。成功保留执行连接，失败/取消释放本次恢复资源；没有终止标记的断流是失败。

### Claude 条目身份与主会话历史映射（草案）

实时转发保留 SDK 交付的不透明 `itemId`。Claude 如何为消息、思考和工具关联原生条目，由 [SDK 实时条目身份](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/claude/item-identity.md)定义。

显式导入只覆盖保留的主会话记录，按原生 record 及内容数组的顺序交付：

| 主会话历史内容 | MASS 事件与条目身份 |
| --- | --- |
| assistant 的文本或思考 | 分别交付 `agent.message` 或 `agent.thinking`。原生 message.id 和 apiBlockIndex 都存在时与实时条目身份相同。多个 block 共用起始 apiBlockIndex 时按数组位置递增。空文本、隐藏或 redacted thinking 占用原位置但不产生条目；仅含空白的非空文本也产生条目。 |
| 缺少 assistant 坐标 | 只有能证明同一 response 内的原生顺序时才推导索引；缺少 response ID 或无法证明坐标时使用 `<record.uuid>:<contentOrdinal>`。contentOrdinal 从零起，仅标识该次观察，无法据此关联实时条目。 |
| tool_use 或 tool_result | 调用使用 tool_use.id，结果使用 tool_use_id。只有工具结果的 user record 只生成工具结果。历史记录同时包含文本与结果时分别交付。 |
| user 的文本 | `user.message` 使用 `<record.uuid>:<contentOrdinal>`。 |

同一 record 中的可见 block 分别交付；`replay.nativeRecordId` 保留 record.uuid，`replay.nativeParentId` 保留 parentUuid。两者描述 transcript 记录链。草案只适用于新观察和新导入，旧事件日志无需迁移、回填或双写。
