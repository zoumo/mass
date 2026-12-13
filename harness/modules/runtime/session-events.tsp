import "@zoumo/agent-sdk-typespec";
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

/** 公共事件类型采用 SDK 的普通事件集合。 */
alias SessionEventType = AgentSDK.EventType;

/** 实时、持久化与查询使用相同的扁平信封。只有实时事件可以携带 native。
 * RuntimeSession 将 SDK 回放标记转换为内部加载进度，交由 Service 结算。 */
alias SessionEvent = AgentSDK.Event<SessionEventAddress>;

/** Service 将原生工作状态投影为会话状态，缺少当前观察时为 null。 */
alias ObservedSessionState =
  | SessionState.idle
  | SessionState.running
  | SessionState.requires_action
  | null;
