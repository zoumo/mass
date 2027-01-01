import "@zoumo/agent-sdk-typespec";
import "../modules/service/models.tsp";

namespace MASS.Design.RPC.V7;

model SessionRuntimeRef {
  name: ResourceName;
}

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
  runtimeRef: SessionRuntimeRef;
}

model SessionSpec extends SessionCreateSpec {
  archived: boolean;
}

model SessionAgent {
  runtimeRef: SessionRuntimeRef;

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

/** v7 身份及生命周期方法。命名参数直接映射为 params 对象。 */
interface SessionIdentityMethods {
  /** 不接收或派发业务输入。 */
  `session/create`(
    metadata: SessionCreateMetadata,
    spec: SessionCreateSpec,
  ): Session;
  `session/get`(sessionRef: SessionRef): Session;
  `session/close`(
    sessionRef: SessionRef,
    precondition?: SessionClosePrecondition,
  ): Session;
  `session/archive`(sessionRef: SessionRef, force?: boolean): Session;
  `session/unarchive`(sessionRef: SessionRef): Session;
}
