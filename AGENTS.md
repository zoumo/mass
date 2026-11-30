# Agent 入口

[MASS harness](harness/index.md)维护会话服务的设计与合同。Superagent Core 的 HTTP 行为见 [Core API](superagent/API.md)，方法、schema 与凭据要求见 [OpenAPI](superagent/openapi.json)。透传的实时事件遵循 [Agent SDK 主干事件合同](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/events.md)。[根词汇表](GLOSSARY.md)解释领域术语。开始工作前，先读 [harness 工作规则](harness/AGENTS.md)、[编码原则](harness/principles/code-principles.md)和[测试与验收原则](harness/principles/testing.md)，再按任务查阅架构、模块与 API 合同。

agent 写入 harness 须有人类明确授权，包括工具生成的改动。授权范围和变更时的处理见 [harness 写入授权](harness/AGENTS.md#harness-写入授权)。

## 工具与外部系统

外部系统操作首先使用专用 CLI。先作有界的能力发现，按需核对可执行路径、版本、命令合同、认证账号、目标环境与资源。浏览器和 UI 自动化仅在人类明确要求，或已确认 CLI 不可用/缺少所需能力后使用，并说明具体原因。

操作后读取权威状态验证结果。命令已提交、退出码为零或状态为 running 不等于最终完成。不得输出凭据或展开后的秘密；不得在未获明确指示时向他人发送消息。

## 修改与验证

修改前确认工作目录、分支与工作区状态。保留其他任务的修改、运行数据、认证材料和 scratch 证据，不覆盖、重置或批量清理无关内容。默认不引入兼容层。

修改主干规则时，同时检查关联引用、合同和验收场景。根据改动运行必要检查，区分通过、失败和未验证。跨语言验收条件不得依赖某语言的私有函数或调度步骤。

## 新增数据库表

实施任何新增数据库表的变更前，必须先在设计评审中说明新增表的用途和必要性，并获得明确同意。

## 当前实现与构建

从仓库根目录运行 mise 和 Go 命令。按[开发指南](docs/development.md)准备工具与离线缓存。根目录的 `go.mod` 管理所有 Go 依赖。命令入口在 [`cmd/`](cmd/)，会话服务和进程内装配在 [`massd/`](massd/README.md)，Core 和 Trigger 在 [`superagent/`](superagent/README.md)。根 `internal/` 放命令与组件共用的私有代码。

| 命令 | 用途 |
|---|---|
| mise run fmt / mise run massd:fmt | 格式化 Go 代码 |
| mise run lint / mise run massd:lint | Go lint |
| mise run test | MASS 与 Superagent 的离线 race 测试，以及 Superagent Web 浏览器测试 |
| mise run massd:test | 依次执行包级、集成和严格回放的离线 race 测试 |
| mise run massd:test:package | 包级单元测试、模块合同测试及包内组件集成用例 |
| mise run massd:test:integration | 受控组件集成与系统测试、SDK 协议探针 |
| mise run massd:test:replay | 通过 SDK Replay Go 库严格回放固定录制 |
| mise run massd:record | 显式启动真实 Agent 生成录制 |
| mise run build | 构建 `bin/massctl`、`bin/massd`、`bin/superagent` 与 `superagent/web/dist` |
| mise run massd:build | 构建 `bin/massctl` 与 `bin/massd` |
| mise run check | 验证 MASS、Superagent 和 Superagent Web |
| mise run massd:check | MASS lint、离线测试、构建和格式检查 |
| mise run massd:test:entrypoints | 隔离的合成产品入口端到端验收 |

默认 `mise run test` 执行离线验证。真实 Agent 验收由操作者显式启动。源码位置变化不隐式移动现有运行数据，现有安装须显式配置原来的绝对数据目录。
