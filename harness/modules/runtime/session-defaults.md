---
type: Contract
title: Runtime Session 默认配置
description: Runtime 保存 Session 工具、MCP 和创建时权限默认值。
status: stable
sources:
  - id: direction
    resource: 项目负责人在 2026-11-08 确认的 Runtime Session 默认配置与合并规则
    title: tools 按字段覆盖，MCP server 按名称覆盖
generated:
  by: "antigravity/gemini-4-neon"
  at: "2026-12-13T18:42:00+08:00"
---

# Runtime Session 默认配置

Runtime spec 顶层的 `tools`、`mcpServers` 和 `permissionPreset` 是该 Runtime 下 Session 的默认配置。它们不属于 `RuntimeConfig`。准确结构见 [Runtime 模型](models.tsp)和 [Service 模型](../service/models.tsp)。

Session spec 与历史 load 输入都可以携带 `tools` 和 `mcpServers` 显式覆盖。Service 在 createSession、resumeSession 和 loadSession 选择或启动所属 Runtime 后读取当前持久 Runtime spec，将这两个字段与 Session 显式值合并，再把完整的 RuntimeSessionSpec 交给 Runtime。工具和 MCP 合并结果只用于本次原生操作。

## permissionPreset

创建新 Session 时，包括带初始输入的创建，如果 `config.permissionPreset` 省略或为空字符串，Service 应用当前 Runtime spec 的非空 `permissionPreset`。支持 `manualReview`、`autoReview`、`fullAccess`。Session 的非空预设优先，创建成功后，Session spec 持久保存应用的预设。Runtime 也省略预设时，创建时将预设留空，由原生打开操作应用 `fullAccess`。

恢复使用 Session 已保存的初始配置。历史 load 使用本次显式配置。修改 Runtime 的预设只影响后续创建，先前省略预设的 Session 也沿用原初始配置。通过 RuntimeService 或 JSON-RPC 更新时，省略预设或传空字符串会清除 Runtime 默认值。`massctl runtime update` 在传入 `--permission-preset` 时更新该字段，空值清除。

## tools

Service 按字段合并 [SDK ToolOptions](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/core.tsp)。Session 显式提供的布尔值覆盖同名 Runtime 默认值，包括显式 `false`。Session 省略的字段继承 Runtime 默认值。双方都省略时，Codex 和 Claude 使用 SDK 默认值。

- `elicitation` 默认开启，控制 Agent 内置提问工具。开启请求可以降级。显式关闭必须保持关闭，无法保证时 SDK 返回 `unsupported`。关闭后若原生仍发出内置提问请求，SDK 返回 `elicitation_tool_disabled`。MCP form 和 URL 按各自能力处理。
- `restrictLocal` 默认关闭，保留原生工具配置。开启请求启用 adapter 能配置的内置本地工具限制。

Runtime 将合并结果传给 SDK `OpenOptions.Tools`。Session 状态中的 `effectiveTools` 记录 SDK 返回的两个布尔结果。实际工具可用性由原生工具声明和运行结果确认。[SDK 工具选项与原生配置](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/session-options.md)

### restrictLocal

Claude 限制内置的文件读写、搜索和命令工具。Codex 限制本地 shell、exec 和图像工具，并允许保留 `apply_patch`。原生模型声明 `apply_patch` 时，该工具仍可修改本地文件。

`effectiveTools.restrictLocal: true` 表示 SDK 已配置可用的原生限制。MCP 工具、权限预设和进程沙箱各自按其合同配置。

### disableSubagents

`disableSubagents` 默认为 `false`，沿用 SDK 的默认行为，不强制开启或关闭原生派生。设为 `true` 时，Runtime 为本次原生操作请求限制派生。每次恢复或加载历史时，Runtime 都重新传入合并后的值。该字段不进入 `effectiveTools` 或能力快照。

