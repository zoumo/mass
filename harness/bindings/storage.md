---
type: Contract
title: 持久化承载
description: MetaStore 可配置唯一权威后端；EventStore 文件权威、SQL 查询副本可重建。
status: draft
sources:
  - id: split-direction
    resource: 项目负责人在 2026-10-20 确认 MetaStore 默认 SQLite 权威、可选文件，以及 EventStore 文件权威
    title: 两条独立持久化路径
generated:
  by: "codex/group/coder"
  at: "2027-01-01T21:34:41+08:00"
---

# 持久化承载

## 模块与权威

[MetaStore](../modules/metastore/design.md) 的 sqlite 后端（默认）以元数据数据库为唯一权威，file 后端以完整资源文件为唯一权威。两者都保存 Runtime 和 Session 全部持久字段，包括 Session 的布尔标记 `spec.archived` 和以 Runtime 名称表示的 `spec.runtimeRef`。[EventStore](../modules/eventstore/design.md) 以事件文件与身份文件为权威，SQLite 只保存可重建的完整事件查询副本。两个 Store 各自管理连接、排他写入与并发读取，各自恢复。[^split-direction]

Runtime.spec 的 `tools` 保存 Session 工具默认值。Session.spec 保存显式 `tools`、MCP server 覆盖和 `config`，包括创建时应用的权限预设，以及原生接受后保存的 model 和 effort。每次打开时合并的默认值只用于该次运行。Runtime 和 Session 的 status 保存各自的 SDK `capabilities` 快照。已建立的空快照编码为 `{}`，未建立或确认释放后省略。Session.status 的 `effectiveTools` 保存本次运行的两个实际工具值，两个布尔字段都编码，包括 `false`。初始值和在线单项更新遵循[配置合同](../modules/runtime/session-config.md)。

## 元数据提交与读取

