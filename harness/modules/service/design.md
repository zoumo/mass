---
type: Module Design
title: Service 模块设计
description: 管理 Runtime 与 Session 资源、目录查询、持久化和跨运行操作编排。
status: stable
generated:
  by: "codex/group/coder"
  at: "2026-12-31T00:16:05+08:00"
sources:
- id: direction
  resource: 项目负责人在 2026-10-19 本次 Runtime 职责讨论中的说明
  title: 一个 agentruntime module，两组公共接口，内部管理实例与全量会话
---

# Service 模块设计

## 职责与所有权

应用服务模块对外提供 RuntimeService 和 SessionService，拥有 Runtime、Session 的持久目录、namespace/name、uid、创建时间、配置修订、状态投影和资源查询。它分别依赖 [MetaStore](../metastore/design.md) 管理资源、[EventStore](../eventstore/design.md) 管理事件，依赖[运行时模块](../runtime/design.md)执行原生操作；另将验证后的事件交给独立 [Events](../events/design.md) 模块处理与广播；存储和 Events 核心均不反向调用 Service。

Service 是应用服务，不是通用 CRUD 仓库：创建 Session、恢复、close 和停止 Runtime 都需要协调持久记录与实际运行。此模块承担失败补偿、在途操作所有权和迟到结果结算，使调用者无需管理半完成操作。[^direction]

## 对存储、Events 与 Runtime 的依赖

JSON-RPC、CLI 与进程内测试调用都进入 RuntimeService 或 SessionService。Service 的输入输出是语言无关业务合同，不使用 HTTP 请求、状态码、连接或传输流对象；协议入口负责解析、认证上下文及协议映射。

Service 决定业务前置条件、操作顺序、资源状态与失败补偿。MetaStore 提供资源 CRUD、唯一性约束、筛选分页及内置 generation 维护，EventStore 提供历史批量追加、读取和 syncedEventId 同步进度；RuntimeRegistry 提供配置校验以及未启动 Core 的构造与登记，并在确认资源释放后由 Service 调用 remove 移除该登记；Service 独占当前进程内的 Runtime 名称 → 运行绑定映射（保留原 Core、配置快照与在途操作），RuntimeCore 管理运行资源，RuntimeSession 提供在线操作。Events 提供每 Session 一个 EventBroadcast，只管实时 Handler，Subscription 由队列 Handler 封装；历史直接由 Service 调用 EventStore，不进入 Broadcast；存储不启动 Agent，Runtime 不读取公共资源目录。

Service 的 Runtime 配置写入使用完整替换。Session 的 setSessionConfig 遵循[在线单项更新合同](../runtime/session-config.md)。这两个接口都不提供 JSON Patch。

Service 不能用普通“先查再写”代替 Store 的原子唯一性检查或配置修订分配。创建 Session 成功后保存失败时，由 Service 协调 Core 清理并保留未知结果责任；Store 事务不能包含外部 Agent 副作用。

Service 使用持久 Session 和 SDK 的恢复结果，不维护额外的来源快照。MetaStore 与 EventStore 分别隐藏持久化实现。MetaStore 通过配置选择唯一权威后端，默认 SQLite，可选文件；EventStore 保持文件权威和 SQL 可重建。两个模块不相互调用，不提供跨模块事务；Service 协调身份、业务许可和生命周期。各自合同见 [MetaStore](../metastore/design.md) 与 [EventStore](../eventstore/design.md)。

## 阅读入口与接口版本

