# Role MCP 形式化验证

本场景把 Role MCP 的认证、路径、工具目录、工具调用准入、跨 work 查询、binding 身份、Session 身份和恢复切换压缩成一个有限状态模型。模型边界是 Core 对 Bearer credential、HTTP path、binding snapshot 和 MASS Session 的检查。网络只抽象为请求进入 MCP endpoint，TLS、反向代理、HTTP 解析、JSON-RPC 编码和 massd 进程本身不在模型内。`authenticateRole` 是认证边界，`serveMCP` 的 role/path 检查是路由边界，`prepareMCPTool` 是工具调用准入边界，`mcpRecord` 的 scoped query 是跨 work 查询边界，`previewSessionMatches`、`checkBinding` 和 `dispatchSessionInput` 的 admit 回调是 Session 与恢复切换边界。

在 MASS 根目录运行直接 TLC 或完整离线场景：

```sh
export TLA2TOOLS="$HOME/.cache/corelease-demo/tla2tools.jar"

mkdir -p /tmp/rolemcp-tlc && cp verification/rolemcp/RoleMCP.{tla,cfg} /tmp/rolemcp-tlc/
java -XX:ActiveProcessorCount=2 -XX:+UseParallelGC -Xmx512m -cp "$TLA2TOOLS" \
  tlc2.TLC -workers 1 -fp 0 -seed 1 /tmp/rolemcp-tlc/RoleMCP

python3 verification/check.py rolemcp
```

`RoleMCP.tla` 覆盖三个角色和五个代表性 subject/work：`router0`（`core`）、`issueA`/`issueB`（`I-A`/`I-B`）和 `ticketA`/`ticketB`（`T-A`/`T-B`）。工具目录枚举由 `ListTools`/`CatalogIsolation` 观察，调用准入由 `PrepareTool`/`ToolAdmission` 观察，跨 work 查询由 `ReadTicket`/`WorkIsolation` 观察。正常轨迹依次经过 `Request`、`ListTools`、`PrepareTool`、`Discover`、`CheckSession`、`ReadTicket`、`SelectBatch`、`BeginRecovery`、`Replace`、`Ready`、`Authorize` 和 `DispatchLate`。

恢复阶段在 `Ready` 之前先由 `Replace` 撤销 `router0` 并建立 `router1`，`Ready` 再把 `router1` 标为 ready；`Authorize` 在同一状态中观察旧凭据、新凭据和通过授权的 binding 集合。`SelectBatch` 在切换前为旧 Session 排入一个事件，`DispatchLate` 在切换后决定是否投递给它。`RoleMCP.cfg` 指定 11 个不变量和活性性质 `Usable`。`verification/check.py` 固定 `-workers 1 -fp 0 -seed 1`，并要求 TLC 输出对应的不变量名和 `State 1:` 反例。

## 不变量与 mutation 对照

`checks.json` 为每个 mutation 同时指定精确的 TLC 失败不变量（`error`）和精确的 Go 失败断言（`message`）；检查器不接受通用的 `expected:` 文本匹配。

| 不变量 | 模型断言 | 生产调用路径 | fault key | Go replay | 精确失败断言 |
| --- | --- | --- | --- | --- | --- |
| `PathIsolation` | path 必须是 none、denied 或认证 binding 的 role | `superagent/core/pkg/server/mcp_http.go` 的 `serveMCP` | `path` | `TestMCPRoleEndpointReplay` | `foreign role entered MCP endpoint` |
| `CatalogIsolation` | 枚举出的 catalog 只能包含当前 role 的工具 | `superagent/core/pkg/mcp/mcp_tools.go` 的 `RoleTools` | `catalog` | `TestMCPRoleEndpointReplay` | `ticket catalog exposed router tool` |
| `ToolAdmission` | 被准入调用的工具必须属于当前 role | `superagent/core/pkg/server/mcp_http.go` 的 `prepareMCPTool` | `tools` | `TestMCPRoleEndpointReplay` | `issue router tool reached business handler` |
| `WorkIsolation` | 返回的 Ticket 必须属于当前 Issue 的 work | `superagent/core/pkg/server/mcp_query.go` 的 `mcpRecord`/`getScoped` | `scope` | `TestMCPRoleEndpointReplay` | `foreign ticket returned to unrelated issue` |
| `BindingIdentity` | discovery 返回的 binding id 必须是当前 subject | `superagent/core/pkg/mcp/mcp.go` 的 `BindingIdentity` | `binding` | `TestMCPRoleEndpointReplay` | `discovery returned wrong binding ID` |
| `WorkIdentity` | discovery 返回的 work/owner id 必须是当前 binding 的 owner | `superagent/core/pkg/mcp/mcp.go` 的 `BindingIdentity` | `work` | `TestMCPRoleEndpointReplay` | `discovery returned wrong work ID` |
| `ThreadIsolation` | 客户端 `_meta.threadId` 在变化时，服务端 binding 投影的 thread 仍为空 | `superagent/core/pkg/server/mcp_http.go` 的 `serveMCP` discovery identity | `thread` | `TestMCPRoleEndpointReplay` | `client thread values propagated into binding identity` |
| `SessionIdentity` | 只有与 binding 匹配的 Session 才能授权读取 | `superagent/core/pkg/server/observer_session.go` 的 `previewSessionMatches` | `session` | `TestMCPRoleEndpointReplay` | `wrong session ID authorized issue read` |
| `CredentialIsolation` | successor 在 `Ready` 出现后，旧 token 不能解析到 `router1` | `superagent/core/pkg/server/roles.go` 的 `authenticateRole` | `stale` | `TestMCPRoleReplacementReplay` | `retired bearer discovered ready successor` |
| `SingleOwner` | 同一快照中通过授权的 binding 集合大小不得超过 1 | `superagent/core/pkg/server/execution.go` 的 `checkBinding` | `double` | `TestMCPRoleReplacementReplay` | `two router generations passed authorization together` |
| `NoOldRoleDelivery` | 投递集合中的每个事件只能到达状态为 ready 的目标 binding | `superagent/core/pkg/server/session_dispatch.go` 的 `dispatchSessionInput` admit 回调 | `late` | `TestMCPRoleReplacementReplay` | `retired router session received queued event` |

