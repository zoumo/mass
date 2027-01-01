---
type: Module Design
title: massctl 模块设计
description: 定义面向人和脚本的资源式命令、参数寻址、结果输出及生命周期边界。
status: draft
sources:
  - id: direction
    resource: 项目负责人在 2026-10-20 的 massctl 设计讨论
    title: 资源与操作采用 subcommand，并在 harness 中定义 CLI 能力
generated:
  by: "codex/group/coder"
  at: "2027-01-01T21:22:32+08:00"
---

# massctl 模块设计

## 状态与范围

负责人已明确命令采用资源、操作两级 subcommand，并确认 runtime create 使用名称位置参数、--type 与常用配置 flag，配置未覆盖时使用 --config-file 或 --config-json。其余内容为能力与交互草案，供逐项讨论；未确认条目不表示已经定稿，本页也不表示实现已经提供这些能力。[^direction]

## 职责与依赖

massctl 是面向终端用户和脚本的客户端模块，提供 `massctl <resource> <operation> [target] [flags]` 形式的 interface。模块隐藏请求构造、Session 引用转换、WebSocket 认证与连接、JSON-RPC 响应及订阅通知，使调用者无需理解内部操作字符串或调用 envelope。

massctl 通过 [JSON-RPC over WebSocket](../../bindings/websocket.md) 调用 [RuntimeService](../service/runtime-service.tsp) 与 [SessionService](../service/session-service.tsp)。业务入口为 `/jsonrpc`。Service 拥有业务校验、生命周期、持久化和操作编排；massctl 不直接访问 Store、Registry、RuntimeCore、原生 Agent 或服务端数据目录，不维护另一套资源状态。

模块拥有命令发现、参数校验、输入读取、请求等待、终端输出与进程退出行为。session create/resume 由 Service 在业务校验后按需启动所属 Runtime，CLI 不额外发送 runtime start。查询、历史和 watch 不触发启动；prompt 不隐式恢复离线 Session。不隐式发送初始 prompt、不重试副作用请求，不通过停止共享 Runtime 处理单 Session 错误。

## 能力清单与命令

资源名称建议使用单数。除 `version` 等本地元命令外，操作归属于资源子命令。

### Runtime

| 命令 | 输入 | 能力与结果 |
|---|---|---|
| `runtime create NAME` | `--type TYPE`、常用配置 flag；补充输入支持 `--config-file FILE` 或 `--config-json JSON`；可选 `--tools-json`、`--mcp-servers-json`、`--permission-preset` | 创建命名资源并设置 Session 默认值，返回 Runtime；不启动 |
| `runtime get NAME` | 无业务请求体 | 查询资源、期望配置、当前状态与已协商能力 |
| `runtime list` | 无筛选参数 | 查询全部 Runtime，不分页；首版不提供筛选（已确认） |
| `runtime update NAME` | 可选 `--type TYPE`、配置 flag、`--config-file FILE` 或 `--config-json JSON`、`--tools-json`、`--mcp-servers-json`、`--permission-preset` | CLI 获取当前 spec，保留未指定的类型和 Session 默认值，更新后提交完整 RuntimeSpec。当前运行不重启。 |
| `runtime start NAME` | 无业务请求体 | 启动或取得当前运行状态，不隐式重启已运行实例 |
| `runtime stop NAME` | 无业务请求体 | 通过 Service 排空并释放所属运行资源 |
| `runtime delete NAME` | 无业务请求体 | 删除实例记录，保留 Service 的引用和释放检查 |

start 和 stop 各发送一次对应操作，均无专属参数。成功返回 Runtime，JSON 输出完整资源。首版不提供 `--restart` 或 `--force`。停止超时或结果未知时报告错误。

