---
type: Module Design
title: 异步加载原生历史
description: 导入已知原生会话，沿既有校验、提交和分发链异步回放。
status: deprecated
generated:
  by: "codex/group/coder"
  at: "2027-01-01T21:16:05+08:00"
sources:
  - id: direction
    resource: 项目负责人在 2026-10-21 授权 SDK 异步历史加载及相关 harness 更新
    title: load 异步接纳，不等待全部历史处理完成
---

# 读取 v6 历史加载数据

异步加载已退役。v7 使用[只读同步导入](import.md)，不再接纳后台加载、保留加载附着、发出进度或提供取消加载操作。

升级不会重写 WAL。旧事件的 `replay.loadId` 和原生记录坐标仍可解码，并且不授予运行、交互或发送权限。已有 `historyLoad` 元数据保存在内部，不投影到 v7 Session 状态；它不表示 v7 存在可继续的加载。

只有已完成的旧加载可以沿普通恢复流程继续。未完成的记录保留已有历史和预留身份，不补齐、不标为导入成功，恢复和交接明确拒绝。已确认不完整的历史不能代替原生记录；迁移边界和回滚见仓库升级指南 `docs/upgrading.md`。
