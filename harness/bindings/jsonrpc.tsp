import "../modules/service/main.tsp";

namespace MASS.Design.RPC;

/** MASS 应用协议版本；与信封中的 JSON-RPC 2.0 分开表达。 */
alias ProtocolVersion = "5";

@minValue(0)
@maxValue(9007199254740991)
scalar NumericRequestId extends int64;

/** 首版接受字符串或非负安全整数，不接受 null 请求 ID。 */
alias RequestId = string | NumericRequestId;

model PeerInfo {
  name: string;
  version: string;
}

model Initialized {
  protocolVersion: ProtocolVersion;
  serverInfo: PeerInfo;
}

model ProtocolErrorData {
  reason: string;
}

model Error {
  code: int32;
  message: string;
  data?:
    | MASS.Design.OperationError
    | InjectFailure
    | CancelFailure
    | ProtocolErrorData;
}

/** Params/Result 由方法声明决定，T 不是任意语言对象。 */
model Request<T> {
  jsonrpc: "2.0";
  id: RequestId;
  method: string;
  params?: T;
}

model Success<T> {
  jsonrpc: "2.0";
  id: RequestId;
  result: T;
}

/** 无法可靠关联的协议错误用 null ID；业务错误回显请求 ID。 */
model Failure {
  jsonrpc: "2.0";
  id: RequestId | null;
  error: Error;
}

model Notification<T> {
  jsonrpc: "2.0";
  method: string;
  params: T;
}

model Subscribed {
  subscriptionId: string;
}

/** v5 必选方法。命名参数映射为 params 对象；RPC 错误由 Failure 表达。 */
interface Methods {
  initialize(
    protocolVersion: ProtocolVersion,
    clientInfo?: PeerInfo,
  ): Initialized;

  @parameterVisibility(Lifecycle.Create)
  `runtime/create`(input: RuntimeCreate): Runtime;
  `runtime/get`(runtimeRef: string): Runtime;
  `runtime/list`(query?: RuntimeQuery): Runtime[];
  `runtime/update`(runtimeRef: string, spec: RuntimeSpec): Runtime;
  `runtime/start`(runtimeRef: string): Runtime;
  `runtime/stop`(runtimeRef: string): Runtime;
  `runtime/delete`(runtimeRef: string): null;

  @parameterVisibility(Lifecycle.Create)
  `session/create`(input: SessionCreate): SessionCreated;
  `session/get`(session: SessionRef): Session;
  `session/list`(query?: SessionQuery): Page<Session>;
  `session/archive`(session: SessionRef, force?: boolean): Session;
  `session/unarchive`(session: SessionRef): Session;
  /** SessionResumed 可先于首个在线观察。Service 错误仍用 -32000，error.data 为 OperationError。
   * 恢复后的输入失败在 result.initialInputError 返回，保留 initialInputReceipt 中的证据。
   * 透传 SessionService 的 code 和 reason，不把材料缺失解释为旧控制释放。
   * 请求可能发出但没有可靠响应时，调用方按结果未知处理。 */
  `session/resume`(session: SessionRef, input?: SessionResume): SessionResumed;
  `session/handoff`(
    session: SessionRef,
    input: SessionHandoff,
  ): SessionHandedOff;
  /** 可选 resourceVersion 前置条件；省略保持普通 close。版本变化返回 conflict 且不关闭。 */
  `session/close`(
    session: SessionRef,
    precondition?: SessionClosePrecondition,
  ): Session;
  `session/inject`(session: SessionRef, input: SessionInput): InjectReceipt;
  `session/prompt`(session: SessionRef, input: SessionInput): InputReceipt;
  `session/inputEvidence`(session: SessionRef, inputId: InputId): InputEvidence;
  `session/answer`(
    session: SessionRef,
    interaction: InteractionRef,
    answer: InteractionAnswer,
  ): InteractionReceipt;
  `session/setConfig`(session: SessionRef, change: ConfigChange): ConfigUpdated;
  `session/cancel`(session: SessionRef): CancelReceipt;
  `session/history`(session: SessionRef, query?: HistoryQuery): HistoryPage;

  @parameterVisibility(Lifecycle.Create)
  `session/load`(input: SessionLoad): SessionLoadAccepted;
  `session/cancelLoad`(session: SessionRef, loadId: string): HistoryLoadStatus;
  /** pendingInteractions 为 true 时仅接受 sessionId 形式的 SessionRef，
   * 先返回订阅成功响应，再按序发送当前运行的待答交互补发事件与实时事件。 */
  `session/subscribe`(
    session: SessionRef,
    pendingInteractions?: boolean,
  ): Subscribed;
  `session/unsubscribe`(subscriptionId: string): null;
}

/** v5 可选扩展，不改变 initialize。未实现时按未知方法返回 -32601。 */
interface OptionalMethods {
  /** 默认 refresh 为 false；目录状态在 result，操作失败在 error。 */
  `runtime/listModels`(
    runtimeRef: string,
    refresh?: boolean,
  ): RuntimeModelCatalog;
}

/** 服务端通知无 ID；没有要求客户端回执的反向业务请求。 */
interface Notifications {
  /** event.native.raw 遵守通用 JSON 校验，发送前可归一化重复键和孤立 UTF-16 代理项。 */
  `session/event`(subscriptionId: string, event: SessionEvent): void;
  `subscription/closed`(
    subscriptionId: string,
    error?: MASS.Design.OperationError,
  ): void;
}
