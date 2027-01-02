import "./jsonrpc-session-v7.tsp";
import "../shared/history-models.tsp";

namespace MASS.Design.RPC.V7;

model SessionQuery extends OmitProperties<
  MASS.Design.SessionQuery,
  "page" | "runtimeRef"
> {
  runtimeRef?: RuntimeRef;
}

alias HistoryQuery = OmitProperties<
  MASS.Design.HistoryQuery,
  "after" | "limit"
>;

model HistoryPage extends OmitProperties<MASS.Design.HistoryPage, "events"> {
  events: HistoryEvent[];
}

model EventAgent {
  runtimeRef: RuntimeRef;
  sessionId: AgentSDK.NonEmptyString;
}

/** 按 namespace 与 sessionName 标识 MASS Session；agent 是事实产生时的原生来源。 */
model ObservedEvent<T extends Reflection.Model> extends OmitProperties<
  T,
  "sessionId" | "replay"
> {
  /** 旧记录没有可证明的来源时省略，不使用当前绑定补填。 */
  agent?: EventAgent;
}

union HistoryEvent {
  ObservedEvent<DialogueUserEvent>,
  ObservedEvent<HistoryCoverageEvent>,
  ObservedEvent<HistoryItemEvent<
    AgentSDK.EventName.AgentMessage,
    AgentSDK.MessagePayload
  >>,
  ObservedEvent<HistoryItemEvent<
    AgentSDK.EventName.AgentThinking,
    AgentSDK.MessagePayload
  >>,
  ObservedEvent<HistoryItemEvent<
    AgentSDK.EventName.ToolCall,
    AgentSDK.ToolCallPayload
  >>,
  ObservedEvent<HistoryItemEvent<
    AgentSDK.EventName.ToolResult,
    AgentSDK.ToolResultPayload
  >>,
}

alias ObservedItem<
  Type extends string,
  Payload
> = ObservedEvent<AgentSDK.ItemEvent<Type, Payload, LiveAddress>>;

alias ObservedLive<
  Type extends string,
  Payload
> = ObservedEvent<AgentSDK.SessionEvent<Type, Payload, LiveAddress>>;

union SessionEvent {
  HistoryEvent,
  ObservedItem<AgentSDK.EventName.AgentMessage, AgentSDK.MessagePayload>,
  ObservedItem<AgentSDK.EventName.AgentThinking, AgentSDK.MessagePayload>,
  ObservedItem<AgentSDK.EventName.MessageChunk, AgentSDK.MessagePayload>,
  ObservedItem<AgentSDK.EventName.ThinkingChunk, AgentSDK.MessagePayload>,
  ObservedItem<AgentSDK.EventName.ToolCall, AgentSDK.ToolCallPayload>,
  ObservedItem<AgentSDK.EventName.ToolResult, AgentSDK.ToolResultPayload>,
  ObservedItem<AgentSDK.EventName.ToolCallChunk, AgentSDK.ToolChunkPayload>,
  ObservedLive<AgentSDK.EventName.StateUpdate, AgentSDK.StateUpdate>,
  ObservedLive<
    AgentSDK.EventName.Error,
    {
      message: AgentSDK.NonEmptyString,
      reason?: string,
    }
  >,
  ObservedEvent<AgentSDK.StandaloneNativeEvent<LiveAddress>>,
  ObservedLive<AgentSDK.EventName.InfoUpdate, AgentSDK.InfoUpdate>,
  ObservedLive<
    AgentSDK.EventName.ConfigOptionUpdate,
    {
      configOptions: AgentSDK.ConfigOption[],
    }
  >,
  ObservedLive<
    AgentSDK.EventName.AvailableCommandsUpdate,
    {
      availableCommands: AgentSDK.AvailableCommand[],
    }
  >,
  ObservedLive<AgentSDK.EventName.UsageUpdate, AgentSDK.UsageUpdate>,
  ObservedLive<
    AgentSDK.EventName.InteractionRequested,
    {
      interaction: AgentSDK.InteractionRef,
      request: AgentSDK.InteractionRequest,
      blocking: boolean,
    }
  >,
  ObservedLive<
    AgentSDK.EventName.InteractionClosed,
    {
      interaction: AgentSDK.InteractionRef,
      outcome: "answered" | "completed" | "cancelled" | "expired" | "failed",
      reason?: string,
    }
  >,
}

interface SessionObservationMethods {
  `session/list`(query?: SessionQuery, page?: PageRequest): Page<Session>;
  `session/history`(
    sessionRef: SessionRef,
    query?: HistoryQuery,
    page?: PageRequest,
  ): HistoryPage;
  `session/subscribe`(
    sessionRef: SessionRef,
    pendingInteractions?: boolean,
  ): MASS.Design.RPC.Subscribed;
  `session/unsubscribe`(subscriptionId: AgentSDK.NonEmptyString): null;
}

interface SessionObservationNotifications {
  `session/event`(subscriptionId: string, event: SessionEvent): void;
  `subscription/closed`(
    subscriptionId: string,
    error?: MASS.Design.OperationError,
  ): void;
}
