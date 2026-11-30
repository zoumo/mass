---
type: Contract
title: ContentBlock
description: 消息输入、输出与工具结果共用的 ACP 五种内容块，不设置公共 Base。
status: stable
generated: { by: "codex/gpt-6", at: "2026-11-30T14:11:56+00:00" }
sources:
  - id: sdk
    resource: https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/values.tsp
    title: SDK ContentBlock
---

# ContentBlock

[输入合同](models.tsp)和事件都直接采用 [SDK ContentBlock](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/values.tsp)。SDK 定义各分支的字段、媒体编码、资源引用和展示元数据；[SDK 示例](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/event-examples.tsp)给出每种内容块的值。[^sdk]

## 输入与持久化

Runtime 在提交前检查输入能力。不支持的内容须明确报错，保留原有内容与顺序。声明的输入结构不能代替具体 provider 对 MIME 与媒体内容的校验。

EventStore 完整保存已经接纳的内容块，包括内嵌媒体和资源正文。读回 `resource_link` 得到原引用。独立于源地址保留内容时，调用方应提供内嵌资源。图片附带来源 URI 时仍须保存 data。

运行时按到达顺序转发消息、思考与工具预览，多个非文本块分别交付。只有完整事实进入历史。分块结束、取消或断流时，MASS 不会把预览合成为完整历史。[事件持久化规则](../modules/runtime/events.md#mass-信封与持久化)

[^sdk]: SDK 统一 Agent 的值类型合同。
