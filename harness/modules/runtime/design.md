---
type: Module Design
title: Runtime 模块设计
description: 按类型校验配置，构造 Runtime 并管理实际运行资源。
status: stable
generated:
  by: "codex"
  at: "2026-12-26T00:19:30+08:00"
sources:
- id: direction
  resource: 项目负责人在 2026-10-19 关于应用服务与运行时拆分的讨论
  title: 两个模块的职责与依赖
---

# Runtime 模块设计

## 职责与依赖

运行时模块封装不同 Agent 的类型配置、进程或连接、原生会话、恢复和事件来源。它只依赖共享值合同；不导入Service 模块的 Runtime、Session、Metadata、SessionRef、分页或状态模型。[^direction]

[应用服务模块](../service/design.md)保存资源并编排运行；运行时模块管理实际运行资源。资源记录停止后仍存在，Runtime 所持的进程或连接则可以释放。

运行时使用 SDK Session 中断前台执行。读取附着状态时可观察原生后台工作。后台取消是独立的可选能力，MASS 的会话中断只作用于前台。

## 接口

| 接口 | 职责 |
|---|---|
| [RuntimeRegistry](runtime-registry.tsp) | 校验类型配置，构造并登记未启动 Core |
| [RuntimeCore 与 RuntimeSession](runtime-core.tsp) | 启停实例运行资源，操作原生 Session |
| [RuntimeModelLister](runtime-core.tsp) | 已启动 Core 的可选原生模型发现 |

类型到具体实现的映射由运行时模块内部维护，不要求 Service 注册、获取工厂或管理插件。未知类型明确失败。

validateInitialInput(type, name, input) 在恢复前按已登记的 Core 校验输入。冷启动时按类型执行同样的校验，未知类型或不支持的输入直接失败。校验不构造 Core，也不启动 Agent。

validateConfig(type, config) 只校验类型与配置。create(type, name, config) 校验并登记未启动的 Core，名称取自 Runtime.metadata.name。未知类型、配置错误或重复登记均失败。只有 start 才取得运行资源。

## 当前运行的所有权

Service 独占管理当前进程中的 Runtime 名称 → 运行绑定映射，保存原 Runtime、配置快照、启动和停止责任。Registry 登记构造的 Core，释放后由 Service 移除；同名并发启动的唯一性由 Service 保证，Registry 拒绝覆盖已有登记。

