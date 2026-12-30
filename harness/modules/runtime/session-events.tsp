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

alias LiveAddress = {
  ...SessionEventAddress;
  replay?: never;
};

alias SDKLiveEvent = AgentSDK.Event<LiveAddress>;

/** Runtime 到 Service 的内部观察仍携带原生身份及待投影用户事实。 */
alias RuntimeObservation = AgentSDK.Event<HistoryEventAddress>;

/** 复用 SDK 事件分支。SDK user.message 仅作内部观察，不在线上发布。 */
union LiveEvent {
  SDKLiveEvent.agentMessage,
  SDKLiveEvent.agentThinking,
  SDKLiveEvent.messageChunk,
  SDKLiveEvent.thinkingChunk,
  SDKLiveEvent.toolCall,
  SDKLiveEvent.toolResult,
  SDKLiveEvent.toolCallChunk,
  SDKLiveEvent.stateUpdate,
  SDKLiveEvent.error,
  SDKLiveEvent.nativeEvent,
  SDKLiveEvent.infoUpdate,
  SDKLiveEvent.configOptionUpdate,
  SDKLiveEvent.availableCommandsUpdate,
  SDKLiveEvent.usageUpdate,
  SDKLiveEvent.interactionRequested,
  SDKLiveEvent.interactionClosed,
}

/** 公共 sessionId 是 MASS Session UID，不是 SDK 信封中的原生 ID。 */
union SessionEvent {
  live: LiveEvent,
  history: HistoryEvent,
}

union SessionEventType {
  "dialogue.user",
  "session.history_coverage",
  EventName.AgentMessage,
  EventName.AgentThinking,
  EventName.MessageChunk,
  EventName.ThinkingChunk,
  EventName.ToolCall,
  EventName.ToolResult,
  EventName.ToolCallChunk,
  EventName.StateUpdate,
  EventName.Error,
  EventName.NativeEvent,
  EventName.InfoUpdate,
  EventName.ConfigOptionUpdate,
  EventName.AvailableCommandsUpdate,
  EventName.UsageUpdate,
  EventName.InteractionRequested,
  EventName.InteractionClosed,
}

/** 历史页只返回完整业务事实和覆盖状态，保留显式加载来源。 */
union HistoryEvent {
  dialogueUser: DialogueUserEvent,
  historyCoverage: HistoryCoverageEvent,
  agentMessage: HistoryItemEvent<EventName.AgentMessage, MessagePayload>,
  agentThinking: HistoryItemEvent<EventName.AgentThinking, MessagePayload>,
  toolCall: HistoryItemEvent<EventName.ToolCall, ToolCallPayload>,
  toolResult: HistoryItemEvent<EventName.ToolResult, ToolResultPayload>,
}

model DialogueUserEvent extends HistoryItemEvent<
  "dialogue.user",
  AgentSDK.DialogueUser
> {}

model HistoryCoveragePayload {
  /** 缺少可证的连续交付边界时只能报告 gap。 */
  status: "gap" | "complete";

  reason?: string;
}

model HistoryCoverageEvent extends HistoryItemEvent<
  "session.history_coverage",
  HistoryCoveragePayload
> {
  replay?: never;
}

model HistoryItemEvent<Type extends string, Payload> extends AgentSDK.ItemEvent<
  Type,
  Payload,
  HistoryEventAddress
> {
  native?: never;
}
