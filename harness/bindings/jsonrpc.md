---
type: Contract
title: JSON-RPC 业务协议
description: MASS 的 JSON-RPC 2.0 消息、方法、错误、实时订阅与业务生命周期映射。
status: draft
sources:
  - id: direction
    resource: 项目负责人在 2026-11-12 确定仅使用 WebSocket、JSON-RPC 2.0，要求更新设计并选择 sourcegraph/jsonrpc2
    title: 统一协议与服务实例
  - id: jsonrpc
    resource: https://www.jsonrpc.org/specification
    title: JSON-RPC 2.0 Specification
generated:
  by: "codex/group/coder"
  at: "2027-01-01T21:34:41+08:00"
---

# JSON-RPC 业务协议

独立 massd 使用 [WebSocket](websocket.md)。内嵌部署中，Core 在同一进程内建立连接。普通调用共享一条连接，每次订阅单独建立连接。每条连接执行相同的消息校验、初始化和 RPC 分发。连接写入受期限约束，关闭一条订阅连接只结束该观察。结束客户端等待不取消 Service 已接纳的工作。

## 职责与范围

业务方法统一采用 JSON-RPC 2.0。客户端连接明确的 MASS 实例。Go 客户端复用同一方法集和消息校验。本页的消息规则和绑定字段作为合同草案维护。[^direction]

Service 仍拥有资源、当前运行、操作接纳与结算、历史及事件发布。JSON-RPC 只映射调用、结果与通知；请求 ID、连接与 subscriptionId 不进入资源 spec、SessionEvent 或存储。Runtime 能力、按需启动、close、默认配置合并和恢复身份保证均沿用业务合同。

输入 cwd 按 Agent 运行环境解释；配置与资源只返回秘密引用。进程内 Handler 管理不作为远程方法暴露。协议不能直接访问 Store 或 RuntimeCore 形成第二条业务路径。

## 基础规则

采用 JSON-RPC **2.0** 的请求、响应和通知信封，所有消息带 `"jsonrpc":"2.0"`。MASS 应用协议版本为 `"6"`。

- 每条传输消息只承载一个 JSON 对象，不支持 batch；数组整体返回 Invalid Request，不执行其中任何元素。
- 客户端业务调用必须带 `id`；接受字符串或 0 至 9007199254740991 的整数，拒绝 null、负数和小数。SDK 生成不重复的非空字符串 ID。同一连接内调用者不复用 ID；服务端发现同一在途 ID 被重复提交时关闭该连接，避免关联歧义。ID 不是幂等键。
- `params` 为对象；零参数方法允许省略或 `{}`，不接受位置数组或 `null`。
- 成功在 `result` 内直接放业务值；无返回值使用 `null`。顶层操作失败用 `error`，不返回业务结果；操作已成但子操作失败时，按方法的结果类型携带子操作错误。
- 字段使用 camelCase。日期、内容块、开放值、缺失与 null 的语义沿用业务类型。
- 拒绝重复 JSON 键、非法 UTF-8、转义的孤立 UTF-16 代理项、非有限数值、固定结构的未知字段和只读字段写入。明确开放的 config、answer、`_meta` 仍允许合同规定的 JSON 值。
- 服务端发送 `session/event` 前可归一化原生 JSON 对象中的重复键和孤立 UTF-16 代理项。业务事件附带的原文与独立原生事件均保留未知字段、显式 null、数组顺序、大整数精度和有效 Unicode，不保证对象成员顺序或转义拼写。每次收到的原生事件都按序交付，归一化不得丢弃事件或中断订阅。整条通知遵守同一套校验规则。
- 不静默字符串化语言对象、丢字段或损失大整数精度。没有无损 JSON 表示时明确失败。
- 不接受客户端通知作为业务命令。结构合法但没有 ID 的通知不执行、不回复，只记录脱敏诊断；不能因它没有响应而让副作用悄悄发生。
- 服务端仅发响应和已定义的通知。
- 畸形信封使用标准协议错误。正常运行中，合法但未知的方法返回 Method not found，不映射为业务 unsupported。

本页基于 JSON-RPC 2.0，明确采用单消息、命名参数和上述 ID 范围的应用约束；不宣称 batch、null/负数/小数 ID 或任意 JSON-RPC 客户端的完整兼容。客户端业务方法必须请求回执，通知形式不接纳业务副作用；服务端事件使用标准 notification。Go 调用与错误处理见 [Go JSON-RPC 绑定](go-jsonrpc.md)。[^jsonrpc]

## 初始化与版本

每条新连接首先调用 `initialize`，只用一次请求/响应，不另加 initialized 通知或协议 Session 资源。`protocolVersion` 专指 MASS 应用协议版本；JSON-RPC 版本固定由顶层 `jsonrpc` 表达，两者分别校验。

```json
{
  "jsonrpc": "2.0",
  "id": "1",
  "method": "initialize",
  "params": {
    "protocolVersion": "6",
    "clientInfo": {"name": "massctl", "version": "example"}
  }
}
```

```json
{
  "jsonrpc": "2.0",
  "id": "1",
  "result": {
    "protocolVersion": "6",
    "serverInfo": {"name": "mass", "version": "example"}
  }
}
```

