import "@zoumo/agent-sdk-typespec";
import "./types.tsp";
import "./states.tsp";
import "./content-blocks.tsp";

namespace MASS.Design;

/** EventStore 的不透明分页位置；调用方不得解析、排序或自行构造。 */
@minLength(1)
scalar HistoryCursor extends string;

@pattern("^[A-Za-z0-9_-]{1,128}$")
scalar InputId extends string;

model SessionInput {
  content: ContentBlock[];

  /** prompt 省略时分配新 ID；要安全查询或重试，首次调用就须提供固定 ID。 */
  inputId?: InputId;

  purpose?: AgentSDK.UserInputPurpose = "user";
}

alias InputResult = AgentSDK.InputResult;
/** SDK 的回执字段加 MASS 输入 ID；空 submission/result 表示该字段尚未确认。 */
model InputReceipt extends OmitProperties<
  AgentSDK.FailedInputReceipt,
  "submission" | "result"
> {
  inputId?: InputId;
  submission: string;
  result: InputResult | "";
}

/** 只读的持久请求证据，不是消息归属、执行完成或原生历史覆盖的证明。 */
model InputEvidence {
  receipt: InputReceipt;
  purpose: AgentSDK.UserInputPurpose;
  nativeId: AgentSDK.NonEmptyString;
  generation: uint64;

  /** 仅对已证明派发并应用的 internal 请求为 true。 */
  applied: boolean;

  inputHash?: string;
}

/** Context acceptance only; no submission/work identity, consumption timing or persistence guarantee. */
model InjectReceipt {
  acceptance: AcceptanceEvidence;
}

model InteractionReceipt {
  interaction: InteractionRef;
  evidence: InteractionEvidence;
}

model CancelReceipt {
  acceptance: AcceptanceEvidence;
  result: "controlAcknowledged" | "noActiveWork";
}

/** 所有接口共用的错误结构；不包装成功业务值。 */
@error
model OperationError {
  /** 稳定错误分类；outcome_unknown 表示副作用结果无法确认，不是确定失败。 */
  code: string;

  /** 可供程序判断的具体原因标识，不包含动态描述或原生错误文本。 */
  reason: string;

  /** 面向人的脱敏说明；调用者不通过解析此字段判断错误类型或是否重试。 */
  message: string;
}

/** An injection error retains all observed acceptance evidence. */
@error
model InjectFailure extends OperationError {
  receipt: InjectReceipt;
}

@error
model CancelFailure extends OperationError {
  receipt: {
    acceptance: AcceptanceEvidence;
  };
}
