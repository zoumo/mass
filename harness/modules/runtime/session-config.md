---
type: Contract
title: Session 配置选项
description: 主 Session 初始配置、在线单项更新与 ACP 配置观察。
status: stable
generated:
  by: "codex/group/coder"
  at: "2027-01-02T01:33:00+08:00"
sources:
- id: acp
  resource: https://agentclientprotocol.com/protocol/v1/session-config-options
  title: ACP 当前配置选项
---

# Session 配置选项

本页规定主 Session 初始与在线单项配置，并描述 Agent 暴露的 ACP `configOptions` 及其更新快照。本页不描述 Runtime
`tools` 与 `mcpServers` 默认值。后者的归属和合并规则见
[Runtime Session 默认配置](session-defaults.md)。

[MASS 配置声明](session-config.tsp)规定初始配置、单项变更与回执。SDK 提供的 `session.config_option_update` 是当前选项的完整快照；MASS 保留分组、选项和展示顺序，空数组清空先前列表。选项的字段、可选性和类型见 [SDK ConfigOption](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/events.tsp)。

任意 ACP setConfigOption 与 JSON Patch 不属于公共写入能力。RuntimeSpec 全量 update 与主 Session 配置是不同操作，不能相互替代。

## 初始配置与恢复

RuntimeSessionSpec 及 SessionSpec 可提供 `config: {model?, effort?, permissionPreset?}`；导入保存同一配置，等恢复时应用。
仅接受对象和字符串；省略、空对象及字段空字符串按 SDK 省略，null、非字符串、NUL、
非法 UTF-8 或不能编码的值在任何原生副作用前拒绝。model 和 effort 原样传入
SDK Open/Resume 的 Config。非空权限预设仅接受 `manualReview`、`autoReview` 和 `fullAccess`，
原样传入 SDK Open/Resume 的 PermissionPreset。创建时按 [Runtime 默认配置](session-defaults.md#permissionpreset)
解析预设。Session 和 Runtime 都省略时，Service 将预设留空。SDK Open/Resume 使用自身默认值 `fullAccess` 处理省略的预设。

Session spec 保存初始配置，包括创建时继承的 Runtime 预设。resume 重新请求保存的初始值。
import 保存本次显式值，直到独立 resume 才向原生会话应用。可变配置不属于恢复身份；
由 SDK 按持久 ID 和 cwd 恢复，返回的原生 ID 必须匹配。旧 spec 省略 config 保持可读，
不迁移个人运行数据。初始配置不是当前生效值快照。

## 运行时单项更新

SessionService.setSessionConfig 一次只设置一项。ConfigChange 的 id 为 `model`、`effort` 或 `title`。value 必须非空、UTF-8 有效且不含 NUL。保留原生字面值的大小写和空白，`default` 也只是字面值。model 和 effort 通过 `RuntimeSession.setConfig` 交给原 Session 的配置接口，title 通过 `RuntimeSession.setTitle` 写入。
重复值仍派发。原生未实现或当前运行不支持时返回 `unsupported`；结构化 `AgentSDK.Capabilities` 不额外虚构配置项，以实际调用结果为准。
接口存在不保证每次原生更新可用；Codex experimental API 限制及 Claude effort 处理由 SDK 负责。
title 能力缺失或明确不支持时静默跳过，不写 annotation；其他失败保持对应错误。

setter 仅作用于当前主 Session 运行。原生接受 model 或 effort 后，Service 将其写入
`spec.config`，只在持久值实际改变时递增 generation。原生接受 title 后，Service 写入
`metadata.annotations["session.title"]`，不递增 generation。写入使用原资源的
resourceVersion 条件更新，不修改 appliedGeneration。后续 resume 请求已保存的
model 和 effort。成功只表示原生接受和持久结算，不承诺当前 turn 切换。不从文本、耗时或
ACK 推断生效，不制造配置事件或完整目录。ACP 完整观察仅在 SDK 提供完整原生观察时
继续转发。

Service 接纳时一次解析持久身份，固定 runBinding、Runtime、Session/source，并承担原运行在途责任。
仅当前有效在线运行可派发，准入沿用 prompt（包括首次状态观察前已验证 live 绑定的例外）。
offline、detached unknown、opening、closing、旧版未完成加载及 Runtime stop 栅栏拒绝；不隐式 start/resume。
active/running/requires_action 无需 idle。close/stop 封闭新更新；已接纳更新仍归原运行，
旧响应不能改写后来运行。网络调用不持有全局锁；取消调用者 context 不证明未执行。

同一 Session 的原生派发与持久结算串行，不跨 Session 建立全局队列，也不与 prompt/cancel/answer
隐式排序。不等待 idle、不重启、不自动重试、不增加 submission binding。没有多项原子性；
需要先 model 后 effort 再 prompt 的调用者逐次等待回执。

## 接受证据与失败

ConfigReceipt 包含原请求 change、AcceptanceEvidence 和持久状态。只有原生明确接受后才写：
model/effort 写 spec.config，实际改变时递增 generation；title 写 `session.title`，不改变 generation。
重复值仍派发，持久记录无变化时返回 persistence=unchanged。title 不支持时返回
persistence=not_attempted 与 skipped=unsupported，不报业务错误。原生接受后持久化失败或结果未知时
返回错误并保留接受证据，不重发原生调用。
确认未发出时 sent=false；本次请求的匹配原生拒绝证明已发出且未接受。完整写出但没有可确认响应时
sent=true，nativeAccepted 缺失；部分写出或证据不能归属本次请求时 sent 缺失。错误分类和本地入队本身都不证明完整写出。
标题能力缺失不派发；若原生通过匹配响应告知不支持，保留完整写出证据，但不填接纳结论。
Go 调用者同时取得回执和错误。公开消息使用 [JSON-RPC 错误模型](../../bindings/jsonrpc.md#错误模型)。

| 观察到的结果 | 业务错误 |
| --- | --- |
| 参数无效、能力不支持 | 分别为 `invalid_argument`、`unsupported` |
| 无有效运行、关闭栅栏或原生前置条件失败 | `conflict` |
| 原生明确拒绝 | 保留 `native_rejected` 及其原因 |
| 已确定未写入且等待超时 | `deadline_exceeded` |
| 已派发但结果未知 | `outcome_unknown` |

远端没有收到可验证响应时保留未知结果，不自动重发或将其归为可重试的 unavailable。

## 原生能力

Runtime 把初始 model、effort 和权限预设交给原生打开或恢复操作。在线更新按请求项派发给对应原生能力。各 provider 的映射和限制见 [SDK Session 配置](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/session-options.md)。Claude CLI 版本门槛和恢复时的身份核对由 [SDK Claude 合同](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/claude/design.md#身份确认)规定。

## 实时原文开关

`SessionSpec.disableNativeEvents` 设为 `true` 时关闭实时原文。省略或 `false` 时透传 SDK 的全部实时原文，沿用 SDK 的类型与顺序。Service 保存该值并在恢复和运行时重建时传入 SDK。该开关在建立附着时确定。[实时事件](events.md)
