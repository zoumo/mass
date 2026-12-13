---
type: Agent Instructions
title: harness 工作与文档维护规则
description: 规定设计合同的权威、harness 写入授权与 OKF 文档维护规则。
status: stable
generated:
  by: "antigravity/gemini-4-neon"
  at: "2026-12-13T18:42:00+08:00"
sources:
  - id: direction
    resource: 项目负责人在 2026-10-20 明确的 harness 定位与写入授权规则
    title: 唯一真相源与人类授权
  - id: okf
    resource: https://github.com/open-knowledge-format/open-knowledge-format/blob/main/SPEC.md
    title: Open Knowledge Format v0.3
---

# harness 工作与文档维护规则

## 读取顺序与唯一真相源

从 [harness 入口](index.md)读取[编码原则](principles/code-principles.md)、[测试与验收原则](principles/testing.md)及任务相关的[总体架构](architecture.md)、模块设计和 [TypeSpec 合同](typespec/README.md)。

公共 interface、通信协议、事件与持久化格式由项目负责人定义，所有语言实现遵守同一设计及其确认后的合同。遇到待决合同或冲突要求，记录约定和影响，由项目负责人决定；现有代码、测试、更新时间或更详细的字段表均不能覆盖设计。

## harness 写入授权

agent 写入 harness 之前，必须满足以下条件之一：

- 当前人类请求明确要求修改 harness 中的相关内容；
- agent 已说明拟修改范围，并事先获得人类同意。

授权包含明确范围及完成该变更必需的关联引用、索引与更新记录同步。范围内无需重复确认。扩大范围须先征询同意。普通编码、修复、测试或检查任务不自动授权修改 harness。

此规则覆盖全部文件的新增、编辑、移动、重命名、删除，以及格式化、导出、安装依赖等工具写入。调用可能写入的工具前须确认已有授权；只读检索和检查可直接进行。未获授权的建议、方案和草案留在聊天或本目录之外。审阅状态、格式检查或编译通过均不能代替写入授权。

## 设计正文与实现记录

变更直接更新对应合同。模块正文、专题页与 TypeSpec 注释写明职责、所有权、接口、不变量、生命周期、失败规则和可观察的验收条件。待决事项标出需要负责人确认的合同及影响。实现缺口不能充当设计待决事项。中间方案和被替代接口的演变由 Git 与设计更新记录保存。

