import "../../shared/models.tsp";
import "./session-config.tsp";
import "./interactions.tsp";
import "./models.tsp";

namespace MASS.Design;

enum SessionEventType {
  historyReplay: "session.history_replay",
  userMessage: "user.message",
  agentMessage: "agent.message",
  agentThinking: "agent.thinking",
  agentToolCall: "agent.tool_call",
  agentToolResult: "agent.tool_result",
  agentMessageChunk: "agent.message_chunk",
  agentThinkingChunk: "agent.thinking_chunk",
  agentToolCallChunk: "agent.tool_call_chunk",
  sessionStateUpdate: "session.state_update",
  sessionError: "session.error",
  unsupportedNativeEvent: "session.unsupported_native_event",
  sessionInfoUpdate: "session.info_update",
  sessionConfigOptionUpdate: "session.config_option_update",
  sessionAvailableCommandsUpdate: "session.available_commands_update",
  sessionUsageUpdate: "session.usage_update",
  interactionRequested: "session.interaction_requested",
  interactionClosed: "session.interaction_closed",
}

/** 实时、持久存储与历史读取共用的信封；adapter 根据打开或恢复时固定的名称补齐后交付，不要求补查 MetaStore。 */
model SessionEventBase<Type extends SessionEventType = SessionEventType> {
  /** 显式 load 的历史来源；不授予当前运行或交互控制权限。 */
  replay?: {
    loadId: string;
    nativeRecordId?: string;
    nativeParentId?: string;
  };

  /** SDK 实时事件保留原 UUID；同一事件发布、持久保存与重试保持不变。
   * 仅用于唯一标识，不表示顺序，不替代分页游标；暂不做原生事件去重。
   * 显式 load 的历史控制事件和 Runtime 生成的 URL 交互结算事件使用独立 UUID。 */
  @minLength(1)
  @format("uuid")
  eventId: string;

  @minLength(1)
  `namespace`: string;

  @minLength(1)
  sessionName: string;

  @minLength(1)
  sessionId: string;

  type: Type;

  /** SDK 实时事件保留原时间。MASS 控制事件使用对应的观察或生命周期时间。Service/Store 保留该时间。 */
  time: utcDateTime;

  /** 条目事件提供；预览与完整事实相同，工具调用与结果共享条目身份。 */
  @minLength(1)
  itemId?: string;

  /** 扩展 map：字符串键、任意类型值，对应 Go map[string]any。
   * unknown 在此表示明确允许的任意扩展值，不是待决占位。 */
  _meta?: Record<unknown>;
}

/** 复用公共信封，但每个联合分支固定 type 与 payload；不再允许任意配对。 */
model SessionEventOf<Type extends SessionEventType, Payload extends {}>
  extends SessionEventBase<Type> {
  payload: Payload;
}

/** 消息与工具均需条目身份；会话事件不虚构 itemId。 */
model ItemSessionEventOf<
  Type extends SessionEventType,
  Payload extends {}
> extends SessionEventOf<Type, Payload> {
  @minLength(1)
  itemId: string;
}

union SessionEvent {
  historyReplay: SessionEventOf<
    SessionEventType.historyReplay,
    HistoryReplayPayload
  >,
  userMessage: ItemSessionEventOf<
    SessionEventType.userMessage,
    MessageEventPayload
  >,
  agentMessage: ItemSessionEventOf<
    SessionEventType.agentMessage,
    MessageEventPayload
  >,
  agentThinking: ItemSessionEventOf<
    SessionEventType.agentThinking,
    MessageEventPayload
  >,
  agentMessageChunk: ItemSessionEventOf<
    SessionEventType.agentMessageChunk,
    MessageEventPayload
  >,
  agentThinkingChunk: ItemSessionEventOf<
    SessionEventType.agentThinkingChunk,
    MessageEventPayload
  >,
  agentToolCall: ItemSessionEventOf<
    SessionEventType.agentToolCall,
    ToolCallEventPayload
  >,
  agentToolResult: ItemSessionEventOf<
    SessionEventType.agentToolResult,
    ToolResultEventPayload
  >,
  agentToolCallChunk: ItemSessionEventOf<
    SessionEventType.agentToolCallChunk,
    ToolChunkEventPayload
  >,
  sessionStateUpdate: SessionEventOf<
    SessionEventType.sessionStateUpdate,
    SessionStateEventPayload
  >,
  sessionError: SessionEventOf<
    SessionEventType.sessionError,
    SessionErrorEventPayload
  >,
  unsupportedNativeEvent: SessionEventOf<
    SessionEventType.unsupportedNativeEvent,
    UnsupportedNativeEventPayload
  >,
  sessionInfoUpdate: SessionEventOf<
    SessionEventType.sessionInfoUpdate,
    SessionInfoEventPayload
  >,
  sessionConfigOptionUpdate: SessionEventOf<
    SessionEventType.sessionConfigOptionUpdate,
    SessionConfigEventPayload
  >,
  sessionAvailableCommandsUpdate: SessionEventOf<
    SessionEventType.sessionAvailableCommandsUpdate,
    SessionCommandsEventPayload
  >,
  sessionUsageUpdate: SessionEventOf<
    SessionEventType.sessionUsageUpdate,
    SessionUsageEventPayload
  >,
  interactionRequested: SessionEventOf<
    SessionEventType.interactionRequested,
    InteractionRequestedEventPayload
  >,
  interactionClosed: SessionEventOf<
    SessionEventType.interactionClosed,
    InteractionClosedEventPayload
  >,
}

