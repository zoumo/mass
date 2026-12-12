---
type: Module Design
title: Runtime 模块设计
description: 按类型校验配置，构造 Driver 并管理实际运行资源。
status: stable
generated:
  by: "codex/gpt-6"
  at: "2026-12-13T04:36:00+08:00"
sources:
- id: direction
  resource: 项目负责人在 2026-10-19 关于应用服务与运行时拆分的讨论
  title: 两个模块的职责与依赖
---

# Runtime 模块设计

## 职责与依赖

运行时模块封装不同 Agent 的类型配置、进程或连接、原生会话、恢复和事件来源。它只依赖共享值合同；不导入Service 模块的 Runtime、Session、Metadata、SessionRef、分页或状态模型。[^direction]

[应用服务模块](../service/design.md)保存资源并编排运行；运行时模块管理实际运行资源。资源记录停止后仍存在，Driver 所持的进程或连接则可以释放。

## 接口

| 接口 | 职责 |
|---|---|
| [RuntimeRegistry](runtime-registry.tsp) | 校验类型配置并构造未启动 Driver，不管理当前运行映射 |
| [RuntimeDriver](runtime-driver.tsp) | 启停实例运行资源，操作原生 Session |

类型到具体实现的映射由运行时模块内部维护，不要求 Service 注册、获取工厂或管理插件。未知类型明确失败。

validateConfig(type, config) 独立校验类型与配置，不创建 Driver、不启动 Agent、不修改持久恢复数据。create(type, name, config) 同样校验配置，并构造一个未启动 Driver；未知类型或配置错误返回 OperationError。create 不登记、查找或复用当前运行，不启动 Agent、不修改持久恢复数据；start 才取得运行资源。name 就是 Runtime.metadata.name，供 Driver 标识实例，不是 Registry 的映射键。

## 当前运行的所有权

Service 独占管理当前进程中的 Runtime 名称 → 运行绑定映射，保存原 Driver、配置快照、启动和停止责任。Registry 只隐藏类型到 Driver 构造方式的映射，不保存当前运行，不提供 get/remove；同名并发启动的唯一性由 Service 保证，不由 Registry 的构造调用保证。