- Codex 在 `thread/start` 或 `thread/resume` 中发送 `features.multi_agent=false` 和 `features.multi_agent_v2.enabled=false`，不调用 `config/read`。热恢复已加载的 thread 时，Codex 可能沿用旧配置。操作成功只证明请求已经提交且附着完成，不证明限制实际生效。
- Claude 在本次启动时禁用 `Agent`、`Task` 和 `Workflow` 工具。普通 Skill 和 slash command 仍可用。带有 `context: fork` 的 Skill 仍能派生子 Agent。

该选项不终止既有子 Agent，不过滤历史，也不限制 MCP、动态工具或 shell 启动其他进程。

## mcpServers

每个 MCP server 以 `name` 为合并键。Runtime 默认列表提供基准顺序；Session 同名项替换整个 server 对象并保留基准位置，Session 新名称按 Session 列表顺序追加。最终列表中的 server 名唯一。

- Session 传空列表表示没有覆盖项，不删除 Runtime 默认项。
- 同一个 Runtime 默认列表或 Session 覆盖列表内部不得出现重复名称。
- `stdio` 要求 `command`，可使用 `args`、`env`、`envFrom` 和可选 `cwd`；`http` 与 `sse` 要求 `url`，可使用 `headers` 和 `headersFrom`。各 transport 不接受另一组字段。
- `envHeaders` 与 `bearerTokenEnvVar` 是 HTTP 的可选认证配置；SSE 不接受这两个字段。具体 Runtime 类型决定 transport、字段和名称约束；不支持项在该 Session 的原生副作用前拒绝。
- `url` 只接受 HTTPS；HTTP 只允许回环主机。URL 不得包含 userinfo 凭据。
- `env` 和 `headers` 的条目使用 `name`，并提供 `value` 或 `valueFrom.fileKeyRef`。HTTP 请求头可以使用字面值。凭据的暴露范围见 [ADR-0002](../../adr/0002-mcp-http-header-values.md)。
- 文件引用使用 massd 所在主机上的绝对路径。文件以 `KEY='value'` 定义条目。`fileKeyRef` 读取指定 `key`。`envFrom` 和 `headersFrom` 的 `fileRef` 导入所有键值，后列出的来源覆盖先列出的来源，显式条目优先。Header 名比较时忽略大小写。
- 每次原生 open、resume 和 load 重新读取文件。文件或指定的键缺失时，该次操作失败。解析值只用于该次原生配置，持久 spec 保存文件引用。

Runtime 写入时校验 provider-neutral 的结构、transport 字段组合和列表内名称唯一性。类型专属支持由对应 Runtime 在 open、resume 或 load 时校验。MCP 配置只声明原生 Session 使用的 server；打开成功不证明 server 已连接、工具可用或远端身份可信。

合并后的列表为 `nil` 时表示 Runtime 与 Session 都未声明 MCP 配置，provider 可继续使用自身环境中的配置。合并结果为非 `nil` 时，表示本次 Session 声明的有效 MCP server 集合（空列表表示本次不额外声明 server）；原生配置合并与隔离边界取决于所选 Runtime 与运行模式：

