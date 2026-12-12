---
type: Module Design
title: 会话历史
description: 管理事实提交、历史读取、实时观察与恢复校验。
status: stable
generated:
  by: codex/gpt-6
  at: "2026-12-12T21:08:03+00:00"
sources:
  - id: direction
    resource: "项目负责人在 2026-10-19 本次 Runtime 职责讨论中的说明"
    title: Service 对 Store 和 Runtime 的依赖
---

# 会话历史

## 职责与所有权

调用者通过 Service 的 Session 管理接口查询历史与订阅事件。本文维护业务协作；实时 Handler 分发由独立 [Events](../events/design.md) 模块承担。[^direction]

Runtime adapter 提供公共事实并自行保管恢复用私有证据。Service 校验公共事实的身份和来源，直接协调 [EventStore](../eventstore/design.md) 和 Session 的 Broadcast。

## 完整事实与预览

完整条目来自真实 Agent 观察。预览用于显示生成中的内容，不因空闲、取消、失败、断线、close 或停止而自动补成完整历史。用户输入副本不能替代真实完整用户条目。

条目完成与前台工作结束分别表达。工具调用、执行结果和控制批准也分别表达；调用参数完整不证明已经执行。输出缺失、显式空值和已知截断保持区别。

MASS 不在内存跨事件保存或拼接 delta，只有 chunk 的 adapter 不自动得到完整消息历史。

持久事件种类由[运行时事件合同](../runtime/events.md)定义。完整观察并不意味着所有状态通知都必须持久化；预览与其他实时通知不进入历史，所有事件仍使用统一 eventId。

## 提交与发布

Service 在共享读取循环之外按 Session 串行协调：