服务重启后 Service 的当前运行映射为空，不自动重建 Runtime，也不以空映射证明旧资源已经释放。Service 先[校正持久状态](../service/design.md#服务重启与状态校正)，之后由创建、恢复 Session、显式原生归档与解档或[模型发现](../service/design.md#runtime-模型发现)按需启动所属 Runtime，或由显式 start 启动。冷进程没有该 Runtime 的当前运行绑定且持久状态为 unknown 时，遵循 Service 的冷启动规则；这不证明旧 provider 工作或后端资源已经结束。同一进程已有运行绑定或未结算责任时仍不能重建。

Service 按名称串行协调构造、运行绑定登记、start、stop 与绑定移除。同名旧运行必须完整释放并结算最终事件后才能移除；启动明确失败且无遗留资源才解除本次绑定，结果未知保留原绑定与责任。迟到清理只处理原绑定，不能移除后来建立的运行。Runtime 的执行方法自行检查运行状态。Registry 不处理资源 CRUD、分页、namespace 或配置 generation。

Session 按 Runtime 名称归属，同名资源的 uid 变化不影响解析。SDK 负责确认恢复的原生身份。两种 Agent 共用 Core 和 Session 生命周期，选择依据见 [ADR-0006](../../adr/0006-runtime-core.md)。

## 原生模型发现

运行时在已启动的 Core 上转发 [SDK ModelLister](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#模型发现) 的原生查询。它不发送 prompt，不创建业务 Session，也不以静态名单或 Provider 目录替代原生结果。[条目字段](models.tsp)保留 SDK 返回的原生 ID 及明确提供的名称、描述、默认项和推理强度；未提供的元数据不推断。接口可见或已启动不保证该原生版本支持模型发现。

成功快照（含空列表）、在途探测的合并与资源回收由 SDK 按 Core 管理。普通查询复用已成功快照；刷新绕过旧快照且失败不覆盖它。同一在途探测中，一个等待者取消不终止其他等待者。停止释放该 Core 的快照；新 Core 不复用旧目录。Runtime 不增加缓存，保留 SDK 的模型发现不支持、暂不可用及其他操作错误的区别，由 [Service](../service/design.md#runtime-模型发现)形成公开结果。

## 配置与恢复

内置类型为 `codex` 和 `claude`。[RuntimeConfig](../../shared/types.tsp) 只接受空对象、单独的 `launch` 或单独的 `connect`。空对象等价于 `{"launch":{}}`。类型、模式、地址和进程配置可随完整 spec 更新。当前运行保留启动时的类型、配置快照和 appliedGeneration，停止后下次启动采用新配置。Session 默认值仍按每次操作单独合并。

| 配置 | 运行与释放 |
|---|---|
| `launch` | 两种 Agent 均可启动本地进程。可指定绝对 `dir` 和字符串数组 `args`。Codex 默认以 `app-server` 通过 stdio 运行。`scenario` 为测试专用绝对路径，`contextSampling: "disabled"` 供 Claude 严格回放使用。 |
| `launch.listen` | 仅 Codex，使用 `unix:///绝对路径` 或 `ws://回环IP:端口`，后者没有路径。SDK 管理监听子进程。`args` 禁止 `--listen`、`--stdio` 与 `--ws-*`。 |
| `connect.url` | 仅 Codex，连接已有 Unix socket、回环 WS 或校验证书的 WSS。连接模式不查找可执行文件、不解析进程环境，不重写远端路径。停止只释放己方连接，外部服务继续运行。 |

RuntimeRegistry 按类型负责配置校验，本地与远端参数不能任意混用。共享联合体中的字段不表示所有 Runtime 都支持全部字段；具体类型自行决定支持项和校验边界（例如仅 Codex 支持 `launch.listen` 和 `connect.url`，`contextSampling: "disabled"` 仅对 Claude 生效而 Codex 接受并忽略）。秘密使用引用，解析失败明确报错，公开结果不携带明文秘密。

地址禁止用户信息、查询串和片段。显式端口为 1–65535。仅本地启动解析 `config.launch.executable`。省略时按 Runtime 类型名在 daemon 的 `PATH` 上查找绝对可执行路径。显式路径须为绝对路径。查找失败返回标识所需 CLI 的错误，本次操作未启动 Agent。

本地启动时，MASS 将 `launch.env` 和 `launch.envFrom` 交给 [SDK 进程环境解析器](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/client/design.md#process-environment-declarations)。SDK 默认继承 daemon 环境，按顺序应用 `envFrom`，最后应用 `env`。MASS 不读取声明引用的文件，不采集和过滤宿主变量。MASS 将本次运行的 SDK 快照作为完整的 `Env` 交给 Agent。启动、历史定位和依赖进程环境的 MCP 模板检查复用该快照，不重新继承 daemon 环境。引用无效时不启动 Agent，资源配置仍保留声明，不保存解析值。

已废弃的 `envPolicy` 键（无论位于 `config` 顶层还是 `launch` 内）不再在读取或校验时自动剥离；MetaStore 仍可按只读记录读取既有条目，但配置校验和 Runtime 启动会明确拒绝包含 `envPolicy` 的配置。受影响的 Runtime 在启动前必须由操作员手动更新为不含 `envPolicy` 的完整配置，其他配置键仍由所属 Runtime 校验。

Claude 启动原生进程和定位历史使用同一有效环境。SDK 使用非空 `CLAUDE_CONFIG_DIR`，否则使用有效 `HOME` 下的 `.claude`。相对路径按原生会话 cwd 解析。普通恢复和历史加载只在所选来源核对会话、cwd 与文件，不回查宿主目录。只有 SDK 明确确认所选来源缺少该会话的恢复材料时，Runtime 才标记材料缺失。权限、范围或身份验证失败不属于材料缺失。

Codex 的 `CODEX_HOME` 属于共享 app-server 的进程环境，不属于单个 Session 的 shell 环境。加载和恢复通过该进程的原生 RPC 定位会话，不扫描宿主目录。

Runtime spec 的 Session 默认值独立于类型专属 `config` 及其运行快照。Service 按 [Runtime Session 默认配置](session-defaults.md) 解析后传给 Runtime。

显式恢复只使用持久会话 ID、目录、权限与生效选项。SDK 成功返回相同 ID 才能接管。失败不能新建替代，也不依据旧快照推断来源。关闭原对象只结束本次绑定，其他会话和 Core 继续运行。

RuntimeSessionSpec 描述 cwd、systemPrompt、additionalDirs、config、tools 和 mcpServers。Service 模块 SessionSpec 复用同一组字段并增加 runtimeRef。工具的默认值、合并和生效规则见 [Runtime Session 默认配置](session-defaults.md#tools)。mcpServers 已由 Service 合并。非 nil 时是本次 Session 声明的有效列表，nil 时保留未声明状态。adapter 校验本类型支持的 transport、字段与名称约束，并按 [MCP 合并与隔离规则](session-defaults.md#mcpservers)配置原生会话。SDK 决定本次工具选项的生效值和错误。

创建和恢复不隐式发送输入。RuntimeCore.newSession 接收 SessionAddress（namespace、sessionName）；Service 在副作用前传入名称，adapter 固定在原运行绑定中。地址不是 Session spec，不参与配置版本。RuntimeSession.open 仅在创建时接收独立于 spec 的显式 SessionInput 并返回 initialInputReceipt。提供 resumeId 时禁止同时传入输入。Service 在恢复提交后向同一附着发送各调用的显式输入。普通恢复、load 和重启不重放旧输入。SessionInfo 返回 sessionId、实际能力和实际功能值，配置 generation 由 Service 模块的运行绑定记录。详见 [Service 恢复合同](../service/session.md#恢复)。原生身份由 [SDK 创建和恢复合同](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md)确认。

## 远端安全要求

远端类型发送认证信息时必须使用安全传输；明文传输只允许回环地址。地址不得夹带凭据，认证秘密通过引用提供。引用缺失或解析失败时明确报错，不自动使用宿主上的其他凭据补齐。

秘密只在取得运行资源所需的阶段解析，不进入公开状态、错误、事件、历史或测试证据。错误诊断同样不得包含展开后的秘密。

协议版本相同只证明协议准入，不证明服务或账号边界。远端恢复不另做独立远端归属复核，仍由 SDK 按持久会话 ID 与当前环境确认返回同一身份；具体恢复边界见[配置与恢复](#配置与恢复)。

远端 Runtime 只释放己方拥有的连接和任务，不得停止共享远端服务。己方连接结束不证明远端工作或其他客户端结束，也不能替代 Session 释放证据。

## 生命周期与失败

SDK 创建、恢复或带回放恢复失败时，Runtime 分别读取[打开失败的证据](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#打开失败的证据)。只有 `Released` 为真才确认本次附着和子进程已经释放。没有证据或释放未确认时，Service 保留原清理责任。操作结果未知与释放成功可以同时成立，释放成功不允许自动重发输入。只有 `RecoveryMaterialMissing` 为真才报告恢复材料缺失。错误码、原因文本和文件系统错误均不能替代这两项证据。

RuntimeCore.start 取得本实例拥有的进程或连接，重复启动不创建第二个所有者。同类型可以有多个独立 Runtime；不把类型注册等同于运行实例启动。

Service 模块先封闭接纳并排空会话，再调用 RuntimeCore.stop。Runtime 若仍有未结算执行必须拒绝停止；释放未知时保留清理责任。远端资源释放遵守[远端安全要求](#远端安全要求)。

[强制归档](../service/session.md#session-归档)时，RuntimeSession 在关闭前单独尝试一次普通中断。已启动的 Codex RuntimeCore 通过 [SDK SessionArchiver](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/core.tsp) 按主会话 ID 操作原生归档，无需建立 Session 绑定。自动重连将 `OpenRequest.requireUnarchived` 传给 [SDK 恢复选项](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/core.tsp)。Codex 检出原生归档时，将 `failed_precondition/session_archived` 映射为 `conflict/session_archived`。显式恢复使用 SDK 的原生解档与身份检查。

RuntimeSession.close 只作用于一个 Session。Service 可从任意 Session 状态调用。即使 Session 仍在工作或发送输入，Runtime 也将关闭请求交给 SDK。对已确认意外退出的本地进程，Runtime 可用 SDK 释放证据结算。Runtime 在确认释放并排空已接纳的输出后报告成功。该方法须并发安全、重复调用安全且结果可重复读取。失败或无法确认由 Service 保持 `closing` 并公开脱敏原因，Runtime 与其他 Session 不受影响。

Claude Runtime 采用 [SDK 本地子进程生命周期证据](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#本地子进程生命周期)。进程 Wait 结果归属于原 Session 绑定，可在退出后读取。Runtime 独立确认 SDK 释放、原 Session 事件消费结束和已接纳输出完成路由，随后释放绑定。流 EOF 单独出现时沿用观察丢失流程。Runtime 不额外 interrupt、等待工作终止、强杀、按 PID 清理或探测后端健康，也不自动重试。

命令接纳时固定当前 RuntimeSession。[普通取消](events.md#职责归属)由 SDK 在执行时选定原生目标。旧操作或事件不能在恢复后改绑。返回接受证据不表示工作完成；取消确认不表示前台终止。未知副作用返回 outcome_unknown，不能自动重发。单会话失败不应停止健康共享运行。

Codex Runtime 在 start 取得共享 Core 的本地进程证据，退出结果可由 Service 晚订阅读取。单个 Session 关闭只释放其绑定。确认共享进程意外退出后，Runtime 等待 SDK 释放证据，排空各 Session 已接纳的输出，并完成各自事件流的交付。Service 按[停止 Runtime 的协调职责](../service/design.md#停止-runtime-的协调职责)结算整次运行。

Runtime 交付身份和名称完整的 [SessionEvent](session-events.tsp)。Service 按会话绑定核对归属并提交历史。公共事实沿用原事件身份，暂不做原生事件去重。

## 事件交付

Service 在每个 RuntimeSession.open 前分别接收[会话事件流](events.md#session-事件流)。RuntimeCore.wait 覆盖没有会话的运行，RuntimeSession.wait 只报告该次附着的终态。等待取消不终止对象。两种终态均须另行确认释放和尾部提交。

## 验收与待决

类型查找与配置校验不启动 Agent；构造 Runtime 不读取资源目录；运行时模块可独立编译。Runtime 的 Session 默认值不参与 Runtime 构造或 start，只有 `RuntimeSession.open`（涵盖创建、恢复与历史回放）接收已合并的 RuntimeSessionSpec。验收还须覆盖工具选项的继承和覆盖、MCP 同名整体替换且保持位置、新名称追加、Session 空列表不删除默认项，以及具体 Runtime 在原生副作用前拒绝不支持的 transport 或字段。重复启动、错误配置、恢复身份不一致、未知释放与旧事件隔离需要在具体 Runtime 实现中验证。`RuntimeSession.close` 还需验证 active/sending 仍调用 SDK、成功不停止共享 Runtime、重复调用和失败结果稳定，且没有额外 interrupt、kill 或自动重试。事件交付还需验证单消费者约束、各 Session 内部顺序、慢会话隔离、有界背压、关闭单会话不影响同伴、停止排空和异常终止。

使用隔离的原生协议对端，分别验证 Claude 和 Codex 在 daemon 与 Runtime 指向不同目录时使用 Runtime 的历史。只在 daemon 目录保存目标会话时，加载和恢复都须失败。Claude 还须验证省略 `CLAUDE_CONFIG_DIR` 时可从有效 `HOME` 的 `.claude` 加载和恢复；包含 `envPolicy` 的配置在校验与启动时须被明确拒绝。

远端类型还需验证认证传输限制、秘密脱敏、缺失引用拒绝且不回退其他凭据，以及停止己方连接不影响其他客户端或共享服务。连接成功或协议握手不代表远端工作结束，恢复仍以 SDK 返回的同一会话 ID 为准。

共享类型已定义为开放字符串 `RuntimeType`、封闭联合体 `RuntimeConfig`、结构化 `AgentSDK.Capabilities`、动态交互回答及接受证据，见[共享值说明](../../shared/types.md)与 [TypeSpec 入口](../../typespec/README.md)。具体 Runtime 决定各自支持的分支与选项，能力字段存在或接口可见均不代表当前版本或该实例必然支持对应原生操作。

[^direction]: 当前讨论要求运行时模块负责类型及实际运行能力，应用服务模块负责资源目录和操作编排；依赖单向。

交互请求与结束见[交互合同](interactions.md)，配置选项见[配置合同](session-config.md)。SessionEvent 为 type/payload 判别联合；chunk 只追加、只做有界转发，完整历史不依靠内存累积 delta。

## 恢复并异步回放

显式 loadSession 按 [异步 load](../service/load.md)先恢复同一个原生会话，再沿本次 Session 流异步回放全部保留主历史。Service 在接纳时合并当前 Runtime 的 tools 和 mcpServers 默认值与本次显式覆盖，并使用历史 load 提供的初始权限配置。Runtime 使用解析后的 RuntimeSessionSpec 建立恢复连接。成功保留恢复的执行连接，本地结算后可直接继续输入；普通 resume 仍不回放。历史带 replay 来源，不能由旧状态恢复工作或审批。接纳、恢复、上游穷尽和本地提交/分发完成分开表达；失败/取消还须释放本次恢复资源，未知保留责任。

恢复时由 Runtime 应用[主 Session 初始配置](session-config.md#初始配置与恢复)。

## Session 标题写入能力

`RuntimeSession.setTitle` 对原在线附着写入显示标题。Codex 和 Claude Runtime 调用该 SDK Session 的可选 `TitleSetter`。原生方法和身份边界见 [SDK 标题合同](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#设置原生标题)。不支持时在运行时返回 `unsupported`，不使用 prompt 代替。

Runtime 保留原生拒绝或结果未知的分类，不重新派发或更换附着。成功只表示原生接受请求，不确认标题已读回，也不产生新的 MASS 标题事件。Service 负责 [annotation 的提交与错误处理](../service/session.md#session-annotation-与标题)。

## Context injection capability

`RuntimeSession.inject` adapts native context-only injection. Interface availability
and capability snapshots do not prove native version support; the actual operation can
return unsupported. Codex uses `thread/inject_items`; Claude uses `shouldQuery:false`
only after a confirmed supported CLI version. Neither path falls back to prompt.
The receipt reports actual acceptance only, with no work identity or response promise.
Input admission is shared with StartOrSteer; unresolved unknown must not be resent.
