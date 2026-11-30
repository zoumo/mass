---
type: Contract
title: HTTP 承载（已替代）
description: 原 REST 与 SSE 绑定的历史入口，当前设计改为 JSON-RPC 2.0 over WebSocket。
status: deprecated
---

# HTTP 承载（已替代）

当前设计由 [JSON-RPC 业务协议](jsonrpc.md) 与 [WebSocket 承载](websocket.md) 定义。旧 REST + SSE 绑定不再是演进合同，不要求保留兼容路由；历史正文由 Git 保存。