1. 完成 Session 及上游事件路由校验，保持 Runtime adapter 提供的统一 SessionEvent、原 eventId 与 time。
2. 持久事件通过 [EventStore 的实时追加入口](../eventstore/design.md#追加查询与同步进度)按序写入 WAL，临时通知不进入历史。
3. 整批写入成功后，只对回执中新写入的事实及其有序后继调用该 Session 的 Broadcast.publish(event)。此时后台刷盘和 SQLite 投影都可以尚未完成。Broadcast 负责实时分发。

同一工具调用与结果可以共享 itemId，类型不同，各自保留。Broadcast 按序发布每次新交付，包括同一条目的后续版本。历史与发布不构成跨模块事务，历史可已提交但由于关闭或故障而未发布，发布也不能证明外部已经读取。

追加失败或结果未知时，Service 保留原事件及 UUID，按原 ID 重试。后序事件不能越过同一 Session 未结算的写入。刷盘失败时保持已落盘的水位，Service 不把已经广播的事件当作持久化成功。若实时分发出错，Service 按 [Handler 失败规则](../events/design.md#handler-加入顺序与-required)结算，保留原交付记录。

掉电后，实时订阅者已看到的未落盘尾部可能缺失。恢复验证及历史加载的已提交位置始终以 WAL 持久尾位为准。SQLite 对外历史由同步成功的前缀生成。

## 历史与实时观察

历史查询返回已提交公共事件，不返回私有证据，不激活 Runtime，也不调用业务处理器。读取验证持久身份、记录结构和顺序，不能用请求页之外的损坏记录隐藏错误。

订阅只观察登记之后的事件。历史与实时订阅之间没有无缝衔接、持久消费游标或恰好一次保证。Service 按名称或 ID 找到同一 Broadcast；取消、过载及缓冲的可观察行为见 [Events 订阅合同](../events/design.md#subscription-的异步流合同)。

## 统一历史查询

`SessionService.listHistoryEvents` 与 `EventStore.list` 共用 [HistoryQuery 和 HistoryPage](../../shared/history-models.tsp)。Service 按名称或 ID 解析同一个 Session，再传递查询。

`types` 精确匹配任一给定类型。省略表示全部类型，空数组无效。实时类型没有持久记录。查询先过滤，再按条目首次追加顺序分页，每个条目返回当前快照中最新的完整事件。`limit` 默认 100。实现容量不足时明确报错。

`after` 是沿所选方向的排他边界。`next` 仅在本次快照中沿同方向还有匹配项时返回。`syncedEventId` 来自同一快照，表示全 Session 的同步进度，不受过滤影响。

| 查询 | `events` 顺序 | `resumeAfter` |
| --- | --- | --- |
| 省略 `order` | 从旧到新 | 省略，保留原响应形状 |
| `desc` 首屏 | 从最新记录开始往旧读 | 同一快照的已提交末尾 |
| `desc` 续页 | 从 `after` 之前继续往旧读 | 省略 |
| 显式 `asc` | 从旧到新 | 有 `next` 时定位到本页最后一条，否则定位到同一快照的已提交末尾 |

`resumeAfter` 是正向游标，可用于 `asc` 补读新条目。快照无记录时，游标定位到第一条之前。显式 `asc` 即使没有返回事件，也提供可继续使用的 `resumeAfter`。`next` 和 `resumeAfter` 都不会补发已越过位置的修订。客户端需要刷新这些条目时重新读取相应范围。

每次调用读取独立快照。后续追加可在下一次读取出现。游标不透明，绑定 Session、方向和规范化过滤条件，不绑定 `limit`。类型集合忽略重复和次序。已有正向游标仍可用于正向查询。无效或不匹配的游标明确报错，不会从头读取。有效游标在查询索引重建后继续可用。

## 同步进度与实时状态

[EventStore 同步进度](../eventstore/design.md#追加查询与同步进度)取自已投影的 WAL 前缀末尾，可能指向历史页中间的条目。旧版本可能已被替换，空页、预览和 eventId 大小都不能证明已经追平。

Agent 的 session.state_update 可以由普通状态 Handler 异步投影到 MetaStore；它不进入 EventStore。状态写入须验证资源版本、当前运行身份及关闭栅栏。状态可落后于通知并可能无法追上；生命周期必需的元数据写入仍由 Service 同步协调。

## 校验与恢复协作

通用校验检查元信息、公共记录、会话归属、eventId 唯一性和持久读取顺序。私有绑定、原生来源与公共投影的一致性由对应 Runtime adapter 校验。

全部已提交公共事件及 Runtime 管理的私有证据分别通过验证后，才允许修复未提交尾部；EventStore 不承载私有证据。已提交记录损坏不能当成尾部修复，也不能先改写数据再报告错误。只读查询不修复文件。

恢复次序由应用服务模块按 [Session 管理](session.md)规则编排。历史读取不主动启动 Agent，不选择替代实例，不把旧记录重新投递给业务消费者。

## 容量与停止

完整持久事实在有界资源内等待或明确失败，不能静默丢失；预览允许按策略丢弃。持续压力可能传回共享运行连接，容量限制不等于整个进程内存上限。

停止区分已接纳事实和仍在上游的观察。Session close 或 Runtime 停止时 Service 继续独立消费原 Session 流，排空尾部并等待 WAL 落盘屏障与必要的实时发布，失败时保留原绑定；保留 Broadcast、健康 Handler 与订阅，恢复继续使用。仅应用 shutdown 才关闭 Broadcast，关闭 Handler 并如实报告未完成的清理（不保证异步动作全部消费），订阅随队列 Handler 结束；超时或未结算不宣告干净关闭。永久阻塞存储时不能同时承诺有限时间完成与全部成功提交。

## 验收场景

| 场景 | 应观察到的行为 |
|---|---|
| 只有增量，随后连接退出 | 无伪造的完整历史条目 |
| WAL 写入失败或结果未知 | 同一 Session 的该批与后继等待写入结算 |
| WAL 写入完成，后台刷盘暂缓 | 实时可见，历史水位在已落盘前缀内 |
| 后台刷盘失败 | 保持原持久水位，恢复后按原 ID 结算，已广播事件不重复发布 |
| WAL 已落盘，SQLite 事务失败 | 保留查询游标；EventStore 续同步，原 ID 重试不重复 |
| 同一工具调用及结果 | itemId 一致，eventId 各自独立 |
| 慢订阅者 | 按有限策略断开，健康提交继续 |
| 恢复时私有证据不一致 | 在修尾或激活前失败，保留原数据 |
| 历史查询与恢复 | 查询不运行消费者，恢复不重演旧业务动作 |

## 原生历史回放

普通查询与重建只读历史。[显式 load](load.md) 使用需要持久化结果的追加入口交付新导入的事实，replay 字段保留来源。已提交的进度按持久尾位更新。原生回放结束、本地持久化和发布完成分别结算。

## 待决事项

持久业务消费者进度尚待定义。文件格式、持久屏障及增量校验的待决事项见[存储绑定](../../bindings/storage.md#尚待细化的协议)。

[^direction]: Service 协调持久事实和实时发布。
