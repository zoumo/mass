import "@zoumo/agent-sdk-typespec";
import "../modules/service/models.tsp";
import "./runtime-v7.tsp";

namespace MASS.Design.RPC.V7;

/** 固定字段、精确匹配；两种引用互斥。ID 为原生值，禁止空值、. 和 ..。 */
union SessionRef {
  byName: {
    `namespace`: NamespaceName,
    name: ResourceName,
    sessionId?: never,
  },
  byNativeId: {
    sessionId: AgentSDK.NonEmptyString,
    `namespace`?: never,
    name?: never,
  },
}

model SessionCreateMetadata extends OmitProperties<
  ObjectMetadata,
  "uid" | "namespace" | "createdAt" | "generation" | "resourceVersion"
> {
  `namespace`: NamespaceName;
}

model SessionMetadata extends SessionCreateMetadata {
  createdAt: utcDateTime;
  generation: Generation;
  resourceVersion: string;
}

model SessionCreateSpec extends Execution.RuntimeSessionSpec {
  runtimeRef: RuntimeRef;
}

model SessionSpec extends SessionCreateSpec {
  archived: boolean;
}

model SessionAgent {
  runtimeRef: RuntimeRef;

  /** 当前绑定的原生 ID；没有已知原生 ID 时省略，不用内部 UID 替代。 */
  sessionId?: AgentSDK.NonEmptyString;
}

model SessionEffectiveTools {
  elicitation: boolean;
  restrictLocal: boolean;
}

model SessionStatus extends OmitProperties<
  MASS.Design.SessionStatus,
  "sessionId" | "nativeId" | "historyLoad" | "effectiveTools"
> {
  agent: SessionAgent;
  lastWorkState?: SessionState;
  effectiveTools?: SessionEffectiveTools;
}

/** 公共资源无 UID 或旧的顶层身份字段。 */
model Session {
  metadata: SessionMetadata;
  spec: SessionSpec;
  status: SessionStatus;
}

/** 离线凭据轮换；身份由 sessionRef 的永久名称提供，不接受内部 UID。 */
model SessionCredentialRotation {
  @minLength(1)
  resourceVersion: string;

  @minLength(1)
  previousPath: string;

  previous: CredentialBinding;
  next: CredentialBinding;
}

model SessionHandoffTarget {
  runtimeRef: RuntimeRef;

  /** 目标原生字面值；省略或空串使用目标默认值。 */
  `model`?: string;

  effort?: string;
}

model SessionHandoff {
  session: Session;
  warnings?: SessionWarning[];
}

/** v7 身份及生命周期方法。命名参数直接映射为 params 对象。 */
interface SessionIdentityMethods {
  /** 不接收或派发业务输入。 */
  `session/create`(
    metadata: SessionCreateMetadata,
    spec: SessionCreateSpec,
  ): Session;
  /** 同步验证并保存原生历史，成功返回可查询的离线 Session。不附着或派发输入。 */
  `session/import`(
    metadata: SessionCreateMetadata,
    spec: SessionCreateSpec,
    sessionId: AgentSDK.NonEmptyString,
  ): Session;
  `session/get`(sessionRef: SessionRef): Session;
  /** 不派发或重放输入。普通恢复可复用在线附着；新附着须恢复原生 ID。 */
  `session/resume`(
    sessionRef: SessionRef,

    /** 仅实际打开时覆盖追加指令；省略使用保存值，空串清空本次追加值。 */
    systemPrompt?: string,

    /** 仅按永久名称调用，且与 systemPrompt 互斥。 */
    credentialRotation?: SessionCredentialRotation,
  ): Session;
  /** 始终新建原生会话，不接收或派发业务输入；旧目标停止寻址。 */
  `session/handoff`(
    sessionRef: SessionRef,
    target: SessionHandoffTarget,
  ): SessionHandoff;
  `session/close`(
    sessionRef: SessionRef,
    precondition?: SessionClosePrecondition,
  ): Session;
  `session/archive`(sessionRef: SessionRef, force?: boolean): Session;
  `session/unarchive`(sessionRef: SessionRef): Session;
}

/** 调用者从同一 Session 快照保留永久名称与当前原生目标。 */
model PromptPrecondition {
  `namespace`: NamespaceName;
  name: ResourceName;
  agent: {
    runtimeRef: RuntimeRef;
    sessionId: AgentSDK.NonEmptyString;
  };
}

alias EvidenceValue = "yes" | "no" | "unknown";

model DispatchEvidence {
  /** 原生请求是否完整写出。 */
  sent: EvidenceValue;

  /** 原生端是否明确接纳；与写出分开判断。 */
  accepted: EvidenceValue;
}

model PromptReceipt {
  promptId: InputId;
  evidence: DispatchEvidence;
  submission?: AgentSDK.NonEmptyString;
}

@error
model PromptFailure extends OperationError {
  receipt: PromptReceipt;
}

interface PromptMethods {
  `session/prompt`(
    sessionRef: SessionRef,
    @minItems(1) content: ContentBlock[],
    promptId?: InputId,
    purpose?: AgentSDK.UserInputPurpose = "user",
    precondition?: PromptPrecondition,
  ): PromptReceipt | PromptFailure;
}

model InjectReceipt {
  evidence: DispatchEvidence;
}

model AnswerReceipt {
  interaction: InteractionRef;
  evidence: DispatchEvidence;
}

model CancelReceipt {
  evidence: DispatchEvidence;

  /** 成功时必有；控制确认不证明工作已经结束。 */
  result?: "controlAcknowledged" | "noActiveWork";
}

model ConfigReceipt extends OmitProperties<
  MASS.Design.ConfigReceipt,
  "acceptance"
> {
  evidence: DispatchEvidence;
}

model ConfigUpdated {
  session: Session;
  receipt: ConfigReceipt;
}

@error
model SessionReceiptFailure<Receipt> extends OperationError {
  receipt: Receipt;
}

interface SessionReceiptMethods {
  `session/inject`(
    sessionRef: SessionRef,
    @minItems(1) content: ContentBlock[],
  ): InjectReceipt | SessionReceiptFailure<InjectReceipt>;
  `session/answer`(
    sessionRef: SessionRef,
    interaction: InteractionRef,
    answer: InteractionAnswer,
  ): AnswerReceipt | SessionReceiptFailure<AnswerReceipt>;
  `session/cancel`(sessionRef: SessionRef):
    | CancelReceipt
    | SessionReceiptFailure<CancelReceipt>;
  `session/setConfig`(sessionRef: SessionRef, change: ConfigChange):
    | ConfigUpdated
    | SessionReceiptFailure<ConfigReceipt>;
}
