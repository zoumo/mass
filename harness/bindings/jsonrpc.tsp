import "../modules/service/main.tsp";
import "./runtime-v7.tsp";
import "./jsonrpc-session-v7.tsp";
import "./jsonrpc-observe-v7.tsp";

namespace MASS.Design.RPC;

/** MASS 应用协议版本；与信封中的 JSON-RPC 2.0 分开表达。 */
alias ProtocolVersion = "7";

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
    | V7.PromptFailure
    | V7.SessionReceiptFailure<V7.InjectReceipt>
    | V7.SessionReceiptFailure<V7.AnswerReceipt>
    | V7.SessionReceiptFailure<V7.CancelReceipt>
    | V7.SessionReceiptFailure<V7.ConfigReceipt>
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

/** v7 的全部请求。命名参数映射为 params 对象；错误映射为 Failure。 */
interface Methods
  extends V7.RuntimeMethods,
    V7.SessionIdentityMethods,
    V7.PromptMethods,
    V7.SessionReceiptMethods,
    V7.SessionObservationMethods {
  initialize(
    protocolVersion: ProtocolVersion,
    clientInfo?: PeerInfo,
  ): Initialized;
}

/** 服务端通知无 ID；没有要求客户端回执的反向业务请求。 */
interface Notifications extends V7.SessionObservationNotifications {}
