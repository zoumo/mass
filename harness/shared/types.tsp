import "@zoumo/agent-sdk-typespec";

namespace MASS.Design;

/** 不透明引用；只在原 Session 与原运行上下文内使用，不解析其内容。 */
alias SubmissionRef = string;
alias WorkRef = string;
alias InteractionRef = string;

/** 开放的类型名称；具体 Registry 决定已实现哪些类型。 */
alias RuntimeType = string;

model RuntimeLaunch {
  executable?: AgentSDK.NonEmptyString;
  args?: string[];
  dir?: AgentSDK.NonEmptyString;
  env?: AgentSDK.MCPNamedValue[];
  envFrom?: AgentSDK.MCPImportSource[];
  listen?: AgentSDK.NonEmptyString;
  scenario?: string;
  contextSampling?: "disabled";
}

union RuntimeConfig {
  local: {
    launch?: RuntimeLaunch,
  },
  external: {
    connect: {
      url: AgentSDK.NonEmptyString,
    },
  },
}

/** 由对应交互约定的动态回答值；可为标量、数组、对象或 null。
 * unknown 是有意开放，接收方仍须按原交互校验。 */
alias InteractionAnswer = unknown;

alias AcceptanceEvidence = AgentSDK.Acceptance;

/** 与输入接受使用相同的证据语义，目标由 InteractionRef 固定。 */
alias InteractionEvidence = AcceptanceEvidence;
