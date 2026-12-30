import "@zoumo/agent-sdk-typespec";
import "./models.tsp";
import "./session-events.tsp";
import "./event-stream.tsp";

namespace MASS.Design.Execution;

/** 同一 Session 有序交付的内部加载进度，仅由 Service 结算。 */
model LoadControl {
  ...SessionAddress;
  sessionId: string;
  loadId: string;
  phase: "started" | "native_completed" | "failed" | "canceled";

  /** started 与 native_completed 携带已核验的同一会话。 */
  resumedSession?: SessionInfo;
}

model OpenRequest {
  spec: RuntimeSessionSpec;
  resumeId?: string;
  loadId?: string;
  overridePrompt?: boolean;
  recoverHistory?: boolean;
  historyAnchor?: AgentSDK.HistoryCoverageAnchor;
}

/** 启动后由 Service 观察终态，包括没有 Session 的运行。取消等待不停止对象。 */
interface RuntimeCore {
  start(): AgentSDK.Capabilities | OperationError;
  validateInitialInput(input: SessionInput): void | OperationError;
  newSession(address: SessionAddress): RuntimeSession;
  wait(): void | OperationError;
  stop(): void | OperationError;
}

/** 已启动 Core 的可选模型发现能力。遵循 SDK 原生目录与快照语义，不创建业务 Session。 */
interface RuntimeModelLister {
  listModels(refresh?: boolean): RuntimeModel[] | OperationError;
}

/** 已启动 Core 的可选能力，按主会话 ID 操作持久记录。 */
interface SessionArchiver {
  setSessionArchived(sessionId: string, archived: boolean):
    | void
    | OperationError;
}

/** 强制归档时在关闭前尝试一次普通中断。 */
interface ArchiveInterrupter {
  interruptForArchive(): void;
}

/** 每次附着独占一个对象。控制只作用于该对象，不得按持久 ID 重新选择目标。 */
interface RuntimeSession {
  /** 读取当前附着的前台状态与明确报告的后台工作。不派发原生请求，可独立于事件流读取。 */
  status(): AgentSDK.SessionStatus;
  /** 同一次附着始终返回同一条流，只允许一个消费者。观察中断不证明资源已释放。 */
  events(): EventStream<RuntimeObservation | LoadControl>;
  /** 缺省创建，提供原生 resumeId 时只恢复原会话。loadId 要求 resumeId；open 不提交输入。
   * 通过 events() 异步交付加载进度与历史事件，open 等待本次回放结算并返回 SessionInfo。
   * 按持久 ID、目录、权限与本次选项请求 SDK。成功返回相同 ID 才可接管，失败不创建替代。 */
  open(request: OpenRequest): SessionInfo | OperationError;
  wait(): void | OperationError;
  close(): void | OperationError;
  cancelHistoryLoad(): void | OperationError;
  sendPrompt(input: SessionInput): InputReceipt | OperationError;
  inject(input: SessionInput): InjectReceipt | InjectFailure;
  cancel(): CancelReceipt | CancelFailure;
  answerInteraction(interaction: InteractionRef, answer: InteractionAnswer):
    | InteractionReceipt
    | OperationError;
  pendingInteractions(): SessionEvent[] | OperationError;
  setConfig(change: RuntimeConfigChange): ConfigReceipt | OperationError;
  setTitle(title: string): void | OperationError;
}

/** 可用时，Service 用 SDK 请求提交原话并取得可持久化的 SDK 事实。 */
interface UserInputSession {
  submitUserInput(input: AgentSDK.UserSubmitRequest):
    | AgentSDK.UserSubmitResult
    | OperationError;
}
