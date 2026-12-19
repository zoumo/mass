---
name: verify-session
description: 修改 massd 的 Resume、凭据轮换、Close、运行代次或显式输入时，复核 TLA+ 模型与离线 Go 回放。
---

在 MASS 根目录按 [验证指南](../../../verification/README.md) 准备工具，运行 `python3 verification/check.py session` 和 `GOWORK=off GOPROXY=off GOMAXPROCS=2 go test -race -count=1 ./massd/pkg/service`。

从指南的源码核对点到目标版本检查 massd/pkg/service 下 lifecycle.go、close.go、service.go 及其调用者。追踪 resumes 登记和唤醒、lane 和 source 校验、关闭接纳、输入发送次数及轮换互斥。按指南的步骤映射逐项核对实际可交错边界。

用 /statechart 解读每份 TLC 结果。正常版画出状态转换，违反性质时对照 tlc.log 的路径和 go.log 的屏障、断言。若正常版失败，在生产代码上核对该路径。可达时记录缺陷与证据，不可达时修正模型并说明原因。若变异未命中，检查 checks.json 的唯一替换点和回放断言。预期行为变化时同步合同、模型和回放。仅在完成映射复核、四项反例与原版复跑后更新指南的核对点和状态数。