本项目承诺的行为、协议兼容范围与验收条件归所属模块。开发指南记录源码位置、构建与验证命令、实际使用的依赖版本及发布步骤。实现差距与测试结果归验证记录。实现核对记录注明检查日期、源码版本、相关工作区变更和证据，并标明未验证场景。模块正文、来源和脚注均不收录这些记录、它们的导航或任务执行范围。MASS 正文写全本项目对外提供的行为与数据格式。对于 SDK 定义的输入回执、实时事件、条目身份和原生能力，直接链接 [SDK 主干设计](https://github.com/zoumo/agent-sdk-go/blob/main/harness/index.md)中的对应合同。MASS 说明采用哪些能力、增加哪些字段、如何转换或处理例外。上游文档链接随 SDK 的 main 分支更新。MASS 的 TypeSpec 直接导入 SDK 输入回执、接受证据与事件合同，示例复用 SDK 提供的实时事件与内容块。MASS 维护应用信封、历史回放等本地扩展。

## 文档组织

| 类型 | 回答的问题 | 内容归属 |
|---|---|---|
| Architecture | 整体如何协作 | architecture.md：module 职责、依赖与端到端流程 |
| Module Design | 哪些复杂性由一个 module 承担 | modules/<module>/design.md 及同目录合同：职责、所有权、不变量、生命周期、失败和验收 |
| Contract | 调用者准确发送、接收或保存什么 | 合同随所属模块维护；传输、持久化与语言映射放在 bindings/；共享值放在 shared/ |
| Development Standard | 开发与验证遵守什么要求 | principles/ 下的编码原则与测试原则 |
| Agent Instructions | 如何读取知识、取得授权、处理冲突并维护文档 | 本文件 |

这些 `type` 值是 MASS 的约定，OKF 允许项目自定义类型。文件名不替代 frontmatter 的 `type` 与 `description`；index.md 用于导航，README.md 用于工具或实现的使用入口。[^okf]

一个规则只维护一份主正文；模块职责与依赖以[总体架构](architecture.md)和各模块合同为准。评估文档与 module 的 depth，看它是否降低读者和调用者必须理解的复杂性。用 deletion test 检查重复：删除页面后规则仍完整存在，应合并；独有责任会散落到多个调用者时，应保留。

`interface` 包含前置条件、排序、失败、能力与配置保证；`seam` 是 interface 所在的位置，`adapter` 是在 seam 满足它的具体实现。depth 应带来 locality（规则集中维护）和 leverage（同一 interface 支撑多个调用者与测试）。

## OKF 规则

本目录遵循 [OKF 0.3](https://github.com/open-knowledge-format/open-knowledge-format/blob/main/SPEC.md)。概念页使用 UTF-8 Markdown 和 YAML 映射，键名唯一。MASS 的概念页填写 `type`、`title`、`description` 和 `status`。根 `index.md` 用引号标记格式版本，并保存知识包标题、简介和许可。子目录索引和 `log.md` 省略 frontmatter。日志按 `YYYY-MM-DD` 分组，最新日期在前。[^okf]

正文链接和元数据路径共用解析规则。相对路径从本文件目录起算，以单个 `/` 开头的路径从 harness 根起算。本地目标须位于 harness 内。外部来源及上游合同使用 URL。`sources` 记录来源，逐条归因使用对应来源 ID 的脚注。[^okf]

`generated` 记录最后一次实质修改的作者与时间。`verified` 只记录实际核实的范围、执行者与时间。日期时间使用带 UTC 偏移的 RFC 3339 格式。只有时间不早于最后实质修改的核实记录计入当前信任等级。[^okf]

MASS 按人类确认范围维护状态：未确认设计为 `draft`，已确认原则、设计和合同为 `stable`，被替代内容为 `deprecated` 并链接替代文档。stable 页中的待决事项仍需另行确认。改名、格式检查、类型引用、占位声明或编译通过均不代表设计批准，也不自动改变状态；实现与运行验收结果另行记录。

OKF 消费者应容忍断链。内部断链属于文档质量问题。[^okf] 不得伪造人工验证记录。机器验证须说明实际范围（如格式和链接），不能解释为语义认可。OKF 生命周期与验证信息本身不是权限或设计批准机制。

## 接口表达

接口方法、参数、返回值与数据类型采用 TypeSpec，随所属模块维护，共享值类型位于 shared/。结构声明、示例与时序图随合同维护。合同成批定稿时，更新 [TypeSpec 入口](typespec/README.md)的 `interface_version`，并在[更新记录](log.md)说明差异。历史版本由 Git 保存，不复制版本目录。`.tsp` 是 concept 引用的合同附件，不添加 Markdown frontmatter。

模块正文和 TypeSpec 描述语言无关的逻辑能力、输入输出、顺序、失败及生命周期，不把 channel、迭代器、goroutine 或锁作为通用接口。属性读取和异步接收操作不强制各语言复制方法名或一对一方法形状。语言映射放在 bindings/ 并链接通用合同，不得削弱其语义。

未决结构须显式标记，合同明确允许的开放值不算占位。事件 `_meta`、工具 `rawInput`/`rawOutput` 见 [SessionEvent](modules/runtime/events.md)，`InteractionAnswer` 见[共享类型](shared/types.tsp)，`ContentBlock` 见[内容块](shared/content-blocks.md)；`RuntimeConfig` 为[共享类型](shared/types.tsp)定义的封闭联合体。JSON 不可承载的语言值须按 [JSON-RPC 编码](bindings/jsonrpc.md#基础规则)转换或报错，持久化编码遵循[存储合同](bindings/storage.md)。

[^okf]: 官方 SPEC.md 的 concept、来源、生命周期、索引和符合性规则；采用 v0.3。
