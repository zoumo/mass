import "./models.tsp";

namespace MASS.Design;

/**
 * 公共 Session 管理接口，范围是全部已纳管 Runtime 的会话。
 * Service 模块按持久归属定位运行时模块的 RuntimeCore。
 * 公共调用者无需先取得 Runtime 实例或内部运行凭证。
 */
interface SessionService {
  /** Append context only to the current valid native binding; never create/resume.
   * Shares admission with sendPrompt. Reject overlap until dispatch returns,
   * even if the caller stops waiting. Reject closing/offline sessions.
   * An unknown outcome allows subsequent independent input. Does not allocate work identity or request a response.
   * Acceptance is preserved on error; unknown is never automatically retried. */
  inject(session: SessionRef, input: SessionInput):
    | InjectReceipt
    | InjectFailure;

  /** 当前运行单项更新。model/effort 原生接受后写 spec.config，title 写 session.title。
   * 原生接受与持久化分别返回；不重发未确认的原生调用。 */
  setSessionConfig(session: SessionRef, change: ConfigChange):
    | ConfigUpdated
    | OperationError;

  /** 新空目标异步恢复同一原生会话并回放；可选 tools/mcpServers 是本次显式覆盖，
   * 与当前 Runtime Session 默认值合并后交给 RuntimeSession。先建接收绑定，完成本地提交/分发后可直接输入。
   * 接受不等于完成，结果查询 Session.status.historyLoad；普通 resume 的补读不属于显式回放。 */
  @parameterVisibility(Lifecycle.Create)
  loadSession(input: SessionLoad): SessionLoadAccepted | OperationError;

  /** 同步读原生历史；完成可查询提交后发布离线 Session，不建立附着。 */
  @parameterVisibility(Lifecycle.Create)
  importSession(
    metadata: ObjectMetadata,
    spec: SessionSpec,
    sessionId: string,
  ): Session | OperationError;

  /** 取消尚未本地完成的原 load 并释放本次恢复资源；最终清理查询状态。
   * 已 completed 拒绝，不误取消后续正常输入或其他客户端工作。 */
  cancelHistoryLoad(session: SessionRef, loadId: string):
    | HistoryLoadStatus
    | OperationError;
  /** input.spec.runtimeRef 选择目标实例，input.metadata.namespace/name 指定名称键；
   * input.spec 中的 tools/mcpServers 是 Session 显式值，与当前 Runtime 默认值合并后交给 RuntimeSession。
   * 省略非空 config.permissionPreset 时，应用当前 Runtime 的非空预设并持久化到 Session spec。
   * 校验后按需启动所属 Runtime，启动失败不打开会话。
   * 先空开并提交 S 和原生身份，再通过同一附着派发显式 initialInput。
   * 持久化 metadata.annotations 后，尝试用原附着设置 session.title。标题写入失败不改变创建结果。 */
  @parameterVisibility(Lifecycle.Create)
  createSession(input: SessionCreate): SessionCreated | OperationError;

  /** 以 SessionRef 查询会话，包含已归档记录。查询不隐式恢复或启动。 */
  getSession(session: SessionRef): Session | OperationError;

  /**
   * 默认覆盖所有 namespace 和已纳管 Runtime 的未归档会话，包括离线会话。
   * 可按归档范围、namespace、Runtime 和运行状态取交集。查询不连接 Agent。
   */
  listSessions(query?: SessionQuery): Page<Session> | OperationError;

  /** 先关闭再归档。默认拒绝活跃工作，force 时尝试中断并继续关闭。 */
  archiveSession(session: SessionRef, force?: boolean):
    | Session
    | OperationError;

  /** 保留 S；先配置并打开或接回目标，再提交路由并尽力释放原附着。仅在提交后派发可选输入。 */
  handoffSession(session: SessionRef, options: SessionHandoff):
    | SessionTransition
    | OperationError;

  /** 将 MASS 归档标记设为 false，返回 Session 快照。任意运行状态均可重复调用。 */
  unarchiveSession(session: SessionRef): Session | OperationError;

  /** 普通恢复通过授权后复用同一 Session uid 的有效运行，返回当前快照，保留工作、
   * 待答交互、订阅和配置。普通恢复和显式输入共享一次打开，等待者可独立取消等待。
   * 离线凭据轮换独占打开，与显式输入和系统指令互斥。
   * 显式输入在打开前校验，绑定提交后按调用独立提交一次，切代后返回未发送。
   * 关闭或停止期间拒绝冲突恢复。旧运行退出只清理原代次。
   * 从 offline 或无控制者且责任已结算的 unknown 打开时，校验后按需启动所属 Runtime，读取当前 Session 默认值
   * 并与持久 Session 显式值合并，再恢复原会话，
   * 延续身份与历史且不恢复其他 Session。unknown 失败仍为 unknown，不重放旧输入、
   * 工具或交互。未结算旧责任阻止冲突激活；失败不以新建替代。服务重启不自动调用本操作。
   * Codex 原生会话已归档时按原 ID 解档。恢复成功后清除 MASS 归档标记。
   * 成功可以先于首次在线观察。新增 conflict reason 包括 resume_capacity_exhausted、
   * resume_runtime_temporarily_unavailable、resume_owner_conflict 和
   * session_recovery_material_missing。前两者要求未开始原生恢复且未派发输入。
   * 缺件要求结构化材料证据、本次尝试结算和未派发输入，不证明旧控制释放。
   * 保留已释放 offline 的 session_recovery_missing。结果不明时不重发。 */
  resumeSession(session: SessionRef, options?: SessionResume):
    | SessionTransition
    | OperationError;