服务重启后 Service 的当前运行映射为空，不自动重建 Driver，也不以空映射证明旧资源已经释放。Service 先[校正持久状态](../service/design.md#服务重启与状态校正)，之后由创建/恢复 Session 按需启动所属 Runtime，或由显式 start 启动。冷进程没有该 Runtime 的当前运行绑定且持久状态为 unknown 时，显式 start/resume 可将旧本地 owner 视为不可达并建立新 Driver；这不证明旧 provider 工作或后端资源已经结束。同一进程已有运行绑定或未结算责任时仍不能重建。

Service 按名称串行协调构造、运行绑定登记、start、stop 与绑定移除。同名旧运行必须完整释放并结算最终事件后才能移除；启动明确失败且无遗留资源才解除本次绑定，结果未知保留原绑定与责任。迟到清理只处理原绑定，不能移除后来建立的运行。Driver 的执行方法自行检查运行状态。Registry 不处理资源 CRUD、分页、namespace 或配置 generation。

恢复私有状态可以按实例 name 组织，但名称不能直接作为任意文件路径。Session 按 Runtime 名称归属，同名资源的 uid 变化不影响名称解析；Driver 仍验证原生会话恢复材料和当前配置，不能用名称相同替代原生恢复验证。

## 配置与恢复

内置类型为 `codex` 和 `claude`。[RuntimeConfig](../../shared/types.tsp) 只接受空对象、单独的 `launch` 或单独的 `connect`。空对象等价于 `{"launch":{}}`。类型、模式、地址和进程配置可随完整 spec 更新。当前运行保留启动时的类型、配置快照和 appliedGeneration，停止后下次启动采用新配置。Session 默认值仍按每次操作单独合并。

| 配置 | 运行与释放 |
|---|---|
| `launch` | 两种 Agent 均可启动本地进程。可指定绝对 `dir` 和字符串数组 `args`。Codex 默认以 `app-server` 通过 stdio 运行。`scenario` 为测试专用绝对路径，`contextSampling: "disabled"` 供 Claude 严格回放使用。 |
| `launch.listen` | 仅 Codex，使用 `unix:///绝对路径` 或 `ws://回环IP:端口`，后者没有路径。SDK 管理监听子进程。`args` 禁止 `--listen`、`--stdio` 与 `--ws-*`。 |
| `connect.url` | 仅 Codex，连接已有 Unix socket、回环 WS 或校验证书的 WSS。连接模式不查找可执行文件、不解析进程环境，不重写远端路径。停止只释放己方连接，外部服务继续运行。 |

RuntimeRegistry 按类型负责配置校验，本地与远端参数不能任意混用。开放字段不表示所有 Driver 都支持任意配置；具体类型自行决定支持项和透传规则。秘密使用引用，解析失败明确报错，公开结果不携带明文秘密。

地址禁止用户信息、查询串和片段。显式端口为 1–65535。仅本地启动解析 `config.launch.executable`。省略时按 Runtime 类型名在 daemon 的 `PATH` 上查找绝对可执行路径。显式路径须为绝对路径。查找失败返回标识所需 CLI 的错误，本次操作未启动 Agent。

本地启动时，MASS 将 `launch.env` 和 `launch.envFrom` 交给 [SDK 进程环境解析器](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/client/design.md#process-environment-declarations)。SDK 默认继承 daemon 环境，按顺序应用 `envFrom`，最后应用 `env`。MASS 不读取声明引用的文件，不采集和过滤宿主变量。MASS 将本次运行的 SDK 快照作为完整的 `Env` 交给 Agent。启动、历史定位和依赖进程环境的 MCP 模板检查复用该快照，不重新继承 daemon 环境。引用无效时不启动 Agent，资源配置仍保留声明，不保存解析值。

旧 Claude 和 Codex 记录中的 `envPolicy` 在读取时忽略。公开响应和该 Runtime 后续的正常保存不包含旧键。没有批量迁移，其他配置键仍由所属 Driver 校验。

Claude 启动原生进程和定位历史使用同一有效环境。SDK 使用非空 `CLAUDE_CONFIG_DIR`，否则使用有效 `HOME` 下的 `.claude`。相对路径按原生会话 cwd 解析。普通恢复和历史加载只在所选来源核对会话、cwd 与文件，不回查宿主目录。只有 SDK 明确确认所选来源缺少该会话的恢复材料时，Driver 才标记材料缺失。权限、范围或身份验证失败不属于材料缺失。

Codex 的 `CODEX_HOME` 属于共享 app-server 的进程环境，不属于单个 Session 的 shell 环境。加载和恢复通过该进程的原生 RPC 定位会话，不扫描宿主目录。

Runtime spec 的 Session 默认值独立于类型专属 `config` 及其运行快照。Service 按 [Runtime Session 默认配置](session-defaults.md) 解析后传给 Driver。

Driver 内部持久保存和读取恢复材料，不能仅依赖内存。恢复验证原会话、账号及数据归属，不以相同 URL、名称或 ID 格式替代验证；失败不能新建会话代替恢复。closeSession 结束本次 MASS 会话运行绑定但保留后续恢复所需材料，不关闭共享事件流，也不停止 Runtime。

DriverSessionSpec 描述 cwd、systemPrompt、additionalDirs、config、tools 和 mcpServers。Service 模块 SessionSpec 复用同一组字段并增加 runtimeRef。工具的默认值、合并和生效规则见 [Runtime Session 默认配置](session-defaults.md#tools)。mcpServers 已由 Service 合并。非 nil 时是本次 Session 的完整有效列表，nil 时保留 provider ambient。adapter 校验本类型支持的 transport、字段与名称约束，并按 [MCP 合并规则](session-defaults.md#mcpservers)排除 ambient MCP server 后配置原生会话。SDK 决定本次工具选项的生效值和错误。

创建和恢复不隐式发送输入。openSession/resumeSession 另接收 DriverSessionAddress（namespace、sessionName）；Service 在副作用前传入名称，adapter 固定在原运行绑定中。地址不是 Session spec，不参与配置版本。可选 CreationDriver 与 ResumptionDriver 接收独立于 spec 的显式 SessionInput，校验先于副作用，同一打开或恢复所有者登记工作后提交；不支持的内容拒绝，不丢字段或转换为隐藏 prompt。普通恢复、load 和重启不重放旧输入。DriverSession 返回 sessionId、实际能力、实际功能值与仅本次显式输入的 initialInputReceipt，配置 generation 由Service 模块的运行绑定记录。显式恢复的提交、真实身份门、早到事实与不可回滚失败语义见 [Service 恢复合同](../service/session.md#恢复)。原生身份由 [SDK 创建和恢复合同](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md)确认。

## 远端安全要求

远端类型发送认证信息时必须使用安全传输；明文传输只允许回环地址。地址不得夹带凭据，认证秘密通过引用提供。引用缺失或解析失败时明确报错，不自动使用宿主上的其他凭据补齐。

秘密只在取得运行资源所需的阶段解析，不进入公开状态、错误、事件、历史、恢复材料或测试证据。错误诊断同样不得包含展开后的秘密。

协议版本相同只证明协议准入，不证明服务、账号或数据身份。相同 URL、名称或会话 ID 不能替代恢复归属验证；具体归属要求见[配置与恢复](#配置与恢复)。

远端 Driver 只释放己方拥有的连接和任务，不得停止共享远端服务。己方连接结束不证明远端工作或其他客户端结束，也不能替代 Session 释放证据。

## 生命周期与失败

Driver.start 取得本实例拥有的进程或连接，重复启动不创建第二个所有者。同类型可以有多个独立 Driver；不把类型注册等同于运行实例启动。

Service 模块先封闭接纳并排空会话，再调用 Driver.stop。Driver 若仍有未结算执行必须拒绝停止；释放未知时保留清理责任。远端资源释放遵守[远端安全要求](#远端安全要求)。

closeSession 只作用于一个 Session。Service 可从任意 Session 状态调用。即使 Session 仍在工作或发送输入，Driver 也将关闭请求交给 SDK。对已确认意外退出的本地进程，Driver 可用 SDK 释放证据结算。Driver 在确认释放并排空已接纳的输出后报告成功。该方法须并发安全、重复调用安全且结果可重复读取。失败或无法确认由 Service 保持 `closing` 并公开脱敏原因，Runtime 与其他 Session 不受影响。

Claude Driver 采用 [SDK 本地子进程生命周期证据](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#本地子进程生命周期)。进程 Wait 结果归属于原 Session 绑定，可在退出后读取。Driver 独立确认 SDK 释放、原 Session 事件消费结束和已接纳输出完成路由，随后释放绑定。流 EOF 单独出现时沿用观察丢失流程。Driver 不额外 interrupt、等待工作终止、强杀、按 PID 清理或探测后端健康，也不自动重试。

命令接纳时固定当前会话运行及工作；旧操作或事件不能在恢复后改绑。返回接受证据不表示工作完成；取消确认不表示前台终止。未知副作用返回 outcome_unknown，不能自动重发。单会话失败不应停止健康共享运行。

Codex Driver 在 start 取得共享 Core 的本地进程证据，退出结果可由 Service 晚订阅读取。单个 Session 关闭只释放其绑定。确认共享进程意外退出后，Driver 等待 SDK 释放证据，排空各 Session 已接纳的输出，并完成共享流的交付。Service 按[停止 Runtime 的协调职责](../service/design.md#停止-runtime-的协调职责)结算整次运行。

Runtime 交付身份和名称完整的 [SessionEvent](session-events.tsp)。Service 按会话绑定核对归属并提交历史。公共事实沿用原事件身份，暂不做原生事件去重。

## 事件交付

Service 在启动 Driver 前取得唯一的事件流，持续接收直至停止排空。多个 Session 共用流时的顺序、背压、公平性与终止见 [Driver 事件流](events.md#driver-事件流)。

## 验收与待决

类型查找与配置校验不启动 Agent；构造 Driver 不读取资源目录；运行时模块可独立编译。Runtime 的 Session 默认值不参与 Driver 构造或 start，只有 open/resume/load 接收已合并的 DriverSessionSpec。验收还须覆盖 工具选项的继承和覆盖、MCP 同名整体替换且保持位置、新名称追加、Session 空列表不删除默认项，以及具体 Driver 在原生副作用前拒绝不支持的 transport 或字段。重复启动、错误配置、恢复身份不一致、未知释放与旧事件隔离需要在具体 Driver 实现中验证。closeSession 还需验证 active/sending 仍调用 SDK、成功不停止共享 Runtime、重复调用和失败结果稳定，且没有额外 interrupt、kill 或自动重试。事件交付还需验证重复取流拒绝、多个 Session 顺序与公平性、慢会话隔离、有界背压、关闭单会话不关闭共享流、停止排空和异常终止。

使用隔离的原生协议对端，分别验证 Claude 和 Codex 在 daemon 与 Runtime 指向不同目录时使用 Runtime 的历史。只在 daemon 目录保存目标会话时，加载和恢复都须失败。Claude 还须验证 `replace` 不继承 daemon 设置，省略 `CLAUDE_CONFIG_DIR` 时可从有效 `HOME` 的 `.claude` 加载和恢复。

远端类型还需验证认证传输限制、秘密脱敏、缺失引用拒绝且不回退其他凭据，以及停止己方连接不影响其他客户端或共享服务。协议握手成功不能代替账号与数据归属验证。

共享类型已定义为开放字符串、配置 map、能力布尔 map、动态交互回答及接受证据，见[共享值说明](../../shared/types.md)。各类型具体配置键、能力名和交互内容由对应 Driver 定义，不能把宽松声明当成已实现能力。接口版本见 [TypeSpec 入口](../../typespec/README.md)。

[^direction]: 当前讨论要求运行时模块负责类型及实际运行能力，应用服务模块负责资源目录和操作编排；依赖单向。

交互请求与结束见[交互合同](interactions.md)，配置选项见[配置合同](session-config.md)。SessionEvent 为 type/payload 判别联合；chunk 只追加、只做有界转发，完整历史不依靠内存累积 delta。

## 恢复并异步回放

显式 loadSession 按 [异步 load](../service/load.md)先恢复同一个原生会话，再沿唯一 Driver 流异步回放全部保留主历史。Service 在接纳时合并当前 Runtime 的 tools 和 mcpServers 默认值与本次显式覆盖，并使用历史 load 提供的初始权限配置。Driver 使用解析后的 DriverSessionSpec 建立恢复连接。成功保留恢复的执行连接，本地结算后可直接继续输入；普通 resume 仍不回放。历史带 replay 来源，不能由旧状态恢复工作或审批。接纳、恢复、上游穷尽和本地提交/分发完成分开表达；失败/取消还须释放本次恢复资源，未知保留责任。

恢复时由 Driver 应用[主 Session 初始配置](session-config.md#初始配置与恢复)。

## Session 标题写入能力

可选的 `SessionTitleDriver` 对原在线附着写入显示标题。Codex 和 Claude Driver 调用该 SDK Session 的可选 `TitleSetter`。原生方法和身份边界见 [SDK 标题合同](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#设置原生标题)。不支持时返回 `unsupported`，不使用 prompt 代替。

Driver 保留原生拒绝或结果未知的分类，不重新派发或更换附着。成功只表示原生接受请求，不确认标题已读回，也不产生新的 MASS 标题事件。Service 负责 [annotation 的提交与错误处理](../service/session.md#session-annotation-与标题)。

## Context injection capability

Optional `InjectDriver` adapts native context-only injection. Interface availability
and capability snapshots do not prove native version support; the actual operation can
return unsupported. Codex uses `thread/inject_items`; Claude uses `shouldQuery:false`
only after a confirmed supported CLI version. Neither path falls back to prompt.
The receipt reports actual acceptance only, with no work identity or response promise.
Input admission is shared with StartOrSteer; unresolved unknown must not be resent.
