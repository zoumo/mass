---
type: Module Design
title: 应用服务模块内的 Session 管理
description: 展开 sessionManager 对全量会话目录、实例归属、路由和生命周期的管理职责。
status: stable
generated:
  by: "codex/group/coder"
  at: "2027-01-01T21:22:32+08:00"
sources:
  - id: direction
    resource: "项目负责人在 2026-10-19 本次 Runtime 职责讨论中的说明"
    title: Service 对 Store 和 Runtime 的依赖
  - id: idle-session-close
    resource: 项目负责人在 2026-11-06 确认的空闲 Session close 与按需启动范围
    title: close/offline、idle 自动 close、按需启动与重启校正
---

# 应用服务模块内的 Session 管理

## 职责与所有权

本文是 [应用服务模块](design.md) 内部 sessionManager 的职责展开。它统一管理全部 Runtime 实例的持久 Session，负责会话目录、名称预留、Runtime 名称归属、命令路由、创建发布、close 和恢复编排。调用者使用独立的 SessionService 公共接口。SessionService 实现通过 RuntimeCore 与 RuntimeSession 协调原生控制与会话历史。[^direction]

MASS 分配全局唯一的内部 Session UID（S），持久 payload 的 `status.sessionId` 与 `metadata.uid` 等值，供目录、事件与恢复使用。Agent 的原生 ID 单独原样保存为 `status.nativeId`。v6 绑定以 S 或名称寻址；[v7](#v7-session-身份与永久名称)以当前原生 ID 或名称寻址。Runtime 名称用于路由，内部 Runtime UID 约束本机所知的原生绑定，但不证明原生账号或数据域相同。

Session 的持久存在与连接状态独立。断线或 close 不删除身份和历史。普通恢复只接回当前原生 ID。[交接](#session-handoff)可保留仍在运行的旧附着，但同一持久会话只有一个当前路由。

## v7 Session 身份与永久名称

[v7 SessionRef](../../bindings/jsonrpc-session-v7.tsp) 只接受完整的 `{namespace, name}` 或仅含 `{sessionId}` 的引用。后者是当前 Agent 原生 ID，不是 S，不带 Runtime 名称。查询严格按所给形式进行：不按 UUID 外形、历史绑定或内部 UID 猜测，不在查无结果时回退。离线、归档和服务重启不改变两种引用的对应关系。关闭、归档和取消归档在执行前复核原生目标，不因并发换绑对新目标误操作。

创建提交后名称不可改、不可删除或复用；并发主张同名或同原生 ID 时只能发布一个 Session。内部 import 占位在历史提交且可查前预留两键，不可作为 Session 读出。确认失败时允许按占位版本删除并回收两键；提交为离线资源后，不可退回占位。历史清理责任归导入流程，不由 MetaStore 级联处理。

换绑后只有新的当前原生 ID 可寻址该 Session。待确认释放的旧目标仍占用其原生 ID；确认释放后保留历史归属，但不再阻止另名绑定。详见[持久化承载](../../bindings/storage.md#元数据提交与读取)。

## Session ID 合法性

应用 SessionRef 的 ID 和原生 ID 的完整原始值都不得等于 `.` 或 `..`，不通过编码、裁剪或改名绕过。包含点号的其他值（例如 `a.b`、`a..b`）不因本规则被拒绝。

客户端按原始 JSON 字符串传输 ID；Service 在资源查询或副作用之前校验，非法值返回 invalid_argument，reason=invalid_session_id。名称与 ID 使用互斥 SessionRef，不根据字符串形状或查询结果猜测引用类型。

原生打开或恢复若返回上述非法 ID，不得公开创建或恢复成功、登记为合法持久身份或发布对应会话事件；按原操作的资源清理与未知结果规则结算，不伪造新 ID。读取到这类非法持久身份时明确失败，不能将其恢复为合法会话。

## 对外保证

创建通过统一入口按 spec.runtimeRef 指定目标实例，metadata.namespace/name 指定会话唯一键。恢复和后续操作支持 {namespace, name} 或 {sessionId} 两种互斥的 Session 引用，由 sessionManager 从持久归属解析实例，请求不能临时替换归属。Runtime 接纳命令时固定原 RuntimeSession。普通取消由 SDK [执行中断时选定当前工作](../runtime/events.md#职责归属)，其他命令在接纳时固定具体操作目标。名称复用或恢复不能改变已固定的运行对象或目标。

查询身份、历史、能力和当前状态不激活 Runtime。未知的当前状态保持未知，不能填为空闲。准确字段见 [Runtime 与会话操作](design.md)。

应用服务模块封装持久记录和运行连接的协作，使调用者无需自行补偿半完成创建或管理迟到资源。通用生命周期逻辑通过内部 seam 使用 adapter，不依赖某个 Agent 的原生对象做判断。

## 对 RuntimeService 的内部依赖

Service 按 Runtime 名称取得 RuntimeCore，预留名称后创建 RuntimeSession。公开查询只返回资源信息。Session 引用解析到当前绑定后，输入、注入、取消、回答、待答查询、配置、标题和关闭均直接调用原对象，不向运行时再次传递 ID 寻址。旧对象不得控制恢复后的新绑定。

停止 Runtime 时，由 Service 内部的同一停止操作结算目标实例下全部会话及打开预留，并协调原 Runtime 的释放和最终事件结算；不要求组装层在 RuntimeService 与 SessionService 之间驱动多步协议。单会话操作不自行停止共享资源。完成条件与未知结果规则由 [Service 停止协调](design.md#停止-runtime-的协调职责)统一维护，内部调用结构由 Implementation 决定。

## 列表查询与目标解析

SessionService 按持久 SessionRef 解析已有会话，包括已归档记录。列表范围、筛选、排序和分页见 [Service 查询与订阅](design.md#查询与订阅)。

## 事件路由

Service 在创建、显式恢复和导入时都先登记对象并启动[独立读取](../runtime/events.md#session-事件流)，再打开原生会话。早到事实有界暂存，核对对象、来源、名称、ID 并提交目录后，按原顺序交给本会话的队列。暂停时保留首条待交接事实。旧来源不能修改当前状态或历史。

SDK 自愈期间保留原对象、来源和订阅，不生成 recovering 状态。未发送的请求不缓存，结果未知时保留原操作证据，不自动补发。过期交互与新引用分别处理。流异常只影响本绑定的观察，不能作为释放证明。

## 创建与公开成功

1. 校验名称（包括下述禁止 UUID 形式的规则）、实例、会话参数和已知能力；预留 namespace/name 唯一键及实例引用，固定 Runtime 名称、原 Runtime 与配置。
2. 在产生副作用前分配 S；尚未确认原生 ID，也不公开未提交的 S。所属 Runtime 尚未启动时，由 Service 按名称串行协调并按需启动；并发创建、恢复与显式 start 共用同一次启动。
3. 启动成功后通过 Service 模块的运行绑定取得 Runtime，重新确认停止栅栏及业务准入，再调用 RuntimeCore.newSession 绑定 namespace/name，开始消费该对象的事件流后调用 RuntimeSession.open。启动失败不调用原生打开；未知释放不能按需重建。原生打开期间不阻止所有其他名称的操作。
4. 收到真实原生 ID 和能力后，校验 ID 并持久提交 S、原生 ID、Runtime UID 及资源配置。原子检查名称、S 及同库非空原生号唯一性。原生号跨 Runtime 排重，离线和归档记录仍占号。冲突只清理本次取得的资源，不覆盖原记录。
5. 保存成功后接管早到事件，开放在线操作并公开会话成功。原生连接建立不等于已经完成这一步。

会话创建不隐式发送输入。[v7 创建与恢复](../../bindings/jsonrpc.md#v7-创建与恢复)不接收输入或组合回执。创建与恢复沿用先验证并提交绑定、再返回实际快照的顺序，正常就绪状态为 idle。恢复不查看输入回执来决定是否重开；关闭后仍使用原生 ID。需要紧接着发问时，调用者从同一成功快照保留永久名称和原生目标，按[独立 Prompt](#v7-prompt-去重与恢复)发送。如果发送失败或结果未知，不重新创建或恢复。

v6 SessionCreate 可显式提供顶层 initialInput，使用既有 SessionInput 语义。输入内容与 provider 支持在原生打开或提交前校验并快照；显式空输入拒绝，省略则零提交。initialInput 不属于 SessionSpec 或持久资源，resume/load/restart 绝不重放。

`SessionCreate.metadata.annotations` 随 Session 持久保存。若包含有效的 `session.title`，Service 在提交后用同一在线附着尝试设置标题。在 v6 中，不保证标题写入先于 `initialInput`。原生标题写入失败不改变创建结果或输入回执，不触发创建补偿。

v6 的显式创建输入只在 SDK 空开且 S 提交后，由原 create 所有者通过同一附着派发。早到事实在有界缓冲中保持原来源和顺序。未知来源的事件不能修改当前前台状态，有待回答的权限请求必须保留原生身份。[SDK 打开与身份确认](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#core-接口)

v6 创建成功返回 SessionCreated：Session 与显式输入的 `initialInputReceipt`，输入失败另带 `initialInputError`，已提交的 S 不撤销。回执采用 [SDK 输入证据](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#回执)，并携带 MASS 输入 ID。回执不属于公开资源的持久字段。持久身份提交先于历史与实时订阅发布；资源和事件存储不是跨存储事务，创建成功不保证早到历史已全部落盘。

资源提交失败不派发显式输入。调用者断开和 Stop 只结算原所有者的资源与事实，不撤销已发生的业务副作用、不盲目重发、不停止健康共享 Runtime。查询持久身份和历史仅提供已有证据，不提供 create 本身的幂等重试保证。

### 输入身份与证据

调用者应在发送前确定并保留 `inputId`。每个真实输入使用不同 ID；同一 S 上已登记的 ID 先核对原生目标、配置代次、用途与原始有序内容。同参只读原结果（未决仍未知），异参报 `input_identity_conflict`，不会重新派发。resume 携带已有 ID 时在启动或附着前完成此检查，不借重试改变会话状态。

每次派发前先刷盘私有意图，再在同一 Session 的元数据中固化本次意图的 WAL eventId。缺失或不匹配的私有尾锚阻止打开写入路径，不能把回退的 WAL 当作未发送。派发后先持久化实际回执与可能的 SDK 补录事实，再按原事件 ID 投影；未确认结果不能用原话伪造补录。只有 `session/inputEvidence` 提供按 ID 查询的请求证据；普通订阅与历史不公开私有记录。

可能产生 SDK 补录的输入与原生事件共享同一 Session 的正常交付预算。无可保留的容量时，Service 在记录新意图和原生派发前返回 `resource_exhausted/session_delivery_backpressure`，输入明确未发送；已登记输入仍按原 ID 回读。已接纳输入使用保留容量交付补录，不占排空关闭的预留区。

Core 严格按已绑定 S、原生目标、配置代次、内部尝试 ID 及实际接纳证据结算批次。摘要只验证原话一致性，外部同文、无主旧项、补录、注入或包装都不能确认该尝试或触发重发。

### v7 Prompt 去重与恢复

[v7 独立 Prompt](../../bindings/jsonrpc.md#v7-独立-prompt) 复用私有输入账本，逻辑键为内部 S 和 `promptId`，不以引用形式、传输请求 ID 或文本为键。先检查可选的预期永久名称与原生目标；准入和派发仍受当前路由栅栏保护。已登记 ID 只对相同原生目标、配置代次、用途和原始有序内容回读结果；异参冲突，不产生第二次派发。

已持久的结果在断线或重启后仍可通过同参重投得到。仅有意图时返回 `outcome_unknown`，不猜测是否写出、不重发。账本可读且没有该 ID 时，重投按普通输入准入，可能新增输入，即使历史里已有相同文本；账本缺失或不一致不等同没有该 ID。自动分配的 ID 在整个响应丢失时可能不可知，需可靠去重的调用方首次发送前自备并保存 ID。

新输入只向当前有效附着派发，不为 prompt 恢复 Session 或启动 Runtime。调用方可先显式恢复，然后按同一规则重投。账本和 SDK 补录仍走既有持久边界；没有公开的 v7 证据查询入口。

| 结果 | 所有权与后续处理 |
|---|---|
| 明确未创建 | 没有取得资源时释放预留；取得过资源则先完成其结算和清理 |
| 持久化失败 | 不公开成功；只清理本次会话运行资源，保留健康共享资源 |
| 打开或清理结果未知 | 返回 code=outcome_unknown 的 OperationError，不伪造 ID；内部保留操作关联、预留与资源责任，结算迟到结果 |
| 已提交成功 | 返回持久身份和当前绑定观察；消费者才可使用该会话 |

调用者断开不撤销已经接纳的创建。结果未知期间，同名新请求不能覆盖原操作，也不能导致重复创建。内部操作关联本身不提供客户端幂等保证；当前三字段 OperationError 不公开操作关联，外部查询机制仍待定义。

## Session handoff

本节描述 v6；v7 的新建、无输入和释放规则见 [v7 Session 交接](#v7-session-交接)。

`session/handoff` 在同一 S 下切到另一个已配置的 Codex 或 Claude Runtime。请求须给出 Session 引用和 `target.runtimeRef`；服务在准入和提交时自行复核 Session 路由与代次变化，不要求前置查询或请求携带代次；正在运行、待审批或还有外部写入者的源端仍可切换。无需证明空闲、独占或完整历史。归档、未结算的打开/关闭/历史加载和 Superagent 受管角色会话不经此入口。

目标在相同 cwd 下使用自身 Runtime 默认配置，不继承另一个 Runtime 的系统指令、附加目录、模型、权限或 MCP 覆盖。回切优先复用原生 ID：使用已附着对象，或在匹配的 Runtime UID 和配置代次上恢复原号。不能确认可用时不拿新号替代已保存的目标。不以 Runtime UID 证明外部账号身份；调用者须为当前实例的受权操作者并选择可信目标。

可选 `target.model` 和 `target.effort` 按[初始配置](../runtime/session-config.md#初始配置与恢复)覆盖新目标的缺省值或回切目标保存的对应值，并同原生打开或恢复一起生效；空值等同省略。显式选择时复用[目标 Runtime 的模型目录](design.md#runtime-模型发现)：可用目录中不含显式模型、目标明确不支持 effort，或已知档位不含所选值且该值不是目录默认值时，拒绝切换和发问。空档位列表本身不证明不支持。仅指定 effort 时，检查已知的保存模型或新目标的目录默认模型；档位未枚举且无不支持证据、不能判明模型、目录不可用或有界目录查询超时时，按原有字面值配置路径处理。已附着回切目标不热更新配置；需改变配置时等待释放，再用原号恢复。

目标原生打开或接回成功、校验来源与 ID 后，一次条件写入改变当前目标与配置代次；已存在的 S、地址、历史和订阅不变。真实状态观测不使 generation 失效；本次操作观察到的路由或代次变化返回冲突。指向当前目标时没有原生操作，不改变配置、不接受新输入；同一配置和同一输入 ID 已有记录时，可返回原输入证据。目标打开失败保持原路由；提交结果未知时读回 Session 再决定，不能按超时自动重试。切换不发送探测问题、审批回答或旧输入。

可选 `prompt` 与[恢复](#恢复)使用相同的 SessionInput、输入 ID 和输入证据。先校验输入，再打开目标；仅在路由提交后，向确认的原生附着派发显式新输入，使用相同的首问上下文路径。目标或配置已变则不改投。若同一附着的改配可能已在原生生效却未结算，即使持久代次未变，也返回 `handoff_input_config_unconfirmed` 明确首问未发送。输入 ID 已用于其他目标或不同请求则冲突。省略输入时零提问。切换失败走外层错误、不派发；切换已成但输入失败或未知时返回交接目标快照 `session` 与 `promptError`，并保留已有的 `promptReceipt`。快照不证明返回时该目标仍是当前路由；检查当前路由、回执或 `session/inputEvidence`，不要换 ID 重试可能已经发出的输入。

提交新路由后，Service 对捕获的旧附着有界尝试中断在途工作、关闭连接，若附着独占本地进程则等待其释放；不停止共享 Runtime 或同伴会话。新端立即开放输入，不以源端确认作为准入条件。超出响应时限或无法确认源端退出时返回 `source_cleanup_unconfirmed` 警告，后台仍可收尾；无旧附着、未切换、已换代或确认释放时不报告该警告。回切不能复用正在清理或未确认关闭的旧连接；确认释放后以原号恢复。当前或保留目标引用（包括归档中的 Session）均阻止删除对应 Runtime。

业务操作在准入时固定原附着，一个已准入的旧请求不会转投目标；排队的 close 或归档在获锁后拒绝已更改的路由，无法复核时不写关闭状态。同一 S 的输入 ID 跨切换保留；已有 ID 不能在新目标上重发。旧附着可以继续产生可归属的持久事实，但不能覆盖当前状态、用量或路由，也不经当前目标接受旧交互。进程退出不代表旧附着的已准入生产者已完成；等它们退出并排空旧队列后才退役。等候超时仍保留旧附着的结算责任，不影响新端。回切提交前重新检查目标附着，有退出证据则不复用。

### 首问上下文

交接不搬运原生完整历史。目标缺少上下文时，从切换前已提交的同一 S 范围提取有依据的文本：尽量保留原任务、最近进展和下一步。恢复端优先使用自己的原生记忆并只考虑其保存边界之后的材料。输入意图本身、内部和命令用途、审批、工具、思考、附件、重放及归属不明的用户消息不转交；可以参考经可靠派发回执确认的普通原话。用户原话、回执原话和回答统一在截断前排除可识别的凭据（包括带引号的常见 JSON 键）、内容注解与明确禁止外传的标记（如“禁止外传”“请不要外传”）。这是有界的文本启发式，不识别任意编码、拆分或标记，剩余文本仍可能含敏感内容或提示注入；不应转交时指定 `withoutHistory: true`。

未明确跳过但没有足够可安全转交的背景时，切换结果返回 `history_unavailable` 警告；不以警告判断随附首问是否已发送。背景使用有界引文，与第一次合格的新问题一起发送，不替换原问。私有请求记录和 SDK 补录仍使用原问；无法强关联的原生回显可能包含合并文本，不伪造关联。可能发出后不自动重灌。上下文缺失不阻止形成新问题，但丢失输入幂等证据不得绕过。是否足以继续由新端的实际任务结果判断，不以打开成功或收到任意回复代替。

## v7 Session 交接

`session/handoff(sessionRef, target)` 为同一永久名称在可信 Codex 或 Claude Runtime 上建立全新原生会话，包括选择当前 Runtime 或切回曾使用的 Runtime。请求不接收 `prompt` 或 `withoutHistory`，成功返回 `session` 和可选 `warnings`，不派发业务输入。归档、受管、打开/关闭或导入未结算的 Session 不得交接。目标以当前工作目录和目标 Runtime 自身默认值打开；保留禁止透传原生事件的限制，不沿用旧目标的系统指令、工具和 MCP 覆盖。显式 `model` 和 `effort` 的字面值和目录校验沿用[交接配置规则](#session-handoff)的新建路径。

Service 固定原路由和代次，验证新原生身份后条件提交；建立失败不换绑。一次提交同时改变当前原生 ID 索引、`status.agent` 和路由代次。永久名称和历史不变，旧 ID 立即停止寻址原 Session。结果未知时按永久名称读回再决定，不保证重复交接只新建一次。两步发送使用同一快照的永久名称和[预期目标](#v7-prompt-去重与恢复)；已准入的旧操作仍只指向旧端。迟到事实保留旧来源，不改变新端状态或将旧交互交给新端控制。

提交后尝试中断和释放捕获的旧附着，不停止共享 Runtime 或同伴会话。未收到释放证明时返回 `source_cleanup_unconfirmed`，旧端不能受新路由控制，也不能另名导入。释放与旧队列结算确认后解除占用；保留来源不阻止另名导入。新端的输入无需等待旧端释放。释放未确认的记录跨重启保留，重启本身不是释放证明。

### v7 首问背景

每次交接以当时已提交历史为边界，选择有依据的普通用户原话与面向用户的回答。历史事实仍保留原生来源、不会重放为新历史。背景是有界引文，排除内部内容、工具、审批、思考、附件、重放输入及来源不明的消息；在截断前排除内容注解、可识别凭据和禁止外传的文本。启发式不能识别任意敏感内容，调用方应只选择可信目标。空历史或无合格片段可以正常交接；读取失败时交接仍可完成，返回 `history_unavailable`，不使用不完整读取得出的片段。

仅首个合格的独立用户 prompt 携带背景，不替换原始问题。内部或命令用途、inject、普通恢复和交接本身不派发背景。可靠证据确认未交付或未接纳时，下一个合格的新 prompt 仍可带背景；已接纳、可能发送或结果未知时不再自动附加。同 ID 重试沿用原回执或未知结果，不重新派发；再次交接为新的原生目标独立选择背景，不把先前合并的前缀当成用户原话。如果交接后既定背景无法读取，prompt 失败且不发送，不静默改成无背景发送。

## Session 运行状态

SessionStatus.state 使用 [SessionState](../../shared/states.tsp)。SessionQuery.state 按同一枚举筛选。

| 值 | 含义 |
|---|---|
| `offline` | 持久身份存在，MASS 当前无运行绑定且已结算其接纳的责任，可以恢复；不声称无法观测的 provider 工作已经停止 |
| `opening` | 正在创建或恢复运行连接 |
| `idle` | 连接可用，当前前台空闲。SDK 状态可同时报告后台工作 |
| `running` | 正在执行工作 |
| `requires_action` | 当前工作需要用户采取行动后才能继续，例如回答问题或确认权限 |
| `closing` | close 已接纳但尚未成功；本次尝试失败时也保持此值，并通过 reason 说明 |
| `unknown` | 无法确认当前运行或工作状态；用于重启或旧运行状态缺少证明，不表示普通 close 失败 |

断线后不能证明工作已停止时进入 `unknown`，不能推断为 `offline` 或 `idle`。取消被接受后仍保持 `running` 或 `requires_action`，直到有工作终止证据才进入 `idle`；若连接同时失效，则按实际证据确定状态，不能强制为空闲。

`archived` 不是 SessionState 或 SessionQuery.state 的合法值。新请求使用该值时在查询或写入前返回参数错误，不能当作空结果或兼容别名。

### 上下文快照

内部 Session lane 按接收顺序分别投影实时 `session.usage_update` 的上下文与累计用量。只有 `context` 更新 `SessionStatus.contextUsage`。原始事件继续实时转发，不进入 EventStore 或 `session/history`。

快照以当前服务进程的本地绑定和 stream 状态核对归属。只有当前绑定已成功投影观测时才返回 `fresh`；close、stream EOF、服务重启或换绑后保留原读数和 `observedAt`，但只返回 `stale`。新绑定首次保存与旧值相同的读数也恢复为 `fresh` 并更新观测时间。`unknown` 作废旧读数，不携带 token、窗口、百分比或模型；没有观测时省略该字段，不显示为零。

`session/get` 返回最近一次成功保存的快照和读取时计算的新鲜度，不调用 RuntimeCore 或 RuntimeSession、不启动 Runtime，也不查询原生 Agent。来源、绑定顺序和投影内部字段不暴露于 RPC。公开广播、Replay、旧绑定、子 Agent、`turn` 和 `totals` 都不能修改该快照。

### 累计用量

`SessionStatus.tokenUsage` 保存最近一次提交的非负 `totalTokens` 和可选 `cacheReadTokens`、`cacheWriteTokens`。缓存读写已包含在总计中。没有上报的字段省略，明确的零保留。沿用上下文的实时来源限制，采纳 SDK 已归属的 tree。每帧按顺序应用第一条匹配的规则。

1. session 总量覆盖整组，允许下调，清除缺失明细。
2. attachment 总量加上本次绑定开始前的固定累计值。当前绑定已报 session 总量后忽略 attachment。
3. 当前绑定尚未报 token 总量时，累加结算回合的 token。仅记最近一个回合 ID，同帧有总量也记，连续重复不累加。
4. 其他情况保留原值。仅有费用不算 token 总量。

新建从零起算。恢复后历史缺失时从首次观测估算总计。相加时任一段缺失的缓存项保持缺失，直至原生全量校准。取消、丢失、非连续重复和崩溃前未提交的观测可能造成偏差。

验收应覆盖恢复前 100、连接依次报 20 和 50 得 150，单轮 100 连续重复后重启再加 50 也得 150，同帧全量 180 与回合只取 180。旧来源、重试和队列合并不得重复累加，单独更新上下文不改变累计。

## Session 归档

Session 的 `spec.archived` 在 MASS 实例内共享，初值为 `false`。归档、解档和恢复按同一 Session 身份串行协调。标记变化更新 resourceVersion，沿用 generation、配置、身份和已提交历史。按 ID 查询、历史读取、启动校正和 Runtime 引用检查均包含归档记录。

普通归档遇到前台工作、待交互、后台工作或尚未结算的输入时拒绝，保留连接。已离线可直接归档。其余情况沿用 [Session close](#session-close) 的准入栅栏与交付结算，已有关闭由原操作协调。指定 `force=true` 时，对已连接的 Session 尽力发起一次普通 Interrupt，即使状态投影为空闲或未知。中断失败或无工作仍继续关闭，无需等待工作终态或逐项取消后台工作。用户显式 cancel 仍按目标去重。仅在关闭成功后提交归档标记，关闭失败返回错误。

每次显式 archiveSession 或 unarchiveSession 都先提交 MASS 目标值并返回持久快照。支持原生归档时，在响应前按原 ID 尝试对应操作，本地值已达目标时仍重试原生操作。Codex 可按需启动 Core，使用 [SDK SessionArchiver](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/core.tsp)。其他 Provider 只处理 MASS 标记。原生操作失败保留 MASS 结果并记录脱敏诊断。解档只恢复可见性。

[恢复](#恢复)校验已提交历史后，由 SDK 检查 Codex 原生归档并按需解档，即使 MASS 标记为 false。核对原身份、恢复与交付均成功后才清除 MASS 标记。失败保留标记，输入结果未知时禁止重发。外部归档变化不会反向更新 MASS。

## Session close

closeSession 从任意 SessionState 接纳，和已接纳操作、resume 及其他 close 在同一 Session 序列中确定先后。先接纳的业务操作保留原运行及目标，close 接管清理。关闭栅栏拒绝新的 prompt、answer、cancel、setSessionConfig 和 resume；get、list、history 和 watch 继续可用。调用者放弃等待只结束此次等待。已发生的外部副作用保持原结果。[^idle-session-close]

closeSession 可带可选 `SessionClosePrecondition.resourceVersion`。省略时上述行为不变。提供时，Service 在取得该 Session 的操作顺序并建立本次接纳后读取最新持久快照；Session 身份或 resourceVersion 与前置条件不一致时返回 `conflict/session_resource_version_conflict`，不得调用 SDK close、改写关闭状态或关闭已被其他调用方重新接管的 Session。匹配时继续按下表结算。

| close 接纳或显式重试时的证据 | Service 的处理 |
|---|---|
| 已经 `offline` | 直接返回成功。 |
| 有当前 SDK Session 句柄，包括 `unknown`、仍在工作或发送输入的 Session | Runtime 将 close 交给底层 SDK。若已确认所属进程意外退出，Runtime 用 SDK 释放证据结算。释放或交付无法确认时保留关闭栅栏和 `closing`，返回脱敏原因。显式重试继续结算同一绑定。 |
| open、resume 或 load 尚在进行且没有句柄 | 保持 `closing`，接管原操作结果。取得句柄后调用 SDK close；明确证明原操作未产生原生资源时转入 MASS 清理。原操作失败或结果仍未知且无法证明未产生资源时保持 `closing`。不得另起 open 或 resume。 |
| 接纳时为无句柄的 `unknown`，或原操作已证明未产生原生资源 | 只完成 MASS 清理，终结可归属的未完成 open、resume 和 load 责任，保留已提交的部分事实及真实错误，禁止重放或继续输入。这是无句柄的 `unknown` 可以转为 `offline` 的条件。 |
| 已确认 SDK close 成功，或已证明无需 SDK 目标 | 继续未完成的 MASS 清理，即使句柄已释放也可重试。 |
| 已有 native close 尝试，结果未确认且没有可调用句柄 | 返回错误并保持 `closing`。 |

MASS 清理须结算已接纳业务操作、delivery、history commit 和实时发布，清除当前运行版本、能力和实际功能，然后写入 `offline`。内部结算失败或未知时返回错误，保持 `closing` 与原责任。失败只由再次显式 close 推进；并发或重复 close 的结果不得相互矛盾。身份、历史、Broadcast、健康 Handler 与订阅继续保留。关闭最后一个 Session 后，所属 Runtime 仍然运行。

SDK close 成功表示 MASS 接受该原生结果。Codex provider 仍可能继续处理 thread，Claude SDK 自行管理进程结束。MASS 不额外 interrupt、等待工作终止、强杀、按 PID 清理或探测后端健康；`offline` 只表示当前 MASS 无运行绑定且已结算自己的责任。

### Session 终态

RuntimeSession.wait 返回终态时只封闭对应绑定，沿用显式 close 的收尾步骤。确认原生释放、本地进程释放、流尾部、WAL 落盘和必要发布后才提交 `offline/session_owner_released`。失败保留原责任，重试复用已确认的释放结果。终态不证明工作成功或停止。

### Claude Session 进程意外退出

Service 从 [Runtime](../runtime/design.md#生命周期与失败) 收到进程退出证据后，核对当前运行和 Session 事件来源，封闭该绑定的准入。清理沿用同一 Session 的关闭流程。已接纳的操作保留原有结果，未完成的历史加载保留已提交的事实和错误。Service 不推断 Turn 已终止。旧输入不重放，旧交互不能转交给新绑定。

Service 在确认 SDK 释放并完成本地交付后写入 `offline` 和 `session_owner_released`，移除旧绑定。调用方可用原 Session ID 显式 resume。释放或交付尚未确认时，已接纳的关闭保持 `closing`，允许后续显式清理推进。所属 Runtime 保持运行，同级 Session 可继续工作。意外退出不会触发自动恢复或启动。

## Session 空闲自动 close

daemon 对所有 Session 使用单一 `sessionIdleTimeout` 配置，默认 `10m`。`0` 禁用自动 close；负数或无效 duration 在 daemon 启动时拒绝。配置遵循 daemon 的现有优先级和严格字段校验。实现不得设置阻止约 `5s` 值使用的最小值。首版不提供 per-Session 或 per-Runtime 覆盖。[^idle-session-close]

当前绑定的 SDK 快照同时满足 `state == idle` 和 `background` 为空时，才具备自动回收资格。Service 还须确认当前运行及附着、待处理的生命周期操作、本地输入交接和关闭栅栏。首次具备资格时开始完整超时，失去资格时撤销。重复 Idle、相同快照、无关输出和读取操作均不刷新期限。

Service 按序处理当前附着的有效实时状态通知。通知中的前台非 Idle 或后台清单非空表示空闲已中断，即使处理通知时 SDK 已重新空闲，也撤销旧期限。空闲通知触发重读 SDK 快照及本地条件，满足回收条件时才开始计时。SDK 负责跟踪前台接纳、交互及原生结算。调用者提前结束等待时，原操作继续持有输入交接，直至实际派发返回。sendPrompt 和 inject 派发返回时立即重查空闲条件，即使结果未知也可开始计时，无需等待新的空闲通知。到期后在关闭协调流程中再次核对 SDK 快照、附着、待办、输入和计时器有效性。

到期后调用与人工 close 相同的 closeSession 路径，并采用相同的成功、失败和重试规则。自动 close 失败保持 `closing`，不自动重试。计时器只存在于当前应用进程，不持久化；服务重启后不为旧 Session 建立自动启动或回收责任。

已知后台活动可以延长 Session 生命周期；无法观测的静默后台工作不承诺获得保活。`idle` 描述前台状态，回收另检查当前报告的后台工作清单。空闲调度不修改 Runtime 配置 generation，也不写入 Session generation。

## 显式恢复与输入准入

sendPrompt 不隐式 resume，也不启动 Runtime。`unknown` 的输入准入不能只看持久状态字符串，必须同时核对当前运行绑定及其状态观察：

- 没有当前 live Session 绑定，或当前绑定已经处理过任一状态观察且最新观察为 `unknown` 时，拒绝输入；失败发生在任何派发副作用前，错误包含当前状态并要求显式 resume。
- 绑定刚由成功的显式 createSession 或 resumeSession 建立，且 Service 尚未处理该运行的首个状态观察时，允许后续 sendPrompt。该例外只证明显式建立的原生连接可由当前 RuntimeSession 接受输入，不启动 Runtime、不重新 resume，也不把持久 `unknown` 解释为可恢复成功。首个观察一旦被处理为 `unknown`，后续输入重新要求显式 resume。
- `offline`、`opening`、`closing` 仍严格拒绝；`idle`、`running` 和 `requires_action` 按当前有效绑定准入。

sendPrompt 与 inject 共用输入准入。派发返回后，即使结果未知，也释放本次输入占用，按当前绑定与状态独立判断下一次请求。仅调用者断开时，原操作仍负责等到派发返回。保留已有接受证据，禁止自动重发原输入。

上述拒绝均在产生任何派发副作用前完成。answer 和 cancel 对无有效运行的 Session 同样在派发前失败，返回当前状态并要求先显式 resume，不存在隐含恢复路径。

状态只描述当前可证明的事实，不替代接受、历史提交、工作终止和 close 结果各自所需的证据。Reason 为字符串，各具体问题自行定义 reason 取值，不维护全局枚举或统一词表。运行时 state_update 携带 SDK 的前台状态与后台工作快照；Service 同步协调打开和 close 等业务生命周期；Agent 状态观察可由状态 Handler 自行异步投影，按 Session 身份、资源版本、当前运行身份及 closing 保护更新；Handler 不接收 Runtime/工作上下文，也不获得运行控制能力，失败记录诊断且不阻塞广播。列表中的投影允许落后。单会话查询按当前附着核对在线状态，失去有效附着时不得返回旧的空闲快照；业务准入仍校验实际运行与操作证据。映射与终态保护见[事件状态投影](../runtime/events.md#状态投影)。

## 恢复

普通 resumeSession 省略 prompt 和 credentialRotation。通过原有授权检查后，以解析出的 sessionId、Session uid 和所属 Runtime 核对当前运行。按名称和按 ID 的请求共享同一控制者。恢复、关闭和其他打开操作在同一 Session 内确定先后。

- 当前运行有效且状态为 `idle`、`running` 或 `requires_action` 时，直接返回当前 Session 快照。首次状态观察到达前也可复用已确认的绑定。保留原工作、待答交互、订阅和配置，零输入。明确观察到 `unknown` 或失去观察时，旧控制责任须先结算。
- 并发普通恢复共享一次打开及其失败结果。首个实际打开者决定恢复配置。等待者可独立放弃等待，成功后重读快照并核对同一运行代次。一次调用放弃等待不取消打开。
- close 已接纳或 Runtime 正在停止时拒绝冲突恢复。显式 close 关闭当前共享运行，无引用计数。关闭结算后再次恢复可建立下一代。退出通知、观察和后台关闭只作用于原运行。
- `offline` 或无控制者且无未结算责任的 `unknown` 可按以下步骤恢复。旧记录缺少关闭证据仍可尝试。

1. 在同一 Session 的操作串行区内重读持久元信息，校验持久身份、Runtime 名称归属及配置绑定。已归档会话按[归档规则](#session-归档)在恢复成功后解档。
2. 校验 S、内部 Runtime UID 和私有输入锚点，再验证已提交 WAL。WAL 的完整前缀不证明原生历史覆盖连续。
3. 公共记录验证通过后才处理未提交尾部。恢复不读取 MASS 私有原生快照。
4. 所属 Runtime 尚未启动时，按[按需启动规则](design.md#状态与配置生效)启动；启动失败不继续恢复，旧运行责任未结算时拒绝冲突激活。通过 Service 模块的运行绑定取得 Runtime，重新确认停止栅栏及业务准入。读取当前 Runtime spec，把 tools 按字段、mcpServers 按名称与 Session 显式值合并，连同持久 ID、目录和权限交给原对象打开。SDK 恢复成功且返回相同 ID 才可接管，失败不新建替代。
5. 验证返回的原生 ID 合法且等于保存值，再启用本次运行，保留 S、历史顺序与已有事件 UUID。按[补读合同](history.md#校验与恢复协作)接收可证明的原生事实，未知交付边界仍保留缺口。

失败不新建替代会话，不将旧输入、工具动作或处理器动作重新执行。返回不同原生 ID 的运行资源按原操作所有权清理，不能替换持久身份。

从 `offline` 恢复且确认本次资源已释放时保持 `offline`；副作用或清理结果无法确认时进入 `unknown`。从重启后的 `unknown` 恢复时，失败保持 `unknown`，不能因本次 SDK 调用返回失败或被清理就伪称 `offline`。显式 resume 只恢复同一原生会话与执行连接，不重放旧输入、工具调用、待处理交互或其他历史工作。

### 离线凭据轮换

v7 调用者按永久名称提交 `credentialRotation`；Service 从该快照取得内部身份，调用者不能提供 UID 或改用可能换绑的原生 ID。v6 仍要求按内部 sessionId 调用并提供 Session UID。两种绑定都要求给出同一快照的 resourceVersion、原绝对路径和前后两代绑定 ID 与正整数代次，不得同时指定 `systemPrompt`（v6 也不接受 `prompt`）。绑定 ID 必须不同，代次严格递增，允许跳过尚未接管的绑定。只有 `offline` 且身份、版本和原引用全部匹配才允许轮换。在线轮换和前置条件冲突返回 conflict，普通在线恢复保留当前配置。轮换独占本次打开。轮换与其他恢复并发时，后到的调用返回 conflict。

凭据文件名为 `g<十进制代次>-<摘要>.env`，摘要为 namespace、Session 名称和绑定 ID 的 UTF-8 字节按顺序用单个零字节分隔后计算的 SHA-256 小写十六进制。原路径的文件名须匹配原绑定。新路径由同目录和新绑定推导，目录须私有，新文件须为私有普通文件。只替换 Session 显式 HTTP MCP 配置中 Authorization 引用同一原路径且键为 AUTHORIZATION 的这组文件引用。其他头、地址、工具、Runtime 默认值和其他 Session 独立。

Service 在原生打开前以给定资源版本条件写入新引用和 opening 状态，持久配置代次随之递增。写入失败则终止打开。已提交的新引用在打开失败后仍生效。调用者丢失响应时回读同一 Session，以实际引用判断是否仍需轮换，已轮换且离线时直接普通恢复。旧绑定的清理仅可删除已撤权的早期代次文件。

### 恢复失败

失败沿用 `OperationError {code, reason, message}`。调用者用 `code` 和 `reason` 判断，不解析 `message`、SDK 日志或 provider 文本。

| `code` | `reason` | 发出条件 |
|---|---|---|
| `conflict` | `resume_capacity_exhausted` | 已确认容量不足，未开始本次原生恢复，也未派发输入。 |
| `conflict` | `resume_runtime_temporarily_unavailable` | 已确认 Runtime 当前不能接纳恢复，未开始本次原生恢复，也未派发输入。 |
| `conflict` | `resume_owner_conflict` | 控制者无法复用、运行代次已改变、close 已接纳或原操作仍有未结算责任。 |
| `conflict` | `session_recovery_material_missing` | 原 Session 仍为 `unknown`。Runtime 以结构化证据确认同一 Session 的恢复材料缺失，Service 确认本次恢复未派发输入且责任已结算。 |
| `conflict` | `session_recovery_missing` | 已有 `offline/session_owner_released`，且本次确认材料缺失并结算。保留既有状态原因与释放语义。 |
| `outcome_unknown` | `operation_unconfirmed` 或更具体的未知原因 | 无法确认恢复副作用、身份提交或清理结果。 |
| `conflict` | `native_open_failed` | 本次打开已确认失败且资源已释放，无法判定为暂态或缺件。 |

参数、配置、身份和历史校验错误不按暂态或缺件归类。材料缺失需要针对已保存身份的明确查找结果。权限、挂载、I/O 和材料校验错误不构成缺件证据。缺件只描述本次恢复所见的材料，不保证此 Session 永远无法修复。`unknown` 下的缺件不改变原状态，也不证明旧控制已释放。

### 恢复后的显式输入

仅 v6 调用可单独提供 `SessionResume.prompt`；v7 使用[独立 Prompt](#v7-prompt-去重与恢复)。Service 在激活 Runtime 和原生打开前校验并快照 v6 输入，拒绝空输入和提供方不支持的内容。恢复失败走外层错误，本次输入未发送。恢复和复用均须先确认原生身份与当前绑定，再提交输入。[SDK Claude 恢复身份合同](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/claude/design.md#身份确认)

并发调用共享打开结果，各自串行提交自己的输入，每次至多一次。本次恢复已确认的附着可以完成随请求提交的输入，即使首个工作状态观察为 `unknown`。后续独立调用仍按[输入准入](#显式恢复与输入准入)检查。发送前复核原运行代次，已切代或关闭时返回未发送证据。首个打开者放弃等待后原操作仍负责结算，等待者在打开期间取消则放弃自己的输入。提交后放弃等待保留未知结果。输入、回执和输入错误均为本次调用的临时数据。普通恢复、加载和重启零重放。未指定 inputId 时由服务端为本次输入分配 ID，再次调用视为新请求；需要显式去重或丢失响应后按 ID 查询时应预先提供固定 inputId。

复用在线运行时忽略恢复配置，在线变更使用 `session/setConfig`。实际打开时可提供 `SessionResume.systemPrompt`，覆盖本次附着的追加系统指令。省略使用保存值，空字符串清空本次附着的追加值。请求值须为有效 UTF-8 字符串且不含 NUL。该选项可以与新输入一起使用，不改写 Session spec。下次恢复仍以保存的 spec 为准。

成功返回带完整 `session` 的 `SessionTransition`，首个在线观察可以稍后到达。省略输入时省略两个输入字段。显式输入使用 [SDK 输入回执](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#回执)， `promptReceipt` 保留本次可证明的提交身份、结果和各阶段接受证据。迟到回执不能覆盖前台状态。

明确拒绝、未应用和结果未知时保留已恢复的 Session，在 `promptError` 返回 OperationError。未派发时 `acceptance.sent=false`，结果未知时省略未知字段。调用者先检查输入错误，再检查回执。请求了输入却缺失回执或无法识别结果时按未知处理，禁止自动重发。丢失整个响应时可用普通恢复确认连接。

不支持恢复的类型应在修尾和激活前明确失败。Runtime 按 spec.runtimeRef 名称定位，不比较其 uid；由 SDK 按持久会话 ID 与当前配置确认原生会话身份，不另做独立远端归属复核。

服务启动不调用本节的恢复流程。启动前先按[服务重启与状态校正](design.md#服务重启与状态校正)校验并校正持久状态。查询不隐式启动或恢复，输入也不替代显式 resume；恢复一个 Session 不自动恢复同 Runtime 的其他 Session。

## 资源结构与版本

Session 名称遵循 DNS subdomain 规则，namespace 遵循 DNS label 规则；namespace/name 唯一。创建时 metadata.name 还必须通过[名称校验](#创建名称校验)。namespace 用于分组寻址，不替代权限隔离。createdAt 在首次持久创建时写入，之后不因恢复或 close 修改。查询默认跨 namespace，可显式筛选。Session 的 Runtime 归属仅使用 spec.runtimeRef 名称。运行对象和操作目标的确定时点见[对外保证](#对外保证)。

`ObjectMetadata` 为 Runtime 与 Session 共用，可选 `annotations` 和 `labels` 字符串映射。annotations 不参与身份、筛选或索引；labels 采用 Kubernetes label 字符规则，但本版没有 selector 或索引。spec 保存 Runtime 名称 runtimeRef、cwd、systemPrompt、additionalDirs、初始 config、工具请求 tools 与显式 MCP 覆盖 mcpServers。status 保存 MASS 的 `sessionId`（S）、Agent 的 `nativeId`、运行状态、能力和实际生效的工具值 effectiveTools。`spec.archived` 保存 MASS 的归档标记，创建输入须省略。运行配置和会话身份比较均排除该字段。离线与归档均保留并占用原生 `nativeId`。

Session.status.appliedGeneration 表示本次会话运行应用的 Session spec 版本，runtimeGeneration 表示它使用的 Runtime 类型配置快照版本。后者来自 Service 模块保存的 Core 配置快照，不能复制 Runtime 的最新期望 generation；Session 默认值不属于该快照。打开或恢复成功后，Service 保存这两个版本、SDK Session 的 `capabilities` 快照与 SDK 的 `effectiveTools` 结果。快照可以为空对象。确认关闭后清除快照和工具结果。未知状态按 [Session close](#session-close) 结算并保留最后确认的事实。[工具选项合并规则](../runtime/session-defaults.md#tools)

当前未增加 updateSession，也没有启动后的通用 metadata 更新。close、恢复、输入、交互与状态变化不改变 Session 运行配置或 generation。`session/setConfig` 是唯一的在线配置入口：model 和 effort 在原生接受后写 spec.config，实际改变时递增 generation；title 在原生接受后写 annotation，不改变 generation。Runtime 更新不自动改变 Session spec；create、resume 和 load 在每次打开时重新读取当前 Runtime 的 tools/mcpServers 默认值并合并，已打开且仍有效的 Session 不热更新。重新启动 Runtime 后恢复 Session 直接使用当前 Runtime 配置由 SDK 确认同一原生会话身份，不额外核对旧类型配置兼容性。

路径按 Agent 所在环境解释；additionalDirs 不授予权限。systemPrompt 只用于配置，不是业务输入。公共 spec 不接收无约束的 _meta、permissions 或任意 MCP 透传 map。字段声明见 [SessionSpec](models.tsp)，初始配置和在线单项更新见[配置合同](../runtime/session-config.md)。

## Session annotation 与标题

`session.title` 是显示文本，不是 Session 名称、恢复身份或 prompt。值必须是合法 UTF-8 字符串，不能仅含空白或包含 NUL。Service 在产生副作用前校验。创建和导入可携带 annotation 与 label；普通 annotation 不做内容校验。

创建时携带的 `session.title` 与 Session 一起保存，再用同一附着尝试原生写入。原生能力缺失、明确不支持、拒绝或结果未知都不改变创建成功、持久 annotation 或 initialInput 回执。

启动后仅通过 `session/setConfig` 的 `title` 项修改标题。Service 先调用可选标题 setter；明确接受后才用 resourceVersion 条件更新 annotation。无变化时不写，重复请求仍派发。原生能力缺失或明确不支持时静默跳过，不返回业务错误，也不写 annotation；拒绝或结果未知时返回错误且不写。没有清空标题的写路径。

annotation 记录调用者请求的值，不是原生写回执。Service 不回读原生标题修正 annotation，也不在恢复时补写。`loadSession` 可保存 annotation 和 label，但不对导入的 Session 命名。普通 annotation 与同名 label 不触发命名。

## 创建名称校验

创建 Session 时，metadata.name 必须满足 ResourceName 的 DNS subdomain 约束，并且不得是 UUID 形式。UUID 形式按以下完整字符串模式识别；保留所有版本位与 variant 位组合，包括全零值，不依赖某个 UUID 库支持的版本：

```text
^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$
```

该规则由 SessionService 在名称预留、持久写入与调用 RuntimeCore 之前执行，JSON-RPC、CLI 和进程内调用采用相同约束。拒绝时返回 code=invalid_argument、reason=session_name_is_uuid；远程入口保留业务错误分类。此限制仅针对 Session 创建名称，不限制原生 ID 的外形。

创建名称限制保持独立于传输；原生 ID 仍可能是其他字符串。[显式 SessionRef](../../bindings/jsonrpc.md#方法与寻址) 区分名称与 ID，不使用 nameOrID 解析。查询、resume、close 和历史读取不重新应用创建名称校验，既有持久身份不因此失去可访问性。

## 并发与资源隔离

实例引用预留与删除检查协调，避免检查“无引用”后又接入新 Session。Runtime 元数据更新不阻塞创建；打开会话绑定已启动运行的生效快照，不按最新期望 spec 改绑。不同 Session 的正常创建和查询不应依赖某个迟到打开操作完成。

任何回滚只操作本次创建的记录与资源，不删改已有会话、凭据或运行数据。名称与 ID 都不直接构成可由用户选择的文件路径。实现可以使用任意语言机制满足这些保证。

## 验收场景

- 普通归档拒绝活跃工作，强制归档在中断后关闭。关闭失败时保留标记，关闭期间新输入被拒绝。成功后按 ID 可读原历史。
- 仅 Codex 原生归档时，普通恢复按原 ID 解档并重新附着，保留 MASS 会话身份与历史。
- 重复归档能重试原生请求。原生解档失败时恢复失败且本地标记保留。恢复成功后原 ID 可见，仅提交本次显式输入。

| 场景 | 应观察到的行为 |
|---|---|
| 不同 namespace 使用同名 Session | 分别创建与查询，按 namespace/name 隔离寻址 |
| 创建 UUID 形式的名称（含全零值） | invalid_argument / session_name_is_uuid；不预留名称、不写入资源、不调用 Runtime；各调用入口一致 |
| 同一 namespace 重复创建同名 Session | 唯一键冲突，不覆盖已有资源 |
| 原始 sessionId 为 `.` 或 `..` | ID 引用在查询或副作用前拒绝；原生返回时不公开成功或登记身份，并结算该操作的资源责任 |
| 两实例返回相同 sessionId | 拒绝第二次登记，不覆盖已有记录；按原操作清理本次运行资源 |
| 通过 sessionId 与 namespace/name 查询同一会话 | 两种引用返回同一身份，均无需提供 Runtime |
| 同时提供 sessionId 和名称字段 | 拒绝含糊引用 |
| 部分 Runtime 停止或失联 | 仍可查询其持久会话，查询不隐式启动或恢复 |
| 指定 Runtime 筛选会话 | 从同一目录返回对应子集 |
| 打开成功、持久化失败 | 无成功会话被公开；只清理本次资源 |
| 打开超时后迟到返回 ID | 原操作继续结算；同名创建仍受预留约束 |
| 输入 A 派发返回未知，当前绑定可用，随后提交独立输入 B | B 可派发。A 仅派发一次，B 的回执不结算 A |
| 本地未提交输入或已空闲，另一客户端启动新 Turn | 订阅者收到当前来源的有效实时事件。前台活动中断空闲计时，观察者不能凭事件代答 |
| SDK 自愈后旧交互已过期，同一 Session 出现新请求 | 原订阅继续收到新事件，旧回答不能作用于新请求 |
| close 与 prompt/resume 并发 | 同一 Session 操作序列决定先后，不产生越过关闭栅栏的新派发或两个有效运行控制者 |
| 已提交历史后部损坏 | 即使请求第一页，也明确失败；不先修尾或激活 |
| 同一 Session 并发普通恢复 | 至多打开一次，复用同一事件流，原审批和配置可用，零输入。取消任一等待者不影响其他调用，旧运行退出不能关闭新运行。 |
| 冷恢复成功 | 保持原 ID、已提交历史前缀、已存 UUID 与同步位置；不重演业务动作 |
| Runtime 默认值已更新后的恢复 | 使用 Session 保存的初始权限与最新 tools 和 mcpServers 合并结果建立连接。Session spec 不写回合并结果 |
| Session 显式 MCP 与 Runtime 默认同名 | 用 Session server 整体替换默认项并保持默认顺序；Session 新名称追加，空列表不删除默认项 |
| 同名 Runtime 的资源 uid 改变 | 按名称定位并由 SDK 按持久身份恢复，不因 uid 不同拒绝 |

## 待决事项

未知操作的公开查询、跨重启保留与客户端幂等键见[Service 合同](design.md)。SessionService 不提供删除操作。

[^direction]: 当前讨论确定 Service 依赖 Store 持久化资源、依赖 Runtime 执行运行操作；通信入口只做协议映射，具体接口由负责人定义。

[^idle-session-close]: 负责人在 2026-11-06 确认 close/offline、空闲自动 close、按需启动和重启状态校正的终态范围。

## 从原生会话加载历史

[显式 load](load.md) 将已知原生身份导入新的空目标。load 的预留、验真、部分失败和可继续输入的条件由该合同定义。

## Context injection

`inject` uses the current native binding and the same input admission as `sendPrompt`.
It cannot implicitly create/resume, request model output or allocate work identity.
Concurrent input rejects without queueing until the current dispatch returns,
even if its caller stops waiting. An unknown outcome belongs to that request.
The binding accepts independent input after dispatch returns and never retries
the uncertain request automatically. Close/stop still drain admitted operations,
and answer/cancel keep their existing control semantics.
Acceptance and OperationError are both retained. Inject does not expand persisted
event categories or prove that the model consumed or durably retained the context.
