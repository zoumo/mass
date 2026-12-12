namespace MASS.Design;

alias PermissionPreset = "manualReview" | "autoReview" | "fullAccess" | "";

/** 主 Session 初始期望值；空字符串省略。 */
model InitialSessionConfig {
  `model`?: string;
  effort?: string;
  permissionPreset?: PermissionPreset;
}

/** 单项更新；value 非空、有效 UTF-8 且无 NUL。 */
model ConfigChange {
  id: "model" | "effort" | "title";

  @minLength(1)
  value: string;
}

/** RuntimeSession 只接受 SDK 配置项；title 由 RuntimeSession.setTitle 处理。 */
model RuntimeConfigChange {
  id: "model" | "effort";

  @minLength(1)
  value: string;
}

/** 请求、原生接受与持久化分阶段证据，不声明当前 turn 已切换。 */
model ConfigReceipt {
  change: ConfigChange;
  acceptance: AcceptanceEvidence;
  persistence:
    | "committed"
    | "unchanged"
    | "not_attempted"
    | "failed"
    | "unknown";
  skipped?: "unsupported";
}
