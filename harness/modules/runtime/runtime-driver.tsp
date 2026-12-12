import "@zoumo/agent-sdk-typespec";
import "./models.tsp";
import "./session-events.tsp";
import "./event-stream.tsp";

namespace MASS.Design.Execution;

/** 同一 Driver 有序交付的内部加载进度，仅由 Service 结算。 */
model LoadControl {
  ...DriverSessionAddress;
  sessionId: string;
  loadId: string;
  phase: "started" | "native_completed" | "failed" | "canceled";

  /** started 与 native_completed 携带已核验的同一会话。 */
  resumedSession?: DriverSession;
}

/** 绑定具体运行资源。内部维护恢复材料、运行代际及事件来源；不读写资源目录。
 * sessionId 由Service 模块从名称解析得到。命令接纳时固定原运行，旧操作不转向新运行。
 * 每个 Driver 一条事件流，由 Service 独占消费并按 sessionId 路由。 */
interface RuntimeDriver {
  /** Service 已固定 loadId/预期身份并建立接收绑定。异步恢复与回放；先验证来源。
   * spec 已包含当前 Runtime 默认值与本次显式覆盖合并后的 cwd、config、tools 和 mcpServers。
   * Codex 和 Claude 使用 SDK 的可选历史恢复能力并保存私有恢复材料。
   * Driver 从同一 SDK 流接收历史、完成标记和实时事件。Driver 核对会话绑定仍健康，
   * 将 SDK 完成标记映射为内部 native_completed，再转发实时事件。成功保留原运行。 */
  loadSession(
    sessionId: string,
    address: DriverSessionAddress,
    spec: DriverSessionSpec,
    loadId: string,
  ): void | OperationError;

  /** 取消己方原 load；成功须确认本次恢复资源释放，未知报错。
   * 回放终止沿同一流表达；已结束的原生读取不发送第二个终止标记。
   * Service 本地 completed 后拒绝此操作，普通运行改用 cancel/closeSession。 */
  cancelHistoryLoad(sessionId: string, loadId: string): void | OperationError;
  /** 取得本 Driver 唯一事件流，多个 Session 共用；不是广播订阅。
   * Service 在 start 前取得并开始接收；取得本身不启动 Agent。
   * 重复取得报错，不创建第二条流或原生连接；流终止后不能重新订阅补历史。
   * 保证同一 Session 内已接纳事件的顺序，不承诺跨 Session 的业务顺序。
   * 有界背压、隔离、停止排空及错误终止见 events.md。 */
  events(): EventStream<SessionEvent | LoadControl> | OperationError;

  /** 取得本类型的运行资源；重复启动不创建第二个所有者。
   * 本地 Codex Driver 从共享 Core 提供可晚订阅的进程退出证据，覆盖零个 Session 的运行。 */
  start(): AgentSDK.Capabilities | OperationError;

  /** Service 模块排空会话后调用；停止期间继续消费事件，不能先关闭接收。
   * 正常停止释放运行资源并在已接纳事件交付后结束流；EOF 不代表业务成功。
   * 仍有在途使用时拒绝，结果未知时保留清理责任，不假装正常终止。 */
  stop(): void | OperationError;

  /** 接纳时固定名称；原生 ID 不得为 . 或 ..；adapter 校验 ID 并补齐事件名称后才向共享流交付，非法返回须结算原操作资源。 */
  openSession(address: DriverSessionAddress, spec: DriverSessionSpec):
    | DriverSession
    | OperationError;

  /** 内部验证和读取恢复材料；输入与返回 ID 均不得为 . 或 ..；恢复原会话，不能以新建替代。 */
  resumeSession(
    sessionId: string,
    address: DriverSessionAddress,
    spec: DriverSessionSpec,
  ): DriverSession | OperationError;

  sendPrompt(sessionId: string, input: SessionInput):
    | InputReceipt
    | OperationError;

  answerInteraction(
    sessionId: string,
    interaction: InteractionRef,
    answer: InteractionAnswer,
  ): InteractionReceipt | OperationError;

  cancel(sessionId: string): CancelReceipt | OperationError;

  /** Service 可从任意 Session 状态接纳 close，包括正在工作或发送输入。
   * 成功须确认 SDK close 成功，或在本地进程确认意外退出后收到 SDK 释放证据。两种情况均须排空 Driver 已接纳的输出。
   * 保留恢复材料。失败由 Service 保持 closing 并决定公开原因。
   * 并发及重复调用安全，结果可重复读取；不自动重试、cancel、interrupt、force kill 或做额外健康探测。 */
  closeSession(sessionId: string): void | OperationError;
}

/** 可选的显式输入创建能力；不支持时在打开原生会话前拒绝。 */
interface CreationDriver {
  /** 仅校验，不能打开会话或提交输入。 */
  validateInitialInput(input: SessionInput): void | OperationError;

  /** 先登记工作，再提交显式输入；验证真实身份后返回原所有者的回执。 */
  openSessionWithInput(
    address: DriverSessionAddress,
    spec: DriverSessionSpec,
    input: SessionInput,
  ): DriverSession | OperationError;
}

/** 可选的显式恢复输入能力；校验先于原生副作用。 */
interface ResumptionDriver {
  validateInitialInput(input: SessionInput): void | OperationError;

  /** 按 SDK 合同恢复并核对原会话身份，在原绑定提交显式输入。
   * 实际观察原 ID/cwd 之前不返回成功或发布事实；失败清理不撤销业务效果。 */
  resumeSessionWithInput(
    sessionId: string,
    address: DriverSessionAddress,
    spec: DriverSessionSpec,
    input: SessionInput,
  ): DriverSession | OperationError;
}

/** 在当前在线附着设置显示标题的可选能力。 */
interface SessionTitleDriver {
  /** 固定原 SDK Session 并调用可选标题 setter。不支持时返回 unsupported。
   * 不发送输入、不恢复、不重试。成功表示原生接受请求，不表示读回确认。 */
  setSessionTitle(sessionId: string, title: string): void | OperationError;
}

/** 可选能力；不支持时返回 unsupported，不强制所有自定义 Driver 实现。 */
interface SessionConfigDriver {
  /** 固定原 SDK Session 并调用 ConfigController.SetConfig；不等待 idle、不重启、不重试。
   * 接受证据保留缺失/false/true；Go 映射保留失败 receipt 与 error。 */
  setSessionConfig(sessionId: string, change: DriverConfigChange):
    | ConfigReceipt
    | OperationError;
}

/** Optional context injection; unsupported is explicit and never falls back to a prompt. */
interface InjectDriver {
  /** Append context through the original native Session without starting, steering,
   * interrupting, queuing or retrying work. Shares input admission with sendPrompt.
   * Preserve actual acceptance, including false/absent evidence and failure receipts. */
  inject(sessionId: string, input: SessionInput): InjectReceipt | InjectFailure;
}

/** 可选的只读待答交互查询能力；不支持时由调用方保持既有实时流。 */
interface PendingInteractionDriver {
  /** 返回当前有效运行在原生 SDK 附着内仍可回答的原 session.interaction_requested 事件副本。
   * 运行已替换、关闭或不可用时不返回旧运行的候选；原生不支持时回报不支持。 */
  pendingInteractions(sessionId: string): SessionEvent[] | OperationError;
}
