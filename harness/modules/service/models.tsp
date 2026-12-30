import "@zoumo/agent-sdk-typespec";
import "./observation.tsp";
import "../runtime/session-events.tsp";
import "../../shared/models.tsp";
import "../runtime/models.tsp";
import "../runtime/session-config.tsp";
import "../../shared/history-models.tsp";

namespace MASS.Design;

/** 原因字符串；各具体问题自行定义取值，不维护全局枚举或统一词表。 */
alias Reason = string;

/** 系统分配的 spec 版本，创建为 1；规范化后的 spec 改变时递增，Session 的 archived 不参与比较。 */
@minValue(1)
scalar Generation extends integer;

/** Kubernetes DNS subdomain 名称：小写字母、数字、连字符与点，最长 253 字符。 */
@minLength(1)
@maxLength(253)
@pattern("^[a-z0-9]([-a-z0-9]*[a-z0-9])?([.][a-z0-9]([-a-z0-9]*[a-z0-9])?)*$")
scalar ResourceName extends string;

/** Kubernetes namespace 名称采用 DNS label，非空且最长 63 字符。 */
@minLength(1)
@maxLength(63)
@pattern("^[a-z0-9]([-a-z0-9]*[a-z0-9])?$")
scalar NamespaceName extends string;

/** Runtime 与 Session 共用；namespace/name 创建后不可修改。 */
model ObjectMetadata {
  /** Runtime 为空；Session 必须提供非空 namespace。 */
  `namespace`: NamespaceName | "" = "";

  name: ResourceName;

  /** 系统生成，用于区分删除后同名重建的资源，不是名称唯一键。 */
  @visibility(Lifecycle.Read)
  uid: string;

  /** 资源首次持久创建的时间；更新、close、恢复、启停均不修改。 */
  @visibility(Lifecycle.Read)
  createdAt: utcDateTime;

  /** 系统维护的本资源 spec 版本。 */
  @visibility(Lifecycle.Read)
  generation: Generation;

  /** MetaStore 分配的不透明并发版本，与 generation 独立；从元数据权威后端恢复时保留；事件 SQL 重建不改变此值。
   * 对外资源只读；MetaStore 条件写入使用读取快照中的值。 */
  @visibility(Lifecycle.Read)
  resourceVersion: string;

  /** 任意字符串键值，不参与身份、筛选或索引；本版只保存和读回。 */
  annotations?: Record<string>;

  /** Kubernetes label 字符规则；不提供 selector 或索引。 */
  labels?: Record<string>;
}

/** 两种寻址形式互斥；sessionId 在全部 Runtime 和 namespace 中唯一。 */
union SessionRef {
  byName: {
    `namespace`: NamespaceName,
    name: ResourceName,
    sessionId?: never,
  },
  byId: {
    /** MASS Session UID（S）；不是原生 ID。 */
    sessionId: string,

    `namespace`?: never,
    name?: never,
  },
}

/** 可选的 close 前置条件；省略时保持普通 close 语义。 */
model SessionClosePrecondition {
  /** 调用者检查过的 Session metadata.resourceVersion，不得为空。 */
  @minLength(1)
  resourceVersion: string;
}

/** config 是类型专属配置，只保存秘密引用且公开结果不返回解析后的秘密；
 * tools、mcpServers 与 permissionPreset 是所属 Session 的默认值，不进入 config，
 * Runtime 启动和 Core 构造也不消费它们。 */
model RuntimeSpec {
  type: RuntimeType;
  config: RuntimeConfig;

  /** 本 Runtime 下 Session 的工具默认值。Session 同名字段覆盖此值，双方均省略时使用 SDK 默认值。 */
  tools?: AgentSDK.ToolOptions;

  /** 本 Runtime 下 Session 的 MCP server 默认值；Session 同名 server 整体覆盖并保持基准位置，
   * 新名称按 Session 顺序追加，Session 空列表不删除默认项。合并后非 nil 的列表是完整有效
   * server 集合；Runtime 与 Session 都省略时保留 provider ambient。 */
  mcpServers?: Execution.MCPServer[];

  /** 新建 Session 省略权限预设时使用。Service 将应用的预设保存在 Session 的初始配置中。 */
  permissionPreset?: PermissionPreset;
}

model RuntimeCreate {
  metadata: ObjectMetadata;
  spec: RuntimeSpec;
}

model RuntimeQuery {
  /** 按期望 spec.type 筛选，不代表当前运行使用的类型。 */
  type?: RuntimeType;

  state?: RuntimeState;
}

model Runtime {
  metadata: ObjectMetadata;
  spec: RuntimeSpec;
  status: RuntimeStatus;
}