`Usable` 断言存在一条到达 `phase = "done"` 且 `status.router1 = "ready"`、`discovered.newToken = "router1"`、`"router1" ∈ authority` 的轨迹。旧 binding 在 replacement 后保留历史凭据记录，但 `checkBinding` 必须拒绝它，新的 binding 使用新 credential 和 generation。

## Go 回放范围

`checks.json` 使用两个命名 replay。`endpoint` 在 `./superagent/core/pkg/server` 回放 MCP endpoint、replacement、recovery 和 archive 场景（5 个测试）；`process` 在 `./superagent/tests/componentintegration/core` 回放真实 Core 与 MASS fixture 的 Role MCP identity 和 late-request baseline（`TestMCPRoleProcessReplay`）。process replay 由检查器设置 `GOFLAGS=-mod=mod`，以便 fixture 子进程使用当前模块缓存。

`verification/check.py` 会自动运行两个 baseline replay、11 个 mutation（TLC 加 endpoint overlay Go 测试）和恢复后的两个 baseline replay。每个 mutation 只覆盖拥有该行为的生产源文件，Go 失败还必须包含 `--- FAIL: <test>` 且不能出现 `DATA RACE`。replacement 的 `double` 断言在同一个只读事务中先对两个已认证快照调用 `checkBinding`，要求旧代被拒绝；`late` 断言在 replacement 后让旧 Session 的 `replayRouterAPI` 收到已排队事件即失败。process replay 是真实 Core/massd 的 identity 与 late-request baseline，未把跨进程 binary overlay 当成 mutation 证据。

额外的七个 process recovery 入口作为补充命令运行，它们验证真实 Core/massd 进程和 restart 边界，不能被本模型的离线 TLC 结果替代：

```sh
GOWORK=off GOPROXY=off GOMAXPROCS=2 GOFLAGS=-mod=mod go test -race -count=1 ./superagent/tests/componentintegration/core \
  -run '^(TestMCPRoleProcessReplay|TestOperatorRecoveryReplayAcrossRestart|TestTicketSessionRecoveryThroughMassd|TestRouterPreparationReplacesVerifiedSessionBeforeFirstReady|TestRemoteComputerRoleSessionsAndReplacement|TestTicketRecoveryRestartRejectsUnisolatedReplacement|TestRoutingTargetRecoveryAndLateReceipt|TestTicketReopenDrainsLateStop)$'
```

## 未覆盖边界

- TLC 只覆盖有限的三角色、五个代表性 subject/work 和 `router0` 到 `router1` 两代 binding 交错。它不证明任意数量 role、Issue、Ticket、并发请求、任意请求与恢复交错或无限恢复队列。
- 模型不执行 TLS、反向代理、HTTP body 限制、JSON-RPC 解码、MCP protocol version 和真实 bearer 文件读取。
- 模型把 MASS Session 的网络调用抽象为身份观察，未证明 massd、Core 和 Agent runtime 的实现等价。当前 Core 不把客户端 `_meta.threadId` 当作授权凭据；回放验证它不会覆盖服务端 binding identity，`thread` mutation 改的是服务端 binding identity 投影，不声称 Core 已把 `_meta.threadId` 作为独立授权字段校验。
- `double` 在 TLA 中观察同一 `Authorize` 状态的两个通过授权 binding，在 Go 中观察同一个只读事务对两代已认证快照的 `checkBinding` 结果；它不等同于对任意并发 owner grant 的穷尽证明。
- `late` 在 TLA 中观察切换后 `delivered` 集合包含为旧 Session 排队的 `queued` 事件；Go 用受控 massd peer 观察旧 Session 实际收到该事件。进程回放覆盖真实 Core/massd 的 baseline 边界，未把跨进程 overlay 的 mutation 结果当作真实进程证据。
- CUA `/apis/mcp/cua`、Trigger outbox、真实 Agent、进程崩溃点和跨 Core store namespace 不在本场景内。