- Claude 使用统一 Agent 层的 stdio 与 Streamable HTTP 映射（通过原生 `initialize` 提交 `mcpServers`）；未额外隔离原生配置目录时，CLI 与企业策略的同名优先级和 ambient 配置行为仍遵循 [SDK 外部 MCP 合同](https://github.com/zoumo/agent-sdk-go/blob/main/harness/modules/agent/session-options.md#外部-mcp-服务)。
- Codex 没有等价 strict 开关，SDK 会把声明的 `mcp_servers.<name>` 逐字段与原生 ambient 配置合并，且空列表不会自动禁用已有 ambient server。需要隔离 ambient 配置时，在 `launch` 模式下通过 `launch.env`（或 `launch.envFrom`）显式提供隔离的 `CODEX_HOME`，并确保其 `config.toml` 与受信任项目目录不声明多余的 `mcp_servers`；在 `connect` 模式下，没有本地 `launch` 进程环境快照，`CODEX_HOME` 与 ambient 隔离由外部 `app-server` 自身环境决定，MASS 无法通过 `launch.env` 隔离或覆盖。Codex 不展开普通 `headers` 或 stdio `env` 中的 `${ENV_VAR}`；adapter 在 `launch` 模式下依据已解析的 `launch` 进程环境快照解析 `${ENV_VAR}` 并映射 `envHeaders` / `bearerTokenEnvVar`，而在 `connect` 模式下因无本地进程环境快照，任何 `${ENV_VAR}` 引用、`envHeaders` 或 `bearerTokenEnvVar` 均在原生打开前以 `invalid_argument` 拒绝（仅字面值和 `fileKeyRef` / `envFrom` / `headersFrom` 文件展开值可用），不能把未解析引用当作有效凭据。

## 生效与恢复

Runtime 更新采用完整替换。直接通过 RuntimeService/JSON-RPC 更新时，省略 `tools` 或 `mcpServers` 会清除对应默认值；CLI 的部分更新流程先读取当前 spec，未提供对应 flag 时保留旧值，显式 `null` 清除。Runtime 自己的 `mcpServers: []` 是已声明的空默认列表，不提供默认 server；Runtime 省略 `mcpServers` 则不额外声明默认项。Session 自己的空列表只表示没有覆盖项，仍继承 Runtime 默认项。

修改 `tools` 或 `mcpServers` 不需要重启 Runtime。下一次 createSession、resumeSession 或 loadSession 读取最新持久 spec 并应用，已经打开且仍有效的 Session 不被热更新。Session 未显式覆盖的值也不会在打开时复制进 Session spec，因此后续 Runtime 更新仍可在下一次打开操作中生效。

Runtime 的 `config` 仍按运行绑定快照影响 Runtime 构造和启动；Session 默认值是独立于该快照的每次操作输入。修改默认值不改变当前 Runtime 的类型配置、`appliedGeneration` 或既有 Session 的当前运行绑定。

恢复不得把上一次合并出的 `tools` 或 `mcpServers` 当作原生身份或恢复目标的一部分。Runtime 默认值改变后，resume 或 load 验证原 Runtime 归属，按持久 ID、cwd 和本次合并的选项调用 SDK 并核对返回身份；默认值变化本身不构成恢复身份不一致。

## 验收要求

- RuntimeCore.start 和 Core 构造不应用 Session 默认值。
- 创建 Session 时覆盖和持久保存权限预设。更新 Runtime 预设后，恢复仍使用 Session 的初始配置，历史 load 使用自身输入。
- Runtime 更新 `tools` 或 `mcpServers` 后无需重启，下一次 create/resume/load 使用新默认值。已经打开的 Session 保持原运行。
- 验证工具选项的继承、同名覆盖、显式关闭、SDK 默认值以及开启请求降级。
- 用受控 Codex 对端验证 `disableSubagents: true` 在 open、resume 和 load 中发送两项关闭配置，且不调用 `config/read`。
- 验证 `restrictLocal` 与 MCP 可以同时配置。检查原生工具声明并用隔离探针验证本地读、写和 exec 的限制。Codex 声明 `apply_patch` 时，验证该例外仍可修改本地测试文件。
- MCP 验证同名替换保持位置、新名称按 Session 顺序追加、空 Session 列表不清空默认项，以及重复名称被拒绝。
- 显式 MCP 列表为空时，验证 MASS 不额外向原生层注入默认 server；需要排除 Codex ambient server 时，在 `launch` 模式下通过 `launch.env` 的隔离 `CODEX_HOME` 验证，`connect` 模式下验证对 MCP `${ENV_VAR}` 引用、`envHeaders` 和 `bearerTokenEnvVar` 的启动前拒绝与字面值/文件值的支持。
- 非回环明文 URL、URL userinfo、SSE 的 HTTP-only 认证字段必须被拒绝。
- 文件引用校验覆盖绝对路径约束、缺失文件与键、合并优先级及恢复时重新读取。
- 显式 Session MCP 在 Runtime 启动和原生副作用前完成公共结构校验；类型不支持在本次原生副作用前失败。
- 合并后的 Runtime 默认 tools 和 MCP server 不写入 Session spec。改变这两项默认值后仍可恢复原 Session。