- `protocolVersion` 必填；clientInfo 可选，提供时 name/version 必填。serverInfo 必填。
- 两端只接受精确字符串 `"6"`。服务器拒绝其他版本，不执行业务，返回 `-32001` 与 `unsupported_protocol_version` 后关闭连接。客户端不接受其他版本的成功响应，不降级或重发业务。
- 未初始化的业务请求返回协议错误，不调用 Service。重复 initialize 返回协议错误，不重置连接或已有订阅。
- 初始化成功响应必须先完成本地发送排序，连接才允许业务派发。客户端必须等到成功响应后再发业务请求，不流水发送初始化和业务。
- initialize 不创建 Session、不启动 Runtime、不补历史。成功只证明协议入口已就绪。
- v6 必选方法集固定且必须完整实现；[可选扩展](#v6-可选扩展)不参与版本协商。Runtime 和 Session 状态使用 SDK 的结构化 `capabilities`。建立快照后可以返回 `{}`。
- Runtime spec 的 `tools` 提供默认工具选项。Session spec 和 `session/load` 的 `tools` 提供显式覆盖。Session 在附着成功后提供 `effectiveTools`，同时返回 `elicitation` 和 `restrictLocal` 两个布尔字段。
- 破坏性协议变更升级 protocolVersion；软件版本、业务合同版本与原生 Agent 版本不能替代它。v6 不接受 v5 的 resume/handoff 参数或结果形状；先升级通信两端，不尝试兼容重投。

初始化是额外的一次往返，用于客户端与独立升级的 massd 在业务副作用发生前确认协议兼容。

## 方法与寻址

除 `initialize` 外，业务请求和服务端通知的 `method` 均采用 `resource/action`，区分大小写。初始化成功后，使用点号分隔的业务请求返回 `-32601`（Method not found）。

下表列出 v6 必选方法。准确声明见 [JSON-RPC TypeSpec](jsonrpc.tsp)，业务值引用 Service TypeSpec，`?` 表示属性可省略。create 输入应用现有 Create visibility，拒绝只读 metadata/status。

| method | params | result |
|---|---|---|
| `runtime/create` | `{input: RuntimeCreate}` | Runtime |
| `runtime/get` | `{runtimeRef: string}` | Runtime |
| `runtime/list` | `{query?: RuntimeQuery}` | Runtime[] |
| `runtime/update` | `{runtimeRef: string, spec: RuntimeSpec}` | Runtime |
| `runtime/start` | `{runtimeRef: string}` | Runtime |
| `runtime/stop` | `{runtimeRef: string}` | Runtime |
| `runtime/delete` | `{runtimeRef: string}` | null |
| `session/create` | `{input: SessionCreate}` | SessionCreated |
| `session/get` | `{session: SessionRef}` | Session |
| `session/list` | `{query?: SessionQuery}` | Page&lt;Session&gt; |
| `session/archive` | `{session: SessionRef, force?: boolean}` | Session |
| `session/unarchive` | `{session: SessionRef}` | Session |
| `session/resume` | `{session: SessionRef, prompt?: SessionInput, systemPrompt?: string, credentialRotation?: CredentialRotation}` | SessionTransition |
| `session/handoff` | `{session: SessionRef, target: SessionHandoffTarget, withoutHistory?: boolean, prompt?: SessionInput}` | SessionTransition |
| `session/close` | `{session: SessionRef, precondition?: SessionClosePrecondition}` | Session |
| `session/inject` | `{session: SessionRef, input: SessionInput}` | InjectReceipt |
| `session/prompt` | `{session: SessionRef, input: SessionInput}` | InputReceipt |
| `session/answer` | `{session: SessionRef, interaction: InteractionRef, answer: InteractionAnswer}` | InteractionReceipt |
| `session/setConfig` | `{session: SessionRef, change: ConfigChange}` | ConfigUpdated |
| `session/cancel` | `{session: SessionRef}` | 成功返回 CancelReceipt，业务失败在 `error.data.receipt` 保留 `acceptance`。仅 `sent: false` 证明未发送，缺失的证据表示未知。控制确认不代表工作结束。 |
| `session/history` | `{session: SessionRef, query?: HistoryQuery}` | HistoryPage |
| `session/load` | `{input: SessionLoad}` | SessionLoadAccepted |
| `session/cancelLoad` | `{session: SessionRef, loadId: string}` | HistoryLoadStatus |
| `session/subscribe` | `{session: SessionRef, pendingInteractions?: boolean}` | `{subscriptionId: string}` |
| `session/unsubscribe` | `{subscriptionId: string}` | null |

`SessionRef` 直接使用已有互斥联合：

- `{sessionId: "62d289d3-3bf8-49a7-ad55-8b00cc0f0f24"}`（S，与 `metadata.uid` 相等）；
- `{namespace: "demo", name: "review"}`。

不提供 nameOrID 字段，不根据 UUID 外形猜测、不自动改用名称。ID 和 interaction 作为原始 JSON 字符串传输。仅 `session/load` 请求的 `input.sessionId` 是待导入的原生 ID；结果仍用 S 寻址，原生 ID 在 `status.nativeId`。

`session/answer` 的 answer 属性必填，但值可以为 null；缺失和显式 null 不等价。分页保持 `SessionQuery.page` 和 `HistoryQuery` 的原始嵌套，不复制 HTTP query 的平铺规则。`session/history` 将 `order` 放在 `query` 内。字段只能省略或取 `"asc"`、`"desc"`。历史响应遵循[统一历史查询](../modules/service/history.md#统一历史查询)。

`session/list` 默认排除已归档会话。`query.archive` 可为 `exclude`、`only` 或 `all`，与 namespace、runtimeRef 和 state 取交集。翻页沿用有效筛选条件并传入 `query.page.after`。`session/get` 仍按 SessionRef 查找已归档会话。归档与取消归档返回包含最新 `spec.archived` 值的 Session 快照。创建请求携带 `input.spec.archived` 时返回参数错误，即使值为 false。操作语义见 [Session 归档](../modules/service/session.md#session-归档)。

runtime/update 仍完整替换 spec；create/resume/load 使用 Runtime Session 默认配置合并规则。create 与 load 的显式 `config` 保存在 Session spec。create 仅在 S 及本次绑定已提交后发送显式输入；仍使用 `initialInputReceipt` 与 `initialInputError`。对已登记的输入 ID，[输入重试](../modules/service/session.md#输入身份与证据)只读返回原证据或冲突。session/load 的结果只表示接纳，后续查询 status.historyLoad。

`runtime/create`、`session/create` 和 `session/load` 接受 `input.metadata.annotations` 与 `input.metadata.labels` 中的字符串值。启动后没有通用 metadata 更新。标题修改使用 `session/setConfig` 的 `title` 项。参见 [Session annotation 合同](../modules/service/session.md#session-annotation-与标题)。

`session/create` 的 `input.spec.disableNativeEvents` 和 `session/load` 的 `input.disableNativeEvents` 均可省略。提供时须使用该字段名和布尔值。其他大小写写法（包括与正名同时出现）和 `null` 返回 `-32602`。重复 JSON 键按[基础规则](#基础规则)返回 `-32600`。

`session/resume` 的 `credentialRotation` 仅适用于按 sessionId 发起的[离线凭据轮换](../modules/service/session.md#离线凭据轮换)，与 `systemPrompt` 和 `prompt` 互斥。恢复成功按[归档规则](../modules/service/session.md#session-归档)恢复可见性。

`session/resume` 和 `session/handoff` 的 `prompt.inputId` 可省略，由服务端分配。显式提供时必须符合 [InputId](../shared/models.tsp)；`null`、空串等不合法值返回 `-32602`，不恢复、不切换、不派发。

```json
{"jsonrpc":"2.0","id":"restore","method":"session/resume","params":{"session":{"namespace":"demo","name":"review"},"prompt":{"content":[{"type":"text","text":"继续"}]}}}
```

`session/handoff` 的 `target` 包含 `runtimeRef` 和可选的非 null 字面字符串 `model`、`effort`。服务端读取并复核路由及代次；调用方不发送 generation，也不用先 get。参见[交接合同](../modules/service/session.md#session-handoff)。

```json
{"jsonrpc":"2.0","id":"switch","method":"session/handoff","params":{"session":{"namespace":"demo","name":"review"},"target":{"runtimeRef":"codex","model":"MODEL_ID","effort":"high"},"prompt":{"inputId":"continue-1","content":[{"type":"text","text":"继续"}]}}}
```

`session/archive`、`session/resume` 和 `session/handoff` 的嵌套固定字段区分大小写。未知或错误大小写的字段、旧版 `input` 包装均返回 `-32602`，在任何业务副作用之前拒绝。可选 prompt 必须为非 null 对象；`force` 和 `withoutHistory` 只能省略或为布尔值，默认 false。

两种操作成功均返回 `{session, promptReceipt?, promptError?, warnings?}`。session 是完整快照；恢复成功可先于首次在线观察，交接快照不保证该路由仍是当前。省略 prompt 不发问，省略两项输入字段。输入 ID 省略时由服务端分配，随可用回执返回；若需要在丢失响应时查询或做显式去重，首次请求就提供固定 ID。

例如交接和输入均已接纳，但没有可转交的历史：

```json
{
  "jsonrpc": "2.0",
  "id": "switch",
  "result": {
    "session": {
      "metadata": {
        "namespace": "demo", "name": "review", "uid": "f17e521b-ad65-4042-b947-4a8d326067a3",
        "createdAt": "2026-12-31T00:00:00Z", "generation": 2, "resourceVersion": "version-2"
      },
      "spec": {"runtimeRef": "codex", "cwd": "/work", "archived": false, "config": {"model": "MODEL_ID", "effort": "high"}},
      "status": {"sessionId": "f17e521b-ad65-4042-b947-4a8d326067a3", "nativeId": "target-native", "state": "unknown", "appliedGeneration": 2, "runtimeGeneration": 1}
    },
    "promptReceipt": {"inputId": "continue-1", "submission": "target-turn", "result": "applied", "acceptance": {"sent": true}},
    "warnings": [{"code": "history_unavailable", "message": "Continuation history is unavailable"}]
  }
}
```

切换或恢复本身失败走 `-32000`，`error.data` 为 OperationError，不发送 prompt。已经成功后，输入失败或结果未知用 `result.promptError`，保留已有 `promptReceipt`，不撤销操作。例如已发送但效果未确认时，可返回 `promptReceipt: {inputId, submission, acceptance: {sent: true}}` 与 `promptError.code: "outcome_unknown"`。未知的证据字段省略。历史缺失或源端清理未确认以带 code、message 的 warnings 返回，不阻止首问。调用方不能把断线、超时或缺少确认的回执视为未派发；先查询当前指向和输入证据，不自动重发。

`session/close` 的 `precondition.resourceVersion` 可选。省略时保持既有调用与结果；提供时 Service 在取得同一 Session 操作顺序后核对最新持久版本。身份或版本不符返回 `conflict/session_resource_version_conflict`，不建立关闭栅栏，也不关闭已被重新接管的 Session。

所有方法保留 [RuntimeService](../modules/service/runtime-service.tsp) 和 [SessionService](../modules/service/session-service.tsp) 的前置条件、成功保证和错误。`session/setConfig` 在原生接受后持久化 model/effort 到 spec 或 title 到 annotation，成功返回持久 Session 和分阶段 receipt；失败在 error.data.receipt 保留已有证据。新协议不新增 Session 删除或任意事件注入。

## v7 Session 身份

[SessionIdentityMethods](jsonrpc-session-v7.tsp) 定义 v7 的身份与生命周期方法。命名参数对象使用固定键，拒绝重复、未知键、旧别名、混合引用与显式空引用。创建不接受 `spec.archived`。读取、关闭、归档、取消归档统一使用 `sessionRef`；关闭可带 `precondition.resourceVersion`，归档可带 `force`。成功时直接返回 Session。

Session 的 `spec.runtimeRef` 与 `status.agent.runtimeRef` 为 `{name}`。当前原生 ID 在 `status.agent.sessionId`，未知时省略。公共 Session 不暴露 UID、`status.sessionId`、`status.nativeId` 或私有恢复记录。两种引用的解析和永久名称规则见 [Session v7 身份](../modules/service/session.md#v7-session-身份与永久名称)。本节的字段定义不改变本文 v6 方法和握手合同。

## v7 创建与恢复

`session/create` 接受 `{metadata, spec}`，`session/resume` 接受 `{sessionRef, systemPrompt?, credentialRotation?}`。二者成功结果均直接为 Session，不含子操作错误或输入回执。旧的 `initialInput`、`prompt`、`input` 包装和其他未知键在业务准入前拒绝。可选参数不得显式为 null。

普通恢复不重复打开有效的在线附着，离线恢复接回原生 ID。`systemPrompt` 只在打开新附着时生效；省略沿用保存值，空串清空本次附加指令。`credentialRotation` 必须按永久名称调用，且不允许同时提供 `systemPrompt`。轮换参数为 `{resourceVersion, previousPath, previous, next}`，不接收 `sessionUid`。见[离线凭据轮换](../modules/service/session.md#离线凭据轮换)。

创建和恢复只管理生命周期，正常就绪为 `idle`，不伪造状态或派发任何输入。需要发问的调用者从同一就绪快照构造[独立 Prompt](#v7-独立-prompt)的永久名称和原生目标前置条件。第二次调用失败或结果未知不得重做生命周期；重试只处理 Prompt，并保留原 ID 和目标前置条件。

## v7 交接

`session/handoff` 接收 `{sessionRef, target}`，其中 `target` 为 `{runtimeRef: {name}, model?, effort?}`。固定字段精确匹配；拒绝旧版 `session`、`prompt`、`withoutHistory` 或字符串 Runtime 引用。成功结果为 `{session, warnings?}`，`session.status.agent` 是已提交的新目标，不含内部 UID、输入回执或子操作错误。

每次交接均新建原生会话且不发送业务输入。旧 ID 在原子换绑后不再定位原 Session；后续发问从返回快照取永久名称与预期原生目标，按独立 Prompt 调用。背景、告警和旧 ID 释放规则见 [v7 Session 交接](../modules/service/session.md#v7-session-交接)。本绑定不改变 v6 握手。

## v7 同步导入

[SessionIdentityMethods](jsonrpc-session-v7.tsp) 的 `session/import` 直接接收 `{metadata, spec, sessionId}`。metadata、spec 的字段与 v7 create 相同，`sessionId` 是唯一待导入的原生 ID。固定键规则与创建一致；不接受 `input`、`prompt`、`archived`、`loadId` 或旧参数包装。

成功直接返回状态为 `offline` 的 Session，`status.agent.sessionId` 为请求的原生 ID。历史已可查询；事件 envelope 保留当前绑定对应的 Agent 来源，`_meta.nativeImport` 记录原生记录 ID、父记录 ID（未知为空串）和从零起的事件块坐标。导入不带 v6 的 `replay.loadId`、`historyLoad` 或进度接口。失败通过 `error.data` 返回，未证实提交或清理时使用 `outcome_unknown/import_unconfirmed`。无响应先按名称或原生 ID 核对状态，不自动重试。完整生命周期见[同步导入](../modules/service/import.md)。此方法定义不启用 v7 握手，不改变 v6 load。

## v7 独立 Prompt

[PromptMethods](jsonrpc-session-v7.tsp) 的 `session/prompt` 直接接收 `{sessionRef, content, promptId?, purpose?, precondition?}`。只接受上节的两种互斥引用；不接受 v6 的 `session` 或 `input` 包装。内容为非空有序内容块数组。省略 `promptId` 时分配新 ID；显式 ID 必须满足 `[A-Za-z0-9_-]{1,128}`。省略 `purpose` 时为 `user`；显式值须为 `user`、`internal`、`command` 或 `context`。固定参数及前置条件不接受显式 null、空值、未知键或大小写变体；无效 wire 形状在准入前返回 Invalid params。

`precondition` 从同一快照取得，提供时须完整包含 `{namespace, name, agent: {runtimeRef: {name}, sessionId}}`。两种寻址形式都先解析 Session，再同时核对永久名称和当前原生目标；前置条件不是备用引用。值不匹配时返回 `conflict/prompt_precondition_failed`。省略前置条件时仍固定本次解析的路由，不能转投并发换入的目标。

成功直接返回 `result: {promptId, evidence, submission?}`。已取得回执的确定失败或结果未知走 `error.data: {code, reason, message, receipt}`，其中 `receipt` 与成功结构相同。回执不含 outcome、result、内嵌 error 或 nativeRecorded。仅保留已知的原生提交 ID，未知时省略。

`evidence.sent` 表示完整写出，`evidence.accepted` 表示明确接纳，均必填，各自为 `yes`、`no` 或 `unknown`。已知未完整写出或明确不接纳用对应的 `no`；不能以写出证据推断接纳，也不能把未知当拒绝。断线、超时或没有响应不证明未派发。

不提供 `session/inputEvidence`、`session/promptEvidence` 或等价查询；旧查询返回方法不存在。恢复方可用原 ID 再调用 prompt，遵守[去重与恢复规则](../modules/service/session.md#v7-prompt-去重与恢复)；没有记录时允许产生额外输入。握手版本留待统一切换。

## v7 Session 操作回执

[SessionReceiptMethods](jsonrpc-session-v7.tsp) 复用上节的三态 `DispatchEvidence`。四个方法均使用 `sessionRef`，固定字段拒绝重复、未知键及大小写变体，不接受旧 `session` 包装。

| 方法 | params | 成功 result |
|---|---|---|
| `session/inject` | `{sessionRef, content}` | `{evidence}` |
| `session/answer` | `{sessionRef, interaction, answer}` | `{interaction, evidence}` |
| `session/cancel` | `{sessionRef}` | `{result, evidence}` |
| `session/setConfig` | `{sessionRef, change}` | `{session, receipt: {change, evidence, persistence, skipped?}}` |

Inject 仅在当前附着上追加上下文，不允许用 prompt 回退，也不接受提交 ID、purpose 或输入包装。Answer 的 `answer` 必须提供，可以是 JSON null；只允许回答原附着的有效待决交互。原生协议若只有单向写入，完整写出足以返回提交成功，但 `accepted` 仍为 `unknown`，不保证原生应用或完成。

Cancel 的 `noActiveWork` 表示当次未选到活动工作；`controlAcknowledged` 只确认中断控制，不确认工作结束。未获得这两种结论时不得报告无活动工作。配置按[在线配置合同](../modules/runtime/session-config.md)将原生接纳与持久化分开；失败仅返回配置回执，不返回 Session 快照。明确不支持标题时仍可跳过且不持久化。

业务错误使用 `error.data.code`，未确认的结果用 `outcome_unknown`。同一操作已取得的回执随 `error.data.receipt` 返回，回执无 `outcome`、内嵌 `error` 或 `nativeRecorded`。原生端已接纳但持久化失败时保留原证据。缺失或不能归属到本次操作的证据用 `unknown`，不得从成功分支、相邻控制帧或错误类别推断写出。没有可信响应不得补造回执或自动重试。此合同不改变 v6 握手或当前分发。

## v6 可选扩展

| method | params | result |
|---|---|---|
| `runtime/listModels` | `{runtimeRef: string, refresh?: boolean}` | RuntimeModelCatalog |

该方法沿用 Runtime 寻址、认证和业务错误映射。省略 `refresh` 等同 `false`；`null` 或非布尔值返回 `-32602`。调用可能启动 Runtime，详见 [Service 模型发现合同](../modules/service/design.md#runtime-模型发现)。

未实现扩展的 v6 服务端返回 `-32601`（Method not found），不启动 Runtime。已实现的服务端用 `result.status` 报告 `available`、`unsupported` 或 `unavailable`，仅 `available` 带 `models`（可以是 `[]`）。客户端不把协议错误误判为业务 `unsupported`；扩展缺失仍可使用必选方法和手动模型配置。其他版本握手失败不属于扩展缺失。

## v7 Runtime 绑定

[TypeSpec](runtime-v7.tsp) 定义尚未启用的 v7 Runtime 请求，不改变现行 v6 握手、方法集或参数。

| method | params | result |
|---|---|---|
| `runtime/create` | `{metadata, spec}` | Runtime |
| `runtime/get`、`runtime/start`、`runtime/stop` | `{runtimeRef}` | Runtime |
| `runtime/update` | `{runtimeRef, spec}` | Runtime |
| `runtime/delete` | `{runtimeRef}` | null |
| `runtime/list` | `{query?, page?}` | `{items, next?}` |
| `runtime/listModels` | `{runtimeRef, refresh?}` | RuntimeModelCatalog |

`runtimeRef` 必须是仅包含非空名称的 `{name}`，不接受字符串简写。create 的 `metadata` 和 `spec` 直接位于 `params`，不接受 `input` 包装或只读字段。create 和 update 均要求完整 spec（包括 `type` 和非 null 的 `config`）；update 替换整个 spec，不是合并。仍有持久 Session 引用（含归档）时不能删除。模型查询的 `refresh` 省略时为 `false`，显式 `null` 无效；`unsupported` 不等于 `available` 加空 `models`。业务条件沿用 [RuntimeService](../modules/service/runtime-service.tsp)。

固定结构的键精确区分大小写，拒绝未知键、大小写变体及正名与变体混用，且不受键顺序影响。例如同时使用 `runtimeRef` 与 `runtimeref` 返回 Invalid params（`-32602`）。任何对象内重复的 JSON 键（含开放配置）按信封校验返回 Invalid Request（`-32600`）；两类错误均在业务派发前返回，不触发驱动或修改资源。允许的动态配置键保留大小写和数值精度，再按 Runtime 类型校验；不能无损处理时明确失败。

## v7 列表、历史与订阅

[观察方法与通知](jsonrpc-observe-v7.tsp)和 [Runtime 列表](runtime-v7.tsp)沿用 v7 固定键规则，不改变现行 v6 握手或报文。

| method | params | result |
|---|---|---|
| `runtime/list` | `{query?, page?}` | `{items, next?}` |
| `session/list` | `{query?, page?}` | `{items, next?}` |
| `session/history` | `{sessionRef, query?, page?}` | `{events, next?, syncedEventId, resumeAfter?}` |
| `session/subscribe` | `{sessionRef, pendingInteractions?}` | `{subscriptionId}` |
| `session/unsubscribe` | `{subscriptionId}` | null |

列表按 Runtime 名称或 Session 的 (namespace, name) 升序分页。Runtime 可按 type、state 精确筛选；Session 可按 namespace、`runtimeRef: {name}`、state、archive 取交集，默认排除已归档。未提交的导入占位在分页前排除。每页读取当前视图，不承诺跨页快照。

`page` 位于顶层且只接受 `after`、`limit`。省略 `limit` 等于 100；显式值须为正整数。提供 `after` 时须是当前方法返回的非空游标，续页须保留有效过滤条件，可改变 `limit`；无法验证或不匹配的游标返回 `invalid_argument`。空页返回 `items: []` 或 `events: []`，无下一页省略 `next`。

历史的 `query` 只接受 `types` 和 `order`；类型、方向、水位和正向补读遵循[历史合同](../modules/service/history.md#统一历史查询)。游标绑定稳定 Session、规范化类型集合与方向，不携带内部 UID；两种引用指向同一 Session 时可共用游标。v6 历史游标不能用于 v7。

两种 [SessionRef](#v7-session-身份) 都可订阅，包括 `pendingInteractions: true`。建立后绑定同一稳定 MASS Session，不跟随可能被其他 Session 认领的原生 ID。沿用[响应、取消与关闭顺序](#订阅与通知)，`session/event` 的事件用 `namespace`、`sessionName` 指明稳定身份，以可选的 `agent: {runtimeRef, sessionId}` 表示事实产生时的 Agent 来源；`agent.sessionId` 是原生 ID，不是 MASS UID。历史使用同一投影，既有 `replay` 独立保留；来源未知时省略 `agent`，不按当前绑定重写。

Core HTTP 投影使用 `sessionRef: {namespace, name}` 匹配历史和实时事件，不输出外层 `sessionId` 或内部 UID。可选的 `agent.sessionId` 仍只表示原始来源；控制请求另行校验当前原生目标及绑定代次。Prompt、Cancel 和 Answer 的 HTTP 错误只在取得原操作回执时附带 `receipt`，Web 保留消息和原始三态，不补造缺失证据。

## 回执、超时与重试

```json
{
  "jsonrpc": "2.0",
  "id": "3",
  "method": "session/prompt",
  "params": {
    "session": {"sessionId": "example-session"},
    "input": {"content": [{"type": "text", "text": "检查这个项目"}]}
  }
}
```

```json
{
  "jsonrpc": "2.0",
  "id": "3",
  "result": {
    "submission": "example-submission",
    "acceptance": {"sent": true}
  }
}
```

此响应只表达实际证据，不表达工作完成。原生接受和记录没有证据时保持缺失，不补 false 或 true。

客户端可以并发发送请求，响应可乱序。协议模块不能串行等待长调用完成后才读下一个请求，否则 cancel、answer、查询会被阻塞。业务顺序由 Service 建立；同一连接先发送 A 后发送 B，不承诺 A 的业务效果先于 B。依赖前一结果时必须等待响应。

本地超时或 context 取消只结束该调用的等待，不自动发 cancel、close 或重发。未发送到传输前取消可报告本地未发送；开始发送后无法证明服务端未接纳时，副作用结果按未知处理。迟到响应不触发第二次操作，ID 不复用以免错误匹配。

连接断开只撤销仍未接纳的连接工作和观察资源。已经接纳的操作由 Service 继续持有、结算；连接 context 不能直接成为业务责任的唯一存活条件。需要取消 Agent 工作必须显式 session/cancel，取消 load 必须携带原 loadId。

close 仍等待现有合同规定的结算，成功返回 offline；失败或未知保持 closing。不为追求“所有请求都立即返回”而擅自把 start/stop/create/close 改成另一套后台任务协议。

## 订阅与通知

### 建立

1. 校验连接状态并解析 SessionRef，固定持久 Session 身份。`pendingInteractions` 省略或为 `false` 时走普通订阅；显式为 `true` 时走待答交互补发订阅，仅接受 `{sessionId}` 形式的 SessionRef，非布尔或 `null` 值返回协议参数错误。
2. 普通订阅调用 `Service.subscribeEvents`；`pendingInteractions: true` 调用 `Service.subscribeChatEvents`，先登记实时订阅队列，再读取当前在线运行的待答请求候选。
3. 分配连接内唯一且不复用的 subscriptionId，登记路由。
4. 将 subscribe 成功响应排入该连接的唯一发送序列，确保该消息先于本订阅的任何补发或实时通知写出。
5. 然后才允许按序转发该订阅的补发事件与实时事件；补发订阅在每条事件发出前经 `Deliver` 核对身份、运行与交互资格并去重。

步骤 2 至 5 之间的事件保留在已有订阅队列，不增加无界准备队列。步骤 4 失败或连接已关闭时释放本次订阅，不遗留 Handler。订阅在步骤 2 后即可能终止：响应成功排队后，再发送已经发生的终止事实，不能伪造持续健康状态。

subscribe 响应就是订阅就绪证明，不再发送独立 ready 通知。客户端要观察某次输入的后续进展，应先等待 subscribe 响应，再发送 prompt。普通请求连接上的 prompt 响应与订阅连接上的事件没有跨连接到达顺序保证。

### 通知形状

| method | params | 含义 |
|---|---|---|
| `session/event` | `{subscriptionId: string, event: SessionEvent}` | 原始统一事件 |
| `subscription/closed` | `{subscriptionId: string, error?: OperationError}` | 该订阅正常或异常结束 |

通知没有 JSON-RPC id。subscriptionId 是投递路由信息，不添加到 SessionEvent 本体、不写入历史，不替代 eventId。

每个订阅按 Service 提供的顺序交付，终止通知位于已进入发送序列的该订阅事件之后。不承诺不同订阅或不同 Session 之间的全局顺序。订阅的连接映射由 [WebSocket 绑定](websocket.md#连接与订阅隔离) 定义：客户端默认每个订阅独占连接，服务端每连接最多一个活动订阅；不增加控制连接或事件连接的协议角色。

### 取消与终止

- unsubscribe 只作用于本连接登记的 ID；不存在或已结束时幂等返回 null，不查询其他连接或泄露其信息。
- 取消建立转发栅栏，停止新事件进入连接发送队列，关闭底层 Subscription，丢弃尚未转发的缓冲。
- 连接可写时，已转发的事件先发，再发唯一一次 subscription/closed，最后返回 unsubscribe 成功响应。客户端收到成功响应后不会再收到该订阅事件。
- 并发主动取消和自然终止共享一个终止结算；已确定的错误不能被主动取消覆盖。重复取消不再发送 closed。
- cancel、Session close、idle 或 Runtime 停止不直接销毁健康订阅，仍遵守现有 Broadcast 生命周期。
- 连接断开时释放全部订阅；缺少明确 closed 就遇到 EOF 的活动订阅按异常结束处理。服务端不承诺断网后还能交付错误通知。

### 历史与恢复

新连接重新 initialize，再按需建立新订阅。协议不自动恢复订阅，不补发断线通知，不缓存或重发输入。历史查询只返回已提交事实，仍不保证历史分页与实时流无缝衔接。

交互继续采用既有 SessionEvent 加 session/answer，不增加反向 RPC。多个客户端看到同一交互时，由 Service 与 RuntimeSession 依据原交互身份校验回答，不在连接层引入独占“控制客户端”。当控制聊天显式传入 `pendingInteractions: true` 时，服务端仅针对该订阅在成功响应后补发当前附着内仍可回答的原 `session.interaction_requested`，并按原运行和 `InteractionRef` 与实时流去重；离线会话、不支持查询的 RuntimeSession、普通订阅、只读预览和历史查询均不受影响。进程重启后的交互恢复、持久历史回放权限动作及跨客户端接管仍不在本版范围。

创建时带 initialInput、以及异步 load，均可能在客户端拿到 Session 身份并建立订阅前产生事件；这些早期实时通知不能保证收到。需要先观察再发送的客户端使用无输入创建、subscribe、prompt；已提交事实可查历史。

![MASS 会话订阅时序，涵盖首次输入、离线恢复、保留健康订阅、断线重连和在线会话的恢复限制](assets/session-events-sequence.svg)

## 背压与发送顺序

订阅在 Service 中保留自己的有界队列；传输采用单一有序写入路径和明确写入期限。实现可以直接逐条消费并等待发送，不强制为每个订阅再建一层事件搬运队列。任何新增发送队列都必须有界，网络写入不能阻塞 Service 的历史提交或其他连接。

- 单个 Subscription 溢出时异常终止该订阅，保留原错误；连接仍可写时发送 subscription/closed。
- 网络写入超时、连接缓冲耗尽或传输失败时关闭该连接。默认独立订阅连接仅使对应观察失败，不关闭普通 RPC 连接或其他订阅连接。
- 客户端每个订阅独立消费，不在公共调用响应的读循环内等待业务回调。客户端本地订阅队列溢出也须明确结束观察并释放该订阅连接。
- subscriptionId 只负责关联，网络写入成功不证明客户端业务消费成功；本版没有逐事件 ACK、消费窗口或流级调度。
- 队列容量与写入期限由组装配置明确；不在通用协议中拍定数值。底层库默认限制不能隐式改写内容块或容量合同，见 [容量原则](../adr/0001-defer-http-capacity-limits.md)。


## 错误模型

| JSON-RPC code | 用途 |
|---|---|
| -32700 | JSON 无法解析 |
| -32600 | 信封无效，或本 profile 不接受的 batch |
| -32601 | 未知 method |
| -32602 | 方法 params 形状不符合合同 |
| -32603 | 协议实现内部错误，脱敏 |
| -32000 | Service OperationError，data 原样承载业务 code/reason/message |
| -32001 | 连接协议状态错误，data.reason 为 not_initialized / already_initialized / unsupported_protocol_version |

数值 code 区分协议错误和业务错误，不给每一种业务错误另发一个数字。解析或信封错误无法可靠提取合法 ID 时响应 id 为 null；业务响应准确回显调用 ID。对合法通知不回复错误。

```json
{
  "jsonrpc": "2.0",
  "id": "3",
  "error": {
    "code": -32000,
    "message": "Operation outcome is unknown",
    "data": {
      "code": "outcome_unknown",
      "reason": "provider_result_unknown",
      "message": "Operation outcome is unknown"
    }
  }
}
```

示例 reason 仅示意，不新增具体 Service 错误分类。程序判断 data.code/reason，不解析 message。

消息可完整分帧时，普通解析/方法/参数错误不自动销毁其他业务和订阅。无法继续分帧、在途重复请求 ID、传输故障及不支持协议版本时关闭连接。客户端收到无法关联的迟到响应可忽略；收到畸形服务端消息则报告协议失败并终止连接。

业务 invalid_argument 与 JSON-RPC Invalid params 不混为一谈：前者是形状合法后 Service 的业务校验；后者是绑定层无法构造声明的入参。

所有错误都不自动证明可安全重试。outcome_unknown、连接 EOF、代理错误或仅收到部分消息均不能宣称确定未执行。维持既有显式幂等操作规则，不增加通用幂等键或 Operation 资源。

保留既有业务错误的证据要求：deadline_exceeded 仅用于已确认本次操作未派发副作用的请求截止；unavailable 表示服务、依赖或订阅当前不可用，且未产生本次副作用。已派发而无法确认结果时使用 outcome_unknown，不能将客户端等待超时直接映射为前两者。


## 传输独立性与后续 HTTP 承载

Service 的业务输入输出和 SessionEvent 不依赖 JSON-RPC 或 WebSocket。JSON-RPC 的方法、结果与错误不包含 WS connection 对象、frame、连接 ID 或关闭码；订阅标识是临时观察句柄，不是业务身份。WebSocket 路径、认证握手、连接数量、断线与心跳单独维护在传输绑定。

未来增加 HTTP 有两条可行路径：HTTP POST 承载同一 JSON-RPC 方法，通知另由 SSE/长轮询承载；或把同一 Service 方法重新映射为 REST 资源与动作，观察使用 SSE。前者可保留方法及结果模型，后者需要重新定义路由和状态码。两者都必须重新定义认证、订阅句柄归属、取消与通知顺序；不能把现有连接内 subscriptionId 直接拿到任意 HTTP 请求上使用。

传输变更不要求改写 Session 身份、持久事件或已有工作生命周期；客户端连接和临时订阅需要重建。它不是一个无需适配的运行时开关，也不承诺旧 REST 客户端直接兼容。当前只实现一种入口，不预建通用 Transport 注册框架或 HTTP 备用实现。

## 验收

通过公开协议验证 initialize、完整方法映射、两种 SessionRef、null answer、初始输入、异步 load 和只读历史；验证错误 code/reason 保留、未知结果不重试、非法通知无副作用及标准响应关联。

验证归档和取消归档接受两种 SessionRef，重复调用安全，列表支持三种归档范围，并能查询已归档会话和历史。

订阅验证响应先于首事件、跨连接事件与输入回执不承诺先后、取消后无新事件、异常终止保留原因、close/Runtime 停止不误销毁健康观察、历史与实时不伪装连续。传输隔离、认证和代理链路场景见 WebSocket 绑定。

公开 Operation 查询、通用幂等键、可靠续传、进程重启后的交互恢复与控制者选举均不属于本版能力。普通订阅不补发既有非持久交互通知；需要恢复当前附着待答交互的控制聊天订阅须显式使用 `{session: {sessionId}, pendingInteractions: true}` 并核对身份边界。

[^direction]: 本次要求先更新设计；不表示运行实现或验收已完成。
[^jsonrpc]: JSON-RPC 规定信封、请求关联、通知和错误；本页另行明确 MASS 业务 profile，不将库的限制表述为标准要求。

### Context injection

`session/inject` uses the same explicit SessionRef and SessionInput as prompt.
It appends context without requesting a model response or allocating work identity.
It never starts, steers, interrupts, queues, retries, creates or resumes a Session,
and unsupported capability never falls back to prompt. Only a current valid binding
can admit it. It shares input admission with prompt; overlapping input and unresolved
native unknown outcomes reject. Closing and offline Sessions reject before dispatch.

Success returns `{"acceptance":{...}}`. Missing, false and true evidence remain distinct;
RPC success alone does not establish native acceptance, consumption or persistence.
A service error uses code `-32000` and data `{code,reason,message,receipt:InjectReceipt}`.
The receipt preserves SDK evidence even for rejection or unknown. Protocol errors have
no receipt. Transport loss has no verifiable receipt and must remain unknown.
