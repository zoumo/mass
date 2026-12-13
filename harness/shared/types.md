---
type: Contract
title: 共享开放值与接受证据
description: Runtime 配置、操作引用、动态回答与接受证据的宽松合同。
status: stable
sources:
- id: direction
  resource: 项目负责人在 2026-10-20 关于其余类型暂时不限制的讨论
  title: 共享类型采用开放定义
generated:
  by: "antigravity/gemini-4-neon"
  at: "2026-12-13T18:42:00+08:00"
---

# 共享开放值与接受证据

准确声明见 [types.tsp](types.tsp)。这些类型已经给出定义，开放字段或 unknown 是有意允许动态值，不是尚未完成的占位。

| 类型 | 表示与责任 |
|---|---|
| RuntimeType | 字符串；Registry 决定支持的类型，不设置全局枚举 |
| RuntimeConfig | 封闭联合体：`{ launch?: RuntimeLaunch } \| { connect: { url } }`（空对象等价于 `{"launch":{}}`）；具体类型决定支持项并校验字段，秘密仅保存引用 |
| SubmissionRef / WorkRef / InteractionRef | 不透明字符串，不规定 UUID、前缀或可解析结构；有效范围由原 Session 与原运行绑定校验 |
| InteractionAnswer | 任意动态值，可为标量、数组、对象或 null；对应交互负责解释与校验 |
| AcceptanceEvidence / InteractionEvidence | 只报告真实观察的 sent、nativeAccepted、nativeRecorded，各字段可缺省 |
| InputReceipt / InputResult | [输入与回执](models.tsp)直接采用 [SDK 回执合同](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#回执)，保留提交引用、结果和各阶段证据。 |

各 Registry 类型按各自支持范围解释并校验 `RuntimeConfig`。Runtime 和 Session 采用 [SDK 结构化能力合同](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/core.tsp)（`AgentSDK.Capabilities`）。能力声明受当前状态和业务准入约束。

Service 按原 Session 和原运行关联回执。交互引用只指向原请求。回执本身不提供客户端幂等或公开操作查询能力。

MASS 原样转交 SDK 的输入结果和接受证据。仅进入 MASS 队列时，不能据此填入 `sent=true`。需要判断工作完成或历史已提交时，调用者分别核对工作结果或[历史提交](../modules/service/history.md)。

接受不表示工作执行完成。InteractionEvidence 复用同一结构，但证据必须对应指定的原交互；过期回答明确拒绝，不能转发给新交互。动态值的具体持久与传输编码仍须在对应绑定中定义，编码失败不能静默丢字段。
