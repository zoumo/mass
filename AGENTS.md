# Agent 入口

[MASS harness](harness/index.md)维护会话服务的设计与合同。Superagent Core 的 HTTP 行为见 [Core API](superagent/docs/api/core.md)，Role MCP 与内部事件编排见 [Role MCP 与编排规则](superagent/docs/architecture/role-mcp.md)，方法、schema 与凭据要求见 [OpenAPI](superagent/docs/api/openapi.json)。透传的实时事件遵循 [Agent SDK 主干事件合同](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/events.md)。[根词汇表](GLOSSARY.md)解释领域术语。非 harness 文档的归属、语种边界与组件级 ADR 索引见 [文档维护规则](docs/AGENTS.md)。开始工作前，先读 [harness 工作规则](harness/AGENTS.md)、[编码原则](harness/principles/code-principles.md)和[测试与验收原则](harness/principles/testing.md)，再按任务查阅架构、模块与 API 合同。

agent 写入 harness 须有人类明确授权，包括工具生成的改动。授权范围和变更时的处理见 [harness 写入授权](harness/AGENTS.md#harness-写入授权)。

## 工具与外部系统

外部系统操作首先使用专用 CLI。先作有界的能力发现，按需核对可执行路径、版本、命令合同、认证账号、目标环境与资源。浏览器和 UI 自动化仅在人类明确要求，或已确认 CLI 不可用/缺少所需能力后使用，并说明具体原因。

操作后读取权威状态验证结果。命令已提交、退出码为零或状态为 running 不等于最终完成。不得输出凭据或展开后的秘密；不得在未获明确指示时向他人发送消息。

## 修改与验证

修改前确认工作目录、分支与工作区状态。保留其他任务的修改、运行数据、认证材料和 scratch 证据，不覆盖、重置或批量清理无关内容。默认不引入兼容层。

修改主干规则时，同时检查关联引用、合同和验收场景。计划、派发、执行和恢复前，按开发指南的 [Ready for PR](docs/development.md#ready-for-pr) 和 [Ready for Merge](docs/development.md#ready-for-merge) 约定负责人、本地允许项、延后项与证据。区分通过、失败和未验证。跨语言验收条件不得依赖某语言的私有函数或调度步骤。

本机仅允许 macOS 原生轻量定向检查，跨任务和 worktree 串行，一次一套，限定范围、并发和超时。禁止自行启动 Docker、OrbStack、其他容器、虚拟机或跨架构转译，禁止本机全量、压力、重复稳定性测试及自动重试或扩大范围。中断后先查原因、残留进程和资源释放情况。用户禁测和冻结要求优先，恢复会话时继续生效。

## 新增数据库表

实施任何新增数据库表的变更前，必须先在设计评审中说明新增表的用途和必要性，并获得明确同意。

## 当前实现与构建

从仓库根目录运行 mise 和 Go 命令。按[开发指南](docs/development.md)准备工具与离线缓存。根目录的 `go.mod` 管理所有 Go 依赖。命令入口在 [`cmd/`](cmd/)，会话服务和进程内装配在 [`massd/`](massd/README.md)，Core 和 Trigger 在 [`superagent/`](superagent/README.md)。根 `internal/` 放命令与组件共用的私有代码。

| 命令 | 用途 |
|---|---|
| `mise run fmt` | 格式化 `massd` 与 `superagent` 的 Go 代码 |
| `mise run lint` | 运行 Go lint |
| `mise run build` | 构建 `bin/massctl`、`bin/massd`、`bin/superagent` 与 `superagent/web/dist` |
| `mise run test` | 运行 MASS 与 Superagent 的离线 race 测试，以及 Superagent Web 浏览器测试 |
| `mise run check` | 运行完整离线门禁（`validate-harness`、lint、vet、测试、构建、格式与 OpenAPI 校验） |
| `mise run massd:record` | 显式启动真实 Agent 生成录制（仅在操作者明确要求时执行） |

完整任务清单与分层测试命令见[开发指南](docs/development.md#task-reference)。上表中的全量检查和构建交给 CI 或专用环境。真实 Agent 验收由操作者显式启动。源码位置变化不隐式移动现有运行数据，现有安装须显式配置原来的绝对数据目录。