delete 无专属参数或交互确认。CLI 不自动 stop，也不通过本地状态判断绕过 [Service 的删除检查](../service/design.md#实例来源与变更策略)。成功时 human 模式显示删除提示，JSON 模式 stdout 留空，退出码为 0。

Runtime 类型由配置合同决定；CLI 不自行增加类型发现操作，也不把类型名当作 Runtime 实例名。

创建使用 `massctl runtime create NAME --type TYPE [配置参数]`。`--executable PATH` 写入 `config.launch.executable`。其他字段用 `--config-file` 或 `--config-json` 输入完整 [RuntimeConfig](../runtime/design.md#配置与恢复)。

`--tools-json` 接收带可选 `elicitation`、`restrictLocal` 和 `disableSubagents` 布尔字段的 JSON 对象或 `null`，`--mcp-servers-json` 接收 MCPServer 数组或 `null`。它们写入 RuntimeSpec 顶层，不进入 RuntimeConfig，也不替代配置输入。Runtime 只保存和校验公共结构，不启动 MCP 或改变 Runtime 运行；后续创建、恢复和加载 Session 时按字段合并。Session 的显式 `false` 覆盖 Runtime 的 `true`。参见[工具选项](../runtime/session-defaults.md#tools)。

`--permission-preset` 设置 RuntimeSpec 顶层的 `permissionPreset`，可用 `manualReview`、`autoReview`、`fullAccess` 或空字符串。该默认值用于新建 Session。更新时省略 flag 保留当前值，传空字符串清除，也可与其他配置输入一起使用。

创建必填项与默认行为已确认：NAME 与 --type 必填，不默认选择 Runtime 类型。配置参数可省略，全部省略时提交空配置 `{}`，由对应 Runtime 类型校验并应用其默认值；CLI 不自行填充类型专属默认配置。Runtime 创建只登记资源，不启动运行资源；后续 session create/resume 由 Service 按需启动，也可提前使用独立的 runtime start 命令。

`runtime update NAME` 先获取 Runtime。`--type` 指定新的期望类型，省略时保留当前类型。

- `--executable` 切换为本地启动，移除 `connect`，保留其他 `launch` 字段。
- --config-file 或 --config-json 输入完整 RuntimeConfig，直接替换原 spec.config；未出现在新 config 中的旧字段不保留。CLI 不将此输入解释为递归合并或 JSON Merge Patch，null 的有效性由配置合同判断。
- `--tools-json` 与 `--mcp-servers-json` 是独立的 Session 默认值输入，可与上述任一配置输入组合。更新时未传对应 flag 保留当前默认值，显式 `null` 清除；create 未传则不写该默认值。

获取失败时不提交更新。更新类型、配置或 Session 默认值时均提交完整 RuntimeSpec。

`--executable`、`--config-file`、`--config-json` 三者互斥。类型和 Session 默认值可与其中任意一种组合。更新时须至少指定类型、配置或一项 Session 默认值。

协议当前不提供条件更新，读取与提交之间不是原子事务；并发更新可能覆盖其他调用方的变更，CLI 不能声称这是受资源版本保护的修改。

### Session

下表的 TARGET 为位置参数 NAME_OR_ID，使用下一节已确认的统一寻址规则。

| 命令 | 输入 | 能力与结果 |
|---|---|---|
| `session load NAME` | 必填 `-n NAMESPACE --runtime NAME --cwd ABS_PATH --session-id NATIVE_ID`；可选 `--model`、`--effort`、`--tools-json`、`--mcp-servers-json` | 异步恢复同一会话并回放到新空目标；显式值成为新 Session 覆盖项；本地完成后直接继续输入 |
| `session cancel-load TARGET` | 必填 `--load-id ID` | 取消原历史读取，返回当前状态；通过 get 查询最终结束 |
| `session create NAME` | 必填 `-n NAMESPACE --runtime NAME --cwd PATH`，可选系统提示、额外目录、`--model`、`--effort`、`--tools-json` 与 `--mcp-servers-json` | 创建并登记 Session，返回持久身份及可选输入回执；仅显式输入发送一次 |
| `session set-config TARGET` | 必填 `--id model\|effort\|title --value VALUE` | 当前主 Session 单项更新，返回 ConfigUpdated；model/effort 写 spec，title 写 annotation |
| `session get TARGET` | 无专属参数 | 查询目标资源，包含已归档会话 |
| `session list` | 可选 `--limit`、`--after`、`-n/--namespace`、`--runtime`、`--state`、`--archive` | 按给定条件请求一页 Session |
| `session archive TARGET` | 可选 `--force` | 关闭后归档，返回 Session 快照 |
| `session unarchive TARGET` | 无专属参数 | 清除 MASS 归档标记，返回 Session 快照 |
| `session resume TARGET` | 可选互斥 `--text TEXT` 或 `--input-file FILE`，可选 `--system-prompt TEXT` | 复用在线连接或恢复原身份，恢复成功后按本次请求提交一次显式输入 |
| `session handoff TARGET` | 必填 `--to RUNTIME`；可选 `--model MODEL`、`--effort EFFORT`、`--without-history`；输入选项同 resume | 目标打开或接回成功后切换同一 MASS Session，可附带一次新输入 |
| `session close TARGET` | 无业务请求体 | 请求关闭目标并输出返回的 Session |
| `session prompt TARGET` | 必填 `--text TEXT` | 首版只发送文本，返回 InputReceipt；不支持文件或 JSON 输入（已确认） |
| `session cancel TARGET` | 无业务请求体 | 请求取消 [SDK 执行中断时选定的工作](../runtime/events.md#职责归属)，返回 CancelReceipt |
| `session history TARGET` | 只保留分页参数 `--limit`、`--after` | 查询已提交历史及同步进度；首版不提供类型筛选（已确认） |
| `session watch TARGET` | 无专属参数、无业务请求体 | 建立独立实时订阅，观察订阅建立后的事件；不补历史、不自动重连，Ctrl-C 只关闭观察（已确认） |

Session 创建参数已确认：NAME、-n/--namespace、--runtime 与 --cwd 必填；可选 --system-prompt TEXT 或 --system-prompt-file FILE（二者互斥），以及可重复 --additional-dir PATH，分别对应 systemPrompt 和 additionalDirs。`--tools-json` 与 `--mcp-servers-json` 写入 Session spec 的显式 tools/mcpServers，由 Service 与当前 Runtime 默认值合并后交给 RuntimeSession.open；CLI 不回写合并结果。创建省略输入时不发送 prompt；可选互斥 --text TEXT 与 --input-file FILE，后者读取 UTF-8 SessionInput JSON 并保留内容块结构。输入不进入 spec 或恢复配置，receipt 不代表完成；不支持字段在副作用前拒绝。文件 - 读取 stdin，两个文件参数不得同时读 stdin。cwd 与额外目录按 Agent 所在环境解释，不以本机路径是否存在决定有效性；额外目录不授予权限。

`session close`、`session archive` 和 `session unarchive` 以 params.session 发送 TARGET 引用并输出返回的 Session 快照。归档指定 `--force` 时发送 `params.force=true`，允许中断活跃工作。显式恢复成功后自动解档。close 失败或结果未知时非零退出；用户可显式重试。重复操作的结果由 [Session close](../service/session.md#session-close) 和[归档合同](../service/session.md#session-归档)决定。

除归档和取消归档外，Session 不提供通用持久更新。主配置支持初始值与在线单项更新。原生接受 model、effort 或 title 后，Service 将值写入 Session。本版不提供删除、待决交互补查、任意 ACP 配置选项写入或远程 EventHandler 管理。

Session 恢复可选互斥 --text TEXT 或 --input-file FILE，使用与创建相同的 SessionInput 读取及校验规则；省略保持零输入，显式空输入拒绝。这是新输入，不是历史或恢复配置；同一原生 ID/cwd 验证前不报告成功，receipt 不表示完成，结果未知不自动重试。

`session resume --system-prompt` 仅在新建附着时覆盖追加指令，显式空字符串清空本次追加值。复用在线连接时沿用现有配置。服务端按[恢复合同](../service/session.md#恢复)处理保存的配置。

`session handoff TARGET --to RUNTIME` 按名称或 ID 直接请求[切换](../service/session.md#session-handoff)。`--model` 与 `--effort` 只配置目标。可用 `--text` 或 `--input-file`（`-` 读 stdin）和 `--input-id` 随切换提交新输入；省略时零提问，之后可正常使用 `session prompt`。切换成功但输入失败或证据不足时仍输出交接目标快照，并以非零状态退出；JSON 中查看 `session`、`promptError` 和 `promptReceipt`。重新发问前先检查当前路由与输入证据，不能把交接快照当作当前路由证明。缺少历史或旧端中断与退出未确认不阻止目标输入。警告向 stderr 输出，JSON 的 `warnings` 保留 code 和 message。`--without-history` 不向目标附带源方历史。

```sh
massctl -o json session handoff review -n demo --to codex --model MODEL_ID --effort high --text '继续' --input-id continue-1
```

独立 v7 绑定的 `session handoff NAME_OR_ID --to RUNTIME` 使用永久名称（带 `-n`）或当前原生 ID，只接受目标的 `--model` 和 `--effort` 配置，不接受输入或 `--without-history`。命令只新建交接目标；JSON 保留 `session` 和可选 `warnings`，警告亦写入 stderr。之后通过独立 Prompt 发问，详见 [v7 交接](../../bindings/jsonrpc.md#v7-交接)。

session prompt 的首版输入范围已确认：仅提供 --text TEXT，将文本构造为 SessionInput 中的一个 text ContentBlock；不提供 --input-file、--input-json、多模态内容输入或隐式 stdin 读取。此限制属于 CLI 首版范围，不缩减 Service/JSON-RPC 的 SessionInput 合同。answer 延后讨论，首版不暴露命令，不将先前建议的参数作为已确认合同。

[v7 操作回执](../../bindings/jsonrpc.md#v7-session-操作回执)绑定启用后，`session inject` 的输入文件只接收 `{content}`，无 namespace 时 TARGET 为当前原生 ID。仅 v7 增加 `session answer TARGET --interaction REF --answer-file FILE`，文件包含一个 JSON 值，可用 `-` 读 stdin。inject、answer、cancel 和 set-config 成功时输出结果；业务失败时，若有回执则 stdout 输出回执，stderr 输出错误并非零退出。无响应不输出假造回执，不自动重试。v6 保持原命令与寻址。

### 本地元能力

- `massctl --help`、资源帮助和操作帮助：展示可用命令、必需参数、互斥规则与示例；未知命令或多余参数报错。
- `massctl version`：显示本地客户端版本，不把客户端版本当成服务端版本。
- 不带操作的根命令或资源命令只显示帮助，不发送业务请求。

元能力范围已确认：提供 help、version，首版不增加健康检查命令、配置管理命令和 completion 命令。不以 Runtime 列表或 `/readyz` 成功宣告模型可用。

## 统一目标寻址

Runtime 使用位置参数 NAME，名称全局唯一，不接受 namespace。

Session 目标统一使用位置参数 NAME_OR_ID，不提供目标 ID flag，不设置默认 namespace；set-config 的 --id 只表示配置项。所有针对已有单个 Session 的命令（get、resume、close、cancel、prompt、answer、history、watch、set-config）采用同一已确认规则。

- 显式提供 `-n/--namespace` 时，位置参数按该 namespace 下的名称解释；namespace 必须非空。
- 不提供 namespace 时，位置参数按全局 sessionId 解释；不依据字符串形状猜测类型，也不执行名称与 ID 之间的查询回退。
- CLI 接受原始 sessionId 与交互引用，由客户端按 JSON 字符串原样传输；不做 URL 或 base64url 编码，不裁剪或规范化原始 ID。
- `session create` 只使用 namespace/name，sessionId 由 Agent 返回。
- `session list` 不接收目标位置参数。`-n/--namespace` 只用于筛选列表。

## 输入与参数校验

常用字段使用显式 flag，复杂或未覆盖的 Runtime 配置支持文件和内联 JSON 输入。命令不接受 `--op` 或要求用户构造统一 Params envelope。

| 输入参数 | 内容 |
|---|---|
| `--config-file` | RuntimeConfig 本身 |
| `--config-json` | 内联 JSON 编码的 RuntimeConfig 本身 |
| `--tools-json` | 带可选 `elicitation`、`restrictLocal` 和 `disableSubagents` 布尔字段的对象或 `null`；Runtime 命令设置默认值，Session create/load 设置显式覆盖 |
| `--mcp-servers-json` | MCPServer 数组或 `null`；Runtime 命令设置默认列表，Session create/load 设置显式覆盖 |
| `--system-prompt` | 文本，原样作为 systemPrompt，与 --system-prompt-file 互斥 |
| `--system-prompt-file` | UTF-8 文本，原样作为 systemPrompt |

所有文件参数支持 `-` 读取 stdin；一次调用最多一个输入源占用 stdin。无文件参数的查询与控制命令不读取 stdin。JSON 文件只接受一个完整值，拒绝尾随额外值；固定字段和开放字段的校验边界沿用 JSON-RPC 与业务合同。

prompt 的 --text 值直接作为文本，不解释为文件路径或 JSON。缺少必需输入、重复单值参数、非法分页值及互斥参数在发请求前报错。answer 的输入形式与校验规则延后讨论。

## 连接、认证与请求等待

全局参数包括 `--url URL`、`-o/--output human|json` 和 `--timeout DURATION`。服务地址依次取自 `--url`、`MASS_URL` 和默认值 `ws://127.0.0.1:24368/jsonrpc`。`--url` 和 `MASS_URL` 接受源地址、挂载前缀或完整业务地址，按 [WebSocket 入口规则](../../bindings/websocket.md#入口与消息)补全。

认证从 `MASS_TOKEN` 读取，按 WebSocket Upgrade 合同放入 Authorization 头，不提供明文 token 命令行参数，不在输出、错误或诊断中泄露秘密。部署、TLS 与实例级权限遵循 WebSocket 合同；CLI 不赋予 namespace 租户隔离含义。

客户端只连接已配置的服务，不负责拉起或停止 massd。普通请求复用普通 RPC 连接；watch 使用独立订阅连接，同一客户端多个观察分别建连和认证。订阅 Close/Ctrl-C 只释放该观察；客户端整体关闭才释放自己拥有的全部连接，不取消 Agent 工作。慢观察连接被驱逐不得连带关闭其他观察或普通 RPC。

超时规则已确认：普通请求默认 30 秒，--timeout 0 表示不限时；watch 只限制建连及等待 initialize 和 session/subscribe 成功响应的时间，不限制就绪后的订阅持续时间。请求截止或进程中断只结束本次等待，不自动取消 Agent 工作、close Session 或停止 Runtime。没有可验证响应的副作用请求按结果未知处理，不自动重发。

## 输出与退出

默认 human 输出与 -o json 已确认：列表使用表格，资源查询使用摘要，操作显示对应资源或回执。表格应保留名称、namespace（适用时）、Runtime 归属与状态，Runtime 摘要区分期望 generation 与 appliedGeneration。

`-o json` 输出完整业务结果，不增加统一成功 envelope；Session 列表保留 items/next，历史保留 events/next/syncedEventId。Runtime 删除成功没有业务结果，不制造空对象或 null 响应。

stdout 只承载结果，stderr 承载错误、订阅 ready 和诊断。JSON 模式下错误以 OperationError 结构输出到 stderr，保留 code/reason/message；本地参数和文件错误也需有稳定分类，具体取值待定。错误不依赖解析 message 来分类。

在 v6 绑定中，当 `session resume` 恢复成功而[显式输入](../service/session.md#恢复后的显式输入)失败或结果未知时，stdout 仍输出已恢复的 Session。`-o json` 保留 `session`、`promptError` 和已有的 `promptReceipt`。命令向 stderr 报告输入错误并以 1 退出。仅核对连接时省略输入。

[v7 创建与恢复](../../bindings/jsonrpc.md#v7-创建与恢复)不接受首问。CLI 的 `--text` 或 `--input-file` 仅在调用侧编排：先完成并输出独立的 Session，再从同一 idle 快照取永久名称与原生目标，发一次带固定 ID 的 Prompt。已有回执独立写 stderr，失败或结果未知时非零退出，保留 Session 输出，不回滚或重新执行生命周期。未指定输入时仅执行生命周期，不发 prompt。

输入成功只表示回执定义的接受证据，保留 acceptance 中缺失、false、true 的区别；取消确认不表示工作已经结束。人类输出不能把这些回执显示为“任务完成”。

退出码已确认：成功 0，一般失败（包括业务错误、传输错误与结果未知）1，参数错误 2，Ctrl-C 130。错误格式和退出码是脚本 interface 的一部分，需保持稳定。

## 分页、历史与实时观察

`--limit` 默认 100，`--after` 接续上一页游标。Session 列表与历史每次请求一页，保留服务端 next。human 模式也显示续页游标。CLI 将游标原样交给对应的查询。

Session 列表将 `--archive exclude|only|all`、namespace、Runtime 与状态参数映射到[目录查询](../service/design.md#查询与订阅)，默认使用 exclude。human 模式以 `ARCHIVED` 列显示标记。翻页沿用原筛选。历史 CLI 只提供 `--limit` 和 `--after`。

watch 在独立 WebSocket 完成 initialize 和 session/subscribe 后确认就绪，再向 stderr 输出就绪提示；json 模式下 stdout 每行输出一个原始 SessionEvent，不混入 ready、心跳或控制帧。human 模式展示同一流的可读事件，不拼造完整历史。

历史查询与实时订阅是独立操作，不提供暗示无缝衔接的 `history --follow`。watch 不补历史、不自动重连；正常关闭成功结束，异常关闭、队列溢出和意外 EOF 明确失败。idle 或一次输入结束不自动终止观察。Ctrl-C 释放本订阅，不发送 cancel，退出码为 130。

需要完整观察发送后的进展时，调用者先建立 watch 并确认 ready，再单独发送 prompt；回执与跨连接事件不保证到达次序。本版不提供隐含这一编排的 `prompt --wait/--watch`。

## 验收场景

| 场景 | 必须观察到的行为 |
|---|---|
| 根、资源、操作帮助 | 可发现全部已实现操作；缺少操作不调用服务；未知命令、多余参数失败 |
| 名称与 ID 寻址 | 带 namespace 按名称，不带按 ID；所有单会话命令一致，无默认 namespace 和查询回退；特殊字符 ID 无损传递 |
| Runtime 创建、更新与启停 | 创建不启动；更新只替换期望 spec；停止通过 Service 协调，不绕过引用与释放检查 |
| Session 按需启动与重启后查询 | create/resume 无需先 start；查询、history、watch 不启动；重启后不显示旧 idle 为当前可用，按 Service 校正结果返回 offline/unknown |
| Session close | 发送目标 SessionRef；成功输出返回的资源，失败以非零状态退出，不额外发送 Runtime 操作 |
| Session 归档 | archive 和 unarchive 发送同一寻址形式；输出返回快照中的归档标记 |
| CLI 配置更新 | 调用单项 setter 修改 model、effort 或 title；原生接受后由 Service 写入并返回持久 Session 与回执 |
| CLI Runtime Session 默认值 | create 将显式默认值写入顶层。update 省略 flag 时保留旧值，使用 JSON `null` 清除 tools 或 mcpServers，使用空字符串清除 permissionPreset |
| CLI Session 覆盖 | create/load 的 flags 只写 Session 显式值；空 MCP 数组不删除 Runtime 默认项，fetch 或构造失败不发起副作用请求 |
| 查询离线 Session | 查询和历史不激活 Runtime 或恢复 Session；prompt 失败并要求先显式 resume |
| 文本输入 | --text 正确构造单个 text 内容块；首版拒绝 prompt 文件/JSON 输入，不隐式读取 stdin |
| 筛选与分页 | Session 列表组合归档范围、namespace、Runtime 与状态。下一页保留筛选和服务端游标。历史分页保留 next 和 syncedEventId |
| 输入与取消回执 | 保留原始接受证据和取消结果，不输出工作完成的虚假结论 |
| 副作用请求断线或超时 | 不重试，不自动清理业务资源，不宣告确定未执行 |
| watch ready、事件与终止 | 控制帧不混入事件 JSONL；异常明确；关闭订阅后 Agent 工作继续 |
| 机器输出与错误 | stdout 可独立解析；错误在 stderr，code/reason/message 与非零退出一致 |
| 认证与连接 | 使用 `/jsonrpc` 和 Upgrade Bearer 头；秘密不进入 URL、日志或输出 |

CLI/JSON-RPC 合同可通过隔离的服务或 WebSocket 协议替身验证；涉及原生输入、取消、close、恢复和观察期间继续工作的端到端结论，仍需按[测试验收原则](../../principles/testing.md)执行真实 Agent 验收。帮助、构建和离线测试通过不代表 Agent 能力已验证。

## 待决清单

1. 本地参数、文件读取等错误的具体 code/reason，以及 human 输出具体字段仍可细化；实现应遵循已确认的错误结构、输出通道和退出码。
2. answer 延后且不纳入首版；不自动引入交互式聊天或 TUI。

页面保持 draft，以便继续细化上述条目。CLI 语法和进程 I/O 在本模块维护；业务数据结构继续引用现有 TypeSpec，不为相同资源复制 CLI DTO。

[^direction]: 本次讨论明确要求资源与操作采用子命令、新增 harness 模块，并确认 runtime create 暴露常用配置 flag、以 --config-file 或 --config-json 覆盖其余配置；未确认条目保持草案。

## 异步原生 load

load 成功退出表示[异步 load](../service/load.md) 已接纳，输出 loadId 及 Session，不隐式等待完成或自动重试。`--tools-json` 与 `--mcp-servers-json` 只传递调用者的显式输入。session get 查询 status.historyLoad，区分原生验证/穷尽、本地完成、失败和取消。--timeout 只限制请求等待；Ctrl-C 不自动取消已接纳回放，取消用 cancel-load 和原 loadId。session history 仍只读已提交记录，watch 只观察订阅之后同一 Broadcast 的事件。

## 主 Session 配置

session create/load 增加可选 `--model VALUE` 与 `--effort VALUE`，映射到初始 config，
非空值原样传递，显式空字符串按 SDK 省略；非法 UTF-8/NUL 在请求前拒绝。
load 保存本次显式值。resume 使用持久的初始 model 和 effort。
Runtime 不增加 model/effort 默认值。

`session set-config TARGET --id model|effort|title --value VALUE` 使用既有 TARGET 寻址；
此处 --id 是配置项 ID。value 非空，逐项直接转发，JSON 输出 ConfigUpdated，失败非零退出。
成功输出持久 Session 与接受/持久证据，失败在 error.data.receipt 保留已有证据。请求不自动重发。配置生效与恢复见[配置合同](../runtime/session-config.md)。