model RuntimeStatus {
  state: RuntimeState;

  /** 当前运行已成功加载的 spec 版本；未启动或确认停止后不提供。 */
  appliedGeneration?: Generation;

  /** SDK Core.start() 返回的当前 Runtime 能力快照。快照可以为空对象，未建立时省略。 */
  capabilities?: AgentSDK.Capabilities;

  reason?: Reason;
}

/** 仅为一次模型发现的结果，不属于 Runtime 的持久资源或状态。 */
union RuntimeModelCatalog {
  available: {
    status: "available",
    models: Execution.RuntimeModel[],
  },
  unsupported: {
    status: "unsupported",
    models?: never,
  },
  unavailable: {
    status: "unavailable",
    models?: never,
  },
}

/** 会话运行选项来自运行时合同；资源层补充实例归属与归档标记。 */
model SessionSpec extends Execution.RuntimeSessionSpec {
  /** MASS 实例内共享的归档标记。新建为 false，由归档、解档与成功的显式恢复维护。 */
  @visibility(Lifecycle.Read)
  archived: boolean;

  /** 对外 Runtime 名称归属。Service 另外记录内部 Runtime UID，约束本机原生身份。 */
  runtimeRef: string;
}

/** 创建名称须符合 ResourceName 且不得为 UUID 形式；由 SessionService 按 session.md 的创建名称校验规则在副作用前拒绝。 */
model SessionCreate {
  metadata: ObjectMetadata;
  spec: SessionSpec;

  /** 仅本次 create 使用；省略则不发送输入，显式空输入拒绝。不得持久为恢复配置。 */
  initialInput?: SessionInput;
}

/** 持久 Session 身份与可选的本次输入证据；receipt 不属于资源。 */
model SessionCreated extends Session {
  initialInputReceipt?: InputReceipt;

  /** Session 提交后发生的输入错误不撤销创建。 */
  initialInputError?: OperationError;
}

model CredentialBinding {
  @minLength(1)
  id: string;

  @minValue(1)
  generation: integer;
}

/** 新绑定代次必须递增，目标文件由会话地址和绑定推导。 */
model CredentialRotation {
  sessionUid: string;
  resourceVersion: string;
  previousPath: string;
  previous: CredentialBinding;
  next: CredentialBinding;
}

model SessionResume {
  /** 仅离线且按 sessionId 调用。与 systemPrompt、initialInput 互斥，原子持久化授权文件引用。 */
  credentialRotation?: CredentialRotation;

  /** 省略为零输入，不持久或重放。 */
  initialInput?: SessionInput;

  /** 仅实际打开者覆盖本次追加系统指令，复用在线运行时忽略。省略使用保存值，空字符串清空本次恢复的追加值。 */
  systemPrompt?: string;
}

/** 实际原生 ID/cwd 验证及绑定提交之后才公开；回执不是持久字段。 */
model SessionResumed extends Session {
  /** 显式输入的本次证据。未知字段省略，失败时也保留已知关联。 */
  initialInputReceipt?: SessionInitialInputReceipt;

  /** 已恢复后输入失败或结果未知。恢复本身失败走外层错误。 */
  initialInputError?: OperationError;
}

/** 已恢复或已切换后的输入证据；部分结果保留已知字段。 */
model SessionInitialInputReceipt extends OmitProperties<
  InputReceipt,
  "submission" | "result"
> {
  submission?: InputReceipt.submission;
  result?: InputReceipt.result;
}

model SessionHandoff {
  runtimeRef: ResourceName;

  /** 调用者检查过的 Session metadata.generation；运行状态更新不影响准入。 */
  generation: Generation;

  /** 默认选择有权限的历史文本；true 表示不补入目标首问。 */
  withoutHistory?: boolean;

  /** 目标原生模型字面值；省略或空值沿用目标自身配置。 */
  `model`?: string;

  /** 目标原生 effort 字面值；省略或空值沿用目标自身配置。拒绝明确不支持或与已知档位冲突的值。 */
  effort?: string;

  /** 仅在目标提交且派发时可确认预期附着与配置后发送的新问题；省略不发问。 */
  initialInput?: SessionInput;
}

/** 返回本次交接的目标快照；不保证调用结束时该目标仍是当前路由。 */
model SessionHandedOff extends Session {
  history: "pending" | "unavailable" | "skipped" | "unchanged";
  resumed: boolean;
  sourceCleanup: "notNeeded" | "released" | "unconfirmed";
  initialInputReceipt?: SessionInitialInputReceipt;

  /** 切换已成但输入失败或结果未知；切换失败走外层错误。 */
  initialInputError?: OperationError;
}