/** 同一会话恢复与原生回放生命周期，不代表本地提交/分发完成；不持久化。 */
model HistoryReplayPayload {
  loadId: string;
  phase: "started" | "native_completed" | "failed" | "canceled";

  /** Driver 明确声明所读保留历史范围，不声称恢复已删除正文。 */
  retainedScope: string;

  /** started/native_completed 必须提供，ID 须与外层相同；成功后保留此运行。 */
  resumedSession?: Execution.DriverSession;

  /** 仅原生当前观察，不从历史推导；没有证据时省略或 null。 */
  currentState?: ObservedSessionState;

  error?: OperationError;
}

/** message 与 thinking 共用同一消息模型，仅由事件 type 区分含义。
 * messageId/itemId 定位条目；内部多个独立 ContentBlock 按同一规则保序处理。
 * chunk 的 content 只表示本次追加；MASS 不跨事件保存或拼接 delta。 */
model MessageEventPayload {
  @minLength(1)
  messageId: string;

  @minItems(1)
  content: ContentBlock[];

  phase?: string;
}

alias ToolStatus =
  | "pending"
  | "in_progress"
  | "completed"
  | "failed"
  | "declined"
  | "unknown";

/** SDK 的封闭动作分类；与具体 provider 的工具名独立。 */
alias ToolKind =
  | "read"
  | "edit"
  | "delete"
  | "move"
  | "search"
  | "execute"
  | "think"
  | "fetch"
  | "switch_mode"
  | "other";

/** 调用与结果共有的可选描述和实际输出；不包装 ContentBlock。 */
model ToolEventFields {
  @minLength(1)
  id: string;

  kind: ToolKind;

  /** SDK 工具身份；不使用旧 MASS name 字段。 */
  @minLength(1)
  toolName: string;

  /** agent、dynamic、mcp 或非空 mcp:<server>。 */
  @pattern("^(agent|dynamic|mcp|mcp:[\\s\\S]+)$")
  provider: string;

  title?: string;
  phase?: string;
  inputRepresentation?: string;
  rawOutput?: EventJsonValue;
  content?: ContentBlock[];
  exitCode?: integer;

  @minValue(0)
  durationMs?: numeric;

  output?: {
    availability: "provided" | "unavailable";
    completeness: "retained" | "truncated" | "unknown";
    truncation?: {
      @minValue(0)
      retainedBytes: integer;

      @minValue(0)
      omittedBytes?: integer;
    };
  };
}

model ToolCallEventPayload extends ToolEventFields {
  rawInput: EventJsonValue;
  status?: ToolStatus;
}

model ToolResultEventPayload extends ToolEventFields {
  status: ToolStatus;
  rawInput?: EventJsonValue;
}

/** 参数片段或工具输出片段均为追加内容；参数片段不要求已是合法 JSON。 */
model ToolChunkEventPayload {
  @minLength(1)
  id: string;

  @minItems(1)
  content: ContentBlock[];
}

/** adapter 只报告工作观察，不决定 Service 的打开或 close 状态。
 * 未知用 null，不虚构 idle；共享值类型不依赖 Service 资源 DTO。 */
alias ObservedSessionState =
  | SessionState.idle
  | SessionState.running
  | SessionState.requires_action
  | null;

model SessionStateEventPayload {
  previousState: ObservedSessionState;
  state: ObservedSessionState;
  stopReason?: string;
  error?: {
    code?: integer | string;
    message: string;
  };
}

/** SDK 原生诊断保留完整 JSON 对象，包括显式 null 和未知字段。 */
model UnsupportedNativeEventPayload {
  @minLength(1)
  agentType: string;

  raw: Record<EventJsonValue>;
}

union EventJsonValue {
  null,
  boolean,
  numeric,
  string,
  EventJsonValue[],
  Record<EventJsonValue>,
}

model SessionErrorEventPayload {
  @minLength(1)
  message: string;

  reason?: string;
}

/** 至少提供一个观察字段。 */
union SessionInfoEventPayload {
  title: {
    title: string,
    updatedAt?: utcDateTime,
  },
  timestamp: {
    title?: string,
    updatedAt: utcDateTime,
  },
}

/** 配置通知是完整列表快照；这与消息 chunk 的追加语义不同。 */
model SessionConfigEventPayload {
  configOptions: SessionConfigOption[];
}

model SessionCommandsEventPayload {
  availableCommands: {
    @minLength(1)
    name: string;

    description: string;
  }[];
}

model SessionUsageEventPayload {
  used: integer;
  size: integer;
  cost?: {
    amount: decimal;
    currency: string;
  };
}