元数据数据库按权威数据备份和恢复，不能从事件文件重建。file 后端的提交协议须维护与 sqlite 后端相同的[条件写入和失败保证](../modules/metastore/design.md#写入查询与失败)。

SQLite 权威库使用格式 6。`runtime` 和 `session` 表都包含 `NOT NULL` 的 `resource_version` 文本列，值与 payload 中的 `metadata.resourceVersion` 一致。同一次行写入维护版本列、查询列和完整资源 payload。`session.uid` 保留内部的 S；独立的 `session.session_id` 存当前原生 ID，缺少时写 SQL NULL。非 NULL 值由部分唯一索引 `session_native_id` 在全库排重，当前原生 ID 精确查询使用该索引，不查询历史目标或内部 UID。不新增表。

两种后端都在内部 Session payload 中保存 `metadata.uid == status.sessionId` 及独立的 `status.nativeId`，不采用 v7 公共投影作为落盘编码。同一权威库中，非空 `nativeId` 跨 Runtime 全局排重，离线和归档 Session 仍占用该原生 ID。私有 `_recovery` 保存 `runtimeUid`、可选的原生覆盖 `anchor` 及已提交的输入意图 `inputJournalHead`。后者是持久 WAL 内私有意图的 eventId，用来发现 EventStore 回退或错配，不证明原生历史覆盖。该对象不进入公开资源。

[交接](../modules/service/session.md#v7-session-交接)在同一次条件写入中更换当前路由和原生 ID，同时更新 SQLite 查询列。v7 将旧目标的原生 ID、Runtime 名称与 UID 保留在 `_recovery.retired`，按原 `route` 代次区分多次交接；旧 v6 `_recovery.previous` 仅保留历史目标和未释放占用，不用于接回。未确认释放的旧目标仍参与排重；`releaseConfirmed` 只能从未确认推进到确认，确认后保留历史但不再占用该原生 ID。没有新表或索引。私有 `handoffHistory` 保存首问扫描范围，正文只在既有 WAL 中。v7 在派发前将该范围与输入尝试 ID 绑定，并与输入尾锚一起落盘。只有账本明确证明该尝试未交付或被拒绝，才允许在原目标上重新使用范围；缺少结果也视作未知。

私有 `_recovery.importPending` 标记导入占位，只允许处于 opening、有原生 ID、未归档且无已提交路由的记录。占位参加名称和原生 ID 排重；确认失败时可比较资源版本删除。完成后变为 offline，同时清除标记，此状态转换不可逆。没有该标记的 Session 不可删除。

[同步导入](../modules/service/import.md) 用本次 UID 隔离事件 WAL 和查询副本；离线提交可记录不可变的 `_recovery.importedThrough`，用于原生补读对照。回收时先封闭该 UID 的投影写入，删除该 UID 的查询副本，再将 WAL 从可扫描布局移出并清理，最后按 UID、未完成状态和资源版本删除占位。中断时重复该顺序，不触碰同名其他 UID。持久格式和数据库表不变。

两个后端在 Session payload 中保存可选的 `status.contextUsage` 和 [`status.tokenUsage`](../modules/service/session.md#累计用量)。旧记录缺省时不补零。异步投影按身份和绑定顺序提交绝对快照，冲突重试不重复累加。重启沿用最近提交值；交接清除旧目标读数。连接基数和最近回合 ID 不持久化。

文件和 SQLite 后端均将 `metadata.annotations` 保存到现有 Session payload。annotation 条件更新复用 `metadata.resourceVersion`，不增加列、索引或存储格式版本。

两个 MetaStore 后端在打开时都拒绝 `status.state` 为 `archived` 的 Session。两种后端读取旧记录和文件事务恢复快照时将顶层 `archived` 映射为 `spec.archived`，保留原值和资源版本。写入完整资源时只使用 `spec.archived`，SQLite 的独立列与该值一致。其他未识别的持久运行状态由 Service 在开放业务入口前按[启动校正规则](../modules/service/design.md#服务重启与状态校正)处理。

SQLite 后端正常打开要求权威标记与数据库均为格式 6，并校验全部资源的版本列、查询列和 payload 一致。file 后端仍使用格式 4 的 `.store.json` 标记。正常打开拒绝旧 SQLite 身份格式，不自动改写旧库。两个标记都只保存格式版本。

格式 5 到 6 仅通过显式离线迁移。在持有数据目录单写者锁时，在一个事务内将旧 `session_id` 重命名为 `uid`，增加新的可空 `session_id`，仅从旧 payload 的 `status.nativeId` 回填。不从旧 MASS Session ID 或 UID 回填；缺失或空值转成 SQL NULL。重复原生 ID 报告冲突，事务回滚。迁移保留 payload、内部身份、历史和游标。事务先提交，外部格式标记后更新；若数据库已是 6 但标记仍是 5，重试验证格式 6 后补写标记。

另保留显式的旧 SQLite 格式 2 到格式 3 的离线升级入口。升级在持有数据目录单写者锁时校验现有权威和资源，在一个事务中从完整 payload 回填版本列，再提交数据库并持久更新外部标记。升级保留资源内容、索引和 `cursor_key`，原有 Session 列表游标可在旧格式下继续使用。这不是升级到 6 的连续路径。

旧格式升级接受数据库与标记均为格式 2、数据库为格式 3 且标记为格式 2，以及数据库与标记均为格式 3。升级重试时先校验格式 3 的权威，再完成标记更新。

## 分页签名密钥

数据根目录的 `.cursor-keys.json` 持久保存两把独立随机密钥。`sessionList` 用于 MetaStore 的目录游标，Runtime 与 Session 列表使用不同种类标记；`eventHistory` 用于 EventStore 的历史游标。全新数据目录由第一个可写入口原子初始化密钥，后续打开复用已保存的值。只读入口只读取密钥。已初始化的目录缺失密钥或密钥文件损坏时，打开失败。密钥文件独立于资源权威库和历史查询副本，重建 `history.sqlite` 后已有的有效历史游标仍然可用。v7 历史游标以内部 Session ID 绑定校验输入，不在游标内容编码该 ID。

## 事件文件与查询副本

每个 Session ID 的权威日志位于 `<data>/sessions/<namespace>/<name>/eventlogs/<Session ID 目录名>/`。标准小写连字符 UUID 原样作为目录名，其他 ID 使用 `id-` 加无填充 Base64URL。目录内的 `identity.json` 保存原始身份，20 位十进制段文件名表示该段的起始序号。两者直接同层。WAL 段只追加完整 SessionEvent，轮转发生在完整记录之后。打开和恢复时校验目录与原始身份，同名但不同 ID 的 Session 分别拥有自己的日志。SessionEvent 可记录 `agent: {runtimeName, sessionId}`，其中 ID 是原生来源；已有记录可不含该字段，重建投影不从当前绑定填补。旧 `events.jsonl` 和嵌套 WAL 布局明确拒绝，保留原文件。原生会话由 Agent 自行保存。

SQLite 的 `event` 表以 `(session_id, type, item_id)` 唯一定位条目，`position` 固定为首次出现的 WAL 位置，`latest_position` 标识当前完整事件的 WAL 位置。`sync_progress` 保存已消费的 WAL 位置和对应 eventId，与条目更新在同一事务提交。历史游标使用稳定位置，重建后仍然有效。追加与增量同步失败、重建和只读打开的保证见 [EventStore](../modules/eventstore/design.md#打开重建与只读)，业务发布见[会话历史](../modules/service/history.md#提交与发布)。

旧私有 `input.intent` 仍可解码、投影原有用户历史和识别旧交接记录，但不产生新记录，也不从 WAL 或旧 `inputJournalHead` 恢复 Prompt 去重。新记录只保存独立历史事实：`dialogue.correlation` 保存去除原生包装所需的尝试关联及原话；`dialogue.submission` 暂存已证实写出的用户历史投影，以便按事件顺序发布或在崩溃后按同一事件 ID 补录，不保存回执；没有 SDK 补录时，`handoff.user` 保留可供交接筛选的已写出原话，不保存 Prompt ID 或回执。SQL 消费私有位置但不创建公共行，也不把私有 eventId 作为公共同步水位。私有记录不能作 Prompt 重试证据。

编码失败须报错，不静默丢字段，不额外限制容量或隐式转换格式。除启动状态校正外，存储不自动迁移数据。

## 尚待细化的协议

文件持久屏障与掉电强度、半写恢复、增量投影校验、游标期限、后端迁移与跨模块删除结算仍待确认。

[^split-direction]: 元数据采用可选权威后端，事件文件始终权威。