/** 恢复已知原生会话并加载历史到新空目标；不发送业务输入。 */
model SessionLoad {
  /** 保存为新目标的初始显式配置，直接传入同一原生恢复连接。 */
  config?: InitialSessionConfig;

  /** 持久保存原文开关并用于本次及后续恢复。省略或 false 时开启。 */
  disableNativeEvents?: boolean;

  metadata: ObjectMetadata;
  runtimeRef: string;
  cwd: string;

  /** 待原生验证的已知原生 ID。结果中的 session.status.sessionId 是新分配的 S。 */
  sessionId: string;

  /** 本次 load 对 Runtime 工具默认值的显式覆盖；作为新 Session 的显式值持久保存，
   * 不复制合并后的 Runtime 默认值。 */
  tools?: AgentSDK.ToolOptions;

  /** 本次 load 对 Runtime MCP 默认值的显式覆盖；同名 server 替换默认项，
   * 新名称追加，空列表表示没有覆盖项；仅显式项写入新 Session spec。 */
  mcpServers?: Execution.MCPServer[];
}

model HistoryLoadStatus {
  loadId: string;
  phase:
    | "accepted"
    | "replaying"
    | "native_completed"
    | "completed"
    | "failed"
    | "canceled";
  nativeVerified: boolean;

  /** 已恢复同一个原生会话；成功后保留该运行供后续输入。 */
  nativeResumed: boolean;

  nativeCompleted: boolean;

  /** 全部提交与 publish 调用结算，不等于外部或异步动作读完。 */
  deliveryCompleted: boolean;

  /** 失败/取消结果不证明释放；清理结算后为 true。成功 load 保留运行，不要求此值为 true。 */
  cleanupCompleted: boolean;

  lastCommittedEventId?: string;
  error?: OperationError;
}

model SessionLoadAccepted {
  session: Session;
  loadId: string;
}

/** Session 归档范围与运行状态分别筛选。 */
union SessionArchiveFilter {
  "exclude",
  "only",
  "all",
}

model SessionQuery {
  /** 省略时查询全部 namespace。 */
  `namespace`?: NamespaceName;

  runtimeRef?: string;
  state?: SessionState;

  /** Service 省略时使用 exclude，MetaStore 省略时查询全部。 */
  archive?: SessionArchiveFilter;

  page?: PageRequest;
}

model Session {
  metadata: ObjectMetadata;
  spec: SessionSpec;
  status: SessionStatus;
}

/** 一次 setConfig 的持久 Session 和分阶段回执。 */
model ConfigUpdated {
  session: Session;
  receipt: ConfigReceipt;
}

/** Latest context observation saved for this Session, independent of this turn
 * and cumulative usage. Freshness is evaluated against the current local
 * attachment when the Session is read. */
model SessionContextUsage extends AgentSDK.ContextUsage {
  /** fresh only while the current local attachment has a successfully projected
   * observation. close, stream EOF, service restart and rebinding make a saved
   * observation stale without deleting its reading or observedAt. */
  freshness: "fresh" | "stale";
}

model SessionTokenUsage {
  totalTokens: int64;
  cacheReadTokens?: int64;
  cacheWriteTokens?: int64;
}

model SessionStatus {
  historyLoad?: HistoryLoadStatus;

  /** MASS 分配的全局唯一 S，与 metadata.uid 相等；close、离线与恢复均保留。 */
  sessionId: string;

  /** SDK 确认的原生会话标识；不得为 . 或 ..；不是 SessionRef 的 ID。 */
  nativeId: AgentSDK.NonEmptyString;

  /** 当前可证明的状态。重启时将缺少结算证明的旧在线状态校正为 unknown。 */
  state: SessionState;

  /** 本次会话运行已应用的 Session spec 版本，不是 Runtime 版本。 */
  appliedGeneration?: Generation;

  /** 本次会话运行所绑定的 Runtime spec 版本。 */
  runtimeGeneration?: Generation;

  /** SDK Session.capabilities() 返回的本次附着快照。快照可以为空对象。 */
  capabilities?: AgentSDK.Capabilities;

  /** SDK Session.effectiveTools() 返回的本次工具配置。确认 close 后清除。 */
  effectiveTools?: AgentSDK.EffectiveTools;

  /** 只保存主 Session 的上下文快照。
   * 没有观测时省略，不从其他用量推导，也不显示为零。 */
  contextUsage?: SessionContextUsage;

  tokenUsage?: SessionTokenUsage;
  reason?: Reason;
}

model Page<T> {
  items: T[];
  next?: PageCursor;
}
