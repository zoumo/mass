import "../../../tools/typespec/agent-sdk/harness/modules/agent/events.tsp";
import "./models.tsp";

namespace MASS.Design;

/** MASS 在 SDK 事件上补齐原运行的寻址与可选历史来源。 */
model SessionEventAddress {
  `namespace`: AgentSDK.NonEmptyString;
  sessionName: AgentSDK.NonEmptyString;

  /** 只有显式 load 使用此来源；它不授予交互控制权限。 */
  replay?: {
    loadId: string;
    nativeRecordId?: string;
    nativeParentId?: string;
  };
}

alias HistoryReplayType = "session.history_replay";
alias SessionEventType = AgentSDK.EventType | HistoryReplayType;

/** 实时、持久化与查询使用相同的扁平信封。 */
union SessionEvent {
  live: AgentSDK.Event<SessionEventAddress>,
  historyReplay: HistoryReplayEvent,
}

/** MASS 为每个历史控制事件生成 UUID。控制事件保留宿主扩展值。 */
model HistoryReplayEvent {
  ...OmitProperties<
    AgentSDK.SessionEvent<
      HistoryReplayType,
      HistoryReplayPayload,
      SessionEventAddress
    >,
    "_meta"
  >;
  _meta?: Record<unknown>;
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

/** Service 将原生工作状态投影为会话状态，缺少当前观察时为 null。 */
alias ObservedSessionState =
  | SessionState.idle
  | SessionState.running
  | SessionState.requires_action
  | null;
