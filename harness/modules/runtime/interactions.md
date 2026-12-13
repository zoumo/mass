---
type: Contract
title: Session 交互事件
description: 权限、结构化信息与外部流程的请求、回答和失效语义。
status: stable
generated:
  by: "antigravity/gemini-4-neon"
  at: "2026-12-13T18:42:00+08:00"
sources:
- id: permission
  resource: https://agentclientprotocol.com/protocol/v1/tool-calls
  title: ACP 权限选项与 selected/cancelled 回答
- id: elicitation
  resource: https://agentclientprotocol.com/protocol/v1/elicitation
  title: ACP form/url elicitation 与响应
---

# Session 交互事件

SDK 定义请求类型、选项、回答格式和原生回答权。MASS 将交互绑定到公开 Session 的当前运行，协调外部 URL 流程并向订阅者发布结算结果。[SDK 交互类型](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/values.tsp) · [交互与回答权限](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#交互与回答权限)

## 请求与结束

Runtime 保留 SDK 分配的 InteractionRef 和原请求。Service 按 Session 身份和当前运行路由回答；恢复后的运行不能使用旧请求的引用。`tools.elicitation` 控制内置提问工具。关闭后若原生仍发出内置提问请求，SDK 返回 `elicitation_tool_disabled`。MCP form 和 URL 请求由各自的原生能力决定。

MASS 的 InteractionAnswer 接受动态值。adapter 按同一运行中的原请求确定答案类型，并验证答案结构与选项范围。form 的 schema 由具体交互校验，不宣称实现了任意 JSON Schema。真实 ACP adapter 还须满足 ACP 自身的 schema 和能力协商要求。

URL 事件只提供外部流程入口，不自动打开地址。accept 只表示同意进入外部流程，不证明授权完成；后续必须由原生端的完成事实结算，凭据不通过事件或回答回传。仅支持 permission 的 Runtime 不得宣称支持 form/url。

adapter 在回答已被原生端接受、请求被取消/失效或外部流程明确完成后发出 session.interaction_closed，携带 interaction、outcome 和可选 reason。answered 结束普通 permission/form 请求；URL accept 之后仍等待原生完成，最终使用 completed。decline/cancel 也需要原生结算证据；不能因为 UI 点击或请求发出便提前关闭。没有结算证据时保留未确定责任，不重新发送或绑定新交互。 URL 完成按原运行、MCP 服务和原生流程标识关联。原生 Session 已确认释放时，仍待完成的 URL 流程以 `expired` 退出。

## 回答与竞态

调用者通过 SessionService.answerInteraction(session, interaction, answer) 回答；Runtime 校验原 Session、原运行与交互仍可回答，然后返回接受证据。事件先于调用返回也是合法时序，调用者不能依赖先 receipt 后 closed 的顺序。

并发回答在单个请求内串行接纳，至多一个回答进入原生提交；重复、过期和已结束请求明确拒绝，未知结果不能自动重发。关闭/恢复/停止不能让旧回答转发到新请求；原请求的迟到关闭只结算旧请求，不改变新运行状态。

取消工作时，ACP adapter 负责按 ACP 协议向待决权限请求提交 cancelled；公共取消接受并不意味着这些请求已完成结算。交互通知只反映原生事实，不会因某个观察者结束订阅而取消。

## 状态与交付

blocking=true 的请求阻塞当前工作，Service 维护当前交互事实与准入，异步状态 handler 将可用运行观察投影为 requires_action；元数据投影失败不阻塞该通知。可以同时存在多个待决交互，Service 只维护交互标识、原运行关联及必要控制信息，不缓存消息 delta。一个交互关闭不说明其他交互关闭，也不证明工作已重新开始或结束；需依据后续工作事实进入 running/idle。

两种交互事件均为实时控制通知，当前不写入 EventStore，也不携带答案内容或秘密。普通 `subscribeEvents`、只读预览与历史查询不补发待决请求，也不从历史重放权限动作。

`RuntimeSession.pendingInteractions` 提供当前附着待答交互的只读查询；支持该能力的 Runtime（首批为 Codex 与 Claude）调用 [SDK 待答交互查询](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#查询待答交互)读取当前附着内仍可回答的原 `session.interaction_requested` 事件（不支持该能力的 Runtime 在运行时返回不支持），供显式请求补发的控制聊天订阅在建立连接时单独补发。补发不进入共享 Broadcast 或 EventStore。当用户对刚补发的请求作答而 Relay 尚未消费到同一原实时事件时，Runtime 可基于 SDK 实时查询完成类型校验而不破坏重复引用的冲突检测，最终回答资格仍由当前运行与 SDK 校验。进程重启后的交互恢复仍不属于本合同范围。
