---
type: Architecture Decision Record
title: Superagent 的测试分层与验收边界
description: 定义 Superagent 的测试归属、离线门禁和真实依赖验收所需的证据。
status: draft
generated:
  by: codex
  at: 2026-11-28T22:34:54+08:00
sources:
  - id: istqb-test-levels
    resource: https://istqb.org/wp-content/uploads/2024/11/ISTQB_CTFL_Syllabus_v4.0.1.pdf#page=29
    title: ISTQB CTFL v4.0.1 §2.2.1 Test Levels
---

# Superagent 的测试分层与验收边界

Superagent 与 massd 直接采用 ISTQB CTFL v4.0.1 §2.2.1 的五层。按被测边界和主断言确定用例归属，以层级作为测试代码、执行入口和 CI 结果的主索引。Core 和 massd 都在 Superagent 的被测系统边界内。独立验证 massd 时，按 massd 自身的系统边界划分。[massd 测试分层](0004-massd-test-layers.md)。[^istqb-test-levels]

可控对端在离线环境提供可重复的业务输入和故障时序。候选产物在授权环境补充当前 CLI、模型、渠道和部署组合的证据。

## 组件测试（Component Testing）

边界是单条局部规则或单个模块的公开合同。单元用例执行真实规则，以固定输入断言输出和错误，例如配置校验、消息转换或状态判断。

模块用例调用真实模块的公开接口，断言事务、状态、持久化或恢复结果。模块拥有的存储、传输或进程资源使用真实的临时实例。相邻模块可用替身。

在 PR 创建或更新时由 GitHub CI 自动运行，使用隔离的本地资源。结果证明所测规则的行为，或模块在选定配置下履行的合同。

## 组件集成测试（Component Integration Testing）

边界是一次组件协作，例如 Core 向 massd 投递 Internal Event。用生产装配运行被测组件及其客户端，使用真实本地传输和自有临时存储。可控 MASS 协议对端可验证 Core 的请求与错误传播。需要验证 massd 已接纳的时序时，使用真实 massd，并用代理控制回执、用原生协议对端控制 Agent 响应。验证崩溃、重启、退出或资源所有权时，启动实际二进制。

例如，massd 接纳 `session.inject` 后丢失回执，Core 在结算前退出。重启使用同一临时数据目录。对照公开状态和对端观察，断言结果未知时保留待结算状态，重试指向原 Session 并沿用 Internal Event ID。后续凭接纳证据结算，再次重启时跳过已结算的事件。

在 PR 创建或更新时由 GitHub CI 自动运行。结果证明所测交接及指定故障下的接纳、失败、重试或结算行为。记录实际参与的组件、协议对端观察和公开读回结果。

## 系统测试（System Testing）

边界是一个完整的 Superagent 业务场景。运行真实 Core 和 massd，由 massd 使用生产 Driver 启动可执行的假 Agent。假 Agent 用原生协议接收实际输入，依据输入、运行时 ID 和工具响应，通过注入的 MCP URL 与角色凭据发出角色动作。测试控制器负责提交渠道输入、模拟渠道响应和读回结果。Trigger 夹具通过公开入口收发消息，通过公开 Outbox 接口观察并提供渠道回执。

同一个 Core 到 massd 的交接在这里把业务输入送达 Agent 进程。Router Session 中的 Agent 收到消息后分派给 Topic。Topic Session 中的 Agent 创建 Issue，并根据 Issue Session 提交的阻塞 Report 向渠道发送问题。Trigger 夹具提交引用回复后，Topic Session 中的 Agent 用工具查得引用关系，结算对应的待答事项并通知当前 Issue Session。Issue Session 中的 Agent 继续执行并提交结果 Report，Topic Session 中的 Agent 验收并完成 Issue。通过公开接口用实际 ID 核对引用与待答事项、Issue 与当前 SessionBinding、继续执行、最终 Report、Issue 状态和出站回执。[Superagent API](../../superagent/API.md)。

在 PR 创建或更新时由 GitHub CI 自动运行，使用回环服务、临时存储和测试凭据。结果证明该业务场景在选定 Driver 和原生协议的离线配置下贯通。记录使用的配置、进程实例、公开结果，以及己方进程和监听器的释放证据。

## 系统集成测试（System Integration Testing）

