---
type: Contract
title: Go JSON-RPC 绑定
description: 定义 Go 调用、订阅、并发、取消与错误的可观察行为。
status: draft
generated:
  by: "codex/group/coder"
  at: "2027-01-01T21:34:41+08:00"
---

# Go JSON-RPC 绑定

客户端和服务端采用[业务协议](jsonrpc.md)与 [WebSocket 承载](websocket.md)。Go 协议适配选用 sourcegraph/jsonrpc2。业务方法的参数和返回值独立于连接对象。

## 调用与关闭

客户端按 ID 关联响应。长时间的 create 或 stop 进行期间，其他调用仍可提交 cancel、answer 或查询。连接在派发前完成初始化、在途 ID 和订阅名额校验。拒绝的请求没有业务副作用。

调用者的 context 控制接纳前检查、等待和观察。Service 管理已经接纳的工作。Call 超时或连接关闭时，调用者保留已经派发但尚未证实的结果；迟到响应不触发重试。写入超时使连接失效，并唤醒等待者。连接关闭后回收该连接所属的等待与处理任务。Client.Close 关闭客户端拥有的连接和订阅，Runtime 和 Session 继续按各自的生命周期运行。

`Client.ListRuntimeModels(ctx, ref, refresh, out)` 调用 [v6 可选扩展](jsonrpc.md#v6-可选扩展)，将成功目录解入 `out`（可用 `*resource.RuntimeModelCatalog`），`refresh=false` 时省略该参数。未实现扩展时的 `-32601` 保留为协议错误，不合成为目录状态，也不自动重试。

Go 调用者在开始请求之前保留 `input := input.WithID()` 的结果，或显式提供稳定的 `InputID`，可在丢回包时只读查询 `Client.InputEvidence`。`SendPrompt`、`CreateSessionWithInput` 要求调用者预填 ID；create 本身不承诺按输入 ID 幂等。

`Client.ResumeSessionWithOptions` 与 `Client.HandoffSession` 使用 `*resource.SessionTransition` 返回 Session 快照、可选警告和输入证据；提供 prompt 时检查 `PromptError` 与 `PromptReceipt`，无可靠回执视作结果未知。两者的 prompt 可以省略 ID，由服务端生成；如果需要按 ID 查询或安全重试，首次请求就提供固定 ID。`Client.ResumeSession` 不发问，只取 `Session`。

独立 v7 方法绑定中，`Client.CreateSessionV7` 与 `Client.ResumeSessionV7` 返回 `jsonrpc.SessionV7` 快照，不发送输入。`resource.SessionRef.NativeID` 对应 wire 的原生 `sessionId`，内部 `SessionID` 不能作为 v7 引用。`Client.SendPromptFromSessionV7` 仅从同一 idle 快照选择永久名称与原生目标，并调用一次 `Client.SendPromptV7`。可靠重试在首发前保留 `input.WithID()` 的结果和原快照，第二步失败时只处理 Prompt。客户端同时返回错误与已有的 `PromptReceipt`，没有可靠证据时返回零值回执，不自动重发。

`Client.HandoffSessionV7(ctx, ref, target)` 使用 `resource.SessionHandoffTarget` 选择 Runtime、模型和 effort，返回 `jsonrpc.SessionHandoffV7`（新 `Session` 快照与可选警告），不派发或自动重试。发问仍使用同一快照调用 `Client.SendPromptFromSessionV7`；按 [v7 交接](jsonrpc.md#v7-交接)处理源端释放和丢失响应。

`Client.ImportSessionV7(ctx, metadata, spec, sessionID)` 绑定 [v7 同步导入](jsonrpc.md#v7-同步导入)，返回 `jsonrpc.SessionV7` 或错误。客户端核对成功结果的名称、原生 ID、Runtime 和 offline 状态，不自动恢复或重发。丢失响应时保留结果未知，调用方用原名称或原生 ID 查询。

## 订阅与错误

客户端为每个订阅使用独立连接。订阅就绪响应先于事件通知；取消订阅时，排队事件、终止通知与回执按[订阅协议](jsonrpc.md#订阅与通知)写出。慢订阅和失败的订阅连接只结束对应观察。[Go 订阅接口](go-events.md)定义事件读取和终止原因。

解析、信封、方法、参数、业务拒绝和内部错误采用[错误模型](jsonrpc.md#错误模型)。Go 客户端保留 OperationError 中的业务 code、reason 和 message。序列化失败返回错误，日志仅含脱敏诊断。

`RuntimeSession.Inject` 和 `Service.Inject` 同时返回 `InjectReceipt` 和 `error`；`Client.Inject(ctx, ref, input, out)` 在返回业务错误前，将随错误交付的 receipt 解入 `out`（未返回原始回执或解码失败时将 `*out` 重置为零值）。`RuntimeSession.Cancel` 和 `Service.Cancel` 同样同时返回 `CancelReceipt` 和 `error`；`Client.Cancel(ctx, ref, out)` 在返回业务错误前，将随错误交付的 receipt（含 `acceptance`）解入 `out`。调用者应检查两者。回执只报告已观察到的派发与接纳证据，不证明工作已经结束。传输或协议错误没有回执，客户端不自动重试。

[v7 Session 操作](jsonrpc.md#v7-session-操作回执)使用 `Client.InjectV7`、`AnswerV7`、`CancelV7`、`SetSessionConfigV7` 与 `SessionRefV7`。成功结果解入 `out`；业务错误附带回执时，`errors.As` 可取得 `*client.ReceiptError`，其 `Receipt` 为对应的回执指针（配置失败只含 `*jsonrpc.ConfigReceipt`）。仍可从错误链提取 `*runtime.OperationError`。丢失响应时不填回执，不从 `out` 的零值推断派发事实。上述方法仅绑定 v7 参数与结果，不启用新的握手。