  /**
   * 从任意状态接纳并立即建立关闭栅栏：新的 prompt、inject、answer、cancel、resume 被拒绝，
   * get/list/history/watch 保持可用。需要 SDK close 的路径以 SDK Session close 成功
   * 为唯一 native 成功条件；随后仍须结算已接纳交付，结算失败保持 closing，完成后才写入
   * offline。未知且当前无 SDK 句柄时完成 MASS 内部清理并进入 offline；opening 等尚无句柄时接管原
   * 操作，不新建 open/resume。offline 重试直接成功。失败或结果未知保持 closing；
   * 重复调用幂等，closing 可再次 close 显式重试。不隐式 resume、不停止 Runtime，
   * 也不删除身份、历史、Broadcast 或订阅。
   * precondition 省略时行为不变；提供时在取得同一 Session 操作顺序后核对最新持久
   * metadata.resourceVersion。版本或身份已变化返回 conflict，且不得关闭已重新接管的 Session。
   */
  closeSession(session: SessionRef, precondition?: SessionClosePrecondition):
    | Session
    | OperationError;

  /**
   * 仅对当前运行绑定且状态为 idle、running 或 requires_action 的 Session 派发；
   * 不隐式 resume 或启动 Runtime，其他状态在产生副作用前失败并要求先 resume。
   * 与 inject 共享输入准入。派发返回后可提交独立输入，即使本次结果未知。
   * 返回实际接受证据；接受不等于执行完成，结果未知时不自动重发。
   * 无法为可能产生的 SDK 补录保留正常交付容量时，记录和派发新输入前返回
   * resource_exhausted/session_delivery_backpressure。
   * 同一 S 上同 ID 同请求仅回读结果；同 ID 不同请求冲突。
   */
  sendPrompt(session: SessionRef, input: SessionInput):
    | InputReceipt
    | OperationError;

  /** 按 S 和输入 ID 读取持久请求证据，不派发输入或改变工作状态。 */
  inputEvidence(session: SessionRef, inputId: InputId):
    | InputEvidence
    | OperationError;

  /** 仅对当前已有有效运行的 Session 直接派发，不隐式恢复；无有效运行时在
   * 派发前返回当前状态并要求先 resume，过期交互不能转向恢复后的新请求。 */
  answerInteraction(
    session: SessionRef,
    interaction: InteractionRef,
    answer: InteractionAnswer,
  ): InteractionReceipt | OperationError;

  /** 仅对已有有效运行的 Session 发起取消。接纳时固定运行，SDK 执行中断时选定当前工作，不隐式恢复；
   * 无有效运行时在派发前返回当前状态并要求先 resume。控制确认不等于工作已经终止。 */
  cancel(session: SessionRef): CancelReceipt | CancelFailure;

  /** 只读取已提交历史，不启动 Runtime、不重演业务动作。 */
  listHistoryEvents(session: SessionRef, query?: HistoryQuery):
    | HistoryPage
    | OperationError;

  /**
   * 解析 Session 后委托唯一 Broadcast.subscribe，返回可取消的异步 EventSubscription；
   * Handler 和队列由 Broadcast 组装，取消订阅解除内部登记；语言/传输映射各自负责。
   * 结束订阅不取消 Session 工作，订阅本身不补历史。
   */
  subscribeEvents(session: SessionRef): EventSubscription | OperationError;

  /**
   * 面向已绑定控制聊天的实时订阅，两种 SessionRef 均解析到同一稳定身份。
   * 先在唯一 Broadcast 上登记实时订阅，再调用 RuntimeSession.pendingInteractions 读取当前在线运行的待答请求（原生不支持时按无候选继续转发实时流）。
   * 仅向该订阅补发原 session.interaction_requested 事件并按当前运行与交互 ID 去重；
   * 离线或不支持查询时继续转发实时流；Session 身份或 UID 变化时终止该订阅。
   * 补发不进入共享 Broadcast 或 EventStore，不影响普通订阅、只读预览与历史。
   */
  subscribeChatEvents(session: SessionRef): EventSubscription | OperationError;
}
