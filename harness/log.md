# 设计知识包更新记录

## 2027-01-02

- [TypeSpec v0.3.69](typespec/README.md)：[Prompt](bindings/jsonrpc.md#v7-独立-prompt) 只接受普通输入；前置条件仅含原生 `sessionId`，去重限当前进程的有界近期记录。旧账本只读，不恢复去重；保留历史与三态回执，不改变方法集。
- [同步导入](modules/service/import.md#原生读取)持久保存用户来源；Claude 回放、摘要及其他非原话标记优先于人工来源标签，旧无分类的用户正文仍可查但不进入交接首问。
- [同步导入](modules/service/import.md#原生读取)持久保存助手来源；交接首问只引用来源已证实为主线的导入助手正文，不改变实时历史规则。
- [Core 批次结算](modules/service/session.md#输入身份与证据)：匹配的成功 Prompt 响应可证明写出，不由此推断接纳。自动恢复复用原 Prompt ID；经 Operator 授权的重新派发使用新 ID。不变更 MASS wire 或持久格式。
- [TypeSpec v0.3.68](typespec/README.md)：[标题配置回执](modules/runtime/session-config.md#接受证据与失败)在 Runtime 合同中保留可归属本次请求的完整写出或匹配响应；标题拒绝与接纳未知仍分别报告，不改变 v7 wire 形状。
- [TypeSpec v0.3.67](typespec/README.md)：移除 Runtime 异步加载的打开参数、内部控制事件及取消方法。原生历史继续使用[只读同步导入](modules/service/import.md)；保留[旧快照与 WAL 解码](modules/service/load.md)，不恢复旧加载，不变更 v7 方法集或存储格式。
- [TypeSpec v0.3.66](typespec/README.md)：移除 Runtime 的生命周期输入校验接口及 Go 组合首问入口，创建与恢复不校验或提交 Prompt。保留独立 Prompt 回执、凭据轮换和旧输入账本读取；不改变 v7 wire 或存储格式。
- [Core HTTP 投影](bindings/jsonrpc.md#v7-列表历史与订阅)：观察事件以结构化 `sessionRef` 表示稳定身份，保留原始 Agent 来源且不回填。Core 和 Web 保留 Prompt、Cancel、Answer 错误中的已有三态回执。不变更 MASS wire 或握手。

## 2027-01-01

- [TypeSpec v0.3.65](typespec/README.md)：MASS 应用 [JSON-RPC](bindings/jsonrpc.md) 切换至 v7，只提供 26 个请求和 2 个通知；无旧版参数分流。原生历史使用同步导入；SQLite 旧身份格式通过显式离线迁移。
- [TypeSpec v0.3.64](typespec/README.md)：删除输入证据查询。Core 和 Web [独立恢复与派发](bindings/jsonrpc.md#v7-独立-prompt)，保留可用的原 Prompt ID，校验稳定名称和原生目标；不将缺失或未知回执判为成功。握手仍留待统一切换。

- [TypeSpec v0.3.63](typespec/README.md)：[v7 同步导入](bindings/jsonrpc.md#v7-同步导入)先占用名称及原生 ID，只读核对来源，历史可查询后发布离线 Session；失败按未完成 UID 回收。显式恢复按原生记录和事件去除重叠；不改变 v6 握手或持久格式。

- [TypeSpec v0.3.62](typespec/README.md)：[v7 交接](bindings/jsonrpc.md#v7-交接)每次新建且零发送，含同 Runtime；原子更新原生寻址，待释放旧端仍防双控。首个合格独立 Prompt 默认携带可转交背景。无新表，不改变 v6 握手。

- [TypeSpec v0.3.61](typespec/README.md)：[v7 Session 操作回执](bindings/jsonrpc.md#v7-session-操作回执)覆盖 inject、answer、cancel 和 setConfig。统一三态发送与接纳证据，业务错误保留已知回执；取消控制与工作结束、配置接纳与持久化分别报告。不改变 v6 握手或持久格式。

- [TypeSpec v0.3.60](typespec/README.md)：[v7 创建与恢复](bindings/jsonrpc.md#v7-创建与恢复)只返回 Session，不接收首问。凭据轮换按永久名称和资源版本保护，不暴露 UID。需要发问的 Go 与 massctl 调用方从同一就绪快照构造独立 Prompt 前置条件。不改变 v6 握手。

- [TypeSpec v0.3.59](typespec/README.md)：[v7 列表、历史与订阅](bindings/jsonrpc.md#v7-列表历史与订阅)统一顶层分页，导入占位不参与可见分页；历史游标和通知无内部 Session UID，双引用订阅绑定稳定名称身份，事件保留产生时的 Agent 来源。

- [TypeSpec v0.3.58](typespec/README.md)：[v7 独立 Prompt](bindings/jsonrpc.md#v7-独立-prompt) 使用扁平参数和可选双目标前置条件。复用私有输入账本，以内部 Session 身份和 prompt ID 去重；三态发送与接纳证据进入成功或错误回执，不提供证据查询。不改变 v6 握手或数据库结构。

- [TypeSpec v0.3.57](typespec/README.md)：[v7 Session 身份](bindings/jsonrpc.md#v7-session-身份)使用永久名称或当前原生 ID 寻址，UID 保留在内部。[SQLite 权威格式 6](bindings/storage.md#元数据提交与读取)从旧 payload 的原生 ID 回填可空列并加入唯一索引；失败的导入占位可以回收，已确认释放的旧目标只保留历史归属。v7 Runtime 和 Session 引用复用同一个 `RuntimeRef`。

- [TypeSpec v0.3.56](typespec/README.md)：定义 [v7 Runtime 请求绑定](bindings/jsonrpc.md#v7-runtime-绑定)。创建参数展开为 metadata、spec，单 Runtime 操作使用 `{name}`，固定键精确匹配，重复键在派发前拒绝。此合同尚未启用，不改变 v6 握手、方法集或持久格式。

## 2026-12-31

- [JSON-RPC 绑定](bindings/jsonrpc.md#基础规则)区分顶层操作错误与结果中的子操作错误；明确恢复和交接拒绝显式非法的 `prompt.inputId`。沿用 v6 和既有 TypeSpec 输入声明。

- [TypeSpec v0.3.55](typespec/README.md)：应用 RPC 升至 v6。`session/resume` 与 `session/handoff` 统一采用显式 Session 引用、可选 prompt 以及包含完整 Session 的结果；handoff 使用 target，不再要求调用方提供 generation。旧应用版本拒绝握手，不降级，存储格式不变。

- [TypeSpec v0.3.54](typespec/README.md)：[Session handoff](modules/service/session.md#session-handoff)可选目标模型、effort 和一次显式首问。切换与输入结果分别结算；拒绝明确不支持的 effort，不因空档位列表拒绝，并在不能确认目标配置时明确首问未发送。交接快照不证明返回时的当前路由。沿用应用信封版本 5 和原存储格式。

## 2026-12-30

- [TypeSpec v0.3.53](typespec/README.md)：切换提交后有界中断并释放旧附着，不等待源端确认才开放目标输入；结果新增 `sourceCleanup`。保护排队关闭的原路由与保留目标引用，自动引文排除可识别的凭据和禁止外传标记。

- [TypeSpec v0.3.52](typespec/README.md)：新增 [Session handoff](modules/service/session.md#session-handoff)，保留应用信封版本 5。目标打开或接回后才更换同一 Session 的原生路由。两个后端在现有 Session payload 中保存非当前目标及首问补充范围，不新增表或列。

- [Session 输入](modules/service/session.md#输入身份与证据)在原生派发前为潜在补录保留正常交付容量；[交付过载](modules/service/history.md#容量与停止)有序保留诊断与原事件。不改变 v5 信封、事件结构或持久格式。

- [TypeSpec v0.3.51](typespec/README.md)：应用 JSON-RPC 精确使用版本 5。Session UID 贯通资源、事件和游标；原生 ID 独立保存；非空原生 ID 在同库跨 Runtime 全局排重，离线与归档仍占号。先提交 Session、再提交显式输入，按输入 ID 查询持久发言证据。公开用户事件采用 SDK 规范投影，补读未知范围保留缺口。file 格式 4、SQLite 权威格式 5，旧库不自动改写。

## 2026-12-29

- [默认 Runtime 登记](modules/service/design.md#runtimeconfig-与实例登记)改为独立与普通共享实例的启动及周期发现，仅补可信 CLI 对应的缺项；仅声明实例不扫描。[隐式本地启动](modules/runtime/design.md#配置与恢复)重新查找可信入口，不改变显式路径或连接。不变更 RPC 与持久格式。

## 2026-12-26

- **v0.3.50** [Runtime 模型发现](modules/service/design.md#runtime-模型发现)按需查询生效 Core，返回 `available`、`unsupported` 或 `unavailable`。新增 v4 可选扩展 `runtime/listModels`（见[模型目录](bindings/jsonrpc.md#v7-runtime-绑定)），不改变当时的 v4 握手；未实现扩展的 v4 对端返回 `-32601`。

## 2026-12-25

- **v0.3.49** [恢复](modules/service/session.md#恢复)删除 `requireUnarchived`，允许普通恢复解档并沿用原会话身份。[MASS 应用协议](bindings/jsonrpc.md#初始化与版本)升至 v4。

## 2026-12-22

- **v0.3.48** [Session 累计用量](modules/service/session.md#累计用量)增加可选的 `status.tokenUsage`，保留总计和缓存读写明细。缺少原生总量时按结算回合估算。

- [Runtime](modules/runtime/design.md) 明确前台中断与可选后台取消的边界。

## 2026-12-18

- **v0.3.47** [ADR-0008](adr/0008-session-uncertainty.md) 将原生前台跟踪与中断选址留在 SDK。删除跨层工作关联和取消目标，保留消息来源、交互与后台控制。Core schema 40 按业务派发与回复决定提醒。

- [ADR-0008](adr/0008-session-uncertainty.md) 记录独立操作继续推进与控制交接的取舍。明确[取消时运行对象和工作目标的确定时点](modules/service/session.md#对外保证)，补充[多客户端观察](modules/runtime/events.md#顺序与来源)和[输入结果未知时的验收场景](modules/service/session.md#验收场景)。

- **v0.3.46** [MASS 应用协议](bindings/jsonrpc.md#初始化与版本)升至 v3，双方在提交业务请求前确认恢复与输入分开结算的合同。[massctl](modules/massctl/design.md#输出与退出) 在显式输入失败时仍输出恢复结果并以 1 退出。[RuntimeRegistry](modules/runtime/runtime-registry.tsp) 在恢复前校验显式输入，冷启动与已有 Core 使用相同的输入规则。

- **v0.3.45** sendPrompt 和 inject 派发返回后允许独立输入，结果未知时保留原回执并按当前 SDK 状态重新判断[空闲回收](modules/service/session.md#session-空闲自动-close)。

- **v0.3.44** [恢复后的显式输入](modules/service/session.md#恢复后的显式输入)在绑定提交后按调用独立发送。SessionResumed 增加 initialInputError，失败时保留本次输入证据。RuntimeSession.open 仅创建时接收输入。

- **v0.3.43** [离线凭据轮换](modules/service/session.md#离线凭据轮换)按 Session 身份、版本和原文件引用校验，通过后将新绑定的授权文件引用与 opening 一起提交。

- **v0.3.42** [普通 Session 恢复](modules/service/session.md#恢复)复用当前有效运行，并发调用共享一次打开，保留待答交互、工作和配置。关闭与退出清理按运行代次生效。

- **v0.3.41** [恢复](modules/service/session.md#恢复)将 `requireUnarchived` 经 [Runtime](modules/runtime/runtime-core.tsp) 传给 SDK。仅 Codex 原生归档时，自动重连返回 `conflict/session_archived`。

## 2026-12-17

- **v0.3.40** [恢复](modules/service/session.md#恢复) 增加可选的 `input.requireUnarchived`。自动重连时，Service 在会话操作串行区内核对归档标记，拒绝恢复已归档的会话。

- **v0.3.39** [归档](modules/service/session.md#session-归档) 先关闭会话。[massctl](modules/massctl/design.md) 的 `--force` 映射 [JSON-RPC](bindings/jsonrpc.md) 的可选 `force`。Codex 支持按原 ID 归档与解档。显式恢复成功后清除 MASS 归档标记。

- **v0.3.38** [Session](modules/service/models.tsp) 将归档标记迁至 `spec.archived`。创建输入须省略该字段。[MetaStore](modules/metastore/design.md) 保留旧归档值，仅变更归档标记时更新 resourceVersion 并沿用 generation。

- **v0.3.37** [JSON-RPC](bindings/jsonrpc.md#方法与寻址) 的 24 个业务请求和 2 个通知统一使用斜杠分隔资源与动作。初始化后，点号方法返回 `-32601`。应用协议保持 v2。

## 2026-12-14

- **v0.3.36** [JSON-RPC 通知](bindings/jsonrpc.md#基础规则)统一校验所有字段。发送前可归一化原生对象中的重复键和孤立 UTF-16 代理项，订阅继续交付后续事件。应用协议保持 v2。

- **v0.3.35** [JSON-RPC](bindings/jsonrpc.md#方法与寻址)统一创建和加载请求的原文开关字段规则。[Session 事件](modules/runtime/events.md#职责归属)明确交互结算的 UUID 与时间由 SDK 分配。Core OpenAPI 的聊天历史页使用独立的持久化事件 schema，保留显式加载来源。

- **v0.3.34** [JSON-RPC 创建](bindings/jsonrpc.md#方法与寻址)要求原文开关使用正名和布尔值。[历史页](shared/history-models.tsp)只返回不含实时原文的完整业务事实，保留显式加载来源。

- **v0.3.33** [JSON-RPC 应用协议](bindings/jsonrpc.md#初始化与版本)升级到 v2。仅服务端 `session.event` 的 `native.raw` 保留 SDK 原文中的重复键和转义的孤立 UTF-16 代理项。两端在初始化时拒绝旧版本。

- [事件背压](modules/runtime/events.md#背压与公平性)明确独立原生观察占用按序队列容量，业务过载单独计数。原绑定在队列腾位后继续交付。

- **v0.3.32** [Session 事件](modules/runtime/events.md)采用 SDK 的实时原文字段与 `session.native_event`。新增持久化的 [`disableNativeEvents`](modules/runtime/session-config.md#实时原文开关)。历史仅保存业务事实和加载证据。

- **v0.3.31** [RuntimeSession](modules/runtime/runtime-core.tsp)提供 SDK 当前状态快照。[会话事件](modules/runtime/events.md#状态投影)透传前台和后台工作。[会话空闲回收](modules/service/session.md#session-空闲自动-close)读取当前附着，等待前台空闲且后台清单为空。按序处理非空闲通知以撤销此前期限，即使 SDK 已重新空闲。

## 2026-12-13

- **v0.3.30** 统一 [RuntimeConfig 与 Capabilities](shared/types.md) 合同；删除废弃的 `envPolicy` 读时忽略与 `replace` 验收条款，明确手动迁移要求；清除已删除的 MASS 私有恢复材料、`bundleDir` 与恢复期旧配置/远端归属复核要求；更新 [Codex MCP 与 `launch.env` / `connect` 边界](modules/runtime/session-defaults.md#mcpservers)、[旧事件 schema 分类与 `RuntimeSession.events()`](modules/runtime/events.md) 及 [Go `Cancel` 失败回执解包](bindings/go-jsonrpc.md)；对齐 [RuntimeCore.validateInitialInput 与 RuntimeSession.open](modules/runtime/runtime-core.tsp) 签名，消除“可选 `RuntimeSession` 接口”、“共享/公共读流循环”、[Registry 登记职责](architecture.md)与草稿测试 ADR 中的过期术语，并还原 `v0.2.17` 历史条目中的 `DriverSessionSpec`。

- [会话事件](modules/runtime/events.md)明确由 SDK 按实际工作目标复用控制证据，覆盖输入回执与旧工作失活迟到的场景。

- [会话事件](modules/runtime/events.md)按 Claude 实际中断目标关联追加输入和迟到的失活事件。

- [会话事件](modules/runtime/events.md)明确无工作 ID 时同轮追加、跨轮失活与启动空闲对取消结果的影响。

- **v0.3.29** [输入回执](shared/models.tsp)透传 SDK 的 `workId`，[会话事件](modules/runtime/events.md)透传 `work`。根工作失活后清除中断目标，只有匹配的终态才能确认完成。

- **v0.3.28** [ADR-0006](adr/0006-runtime-core.md) 明确运行和附着的所有权。[显式恢复](modules/service/session.md#恢复)以持久会话和 SDK 返回身份为准，移除私有恢复记录及二次查询要求。[打开失败](modules/runtime/design.md#生命周期与失败)时分别核实释放与材料缺失证据。

- **v0.3.27** [RuntimeCore 与 RuntimeSession](modules/runtime/runtime-core.tsp) 分开运行和会话操作。[Service](modules/service/session.md#事件路由) 独立消费每次附着的事件流，按终态范围结算释放与历史尾部。

- **v0.3.26** [Runtime 配置](modules/runtime/design.md#配置与恢复)明确本地启动、Codex 监听和连接模式。[massctl](modules/massctl/design.md)支持更新类型。[事件](modules/runtime/events.md)透传消息与工具关联，[控制回执](shared/models.tsp)保留取消派发证据。

- **v0.3.25** [ADR-0007](adr/0007-history-revisions.md) 明确 [EventStore](modules/eventstore/design.md) 保留交付记录、按条目更新[历史页](modules/service/history.md#统一历史查询)，同步进度独立于条目位置。

## 2026-12-12

- **v0.3.24** [持久化承载](bindings/storage.md)约定按 Session ID 保存扁平 WAL 段，原始身份与段文件同层。MetaStore 列表与 EventStore 历史分页密钥集中到数据根目录，重建查询副本时沿用历史签名密钥。新版存储布局使用全新数据目录，保留旧 SQLite 格式 2 到格式 3 的显式离线升级入口。

- **v0.3.23** [EventStore](modules/eventstore/design.md#文件提交与-sql-投影)区分 WAL 写入、后台落盘和 SQLite 投影。[会话实时发布](modules/service/history.md#提交与发布)在整批写入成功后按序进行，历史查询与持久恢复使用已落盘的前缀。

## 2026-12-11

- **v0.3.22** [Session 交互事件](modules/runtime/interactions.md#状态与交付)、[Service 模块设计](modules/service/design.md#查询与订阅)、[JSON-RPC 业务协议](bindings/jsonrpc.md#建立)与 [Events 模块设计](modules/events/design.md#语言无关的接口表达)同步当前附着的待答交互补发合同：新增可选 `PendingInteractionDriver` 与 `SessionService.subscribeChatEvents`（仅接受 `sessionId`），为 `session.subscribe` 增加可选 `pendingInteractions` 布尔参数，先返回订阅成功响应再补发当前运行仍可回答的原 `session.interaction_requested` 并按运行与交互 ID 去重；进程内控制订阅可在同一单队列 Broadcast 上保留不透明内部来源令牌。

## 2026-12-09

- [Codex 共享进程退出](modules/service/design.md#停止-runtime-的协调职责)封闭该次 Runtime 的准入，结算原操作与事件。释放完成后 Runtime 为 `stopped`，原有 Session 可按需恢复。

- [Claude Session 进程退出](modules/service/session.md#claude-session-进程意外退出)使用 SDK 退出与释放证据结算原绑定。完成交付后可用原 Session ID 恢复，其他 Session 和所属 Runtime 继续运行。

- **v0.3.21** [统一历史查询](modules/service/history.md#统一历史查询)增加 `order` 与 `resumeAfter`。倒序首屏可从同一快照的已提交末尾正向补读。省略 `order` 时保留既有行为和响应形状。

- [Runtime 环境声明](modules/runtime/design.md#配置与恢复)交由 SDK 解析，Claude 和 Codex 使用 SDK 的完整 `Env` 快照。不再支持 `envPolicy`，读取既有记录时忽略旧键。

- [Runtime 原生环境](modules/runtime/design.md#配置与恢复)决定 Codex 和 Claude 的历史来源。Claude [加载历史](modules/service/load.md)不再要求显式 `CLAUDE_CONFIG_DIR`。恢复材料缺失只根据 SDK 的结构化证据判定。

## 2026-12-07

- [Runtime 标题接口](modules/runtime/design.md)覆盖 Claude 已确认的原生附着，沿用现有 title 回执和持久化规则。

- **v0.3.20** [Session metadata 与 setConfig](modules/service/session.md#session-annotation-与标题) 改为共享 `ObjectMetadata` 的可选 `annotations` 和 `labels`，删除 `SessionMetadata`、`session.patchAnnotations` 与 `session.update`。`session.setConfig` 新增 title，并在原生明确接受后持久化 model/effort 到 spec、title 到 annotation；成功返回 `ConfigUpdated`，失败保留分阶段 receipt。

- **v0.3.19** [Session 上下文快照](modules/service/session.md#上下文快照)在 `SessionStatus.contextUsage` 保存当前绑定最近一次实时 `context` 观测。`session.get` 按本地绑定返回 `fresh` 或 `stale`，关闭、stream EOF、重启和换绑后保留原读数与观测时间但不声称仍新鲜。`turn`、`totals` 和费用不持久化。[TypeSpec](modules/service/models.tsp)直接复用 SDK `ContextUsage`。

- **v0.3.18** [Session close](modules/service/session.md#session-close)增加可选 `SessionClosePrecondition.resourceVersion`。Service 在同一 Session 操作顺序内核对最新持久版本；不匹配返回 conflict 且不关闭已被重新接管的 Session。省略保持既有行为，并同步 [JSON-RPC](bindings/jsonrpc.md#方法与寻址)。

- **v0.3.17** [Session 恢复失败](modules/service/session.md#恢复失败)通过现有 `OperationError` 区分容量不足、Runtime 暂不可用、控制冲突和恢复材料缺失。`unknown` 下的缺件不证明旧控制已释放。保留成功形状、数值 JSON-RPC 错误码和已释放 `offline` 的缺件语义。

## 2026-12-06

- **v0.3.16** [Runtime 和 Session 工具选项](modules/runtime/session-defaults.md#disablesubagents)采用 SDK 的 `disableSubagents`。默认不请求限制。Session 省略时继承 Runtime，显式 `false` 可覆盖 Runtime 的 `true`。[massctl](modules/massctl/design.md) 通过 `--tools-json` 设置该字段。更新只影响后续创建、恢复或加载，Codex 热恢复成功不证明限制生效。

## 2026-12-05

- [Superagent 测试分层](adr/0005-superagent-test-layers.md)中的引用回复示例由 Issue 接收路由、管理 Ticket 并验收 Report。

- [Superagent 测试分层](adr/0005-superagent-test-layers.md)中的引用回复示例使用 Ticket 表示 Topic 委派的工作。

## 2026-12-03

- **v0.3.15** [Session 恢复](modules/service/session.md#恢复)接受仅本次附着使用的 `systemPrompt`。省略使用已保存的追加指令。

## 2026-12-01

- **v0.3.14** Runtime 与 Session 状态采用 SDK 的结构化 `capabilities`。使用 `tools` 请求内置工具配置，使用 `effectiveTools` 报告实际结果。[工具选项](modules/runtime/session-defaults.md#tools)按字段合并，并通过 [massctl](modules/massctl/design.md) 的 `--tools-json` 配置。

- **v0.3.13** [原生历史加载](modules/service/load.md)从同一 SDK 流接收历史、完成标记和实时事件。Driver 将完成标记转换为内部信号，Service 在提交并发布历史后开放输入。

- [原生历史加载](modules/service/load.md)通过 SDK 的可选恢复能力导入 Codex 和 Claude 的历史。MASS 保存恢复材料并按原交付顺序结算。

- **v0.3.12** 从[公共 SessionEvent](modules/runtime/events.md)移除 `session.history_replay`。订阅者通过 `session.get` 的 `status.historyLoad` 查询进度，历史事实保留 `replay` 来源。[加载合同](modules/service/load.md)定义内部信号与历史事实的交付顺序。

## 2026-11-30

- **v0.3.11** 的[输入回执](shared/models.tsp)直接引用 SDK 的提交结果与证据，随上游校验提交引用。[状态投影](modules/runtime/events.md#状态投影)保留 MASS 生命周期规则。

- MASS 的 TypeSpec 和示例导出器通过 SDK 包名导入上游合同与示例。

- [文档维护规则](AGENTS.md)与[索引](index.md)采用 OKF 0.3。**v0.3.10** 的 [Runtime 事件合同](modules/runtime/events.md)直接导入 SDK 主干事件类型和实时示例，涵盖未映射的原生诊断，说明 MASS 的转发、控制事件与历史行为。

- 将五层测试的共同定义集中到[测试与验收原则](principles/testing.md)。两份测试 ADR 保留各自的系统边界与待确认的决策。将模块维护规则并入 [harness 工作规则](AGENTS.md)，从入口直接导航两份原则。

- [SQLite MetaStore 权威格式 3](bindings/storage.md#元数据提交与读取) 为 Runtime 和 Session 增加独立版本列。离线升级保留资源与已有列表游标。数据库先提交，标记更新中断时可重跑升级。
- [MetaStore](modules/metastore/design.md#写入查询与失败) 的 SQLite 后端按行执行 Runtime 和 Session 写入。更新和删除在事务中校验目标行及预期版本。打开时校验完整目录。

- **v0.3.8** 增加 [MASS Session 归档与取消归档](modules/service/session.md#session-归档)。独立布尔标记控制默认列表可见性，归档范围可与运行状态和资源范围组合筛选。列表按 namespace 和 name 分页，旧格式游标失效。同步 [JSON-RPC](bindings/jsonrpc.md#方法与寻址)、[massctl](modules/massctl/design.md#能力清单与命令) 和 [SQLite 权威格式 2](bindings/storage.md#元数据提交与读取)。

## 2026-11-28

- 起草 [ADR-0005](adr/0005-superagent-test-layers.md)，为 Superagent 采用 ISTQB 五层，记录离线门禁、真实接点联调和候选产物验收的边界。

- 起草 [ADR-0004](adr/0004-massd-test-layers.md)，记录 massd 的功能测试分层、组件闭环和负载验收边界。

- **v0.3.7** 增加 Session 功能 [`restrictLocalTools`](modules/runtime/session-defaults.md#restrictlocal) 和对应的生效值。Codex 保留 `apply_patch` 例外。同步历史恢复事件示例。

- 更新 [ADR-0004](adr/0004-massd-test-layers.md)，按 ISTQB 层级定义 massd 用例主归属。固定录制的严格回放进入 PR 离线门禁，高成本的离线规模和负载验证由独立 CI 运行，真实接点和发布场景按需验证。

## 2026-11-26

- [Session 配置合同](modules/runtime/session-config.md#初始配置与恢复)采用 SDK 默认权限 `fullAccess`。创建时 Session 和 Runtime 都省略预设，恢复时已保存的预设为空，或历史加载未指定预设，均由 SDK 应用该默认值。

## 2026-11-25

- [服务启动](modules/service/design.md#服务重启与状态校正)拒绝包含 `archived` Session 的持久数据。其他未识别的持久状态校正为 `unknown`。同步[存储合同](bindings/storage.md)和升级说明。

## 2026-11-23

- **v0.3.6** 为 [资源引用](shared/content-blocks.md) 增加可选的 `icons`，同步 TypeSpec 和事件示例。

## 2026-11-22

- 更新当时的 Go 应用目录规范，统一模块根 `cmd/`，按组件组织业务包，并明确进程内装配与共用私有代码的归属。
- 增加 Core 的可选 [`/massd/` 挂载](bindings/websocket.md)，沿用 MASS handler 的认证、探针、订阅和退出流程。
- 明确 [MASS 内嵌部署](architecture.md) 的数据目录所有权和 [进程内 JSON-RPC 连接](bindings/jsonrpc.md) 的行为。
- 独立 massd 的 [WebSocket 业务入口](bindings/websocket.md)改为 `/jsonrpc`。客户端可用源地址、挂载前缀或完整业务地址连接同一个实例。
- **v0.3.5** 在开放业务接口前登记缺失的 `claude` 和 `codex` Runtime。新登记实例采用普通 Runtime 管理规则，并为新建 Session 提供 `fullAccess` 默认值。Session 保存创建时选定的预设供后续恢复。见 [ADR-0003](adr/0003-register-default-runtimes.md)。

## 2026-11-20

- **v0.3.4** 增加主 Session 初始 `permissionPreset`。创建、恢复和加载时将 Session 初始配置传给 SDK。省略时使用 SDK 的 `autoReview`。

## 2026-11-19

- **v0.3.3** 增加可选 Runtime Inject、Service 和 JSON-RPC 的 context-only 输入以及 Go 失败回执。Inject 和 prompt 共用输入准入。Prompt 的空闲回收依据当前工作结算证据。原生派发结果未知的绑定由显式生命周期操作结算。统一权限选项增加 kind/scope，独立审批可省略 toolCallId，历史录制保留原选项值。URL 接受后保持待决，Runtime 按关联原生证据生成独立的完成或过期事件。

## 2026-11-12

- **统一 JSON-RPC/WebSocket 设计**：公共业务接口改为 JSON-RPC 2.0 over WebSocket；废止 REST/SSE 绑定，保留历史入口说明。客户端连接明确服务实例，普通调用与每个订阅分连接，服务端每连接最多一个活动订阅；慢连接驱逐不取消 Agent 工作。新增消息/方法 TypeSpec 及错误、初始化、背压、认证、数据目录所有权和 HTTP 可迁回边界，在 SDK 接口之后修订为 v0.3.2，详细绑定为 draft。
- **Go JSON-RPC 选型**：按负责人要求采用 sourcegraph/jsonrpc2，明确其 batch/ID 限制及 Handler、上下文、写入和错误映射适配要求；同步架构、CLI、技术选型与导航。选择单传输不预建多传输框架，也不让业务合同依赖 WebSocket 对象。

## 2026-11-11

- **主 Session 配置**：按人类批准的配置语义增加初始 model/effort、瞬态单项 setter 与原运行责任合同，同步 TypeSpec、传输/存储及 CLI 映射。setter 不持久、恢复请求初始值；设计批准不代表实现或运行验收通过。

## 2026-11-10

- **统一事件收敛到 agent-sdk-go**：经负责人授权，MASS live SessionEvent 的 type、payload、eventId、time、itemId、`_meta` 与工具 `toolName/provider/kind` 以 SDK `agent.Event` 为唯一真相源；MASS relay 只补 namespace/sessionName、Source、历史 replay 和持久化分类。删除 `agent.plan`，工具旧 `name` wire 与计划类型均为公开 breaking change；内容块与输入直接使用 SDK 类型，InputReceipt 增加 SDK 四态 result。同步 Runtime 事件合同、共享模型与示例，接口修订为 v0.3.0。

## 2026-11-08

- **增加 Runtime Session 默认配置**：经负责人授权，RuntimeSpec 顶层增加 `features` 与 `mcpServers`，不放入类型专属 `config`。Runtime 启动、Driver 构造和 registry 配置校验不消费默认值；Service 在 createSession、resumeSession 与 loadSession 时读取当前 Runtime spec，与 Session 显式值合并后交给 Driver。features 按同名字段覆盖，MCP server 按名称整体覆盖并保持 Runtime 顺序，新名称按 Session 顺序追加；Session 空 MCP 列表表示无覆盖，不清空 Runtime 默认项。合并结果为 nil 时保留 provider ambient，非 nil（含空列表）是本次完整 server 集合：Claude 使用 strict MCP configuration，Codex 要求隔离且不含 ambient `mcp_servers` 的 `CODEX_HOME`。远端 URL、秘密引用和 transport 字段采用公共安全约束。Session spec 只保存显式值，不复制合并结果。Runtime 更新对下一次 Session 打开操作生效，已打开 Session 不热更新。同步 Runtime/Service、load、架构、HTTP、存储、massctl 与合同入口，接口修订为 v0.2.20。

## 2026-11-07

- **冷重启接管 unknown Runtime**：经负责人确认，服务启动仍将缺少结算证明的 Runtime 保留为 unknown；冷进程没有当前运行映射时，显式 start/resume 可建立新 Driver，并把旧本地 owner 视为不可达。该接管不改变启动校正事实，也不证明旧 provider 工作或后端资源已经结束；同一进程已有运行绑定或未结算责任时仍拒绝重建。同步 Service、Runtime、总体架构与合同入口，接口修订为 v0.2.19。

## 2026-11-06

- **空闲 Session 自动 close 与按需启动**：经负责人确认，删除 Session archive/archived，统一使用 close/offline。close 从任意状态接纳并立即阻止新 prompt、answer、cancel、resume；需要调用 SDK 时，SDK Session close 成功是唯一 native 成功条件，随后仍须结算 MASS 已接纳交付并进入 offline。失败或结算未知保持 closing 且不自动重试，重复 close 幂等并可从 closing 显式重试；无句柄 unknown 的 close 与已 offline 重试按例外规则直接结算。服务启动不启动 Runtime 或 Session，旧在线状态校正为 unknown，旧 archived 记录迁移为 offline；create/resume 按需启动 Runtime，prompt/answer/cancel 不隐式恢复。新增 daemon `sessionIdleTimeout`，默认 10m、0 禁用、负数或无效值拒绝，只自动 close 已确认 idle 的 Session，不停止 Runtime。同步 Service、Runtime、事件、HTTP、CLI、持久化、词汇、架构与实现差距记录，接口修订为 v0.2.18；本次仅更新 harness 与根 `GLOSSARY.md`，Go 实现未修改。

- **记录 Claude block 条目身份草案**：按负责人 2026-11-06 讨论，新增 draft 合同，明确 thinking/text 使用 `message.id` 与 content block 索引生成 `itemId`，tool 使用原生 `tool_use.id`；chunk 与完整事件共用 `itemId`，客户端按 item 闭合。未修改 TypeSpec 或实现。

- **增加会话功能开关**：经负责人授权，DriverSessionSpec 增加可扩展的 features，首个开关 agentQuestions 默认 true；DriverSession 增加 effectiveFeatures，SessionStatus 增加实际生效值。请求开启但 Runtime 不支持时降级为 false，不返回错误；默认值与具体 Runtime 是否支持无关。两个 Driver 分别使用 Codex thread 级 config 与 Claude 的 AskUserQuestion 禁用参数实现，接口修订为 v0.2.17。

## 2026-11-01

- **显式新输入恢复**：经负责人授权，SessionResume 增加可选 initialInput，SessionResumed 返回临时回执；省略保持零输入，输入与回执不进入持久恢复配置。Claude 在验证保存身份/cwd 并定向原会话后可先提交新输入，再等待同一原生 ID/cwd；成功与事实发布仍受实际身份及持久提交门控。明确早到完成、未知业务效果和原所有者取消清理；同步 HTTP、CLI 与可选 Runtime 能力，接口修订为 v0.2.16。

- **显式首条输入创建**：经负责人授权，SessionCreate 增加 create-only initialInput，SessionCreated 返回可选回执；明确同一所有者、先登记工作后提交、真实身份、有界早到事实、持久提交后发布、未知结算和恢复不重放。CLI 增加显式文本或 SessionInput JSON 文件，省略仍零输入；保持 Claude 本地写入与 Codex 原生接受证据区别。接口修订为 v0.2.15。

## 2026-10-22

- **精简 harness 工作规则**：合并 AGENTS.md 中重复的设计权威、实现记录、文档状态和验证要求；模块职责与动态值细节改为引用权威合同。确认 Go 原则统一使用 principles/golang，保留历史记录中的原路径。

- **采用 harness-agent 规范**：将 Go 原则目录迁到 principles/golang，区分应用与工具库目录规范，补充 SDK 规则。保留已有 principles/AGENTS.md，缺失测试前置条件报告未执行，内部引用同步更新。

- **合并知识管理约定**：将 conventions.md 的知识组织、OKF 元数据、来源、接口表达及文档维护规则合并到 harness/AGENTS.md，删除原文件并同步入口和 Module 规则引用。

- **词汇表移至根目录**：将 harness/glossary.md 正文迁至根目录 GLOSSARY.md，替换原跳转页；同步导航、内容归属说明与词汇表内部链接。

- **合并重复工作规则**：设计权威、写入授权和冲突裁决统一维护在 harness/AGENTS.md；conventions.md 保留知识组织与文档维护约定，通过链接引用工作规则。

- **规范 Module 设计文档内容**：在 modules/AGENTS.md 维护目录规则；Module 设计正文、专题页与 TypeSpec 注释只维护设计合同和验收要求，不承载实现差距、进度、验证结果或任务执行范围，也不添加差距记录导航。上层约定和入口只保留规则链接，差距记录入口统一保留在索引和工具入口；同步清理 Module 页面中的相关链接与执行范围说明。

- **收口 Module 职责与内部协调**：按负责人逐项确认，EventStore 正常追加自动同步 SQL，失败后在后续同步触发时从已验证消费位置续接，调用方无需先恢复或重新打开；保留原 ID 幂等、查询不静默漏项及不补广播。RuntimeRegistry 仅校验配置与构造 Driver，当前运行映射由 Service 独占；完整停止流程由 Service 内部的同一操作拥有，组装层只注入依赖，删除固定的多步协调 TypeSpec，保留最终事件结算和未知责任保证。接口修订为 v0.2.14。
- **集中实现差距记录**：Module 正文维护当前合同与验收要求，实现差距集中到 implementation-gaps.md，绑定检查日期、源码版本和静态证据，更新记录只保留设计历史。状态投影的已讨论限制暂时接受，现有状态存储与异步 Handler 合同不变；本次只更新 harness，不修改实现。

## 2026-10-21

- **Runtime 按需启动与重启状态校正**：按负责人确认，创建/恢复 Session 自动启动所属 Runtime，与显式 start 共用同一次串行协调；查询、历史、订阅不激活，停止栅栏与未知释放仍阻止重建。服务启动不恢复 Runtime 或 Session，开放业务接口前由 Service 校正持久状态：确认释放的普通 Session 为 offline，显式归档的保持 archived，旧在线状态缺少结算证明的为 unknown；Runtime 保留已确认的 stopped，否则为 unknown。同步架构、Service/Runtime、状态注释、HTTP/massctl 和验收场景，接口修订为 v0.2.13；本次仅更新 harness，Go 实现未修改。

- **load 改为恢复加回放**：按负责人确认，load 恢复同一原生会话并异步回放全部保留主历史，成功保留执行连接，本地提交/分发结算后直接接受后续输入，不再要求再次 resume。普通 resume 保持不回放；补充 nativeResumed、回放输入屏障、成功运行与失败清理的区别、未知恢复结果保留占用及 completed 后旧取消拒绝。同步 Runtime/Service/HTTP/massctl 合同，接口修订为 v0.2.12；MASS 只更新设计。

- **异步加载原生保留历史**：新增显式 load/cancel-load 合同；先建 Service 接收绑定，再沿既有 adapter → Service → EventStore → Broadcast 管线回放。接纳、原生读取结束与本地提交/分发完成分别表达；历史带 replay 来源，状态和旧交互不复活。首版只允许新的空目标并拒绝重复/部分重试，保留失败及原 UUID 追加责任。普通 resume 不重放。同步 Runtime/Service/事件、HTTP/massctl 与 TypeSpec v0.2.11；仅设计，MASS 未实现、未升级 SDK。

- **订阅归 Broadcast、顺序 Handler 与语言映射**：按负责人确认，Broadcast 提供 subscribe 内部创建单队列 Handler，Service 只委托；移除公共 removeHandler 和 Handler name/order，普通 Handler 随 Broadcast 关闭，订阅取消只解除自身内部登记。保留只读 required，严格按加入顺序串行；required 失败停止当前事件后续调用，普通失败继续，不调整顺序、不回滚或自动重试。Subscription 通用合同为可取消异步流，表达接收、结束和终止原因；独立 Go 语言映射使用只读 channel、Err 和 Close。接口修订为 v0.2.10；先校验 harness，再同步 spec/tickets，当前不实现。

- **简化为纯实时 Broadcast**：负责人要求去掉 EventDelivery、运行关联和过度设计。发布与 Handler 直接使用统一 SessionEvent；Service 按 sessionId 或 namespace/name 定位同一 Broadcast。接口收敛为 publish/addHandler/removeHandler/close，Subscription 由 Service 登记一个队列 Handler 后返回 next/close。删除来源泛型、上下文、命令 adapter、Handler 分类/排序/提交标记、Factory、resume/drain 与内建历史 Handler。历史由 Service 直接协调 EventStore，先持久提交再实时发布；Broadcast 不管历史。v0.2.9 取代此前 v0.2.7/v0.2.8 的相关处理链合同；先校验 harness 再同步计划，当前不实现。

- **Session Broadcast 与统一 Handler**：按负责人确认，每个持久 Session 在应用进程内一个 EventBroadcast，由 Service 管理身份映射；广播只管理 Handler，Subscription 是专用单队列 Handler 的读取封装，不再维护独立 watcher 或全局 Handler 登记。统一 publish/addHandler/removeHandler/subscribe 等接口；EventDelivery 与 HandlerContext 逐事件传递进程内原来源，Service adapter 按来源验证状态和命令。Runtime 停止/归档保留 Broadcast、健康 Handler 与订阅，最终上游排空后再次 drain；应用 shutdown 才关闭对象和消费者。保留 required 失败屏障与异步状态允许失败；接口修订为 v0.2.8。先校验 harness，再同步本地 spec/tickets；当前不实现。

- **独立 Events 处理与广播模块**：按负责人确认，将 handler、分 Session 处理链、实时订阅、背压和关闭从 Service 移入 Events。内建 EventStore 提交为首个 required，其余 required 按 order 串行成功后才分发；失败暂停该 Session，显式恢复，不回滚已提交历史。async 独立有界串行交付，状态投影采用允许失败的 continue，不阻塞广播。关闭先结算 required/分发屏障，再限时排空 async 并结束订阅，未完成如实报错；Service 保留来源校验、生命周期和命令 adapter。接口修订为 v0.2.7；先更新 harness 再同步 spec/tickets，当前不实现。

## 2026-10-20

- **拆分 MetaStore 与 EventStore**：按负责人确认，模块、接口、生命周期和恢复独立管理，原 HistoryStore 改名 EventStore。MetaStoreConfig 选择唯一权威后端，默认 sqlite，可选 file，不双权威、不自动回退；EventStore 文件权威，SQL 为可重建完整查询副本，文件提交后更新 SQL，append 成功后由 Service 发布。同步架构、词汇、承载和 TypeSpec 入口，接口修订为 v0.2.6。旧双库完整副本计划被替代，新 spec/tickets 暂停执行；本次仅文档和合同变更，不继续实现。

- **确定配置读取选型**：采用 Viper 读取配置，默认配置文件使用 YAML；通过 Cobra flag 绑定统一显式参数、配置文件和默认值的优先级，配置实例独立。

- **确定 HTTP 客户端选型**：采用 Resty 作为 Go 默认 HTTP 客户端，提供官方仓库链接；超时、重试、重定向与流式响应处理遵循所调用接口的合同。

- **保存 Go lint 配置模板**：将当前 Go 实现的 golangci-lint 配置原样复制到 principles/go/templates/golangci-lint.yaml，作为通用 v2 配置基线；技术选型增加模板入口，目录规则明确通用模板归属。项目实际配置保持独立维护。

- **确定日志、lint 与可观测性选型**：采用标准库 log/slog、golangci-lint 和 OpenTelemetry Go，补充通用使用要求；技术栈按领域分节、不使用表格，第三方库和工具均提供官方链接。具体版本、执行命令与部署配置留在实现资料，本次不代表日志或遥测接入已完成。

- **清理原则中的项目关联规则**：逐篇检查 principles，将 agent-workflow.md 的知识读取、写入授权和工作流程合并至 harness/AGENTS.md，删除原页并更新入口链接；测试原则不再依赖 Runtime 领域名，Go 目录与选型规则继续作为通用语言级规范保留。

- **明确 principles 内容边界**：新增目录 AGENTS.md，原则仅维护跨项目可复用的工作、编码、测试与语言级规范；将当前 Go 实现的路径、构建命令和运行数据注意事项从原则正文移至根 AGENTS.md，同步原则索引。

- **修正 Go 命令代码归属**：负责人确认二进制入口放在 cmd/<程序名>/main.go，程序专属命令代码放在 cmd/<程序名>/subcommand/；pkg 保留可复用业务模块。同步 massctl 设计并迁移命令实现，不改变命令行为。

- **确认 massctl 首版范围并启动实现**：配置 flag 首版提供 --executable，其余字段走完整 config；配置 flag/文件/内联 JSON 三种方式互斥，多个字段 flag 可组合，无配置更新为参数错误。不提供完整资源文件创建、completion 或 answer 命令。负责人授权按已确认模块范围开始改造，human 字段和本地错误分类可继续细化，文档保持 draft。

- **确认 CLI 全局约定**：服务地址采用 --url > MASS_URL > 本机 24368，认证读取 MASS_TOKEN；默认 human，JSON 输出完整结果、watch 输出 JSONL，错误走 stderr。分页默认 100、不自动翻页；退出码为 0/1/2/130。普通请求默认超时 30 秒，0 表示不限时，watch 仅限制建连就绪等待；提供 help/version，首版无健康检查和配置管理命令。

- **确认 Session 创建、历史与观察参数**：创建必填 NAME、namespace、runtime、cwd，可选互斥的系统提示文本/文件与可重复额外目录，不发送 prompt；history 首版只保留 --limit/--after，不提供类型筛选；watch 无专属参数，观察订阅后的事件，不补历史、不自动重连，Ctrl-C 只关闭观察。

- **简化 Session 输入范围**：prompt 首版仅接受 --text 文本，构造单个 text 内容块，不提供文件、JSON、多模态输入或隐式 stdin；Service/HTTP 输入合同不变。answer 延后讨论，参数不定稿。

- **Go 规则独立与通用化**：目录结构与技术选型改为项目无关、单文件可读的通用规则，移除 MASS 路径、业务模块示例、项目合同及其他文档引用；保留 cmd/pkg 强制布局和已确认的三项技术选型。

- **建立 Go 工程规则**：按负责人要求在 principles/go 下新增目录结构与技术选型两份规则；强制 cmd 的子目录对应可编译二进制，pkg 的子目录对应模块。技术选型先确定 Cobra 管理 CLI/flag、testify 测试并尽可能使用 suite、Huma v2 + chi 承载 HTTP。同步原则索引与读取入口。

- **收敛 HTTP 规范职责**：HTTP 文档只规定 URL、方法与处理语义、状态码、认证和 SSE 协议；移出内部调用方式、手写 DTO 清单、完整 JSON 示例与具体代理配置。请求/响应 schema 和 OpenAPI 由代码生成；框架选型放入 Go 规则，代理配置保留在实现资料。

- **拒绝点号 Session ID**：按负责人确认，原始 sessionId 恰为 `.` 或 `..` 时非法；同步 Service/Runtime 的创建、恢复、持久身份与引用校验，以及 HTTP/客户端的编码前和单次解码后校验。更新 Huma/OpenAPI 调研结论，这两个值不再是需兼容的合法 ID；普通含点号 ID 仍按原值处理。接口知识包修订为 v0.2.5，本次仅更新规范与调研资料。

- **确认 Session 统一寻址与列表范围**：已有单个 Session 的命令统一使用 NAME_OR_ID，显式 namespace 时按名称，不提供时按全局 ID；无默认 namespace、--id 或查询回退。Session 列表首版不提供筛选，只保留 --limit/--after 分页。

- **确认 Runtime 删除命令**：`runtime delete NAME` 无专属参数，不允许删除正在运行的 Runtime，不自动停止，保留 Service 的 Session 引用与资源释放检查；不级联、不提供 --force、不交互确认。成功时 human 显示提示，JSON stdout 留空，退出码为 0。

- **确认 Runtime 停止命令**：`runtime stop NAME` 不增加专属参数，由 Service 协调排空与释放，成功返回 Runtime 并保留配置、Session 身份和历史；未知结果或超时不宣告停止成功，首版不提供 --force。

- **确认 Runtime 启动命令**：`runtime start NAME` 不增加专属参数，停止状态按最新配置启动，已运行时返回当前资源，不隐式重启；首版不提供 --restart，应用新配置使用独立 stop/start。成功返回 Runtime，JSON 模式输出完整资源。

- **确认 Runtime 配置更新语义**：显式配置 flag 覆盖对应字段并保留其他旧字段；--config-file/--config-json 提供完整配置，直接替换原 config，不递归合并。输入混用和空更新规则继续讨论。

- **暂缓 HTTP 容量限制**：按负责人要求记录 ADR-0001，当前不对请求体大小等 HTTP 容量边界设置强制限制，遇到具体问题再讨论。同步移除 HTTP 合同的请求体超限 413 强制要求，保留实际资源耗尽的错误映射；接口知识包修订为 v0.2.4。本次仅更新决策与合同。

- **确认 Runtime CLI 更新流程**：`runtime update` 先获取当前 spec，保留 type，接受部分配置并合并后提交完整 spec；不提供 --type，不修改 Service/HTTP 的完整替换合同。具体配置合并规则待确认，当前 HTTP 无条件更新保护。

- **确认 Runtime 列表范围**：massctl 首版 `runtime list` 不提供筛选参数，列出全部 Runtime；Service/HTTP 的筛选能力保持不变。

- **确认 Runtime 创建默认行为**：NAME 与 --type 必填，不默认选择类型；配置可省略，此时提交 `{}`，由 Runtime 类型校验并应用默认值。创建只登记资源，启动使用独立命令；配置输入组合与覆盖规则尚未确认。

- **确认 Runtime 创建输入方向**：massctl 使用 `runtime create NAME --type TYPE`，常用配置字段暴露为 flag，预设 flag 不足时推荐 `--config-file` 或 `--config-json`；具体字段与输入组合规则继续讨论，模块保持 draft。

- **Session 名称校验与 SSE 代理要求**：按负责人要求，创建 Session 时拒绝 UUID 形式的名称，由 Service 在副作用前统一校验；原生 sessionId 不限于 UUID，因此保留非 UUID ID 与名称冲突的保护。SSE 明确发送 `Cache-Control: no-cache, no-store, no-transform` 与 `X-Accel-Buffering: no`，部署同时关闭代理缓存及响应缓冲，并通过真实代理链路验收逐帧交付。接口知识包修订为 v0.2.3；本次为合同变更，未实现或运行验收。

- **简化 HTTP 资源路径**：按负责人要求，将 Runtime 配置更新改为 `PUT /apis/v1/runtimes/{runtime}`，请求体仍为 RuntimeSpec；namespace 下的 Session 路径改为 `{nameOrID}`，接受名称或原始 sessionId。两种 Session 路径统一使用 URL escape 与单次解码，补充 namespace 校验、名称/ID 歧义冲突和特殊字符验收；创建 Location 使用无歧义的全局 ID 路径。交互引用仍使用 base64url。接口知识包修订为 v0.2.2，TypeSpec 签名不变；本次只修改规范。

- **起草 massctl 模块**：按负责人要求新增 CLI 能力设计，采用资源、操作两级子命令，列出 Runtime/Session 操作、统一寻址、文件输入、输出与错误、分页和实时观察边界及验收场景。除子命令方向外，具体能力、命名、默认值和进程 I/O 约定保持 draft，待逐项确认；不代表实现完成，不修改 Service/HTTP 合同或 TypeSpec 接口版本。

- **统一 HTTP API 前缀**：按负责人要求，业务 URL 从 `/v1` 调整为 `/apis/v1`，覆盖 Runtime、Session 的 ID/名称寻址、历史、SSE 与创建响应 Location；旧路径不提供兼容别名或重定向。健康探针保持 `/livez`、`/readyz`。同步路径验收要求，接口知识包修订为 v0.2.1；Service/Runtime/Store 的 TypeSpec 签名不变。本次为规范变更，不代表语言实现已完成迁移。

- **定稿 HTTP v1**：按负责人“先起草、由另一 agent 审阅，无问题后写入 harness”的条件授权，经独立 agent 审阅、修订与复核通过，确定资源式 REST JSON API 与可选 SSE，不采用公共 JSON-RPC。明确 Runtime/Session 路由、两种会话寻址、输入/回答/取消回执、历史分页、错误映射、SSE ready/终止边界、实例级 Bearer 认证与健康探针。不透明 Session ID/交互引用的路径片段使用规范 base64url，JSON 中保留原值；错误 code 保持开放。接口知识包修订为 v0.2.0，Service/Runtime/Store 签名未改。幂等键、Operation 查询、细粒度授权、待决交互补查、webhook 与连续续传不在本版；定稿和 agent 文档审阅不代表实现或真实 Agent 验收完成。

- **更新确认状态**：按负责人要求，将已确认的整体架构、模块设计、事件与共享结构、工作原则、词汇及知识管理/合同入口从 draft 更新为 stable。HTTP 与持久化承载保留 draft，页面内的待决事项继续保持未确认；状态不代表实现或运行验收完成。

- **明确设计文档命名**：整体逻辑架构统一为 architecture.md，Service、Store、Runtime 的主设计统一为模块目录下的 design.md；补充整体架构的范围说明，同步索引与仓库引用。TypeSpec 工具使用入口保留 README.md。

- **建立 Harness**：知识目录迁为 harness，作为项目演进与发展的唯一真相源；开发原则归入 principles，增加 agent 工作入口及事先授权的写入规则。同步仓库入口、语言资料与校验工具路径，知识结构遵循 OKF v0.2。

- **整理当前设计**：文档独立描述 Service → Store / Runtime 的职责与依赖；接口和结构以当前 TypeSpec 为准，具体实现与真实 Agent 验收另行验证。
- **名称归属**：Session.spec.runtimeRef 持久保存 Runtime 名称，不保存或比较归属 Runtime 的 uid；停止协调按名称固定原 Driver。原运行、原工作和迟到操作继续按各自关联结算。
- **资源与配置**：Runtime、Session 使用 metadata/spec/status；状态采用 RuntimeState、SessionState，Reason 为开放字符串。Runtime 配置更新为全量替换，不热切换当前 Driver，不提供 JSON Patch。
- **存储合同**：MetaStore 提供资源 CRUD、generation 与 resourceVersion；HistoryStore 直接追加与查询统一事件。文件保存完整数据，SQLite 为可重建索引，准确文件提交协议仍待定义。
- **运行时合同**：RuntimeRegistry 校验配置、构造并登记未启动 Driver、按名称查找和移除；RuntimeDriver 执行实际启停与原生会话操作。每个 Driver 提供一条由 Service 独占消费的多会话事件流。
- **统一事件**：公共信封包含完整 Session 名称与身份，adapter 在打开/恢复时绑定名称并补齐事件；每种 type 固定 payload。eventId 为一次生成的 UUID，不表示顺序或原生事件去重。
- **内容与增量**：message、thinking 共用消息模型、条目身份及内容块规则。chunk 只追加，MASS 不跨事件累积 delta，也不依靠拼接生成完整历史。内容采用 ACP 的五种 ContentBlock。
- **观察与交互**：资源分页、历史查询和实时订阅已有声明；Service 与 Store 共用历史查询/分页模型。交互请求和关闭使用独立事件，配置选项采用 ACP 风格的选择、分组和布尔结构。
- **事件处理器**：进程内按 Session 构造并串行处理，支持登记、关闭、停用与显式启用；业务消费与核心持久提交分离，不提供可靠业务重放。
- **开发规范**：语言无关编码原则与测试验收要求独立维护在 principles/；远端认证、秘密、原生身份与资源所有权要求随 Runtime 维护。
- **删除过时内容**：删除旧文档来源清单、被替代的设计记录及 HTTP/存储格式摘录，移除对前一版文档目录的引用。HTTP 与持久化绑定仅保留当前要求和真实待决项。
