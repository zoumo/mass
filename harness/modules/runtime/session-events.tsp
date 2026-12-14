import "@zoumo/agent-sdk-typespec";
import "./models.tsp";

namespace MASS.Design;

using AgentSDK;

/** MASS 在 SDK 事件上补齐原运行的寻址。 */
model SessionEventAddress {
  `namespace`: AgentSDK.NonEmptyString;
  sessionName: AgentSDK.NonEmptyString;
}

model HistoryEventAddress extends SessionEventAddress {
  /** 只有显式 load 使用此来源；它不授予交互控制权限。 */
  replay?: {
    loadId: string;
    nativeRecordId?: string;
    nativeParentId?: string;
  };
}

/** 公共事件类型采用 SDK 的普通事件集合。 */
alias SessionEventType = AgentSDK.EventType;

/** 实时订阅可收到 SDK 实时事件和显式加载的历史事实。
 * RuntimeSession 将 SDK 回放标记转换为内部加载进度，交由 Service 结算。 */
union SessionEvent {
  live: AgentSDK.Event<{
    ...SessionEventAddress,
    replay?: never,
  }>,
  history: HistoryEvent,
}

/** 历史页只返回完整业务事实，保留显式加载来源。 */
union HistoryEvent {
  userMessage: HistoryItemEvent<EventName.UserMessage, MessagePayload>,
  agentMessage: HistoryItemEvent<EventName.AgentMessage, MessagePayload>,
  agentThinking: HistoryItemEvent<EventName.AgentThinking, MessagePayload>,
  toolCall: HistoryItemEvent<EventName.ToolCall, ToolCallPayload>,
  toolResult: HistoryItemEvent<EventName.ToolResult, ToolResultPayload>,
}

model HistoryItemEvent<Type extends string, Payload> extends AgentSDK.ItemEvent<
  Type,
  Payload,
  HistoryEventAddress
> {
  native?: never;
}
