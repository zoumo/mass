# Role MCP 形式化验证

本场景把 Role MCP 的认证、路径、工具目录、binding 身份和恢复切换压缩成一个有限状态模型。模型边界是 Core 对 Bearer credential、HTTP path、binding snapshot 和 MASS Session 的检查。网络只抽象为 `AcceptNetwork`，TLS、反向代理、HTTP 解析、JSON-RPC 编码和 massd 进程本身不在模型内。`authenticateRole` 是认证边界，`serveMCP` 的 role/path 检查是路由边界，`prepareMCPTool` 和 `callRoleTool` 是工具与 Session 二次校验边界。

在 MASS 根目录运行完整离线场景：

```sh
export TLA2TOOLS="$HOME/.cache/corelease-demo/tla2tools.jar"
python3 verification/check.py rolemcp
```

`RoleMCP.tla` 的正常轨迹依次经过网络接纳、credential 认证、工具目录发现、身份复核、binding replacement 和旧 role 关闭。`RoleMCP.cfg` 指定六个不变量和活性性质 `Usable`。`verification/check.py` 固定 `-workers 1 -fp 0 -seed 1`。

## 不变量与调用路径

| 不变量 | 模型断言 | 生产调用路径 | mutation witness |
| --- | --- | --- | --- |
| `PathIsolation` | path 决定的 role 必须等于认证 binding 的 role | `superagent/core/pkg/server/mcp_http.go` 的 `serveMCP` | `path` 使 role mismatch admission 失效，`TestMCPRoleEndpointReplay` 应报告跨 role 请求被接受 |
| `CredentialIsolation` | credential 只能指向当前 binding，且 Session 身份必须仍有效 | `roles.go` 的 `authenticateRole`、`checkRoleSession`、`execution.go` 的 `checkBinding` | `stale` 放宽 archived Session 身份校验，`TestMCPRoleEndpointReplay` 接受 closed Session credential |
| `BindingToolIsolation` | tool 必须属于当前 endpoint catalog | `mcp_http.go` 的 `prepareMCPTool`、`superagent/core/pkg/mcp/mcp_tools.go` 的 `RoleTools` | `tools` 放宽 catalog 检查，`TestMCPRoleEndpointReplay` 接受跨 role tool call |
| `IdentityConsistency` | thread、Session 和 work 观察值与 binding snapshot 一致 | `roles.go` 的 `checkRoleSession`、`execution.go` 的 `sameBinding`、`superagent/core/pkg/mcp/mcp.go` 的 `BindingIdentity` | `thread` 将 foreign `_meta.threadId` 写入 discovery identity，`TestMCPRoleEndpointReplay` 检查服务端 binding identity 不被客户端 metadata 污染 |
| `SingleOwner` | recovery/replacement 只保留一个 owner | `execution.go` 的 `replaceSession`、`session_recovery.go` 的 `checkPreparation` | `double` 清除 successor 的前继 binding，`TestClaudeRouterReplacementRespectsInputAndOwnership` 检查并发 replacement 只生成一个 successor，并保留前继链 |
| `NoOldRoleDelivery` | closing/recovery 后旧 role 不再活跃或接收投递 | `mcp_http.go` 的 inactive binding admission gate、`execution.go` 的 dispatch recheck | `late` 放宽 `mcpRequest` 的状态门，`TestMCPRoleEndpointReplay` 让 retired binding 的迟到 discovery 被接受 |

模型中的 `threadId`、`binding`、`sessionId`、`workId` 对应 `_meta` identity、`SessionBinding`、MASS Session reference 和 Issue/Ticket owner。`router`、`issue`、`ticket` 目录只允许各自 catalog 中的工具。旧 binding 在 replacement 后保留历史凭据记录，但 `checkBinding` 必须拒绝它，新的 binding 使用新 credential 和 generation。

## Go 回放范围

`checks.json` 使用两个命名 replay。`endpoint` 在 `./superagent/core/pkg/server` 回放 MCP endpoint、replacement 和 archive 场景，`process` 在 `./superagent/tests/componentintegration/core` 回放真实 Core 与 MASS fixture。process replay 由检查器设置 `GOFLAGS=-mod=mod`，以便 fixture 子进程使用当前模块缓存。

```sh
GOWORK=off GOPROXY=off GOMAXPROCS=2 GOFLAGS=-mod=mod go test -race -count=1 ./superagent/tests/componentintegration/core \
  -run '^(TestMCPRoleProcessReplay|TestOperatorRecoveryReplayAcrossRestart|TestTicketSessionRecoveryThroughMassd|TestRouterPreparationReplacesVerifiedSessionBeforeFirstReady|TestRemoteComputerRoleSessionsAndReplacement|TestTicketRecoveryRestartRejectsUnisolatedReplacement|TestRoutingTargetRecoveryAndLateReceipt|TestTicketReopenDrainsLateStop)$'
```

`verification/check.py` 会自动运行两个 baseline replay 和六个 endpoint mutation。process replay 是真实 Core/massd 的 identity 与 late-request baseline，未把跨进程 binary overlay 当成 mutation 证据。额外的七个 process recovery 入口仍作为补充命令运行，它们验证真实 Core/massd 进程和 restart 边界，不能被本模型的离线 TLC 结果替代。

## 未覆盖边界

- TLC 只覆盖有限的单 Router、单 Issue、单 Ticket 和两代 binding 交错。`PublishReplacement` 抽象 successor 发布，`LateRequest` 与 `DispatchLate` 分别抽象旧 credential 在 closing 期间排队和 dispatch，不证明任意数量 role、并发请求或无限恢复队列。
- 模型不执行 TLS、反向代理、HTTP body 限制、JSON-RPC 解码、MCP protocol version 和真实 bearer 文件读取。
- 模型把 MASS Session 的网络调用抽象为 identity observation，未证明 massd、Core 和 Agent runtime 的实现等价。当前 Core 不把客户端 `_meta.threadId` 当作授权凭据，回放验证它不会覆盖服务端 binding identity。
- `thread` mutation 改动服务端 binding identity projection，用来证明错误客户端 metadata 不会替换服务端身份。它不声称 Core 当前已经把 `_meta.threadId` 作为独立授权字段校验。
- `double` mutation 检查 successor 链和单 successor 结果。它不等同于对任意并发 owner grant 的穷尽证明。
- CUA `/apis/mcp/cua`、Trigger outbox、真实 Agent、进程崩溃点和跨 Core store namespace 不在本场景内。
