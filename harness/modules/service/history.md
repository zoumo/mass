---
type: Module Design
title: 会话历史
description: 管理事实提交、历史读取、实时观察与恢复校验。
status: stable
generated:
  by: codex/gpt-6
  at: 2026-10-19T18:19:17+08:00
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
2. 对持久事件直接调用 EventStore.append：其[提交保证](../eventstore/design.md#文件提交与-sql-投影)覆盖权威日志和查询副本。临时通知不调用历史追加。
3. append 成功后调用该 Session 的 Broadcast.publish(event)；临时通知直接 publish。Broadcast 只实时分发，不执行持久提交 Handler，也不接收 committed 或内部来源。

同一工具调用与结果共享 itemId，但有独立 eventId，不能覆盖历史。历史按持久追加顺序读取；Broadcast 按 Service 的 publish 顺序实时分发。两者不构成跨模块事务，历史可已提交但由于关闭或故障而未发布，发布也不能证明外部已经读取。

追加失败或结果未知时，Service 保留原事件及 UUID；重试使用原 ID，依据 Store 的返回与查询证据判断可读性。后序事件不能越过同一 Session 未结算的持久事实。不同 Session 没有全局顺序。若实时分发出错，Service 按 [Handler 失败规则](../events/design.md#handler-加入顺序与-required)结算；已提交历史与先前投递继续有效，不盲目重送整条事件。

持久化屏障强度见 EventStore 与承载合同。刷新、掉电持久性、元信息原子保存和跨记录事务是不同保证；实时分发成功不是其中任一证明。

## 历史与实时观察

历史查询返回已提交公共事件，不返回私有证据，不激活 Runtime，也不调用业务处理器。读取验证持久身份、记录结构和顺序，不能用请求页之外的损坏记录隐藏错误。

订阅只观察登记之后的事件。历史与实时订阅之间没有无缝衔接、持久消费游标或恰好一次保证。Service 按名称或 ID 找到同一 Broadcast；取消、过载及缓冲的可观察行为见 [Events 订阅合同](../events/design.md#subscription-的异步流合同)。

## 统一历史查询

SessionService.listHistoryEvents 与 EventStore.list 共用 [HistoryQuery、HistoryPage](../../shared/history-models.tsp)。Service 按名称或 ID 解析同一 sessionId 后传递查询，返回 events、next、syncedEventId，不再使用资源列表的 Page<T>/PageCursor。

query.types 为 OR 精确匹配，省略表示全部类型，空数组非法；实时类型没有持久记录可返回。先过滤再按持久追加顺序分页，after 是排他的 HistoryCursor，绑定 Session 与规范化过滤条件（类型集合忽略重复和次序），不绑定 limit。默认 limit=100，不设合同级最大值，实现容量不足时明确报错；next 仅在该页读取视图内存在后续匹配事件时返回。syncedEventId 来自同一读取视图的全会话同步进度，不因过滤改变。

每次调用读取自己的快照，不承诺跨页快照隔离；后续追加可在下一次读取出现。游标不能比较大小、与 eventId 互换或依赖易变的数据库行号；无效、过期或 Session/过滤条件不符时返回明确错误，不静默从头开始。游标编码与保留期限由 Store 实现定义；有效游标应在可重建索引重建后继续有效。

## 同步进度与实时状态

[EventStore 同步进度](../eventstore/design.md#追加查询与同步进度)区分持久可读的事件与内部文件消费位置。判断某个上游目标事件是否已同步，要核对事件确实存在；空页、预览和 eventId 大小都不能证明已经追平。

Agent 的 session.state_update 可以由普通状态 Handler 异步投影到 MetaStore；它不进入 EventStore。状态写入须验证资源版本、当前运行身份及关闭栅栏。状态可落后于通知并可能无法追上；生命周期必需的元数据写入仍由 Service 同步协调。

## 校验与恢复协作

通用校验检查元信息、公共记录、会话归属、eventId 唯一性和持久读取顺序。私有绑定、原生来源与公共投影的一致性由对应 Runtime adapter 校验。

全部已提交公共事件及 Runtime 管理的私有证据分别通过验证后，才允许修复未提交尾部；EventStore 不承载私有证据。已提交记录损坏不能当成尾部修复，也不能先改写数据再报告错误。只读查询不修复文件。

恢复次序由应用服务模块按 [Session 管理](session.md)规则编排。历史读取不主动启动 Agent，不选择替代实例，不把旧记录重新投递给业务消费者。

## 容量与停止

完整持久事实在有界资源内等待或明确失败，不能静默丢失；预览允许按策略丢弃。持续压力可能传回共享运行连接，容量限制不等于整个进程内存上限。

停止区分已接纳事实和仍在上游的观察。Session close 或 Runtime 停止时 Service 继续消费原 Driver，结算自己的历史追加和已接纳的实时 publish 调用；保留 Broadcast、健康 Handler 与订阅，恢复继续使用。仅应用 shutdown 才关闭 Broadcast，关闭 Handler 并如实报告未完成的清理（不保证异步动作全部消费），订阅随队列 Handler 结束；超时或未结算不宣告干净关闭。永久阻塞存储时不能同时承诺有限时间完成与全部成功提交。

## 验收场景

| 场景 | 应观察到的行为 |
|---|---|
| 只有增量，随后连接退出 | 无伪造的完整历史条目 |
| 持久化写入失败 | 实时订阅与处理器均收不到失败记录的已提交版本 |
| 文件已提交、SQL 同步失败后再次触发 | EventStore 自动续同步，原 ID 重试不重复，未同步前不发布；副本补同步不补广播 |
| 同一工具调用及结果 | itemId 一致，eventId 各自独立 |
| 慢订阅者 | 按有限策略断开，健康提交继续 |
| 恢复时私有证据不一致 | 在修尾或激活前失败，保留原数据 |
| 历史查询与恢复 | 查询不运行消费者，恢复不重演旧业务动作 |

## 原生历史回放

普通查询与重建只读历史。[显式 load](load.md) 会将新导入的事实通过同一条提交与分发路径交付，replay 字段保留来源。原生回放结束、本地提交以及发布完成分别结算。

## 待决事项

持久业务消费者进度尚待定义。文件格式、持久屏障及增量校验的待决事项见[存储绑定](../../bindings/storage.md#尚待细化的协议)。

[^direction]: Service 协调持久事实和实时发布。
