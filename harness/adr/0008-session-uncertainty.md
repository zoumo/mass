---
type: Architecture Decision Record
title: 在操作结果未知时继续使用 Session
description: 按下一步需要的证据决定能否推进，保留旧操作的责任和控制边界。
status: stable
generated:
  by: "codex/gpt-6"
  at: "2026-12-18T12:47:50+08:00"
---

# 在操作结果未知时继续使用 Session

断连可能只丢失回执，原生操作已经生效。等待每个结果确定会让一次丢包永久阻塞会话，自动补发又可能重复执行。多个客户端还可能在同一原生 Session 上发起工作，看到新一轮活动也无法认定哪次输入生效。

## 决策

保留未知结果，按下一步实际依赖的证据决定能否继续。当前绑定仍有效时，继续[观察原生工作](../modules/runtime/events.md#顺序与来源)，按[输入准入](../modules/service/session.md#显式恢复与输入准入)处理独立请求。连接中断优先由 [SDK 自愈](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/design.md#codex-共享连接恢复)。需要更换控制者时，先[结算原控制责任](../modules/service/session.md#恢复)，避免两个控制者同时写入。

## 代价

调用方可能始终无法确认一次输入的结果。从调用方发起普通取消，到 SDK 实际执行中断并选定目标，当前工作可能已经切换。选定后，恢复不能把旧命令转给新工作。[中断回执](../modules/runtime/events.md#职责归属)与工作终止分别判断。
