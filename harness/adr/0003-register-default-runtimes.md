---
type: Architecture Decision Record
title: 发现并登记默认 Claude 和 Codex Runtime
description: 记录默认 Runtime 的登记时机、配置所有权和 Session 权限选择。
status: stable
sources:
  - id: direction
    resource: 项目负责人确认默认权限和可编辑性（2026-11-22），以及独立与普通共享实例的发现范围和查缺规则（2026-12-29）
    title: 默认 Runtime 的登记和管理
---

# 发现并登记默认 Claude 和 Codex Runtime

独立和普通共享 `massd` 只在默认名称缺失且发现有效 CLI 时登记 `claude`、`codex`。这使得安装了 CLI 的用户可以直接按名称创建 Session，又不为空 PATH 或未安装的 CLI 创建占位。登记产生普通持久 Runtime；客户端可以更新或删除，已有同名资源优先，卸载 CLI 不删除资源。显式仅声明实例不发现。[^direction]

新登记实例使用 `fullAccess` 作为新建 Session 的权限默认值。调用者可以在 Runtime 上修改默认值，也可以在创建 Session 时明确指定权限。创建时将选定的权限写入 Session spec，恢复沿用该值。登记时机和权限解析分别见 [Service](../modules/service/design.md#服务重启与状态校正) 和 [Session 配置](../modules/runtime/session-config.md#初始配置与恢复)。

[^direction]: 负责人要求默认实例和手动登记的实例采用相同的管理规则。