边界是 Superagent 与选定外部系统的接点。运行参与接点的真实产品组件，以及实际 Agent CLI、模型或代理、Trigger、渠道或其他相关服务。通过专项联调验证接口合同，断言所选接口的请求、接纳回执或异常行为。例如，渠道投递联调运行真实 Trigger 和授权渠道，核对发送结果及渠道消息 ID 与 Outbox 回执的关联。场景可用夹具代替范围之外的接点。

接点变化、需要诊断或新录制时，在授权环境按需执行。证据限于实际参与的组件、外部实例及所测合同。记录产物、环境、请求与读回结果，以及清理证据。

## 验收测试（Acceptance Testing）

边界由候选产物的发布条件与所选业务场景确定。真实冒烟验证最小发布闭环。例如，运行候选 Core 和 massd，由生产 Driver 启动真实 Agent CLI 并调用目标模型。Trigger 夹具提交一条消息，核对 Core 接纳、Session 执行、结果可读和资源释放。其他发布条件可以要求真实 Trigger 或渠道参与。

最终 E2E 在目标部署组合中验证关键用户流程。运行候选 Core、真实 Trigger、massd、生产 Driver 和真实 Agent，使用授权的实际渠道及所需外部服务。用户从真实渠道发送消息，发布方核对 Core 接纳、Session 执行、最终业务结果和渠道确认，再核对用户侧收到的回复。

候选产物就绪后，按发布或变更要求在授权环境执行真实冒烟。最终 E2E 还要求目标部署就绪。报告所测发布条件是否满足，记录候选产物、部署组合、实际使用的 Agent 和渠道、业务结果及清理证据。最终 E2E 另记录用户侧回执。

## 测试方式与证据复用

回放、故障注入、冒烟和 E2E 是验证方式，用例由被测边界和主断言确定归属。用录制的 MASS 协议应答回放 Core 投递，断言请求匹配及回执处理，归组件集成测试。证据限于所选协议轨迹。可控协议对端可安排回执丢失、断连和重复请求，也可固定原生协议应答。系统测试由假 Agent 进程根据现场输入和工具结果实际调用角色 MCP。

以最小发布闭环为目标的真实冒烟和以关键用户流程为目标的最终 E2E 都归验收测试。已有验收场景使用相同的候选产物、外部依赖和配置，并实际断言所需接点合同时，系统集成复用该次运行的证据。对缺失的接点断言单独执行联调。

## 用例归属与执行入口

每个用例按主断言指定一个主测层。单元和模块用例随代码放置，以包或用例归属标记为组件测试。跨组件用例由目录或归属清单标记。夹具可以跨层共用。现有正式命令保留，可作为聚合或筛选入口。记录各入口覆盖的层级和筛选范围，CI 按层级报告实际执行的用例。

根 `mise run test` 与 `mise run check` 均覆盖日常测试。CI 选择一个完整入口，或用互不重叠的子任务拆分。保留 `superagent:test`、`superagent:web:check` 和 `superagent:check` 的用途。浏览器套件验证页面展示和操作，自行启动一次 Core 夹具。Core 的协议与持久化由 Go 用例验证。[Superagent 检查入口](../../superagent/README.md#checks) · [mise 任务定义](../../mise.toml)。

同一用例在一次标准 CI 运行中，每种配置只执行一次。按用例、入口、配置和主断言核对实际运行清单。不同存储后端、Driver、协议轨迹和故障条件各自提供证据。记录各套件和主要夹具的耗时。

组件测试、组件集成测试和系统测试进入离线 GitHub CI。依赖准备完成后，默认 CI 使用本地资源，并显式关闭真实 Agent、真实 Trigger 和录制生成的开关。固定录制回放可随离线门禁运行。真实外部依赖的接点联调、录制生成、诊断、真实冒烟和最终 E2E 按需执行。耗时或资源消耗较高的离线规模、容量和长时压力验证由独立 CI 任务定时或按相关变更自动运行。PR 保留有界的并发、过载和恢复断言。

结果关联实际执行的源码或产物、配置、环境及场景，区分夹具启动、断言和清理结果。报告通过、失败或未执行。前置条件不足时，记录未执行及原因。隔离、资源清理和结果声明遵循[测试与验收原则](../principles/testing.md)。

[^istqb-test-levels]: [ISTQB CTFL v4.0.1 §2.2.1，第 29 页](https://istqb.org/wp-content/uploads/2024/11/ISTQB_CTFL_Syllabus_v4.0.1.pdf#page=29)按被测对象、目标和责任区分测试层级。