| 声明 | 内容 |
|---|---|
| [RuntimeService](runtime-service.tsp) | Runtime 资源管理、启停编排与[模型发现](#runtime-模型发现) |
| [SessionService](session-service.tsp) | 全量 Session 目录、生命周期、输入、交互、历史和观察 |
| [运行时事件](../runtime/session-events.tsp) | 实时与历史共用的事件信封、type/payload 联合与顶层扩展 map |
| [models.tsp](models.tsp) | 资源、Metadata、名称引用、查询与分页 |
| [停止协调](#停止-runtime-的协调职责) | 本模块拥有的完整停止行为与完成条件 |
| [observation.tsp](observation.tsp) | Session 列表分页，引用 Events 拥有的实时订阅 |
| [Events](../events/main.tsp) | 每 Session 的实时 EventBroadcast、统一 Handler 与队列订阅 |
| [共享历史模型](../../shared/history-models.tsp) | Service 与 Store 共用的历史查询、分页与同步进度 |

当前接口版本见 [TypeSpec 入口](../../typespec/README.md)。签名与字段只在 TypeSpec 维护；本页解释其行为保证。

## 对外保证与 seam

RuntimeService 的资源查询返回 Runtime 资源快照。getRuntime 和 listRuntimes 不启动 Agent。listRuntimes 按 type 和 state 取交集，按名称升序返回全部匹配资源。Session 列表和历史查询分别分页。

按名称或 ID 解析目标属于 Service 模块。普通操作与 subscribeEvents 的 SessionRef 支持互斥的 {namespace, name} 与 {sessionId}；两者解析到同一持久身份和通道。面向控制聊天补发的 subscribeChatEvents 仅接受 {sessionId}，避免同名不同 Session 误领待答交互。停止实例不删除会话，断线也不删除目录。目录读取失败必须明确失败，不能把部分列表当作全量结果。

## 查询与订阅

Session 列表默认跨全部 namespace 和 Runtime 返回未归档记录，包含未归档的离线记录。用 `archive=exclude` 查询未归档记录，用 `archive=only` 查询已归档记录，用 `archive=all` 查询两者。归档范围与 namespace、runtimeRef 和 state 筛选取交集。state 按单个运行状态精确匹配。省略这三个条件中的任意一个时，该条件不限制结果。getSession 按 SessionRef 查询目标，包含已归档记录。

Session 列表使用 PageRequest.after/limit 和 Page<Session>.items/next。limit 为正整数，默认 100。合同不设最大值，超出实现容量时明确报错。先筛选，再按 namespace、name 的字符串字典序升序分页。游标是排他位置，绑定有效筛选条件，允许调整 limit。翻页使用各页读取时的目录，因此归档或运行状态变化可能影响后续页。无效、条件不符或旧格式游标返回参数错误，调用者可从第一页重新查询。Session 列表和历史使用各自的游标。`archived` 作为 state 筛选值时，在查询前返回参数错误。

Service 解析 Session 身份，按[历史查询合同](history.md#统一历史查询)传递查询并返回完整页。subscribeEvents 核实身份和准入后，将两种 SessionRef 解析到同一 Broadcast，调用其 subscribe。subscribeChatEvents 仅接受 sessionId，先在同一 Broadcast 上登记保留不透明来源令牌的实时订阅，再调用 `RuntimeSession.pendingInteractions` 读取当前在线运行（含已完成 `loadSession` 的活跃运行）的待答请求，按当前运行与 `InteractionRef` 去重并核对资格后交付；运行在查询期间退出或替换时丢弃旧运行候选而保持订阅存活，Session 身份或 UID 改变时终止该订阅，离线或不支持查询时保留正常实时流。订阅的顺序、取消、缓冲与终止由 [Events](../events/design.md#subscription-的异步流合同) 定义。

## 统一资源结构

Runtime 与 Session 都采用 metadata/spec/status。Session 的 `spec.archived` 为只读布尔字段，创建输入须省略。RuntimeSpec 包含 type、类型专属 config，以及顶层 Session 默认值 tools、mcpServers 和 permissionPreset。Runtime namespace 为空，name 全局唯一。Session 的名称键是 namespace/name，sessionId 跨 Runtime 和 namespace 唯一。

只有 Session metadata 支持 [annotation](session.md#session-annotation-与标题)。annotation 写入更新 `resourceVersion`，不更新 spec 的 `generation`。

两类资源复用 ObjectMetadata；uid、createdAt、generation、resourceVersion 由系统生成。创建输入仅接受 namespace/name 与 spec；名称创建后不变，uid 区分同名重建。名称采用 DNS subdomain 规则，namespace 采用 DNS label 规则，名称限 1–253 个字符，各段以小写字母或数字开头和结束，段内可用连字符，以点分隔。namespace 为单个 1–63 字符的段。准确约束见 [models.tsp](models.tsp)。namespace 不自动代表权限隔离。

Session 通过 spec.runtimeRef 持久保存 Runtime 名称，Service 按该名称定位当前 Runtime 资源和 Core，不保存或比较归属 Runtime 的 uid。同名 Runtime 的 metadata.uid 变化不构成归属或恢复拒绝条件；由 SDK 按持久身份和当前配置恢复原会话。metadata.uid 只标识资源本身。

## 实例来源与变更策略

RuntimeService 支持在线登记、更新和删除。配置文件的初始导入及重启合并规则仍待定义；不能静默覆盖已经确认的在线修改。

updateRuntime 直接接收 RuntimeSpec，完整替换期望 type/config 及 Session 默认值；不接受 metadata、status 或前置版本条件。metadata.name、namespace、uid、createdAt 不通过更新修改。RuntimeRegistry 负责类型专属 config 校验，Service 负责 Session 默认值的公共结构校验；合法更新不因运行状态或会话引用而拒绝。deleteRuntime 只删除已停止实例的资源记录。持久 Session 引用（含已归档）、在途创建或未释放的运行资源均阻止删除；删除不会级联到 Session 或历史。

直接调用 updateRuntime 或 JSON-RPC 时，省略 `tools`、`mcpServers` 或 `permissionPreset` 会清除对应默认值。CLI 的部分更新规则见 [massctl](../massctl/design.md#runtime)。

Service 以读取快照的 resourceVersion 提交完整资源；冲突后重新读取并判断业务操作。generation 与条件写入由 [MetaStore](../metastore/design.md#资源键与并发控制) 维护。

## RuntimeConfig 与实例登记

Service 保存 spec.type 和 spec.config。资源创建与配置更新调用 RuntimeRegistry.validateConfig(type, config) 校验配置；校验失败直接返回错误，校验成功只保存资源，不创建 Core、不启动 Agent，也不修改当前运行实例。RuntimeType 为开放字符串，RuntimeConfig 为 `{ launch?: RuntimeLaunch } | { connect: { url } }` 封闭联合体（空对象等价于 `{"launch":{}}`）；各具体类型在共享联合体内决定支持项与校验规则，具体约定与校验责任见[运行时配置](../runtime/design.md#配置与恢复)。未知类型和不合法配置明确失败，不能任意透传原生参数。

独立与普通共享实例在状态校正和显式 Go 声明登记后、开放业务接口前，扫描标准名称 `claude` 和 `codex`，不扫描其他名称或类型。空库与非空库均适用。显式声明保留名称，重复声明或与存量 type/config 冲突时启动失败。任意同名存量资源都不触发探测且不改写，异名资源不阻止登记。显式仅声明实例不扫描或计时；连接外部实例的调用方只连接，不启动本地实例。

仅对确认为不存在的名称并行执行 SDK 安装发现，共用 2 秒探测期限，每个缺项最多启动一个版本进程，不构造 Core、不打开 Session。未安装、不可信、版本无效、不支持或超时仅跳过该项；只诊断名称、原因和耗时，不记录路径或原生输出。探测清理完毕后串行提交期限内的有效结果：名称与类型相同，初始 `config` 为空对象，权限为 `fullAccess`，状态为 `stopped`。不持久化观察到的路径或版本。与人工创建冲突时重新读取，同名已存在则保留原项。存储异常不是“不存在”：首轮中止启动，周期扫描结束该轮并在下一轮重试，不撤销已经提交的资源。

一个实例仅有一条扫描循环，前一轮完成 5 分钟后才开始下一轮，复用实例不会开始新的循环。实例关闭时取消并等待在途探测及写入收尾，再关闭存储；取消后不提交迟到的结果。登记后沿用普通 Runtime CRUD、引用和释放检查。CLI 卸载不移除条目；合法删除后如果仍可发现该 CLI，后续扫描以新 UID 和默认值重新创建。决策见 [ADR-0003](../../adr/0003-register-default-runtimes.md)。

Service 在持久写入前校验 Runtime spec 的 Session 默认值。完整归属、字段与解析规则见 [Runtime Session 默认配置](../runtime/session-defaults.md)。

## 状态与配置生效

1. createRuntime 通过 MetaStore 保存配置，由 MetaStore 初始化 generation 为 1；尚未启动时没有 appliedGeneration。
2. createSession 和 resumeSession 在业务校验通过后自动启动所属 Runtime；listRuntimeModels 也按需启动目标 Runtime。它们与显式 startRuntime 共用按 Runtime 名称串行协调的启动流程，原子捕获 type/config/generation，调用 RuntimeRegistry.create(type, name, config) 构造 Core，由 Service 登记本次运行绑定，再调用 Core.start。Session 默认值不进入本次类型配置快照。成功后记录所捕获的 appliedGeneration 和实际能力。
3. 启动中更新只改变期望 spec。已运行时再次 start 返回当前资源，不热更新、不创建第二个 Core；新 Session 复用旧运行的类型配置快照，但 create/resume/load 仍读取最新持久 Runtime spec 中的 Session 默认值。
4. 应用新配置必须先完成停止，再启动。停止中仍可保存新 spec；清理使用原 Core、原类型和原配置。
5. 确认停止后清除当前 appliedGeneration 与能力；结果未知时保留最后确认事实和原操作责任。

Session 默认值的生效独立于 Runtime 运行代际。createSession、resumeSession 和 loadSession 在确定当前运行绑定后读取最新 Runtime spec，并合并 tools 和 mcpServers。createSession 还会在 Session 省略预设时应用非空的 Runtime permissionPreset，并将该值保存在 Session 初始配置中。已有 Session 无需改写或重启。

并发创建、恢复、模型发现和显式启动共享同一次启动及其结果，不构造第二个 Core。启动失败时，相关请求失败，不继续调用原生 open、resume 或模型发现；未知结果不自动重试。停止栅栏建立后不允许按需启动绕过栅栏或自动重开接纳；与停止并发的操作须重新确认目标运行可接纳。正常完成停止后，后续按需启动使用最新配置。

按需启动不自动恢复该 Runtime 下的其他 Session。createRuntime、配置更新、资源 get/list、历史读取和实时订阅均不触发启动。sendPrompt、回答和取消要求已有有效的 Session 运行，不隐式恢复离线会话。显式 loadSession 仍按其独立合同要求 Runtime 已启动。

Service 独占维护 Runtime 名称 → 当前运行绑定的映射，保留原 Core、配置快照与原操作关联；RuntimeRegistry 仅登记构造结果。Core 不接收 generation，也不返回资源状态；Session.status.runtimeGeneration 由 Service 模块从此绑定读取，不能取最新期望 generation。Session 自身 appliedGeneration 另行记录，二者不等同。

例如期望版本为 4，而当前 Core 使用版本 3，则 Runtime 的 generation/appliedGeneration 为 4/3。版本一致不代表运行健康。RuntimeConfig 更新后按最新配置启动新运行，由 SDK 按持久会话 ID、目录与当前配置恢复原会话，MASS 不额外比较新旧类型配置快照；tools 与 mcpServers 的更新也不进入该运行快照，而是在下一次 Session 打开时重新合并。

## Runtime 模型发现

`listRuntimeModels` 按 Runtime 名称使用既有访问控制与启动流程，启动成功后只查询已生效绑定的 [Core 可选能力](../runtime/design.md#原生模型发现)。运行中修改期望配置不改变查询目标；停止并重启后使用新 Core。该调用不创建业务 Session、不发送 prompt，也不因目录为空、不可用或查询取消而主动停止已启动的 Runtime。停止封闭新查询并在释放原 Core 前等已接纳查询退出；查询不改绑到后续运行。

| `RuntimeModelCatalog.status` | 含义 |
|---|---|
| `available` | 原生查询成功，必带 `models`；空目录返回 `[]`。 |
| `unsupported` | 当前 Core 没有模型发现能力，或 SDK 返回 `unsupported/list_models_unsupported`；省略 `models`。 |
| `unavailable` | SDK 返回 `unavailable/list_models_unavailable`，无法取得原生目录；省略 `models`。 |

只将上述模型发现错误映射为目录状态；参数、鉴权、资源、启动或停止、基础设施和取消仍按原有错误语义处理。结果和公开错误不暴露原生诊断或秘密。省略 `refresh` 等同 `false`；Service 仅透传刷新选项，不另行缓存或持久化目录。资源状态、Bootstrap、显式启动及普通 Session 操作均不枚举模型，不限制手动填写。仅在[交接时显式选择模型或 effort](session.md#session-handoff)的路径复用目标 Core 的目录结果预检。

## 资源状态

RuntimeStatus.state 使用 [RuntimeState](../../shared/states.tsp)：`stopped`、`starting`、`running`、`stopping`、`unknown`。创建 Runtime 资源后为 `stopped`；启动成功进入 `running`。启动明确失败且确认无遗留资源时回到 `stopped`，无法确认资源状态时为 `unknown`。停止协调开始后为 `stopping`，只有确认本实例拥有的资源释放后才进入 `stopped`。停止结果未知时保持 `stopping` 并保留原操作责任。`running` 不单独证明全部会话健康，也不表示远端共享服务由 MASS 独占。

Session 的状态、归档、关闭栅栏、空闲计时和显式恢复准入见 [Session 生命周期](session.md#session-close)。

## 服务重启与状态校正

服务启动打开持久目录、校验数据、校正旧运行状态并按实例模式完成[实例登记](#runtimeconfig-与实例登记)。Runtime 和 Session 的运行仍由调用者按需启动或恢复。重启前保存的 idle 不能直接作为重启后的可用状态。

Service 在开放业务接口前，通过 MetaStore 完成状态校正；不由 get/list 的读取副作用触发，也不由 MetaStore 自行推断运行状态。校正涵盖已归档和未归档记录，只更新 status 及其 resourceVersion，保留归档标记、metadata 身份、createdAt、spec、generation、sessionId、历史 eventId 和同步位置。更新失败时不开放带有旧在线状态的业务接口；中断后再次启动可重复校正，不自动进行原生操作。

| 重启前的事实 | 重启后的 Session 状态 |
|---|---|
| 持久运行状态 `status.state` 为 `archived` | MetaStore 拒绝打开，服务启动失败 |
| 其他未识别的持久状态 | `unknown`，通过 reason 说明旧运行未确认 |
| 原本为 offline 且无未结算责任 | offline |
| 保存为 opening、idle、running、requires_action 或 closing，但跨重启缺少释放或结算证明 | unknown，通过 reason 说明旧运行未确认 |
| 原本为 unknown 或有未结算操作/load | unknown，继续保留原责任，不把重启当作结算证据 |

保留未结算责任不等于要求一直停留到原生结果可知；用户显式 close 后按其清理规则接管并终结 MASS 内部责任，但不会把原生结果未知伪造成成功。

正常应用 shutdown 在完成事实排空和资源释放后，将已关闭 Session 记录为 offline，不创建用户请求的 close 历史或保留旧运行控制。异常退出后，即使旧状态是 idle，也不能仅因本地连接消失便断言原生工作或资源已释放。未知责任需要显式接管，不能直接按 offline 执行冲突恢复；本轮不新增独立跨重启结算 API。

Runtime 同样不能沿用旧 running 作为当前可用证明。已确认停止的保留 stopped；旧 starting/running/stopping 或已有不确定责任的校正为 unknown。Service 当前运行映射为空不证明旧运行资源释放。冷进程没有该 Runtime 的当前运行映射时，显式 start/resume 或 listRuntimeModels 可以把持久 unknown 视为旧本地 owner 已不可达并建立新 Core；该动作不证明旧 provider 工作或后端资源已经结束。同一进程已有运行绑定或未结算责任时仍不能重建。

缺少释放证明时保留最后确认的版本、能力作为旧观察。它们和历史交互都不能授予当前执行许可，显式操作仍须满足 [Session 准入](session.md#显式恢复与输入准入)。

## 内部运行能力的取得与释放

Service 通过 RuntimeRegistry.create 构造 Core，并在自己的当前运行映射中登记本次运行绑定；后续查找只读取此映射。Registry 维护工厂与已登记的 Core。Service 按名称串行协调实例生命周期并固定原 Core；start 才取得进程或连接。启动明确失败且无遗留资源才移除本次绑定；结果未知保留原绑定与操作责任，迟到清理不能移除后来建立的运行。

SessionService 按 Session.spec.runtimeRef 定位所属 Runtime；创建和恢复在校验后按需启动，再通过运行绑定取得 Core。已有运行复用原配置和 Core，不因新请求热更新。资源查询、历史读取和订阅绝不隐式激活。原操作在副作用前关联，调用超时不解除资源责任。

Core 管理原生连接，Service 持有每次附着的 Session 和事件来源。close 后需结算全部已接纳操作与核心事实；SDK 失败或无法确认的结果继续归原 close 责任管理，不能移除预留后自动重试。

## 停止 Runtime 的协调职责

启动成功后 Service 立即观察 RuntimeCore.wait。即使没有会话，Core 终态也触发本次运行的停止流程。等待取消不影响运行。单会话终态只进入该会话的[关闭流程](session.md#session-终态)。本地进程须保留原释放凭据。未确认释放、会话尾部落盘或必要发布时保持停止责任，禁止写入 stopped 或自动重建。

完整停止流程由 Service 内部的同一停止操作拥有，RuntimeService 和 SessionService 是同一 Module 的两组公共能力。调用者只调用 stopRuntime；组装层只注入依赖，不传递 barrier、排空证明或驱动分阶段停止。以下行为及完成条件是合同，不固定内部对象之间的调用结构：

1. 原子封闭该实例的新激活、模型发现、创建、恢复、load、输入和交互回答，覆盖尚无 sessionId 的在途创建。
2. SessionService 处理全部会话及在途操作，包含 load 预留与回放；依次封闭写入，调用对应 RuntimeSession.close 或 cancelHistoryLoad，提交已接纳事实并结算内部使用责任。
3. 会话、模型发现及其他原操作排空确定完成后调用原 Core.stop；停止期间持续接收最终事件，并再次确认 Service 的历史提交和实时发布待办均已结算。Core 有未结算执行时仍拒绝停止，不能绕过安全检查。
4. 只有实际运行资源释放和最终事件结算都得到确认，才由 Service 移除原运行绑定、更新 Runtime 状态并公开停止成功。同名串行协调持续到移除完成，旧清理不能误删新绑定。

barrier、排空证明或其他协调手段可作为 Service 的 internal seam，由 Implementation 自行选择，不要求各语言实现固定的 beginStop/drainRuntimeSessions/finishStop Interface。

同实例并发停止共享原责任。排空、停止或释放未知时保留接纳关闭及操作所有权；不能静默重开。取消、关闭、已接纳事实交付和只读查询仍可推进。停止期间持续读取每个原 Session 的流，在最终事件交付后结算 Service 自己的历史追加和 publish 调用；不调用 Broadcast.close。停止后保留资源目录、历史、Session Broadcast、健康 Handler 和订阅，显式恢复沿用原关系；应用 shutdown 才关闭 Broadcast 和消费者；显式启动按最新配置重新建立运行。

单 Session 异常不能通过停止健康共享运行掩盖；其他 Runtime 独立。远程 Core.stop 只释放本实例拥有的连接与任务，不能宣称停止了远端共享服务。

Codex 共享 app-server 意外退出时，Service 核对通知所属的 Core 和当前运行，随即启动上述停止流程。零个 Session 时也能观察退出。在途创建、恢复与加载由原操作结算；已有回执与已提交事件保留，未确认身份的创建不会产生 Session。已绑定 Session 完成释放后写入 `offline/session_owner_released`，原先离线的 Session 保留原记录。部分写入失败时，该运行保持 `stopping`，后续显式停止沿用原责任继续清理。

全部释放后，单独 start 只启动 Runtime。显式恢复使用原身份和生效选项重建指定 Session；多个 Session 并发恢复时共享同一次 Runtime 启动。旧输入与交互均不会自动重放。

## Session、事件与历史

[Session 生命周期](session.md)规定创建、恢复、输入准入与关闭；[显式 load](load.md)规定新空目标的导入。Service 校验原运行和 Session 身份，按[会话历史](history.md#提交与发布)协调持久事件追加与实时发布。

## 错误与未知结果

OperationError 共享 code、reason、message 三个字段。code=outcome_unknown 表示无法确定副作用结果，不能视为未执行或自动重试。接受输入、历史提交、工作结束和资源释放分别需要证据；取消确认不证明工作已结束。

恢复不能重新定向旧命令和交互。运行和目标的确定时点见 [Session 对外保证](session.md#对外保证)。reason 为字符串，由各具体问题自行定义；具体操作关联的公开查询机制与跨重启幂等规则仍待设计。

## 验收场景

- 已停止实例仍可查询，列表不启动 Agent；Runtime 列表无分页，Session 目录可分页。
- 归档范围可与 namespace、Runtime 和状态组合筛选。列表按 namespace 和 name 分页。游标错误或条件改变时明确失败。
- 归档标记跨重启保留。已归档 Session 参加启动校正，并继续约束所属 Runtime 的删除。
- 并发启动只有一个运行所有者；更新与启动并发不会误报 appliedGeneration。
- 停止状态下直接创建或恢复 Session，自动启动所属 Runtime；并发请求共用一次启动，其他 Runtime 和 Session 不被自动激活。
- 启动失败不调用原生 open/resume 或模型发现；同一进程停止中、已有运行绑定或未结算资源时不绕过栅栏、不自动重试。
- 服务重启不启动 Runtime 或 Session。持久运行状态 `status.state` 为 `archived` 时启动失败。其他未识别的状态和缺少结算证明的旧在线状态校正为 `unknown`。冷进程无当前运行映射的 `unknown` Runtime 可按冷启动规则建立新 Core；模型发现不恢复 `unknown` Session，resume 失败时 Session 保持 `unknown`。已有运行绑定或未结算责任时仍拒绝。
- SessionQuery.state=archived 被拒绝，不返回空页或兼容别名。
- 通过隔离 PATH 和假 CLI 验证：首次扫描完成才就绪，空 PATH 仍可就绪；周期扫描只补新发现的缺项，保留同名资源的身份、spec、权限和 generation。扫描不重叠，关闭取消并等待收尾，显式仅声明模式没有探测或计时。
- 运行中更新不替换 Core；停止使用原 Core 并保留未确定责任。
- 通过受控的原生协议对端验证：冷态模型发现只启动一个 Runtime，不创建 Session；普通重复与并发查询共用 SDK 快照或在途探测，刷新失败保留上次成功值；三态与操作错误互不替代。运行中更新仍查原 Core，停止等已接纳查询退出，重启隔离旧目录并释放原运行资源。
- Runtime 更新 tools/mcpServers 不需要重启；下一次 create/resume/load 使用新默认值，已打开 Session 不变。
- 新建 Session 保存应用的权限预设，恢复使用保存的初始配置。Session spec 省略每次打开时合并的 Runtime 默认 tools 和 mcpServers。
- Session 按 runtimeRef 名称定位 Runtime，不比较 Runtime uid；恢复由 SDK 按持久身份与当前配置接管同一原生会话，不重放业务动作。
- 通过 RuntimeService 单独停止实例，仍执行完整排空与释放协调。

## 定稿清单

配置导入、各类型的具体配置/能力名称、事件剩余细节和操作查询仍待确认。共享类型已采用开放字段或不透明字符串，列表分页、历史查询与实时订阅已定义；这些声明不表示具体 Core 已支持全部业务能力。RuntimeSession.events() 为每次附着提供独立单消费者流；语言绑定的取消方式、具体队列容量和公平调度实现仍待确定。

[^direction]: 当前讨论确定 Service 依赖 Store 持久化资源、依赖 Runtime 执行运行操作；协议入口只做协议映射，具体接口由负责人定义。
