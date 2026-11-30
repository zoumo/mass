namespace MASS.Design;

alias PermissionPreset = "manualReview" | "autoReview" | "fullAccess" | "";

/** 主 Session 初始期望值；空字符串省略。 */
model InitialSessionConfig {
  `model`?: string;
  effort?: string;
  permissionPreset?: PermissionPreset;
}

/** 单项瞬态更新；value 非空、有效 UTF-8 且无 NUL。 */
model ConfigChange {
  id: "model" | "effort";

  @minLength(1)
  value: string;
}

/** 请求与接受阶段证据，不声明当前 turn 已切换或值已生效。 */
model ConfigReceipt {
  change: ConfigChange;
  acceptance: AcceptanceEvidence;
}
