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

`Client.ListRuntimeModels(ctx, ref, refresh, out)` 调用 [模型目录方法](jsonrpc.md#v7-runtime-绑定)，将成功目录解入 `out`（可用 `*resource.RuntimeModelCatalog`），`refresh=false` 时省略该参数。目录不支持由业务结果状态表达，不自动重试。

两个 Go Prompt 方法使用 `runtime.PromptInput`，仅含内容与可选 ID，不接受来源。首次发送前保留 `input.WithID()` 的返回值或显式提供稳定 ID。丢回包后先核实已发生的效果、稳定名称与原生目标；没有只读输入证据方法。只有原 massd 进程仍保留匹配记录时，相同 ID 与内容的重试才去重；记录到期、被淘汰或进程重启后可能再次派发。create 本身不承诺按输入 ID 幂等。

`Client.CreateSessionV7` 与 `Client.ResumeSessionV7` 返回 `jsonrpc.SessionV7` 快照，不发送输入。`resource.SessionRef.NativeID` 对应 wire 的原生 `sessionId`，内部 `SessionID` 不能作为 v7 引用。`Client.SendPromptFromSessionV7` 仅从同一 idle 快照选择永久名称与原生目标，并调用一次 `Client.SendPromptV7`。第二步失败时只处理 Prompt，不重复生命周期操作。客户端同时返回错误与已有的 `PromptReceipt`，没有可靠证据时返回零值回执，不自动重发。

Go Service 的创建和恢复只返回 `resource.Session`。Runtime 附着也没有输入或输入回执；驱动在独立 Prompt 路径校验与提交。历史账本仍可读取既有输入事实。

`Client.HandoffSessionV7(ctx, ref, target)` 使用 `resource.SessionHandoffTarget` 选择 Runtime、模型和 effort，返回 `jsonrpc.SessionHandoffV7`（新 `Session` 快照与可选警告），不派发或自动重试。发问仍使用同一快照调用 `Client.SendPromptFromSessionV7`；按 [v7 交接](jsonrpc.md#v7-交接)处理源端释放和丢失响应。

`Client.ImportSessionV7(ctx, metadata, spec, sessionID)` 绑定 [v7 同步导入](jsonrpc.md#v7-同步导入)，返回 `jsonrpc.SessionV7` 或错误。客户端核对成功结果的名称、原生 ID、Runtime 和 offline 状态，不自动恢复或重发。丢失响应时保留结果未知，调用方用原名称或原生 ID 查询。

## 订阅与错误

客户端为每个订阅使用独立连接。订阅就绪响应先于事件通知；取消订阅时，排队事件、终止通知与回执按[订阅协议](jsonrpc.md#订阅与通知)写出。慢订阅和失败的订阅连接只结束对应观察。[Go 订阅接口](go-events.md)定义事件读取和终止原因。

解析、信封、方法、参数、业务拒绝和内部错误采用[错误模型](jsonrpc.md#错误模型)。Go 客户端保留 OperationError 中的业务 code、reason 和 message。序列化失败返回错误，日志仅含脱敏诊断。

[v7 Session 操作](jsonrpc.md#v7-session-操作回执)使用 `Client.InjectV7`、`AnswerV7`、`CancelV7`、`SetSessionConfigV7` 与 `SessionRefV7`。成功结果解入 `out`；业务错误附带回执时，`errors.As` 可取得 `*client.ReceiptError`，其 `Receipt` 为对应的回执指针（配置失败只含 `*jsonrpc.ConfigReceipt`）。仍可从错误链提取 `*runtime.OperationError`。丢失响应时不填回执，不从 `out` 的零值推断派发事实。所有连接只使用 v7 握手。
