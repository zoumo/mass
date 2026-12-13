---
type: Architecture Decision Record
title: massd 的测试分层与验收边界
description: 按 ISTQB 层级规定 massd 的被测边界、运行时机和证据范围。
status: draft
generated:
  by: "antigravity/gemini-4-neon"
  at: "2026-12-13T18:42:00+08:00"
sources:
  - id: istqb
    resource: https://istqb.org/wp-content/uploads/2024/11/ISTQB_CTFL_Syllabus_v4.0.1.pdf#page=29
    title: ISTQB CTFL v4.0.1 §2.2.1–2.2.3
---

# massd 的测试分层与验收边界

[测试与验收原则](../principles/testing.md)定义五层。massd 的系统边界包括公开 RPC、Service、存储、事件分发和生产 Runtime adapter。CLI 是外部调用者，原生 Agent、模型端点和代理是外部依赖。Core 与 massd、Trigger 与 Core 的交接由相邻组件的场景验证。[^istqb]

## 离线门禁

组件用例覆盖配置、事件转换、EventStore 历史、MetaStore 版本与恢复。组件集成用例组装 Service、存储和分发模块，用受控 Runtime adapter（`RuntimeCore` / `RuntimeSession`）或协议对端制造结果未知、写入中断、慢订阅等条件。通过公开返回、持久事实和订阅结果核对提交与发布次序、状态转换及失败补偿。

系统场景通过 RPC 或 CLI 驱动真实 daemon、存储和生产 Runtime adapter，覆盖创建、输入、交互、历史、恢复和清理。受控原生对端用于复现指定故障；固定录制用于复验已有原生协议轨迹。严格回放须核对材料哈希、协议匹配、完整消费、公开业务结果，以及确认未启动真实 Agent 的回执。分别断言请求接纳、工作完成、历史读回和进程、监听器释放。

上述三层进入离线 PR 门禁，保留有界的并发、过载与恢复断言。模块基准衡量局部开销，EventStore 规模验收衡量存储合同。系统负载场景用真实 daemon、存储与可控 Agent 核对吞吐、延迟、资源使用及降载恢复。高成本规模、容量基线与长时压力由独立离线 CI 按相关变更或定时触发。容量与尾延迟绑定负载和固定测量环境。消息大小和缓冲行为见 [ADR-0001](0001-defer-http-capacity-limits.md)。

## 真实接点与发布

实际 Agent CLI、模型端点或代理发生变化或需要诊断时，在授权环境对指定接点核对协议、认证、回执或错误。记录所用产物、CLI 版本、端点、模型与配置。新场景或协议变化可显式运行真实 Agent 生成录制。录制和诊断只有实际核对了接口断言，才为该断言提供证据。

候选产物就绪后按发布要求执行真实冒烟。用候选 massd 与真实 Agent 完成一轮输入，读回工作完成和公开历史，并核对资源释放。最终 E2E 另须在目标部署组合验证发布要求的用户流程。执行前确定产物、环境、场景和通过标准。按实际读回逐项记录结果，已满足的接点断言可复用同一次验收的证据。

[^istqb]: CTFL §2.2.1–2.2.3 提供分层依据。这里记录 massd 的系统边界、运行时机和证据选择。
