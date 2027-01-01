import "@zoumo/agent-sdk-typespec";
import "../../shared/models.tsp";
import "./session-config.tsp";

namespace MASS.Design.Execution;

/** SDK 原生模型目录条目在 MASS 中的字段映射。ID 与推理强度均为原生值。 */
model RuntimeModel {
  id: AgentSDK.NonEmptyString;
  name?: string;
  description?: string;
  isDefault?: boolean;
  reasoningEfforts?: RuntimeModelReasoningEffort[];
  defaultReasoningEffort?: AgentSDK.NonEmptyString;
}

model RuntimeModelReasoningEffort {
  id: AgentSDK.NonEmptyString;
  description?: string;
}

/** Session 级 MCP server 声明；Runtime 可保存默认列表，Session 可按名称覆盖。 */
model MCPServer {
  /** 在同一个有效列表中唯一；具体 Runtime 类型可追加名称约束。 */
  @minLength(1)
  name: string;

  /** stdio 使用 command/args/env/envFrom/cwd，http 与 sse 使用 url/headers/headersFrom。 */
  type: "stdio" | "http" | "sse";

  /** stdio 必填，表示启动 MCP server 的命令。 */
  command?: string;

  /** stdio 参数。 */
  args?: string[];

  /** stdio 子进程环境变量。 */
  env?: MCPNamedValue[];

  /** 从文件批量加载 stdio 子进程环境变量。 */
  envFrom?: MCPImportSource[];

  /** stdio 工作目录；具体 Runtime 类型决定是否支持。 */
  cwd?: string;

  /** http 或 sse 必填。 */
  url?: string;

  /** http 或 sse 请求头。 */
  headers?: MCPNamedValue[];

  /** 从文件批量加载 http 或 sse 请求头。 */
  headersFrom?: MCPImportSource[];

  /** 由环境变量名解析 HTTP 请求头；仅 HTTP，具体 Runtime 类型决定是否支持。 */
  envHeaders?: Record<string>;

  /** 从指定环境变量取得 Bearer token；仅 HTTP，具体 Runtime 类型决定是否支持。 */
  bearerTokenEnvVar?: string;
}

/** name 指定目标名称。value 与 valueFrom 必须且只能出现一个。 */
model MCPNamedValue {
  name: string;
  value?: string;
  valueFrom?: MCPValueSource;
}

model MCPValueSource {
  fileKeyRef: MCPFileKeyRef;
}

model MCPFileKeyRef {
  path: string;
  key: string;
}

model MCPImportSource {
  fileRef: MCPFileRef;
}

model MCPFileRef {
  path: string;
}

/** 运行环境中的会话选项，不含资源名称、实例引用或版本字段。 */
model RuntimeSessionSpec {
  /** 初始显式期望配置；create/resume 传给 SDK，import 只保存，不属于恢复身份。 */
  config?: InitialSessionConfig;

  cwd: string;
  systemPrompt?: string;
  additionalDirs?: string[];

  /** 省略或 false 时透传全部 SDK 实时原文。true 时关闭，适用于本次附着。 */
  disableNativeEvents?: boolean;

  /** Service 已完成 Runtime 默认值与 Session 显式值的字段级合并；SDK 决定省略字段的默认值。 */
  tools?: AgentSDK.ToolOptions;

  /** 本次 Session 的完整有效 MCP server 列表；Service 已按名称合并 Runtime 默认值与
   * Session 显式项。省略表示未声明；空数组表示明确不额外声明 server（是否合并原生 ambient 配置取决于具体 provider 与运行模式）。 */
  mcpServers?: MCPServer[];
}

model SessionInfo {
  /** 原生会话 ID；不得为 . 或 ..，非法 ID 不得作为打开或恢复成功结果发布。 */
  sessionId: string;

  /** SDK Session.capabilities() 返回的本次附着快照。允许为空对象。 */
  capabilities: AgentSDK.Capabilities;

  /** SDK Session.effectiveTools() 返回的本次工具配置。 */
  effectiveTools: AgentSDK.EffectiveTools;

  /** 普通恢复可能提供 SDK 补读报告；报告不证明 MASS 已收到并持久化该范围。 */
  historyCoverage?: AgentSDK.HistoryCoverageReport;
}

/** Service 在构造并打开 RuntimeSession（对应创建、恢复与历史回放的 RuntimeSession.open）时传入；adapter 只保存当前运行绑定，不查询资源目录。 */
model SessionAddress {
  @minLength(1)
  `namespace`: string;

  @minLength(1)
  sessionName: string;
}
