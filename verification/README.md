# MASS 离线模型检查与 Go 回放

在 MASS 根目录运行。准备 Python 3.9+、Java 17、mise.toml 指定的 Go 1.27.4 和本地模块缓存。TLC 使用与 SDK 相同的 [v1.7.4 发布包](https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar)，入口校验 SHA-256。将已有 jar 的绝对路径赋给 TLA2TOOLS。

```sh
export TLA2TOOLS="$HOME/.cache/corelease-demo/tla2tools.jar"
python3 verification/check.py session
GOWORK=off GOPROXY=off GOMAXPROCS=2 go test -race -count=1 ./massd/pkg/service
```

首行输出临时证据目录。根目录保存正常模型、配置、tlc.log 与 go.log。各变异目录另存故障配置、替换源码和 overlay.json。检查器串行运行 TLC 和选定的 Go race 用例，逐项匹配指定性质、反例轨迹和 Go 失败断言，最后在 restored/go.log 核对原版全部回放。超时、源码匹配漂移、漏跑、数据竞争或意外失败均需排查。

新增场景使用 `python3 verification/check.py <目录名>`。参照 [session/checks.json](session/checks.json)，在 verification 下同名目录放置自包含的 .tla、同名 .cfg 及 checks.json。配置中保留一处 `Fault = "none"`。package 为相对根目录的单个 Go 包，tests 列出完整顶层测试名。每个 mutations 键对应 Fault 字符串，error 为 TLC 预期错误，file 相对该包，old 必须唯一，new 为注入内容，test 和 message 指定应失败的测试及断言。使用临时 Go overlay，测试资源由各用例隔离。

## Session 的验证范围

依据 [Session 合同](../harness/modules/service/session.md)，源码核对点为 5ecec1e1a8f3b647a3edc0787adf58948baf7a8c。模型固定同一 Session ID、UID 和 Runtime，起点为 offline。两个调用者各发起一次请求，各自选择普通、显式输入或轮换。最多两代有效实例。generation 表示成功建立的运行代次，与配置版本和凭据代次独立。

| 模型步骤 | 生产代码与观察 |
|---|---|
| Request、Cancel、Complete、Wake | [lifecycle.go](../massd/pkg/service/lifecycle.go) 的 resumeSessionSnapshot 登记或加入，waitForResume 独立取消及重读，resumeSession 发布结果。opening 计算未结算原生打开。失败分支假定资源已释放，下一请求可重新打开。RotationExclusive 检查轮换双方均不能加入同一次打开。 |
| BeginClose、FinishClose、LateClose | sessionOperationGuarded 接纳当前关闭，[close.go](../massd/pkg/service/close.go) 结算。关闭排队折叠到获准点。closeOverloadedSession 按原 source 判定旧代回调。 |
| Send、Leave、Reply | 独立 Prompt 经 [sendPrompt](../massd/pkg/service/service.go) 和 controlWork 复查目标。失配返回未发送。已进入原生写入时，调用者退出后仍等底层完成。每个调用独立计数。 |

TLC 2.19，单 worker，fp 0，seed 1。正常版生成 2691 个状态，去重 1077 个，队列剩余 0。Terminates 要求最终所有调用均结算且关闭完成。有限请求、关闭次数和故障下假定 Progress 弱公平，持续可执行的推进最终发生，包括原生打开、输入和关闭返回、可隔离旧实例及等待者获调度。故障可返回错误，活性允许失败结算。允许停顿，由时序性质检查永久等待。

| 故障与判据 | 反例及受控 Go 回放 |
|---|---|
| double · UniqueOwner | 打开未发布又打开。TestPlainResumeSharesOpeningAndCancellation 阻塞首个打开，加入等待者并取消其中之一，检查原生打开次数。 |
| late · GenerationSafe | 第一代关闭、第二代接管、第一代关闭回调获准。TestLateExitAndCloseCannotRetireResumedLane 注入旧退出、观察丢失和后台关闭，检查拒绝及第二代复用。 |
| replay · NoReplay | 显式输入完成后同一请求再次发送。TestSharedResumeDoesNotDispatchPrompt 让两个恢复调用共享一次零发送打开，再独立提交与重试 Prompt，核对发送次数和回执。 |
| lost · Terminates | 等待者加入，打开结算却缺唤醒，随后无限停顿。TestPlainResumeSharesOpeningAndCancellation 在放行后限时检查等待者，分别覆盖成功和失败。 |

TestResumeCredentialRotation 在原生打开处阻塞，交换普通恢复与轮换的先后顺序，检查后到者的 owner conflict、轮换失败后使用新引用恢复和在线复用。TestPromptLateReplyIsNotReplayedAfterResume 检查取消等待后的迟到输入结果，并验证再次恢复后重试同一 Prompt 不重复发送。

Go 回放按反例的关键顺序安排屏障，允许额外观察步骤和调用者。模型抽象掉持久化细节、配置校验、打开内部各阶段、运行时停止、进程崩溃和网络。验证范围限于上述有限交错，未证明模型与 Go 等价或任意数量请求下的进展。

## Core binding recovery

Run `python3 verification/check.py binding` with the same tools and environment as the Session check.
Run `GOWORK=off GOPROXY=off GOMAXPROCS=2 go test -race -count=1 ./superagent/tests/componentintegration/core -run 'Recovery|Restart|Lifecycle'`
for the process scenarios. The three-process cutover test requires the local Core and testdws fixtures from
[the offline Go script](../scripts/test-superagent-go.sh).

[Binding.tla](binding/Binding.tla) models one logical owner, two competing recovery requests,
Sessions S1 and S2, and two binding credentials. The implementation reference is MASS
`1595d3bddd6eb08f3b2806ca944cb727716722b8` with Core schema 38.
The [delivery contract](../superagent/docs/architecture/role-mcp.md#delivery-after-recovery)
allows same-ID retries before a newer input intervenes. This scenario starts after one
native send of A with an unknown result and a separate pending B. Operator retry is outside the run.

| Transition and property | Implementation and observations |
|---|---|
| Restart, Claim, SingleRecovery | [resetReadyBindings and updateBindingAtRevision](../superagent/core/pkg/server/execution.go) reset readiness and publish recovery. [checkPreparation](../superagent/core/pkg/server/session_recovery.go) checks the snapshot and observing operation ID. The model remembers the winner of the first race. Subsequent automatic preparation IDs are abstracted. |
| Resume, FenceWriter, Replace, PrepareCandidate | One massd instance owns each Session as assumed by the [Session model](session/Session.tla). Resume carries no input. Missing material requires [writer release](../superagent/core/pkg/server/runtime_release.go) before [replaceSession](../superagent/core/pkg/server/internal_event_recovery.go) commits revocation, candidate identity and supersession together. The candidate has a fresh credential before Create assigns S2. UniqueAuthority checks the current binding ID and SafeReplacement checks isolation. [checkBinding](../superagent/core/pkg/server/execution.go) enforces access after token lookup. |
| AdmitB, SettleB, LateEvidence, RetryA | [selectInternalBatch, admitInternalBatch and finishInternalBatch](../superagent/core/pkg/server/internal_event_dispatch.go) prioritize B, persist its ID in A's last attempt as deferredBy, then settle B. Deferred A remains dispatching for history checks. Matching evidence may settle it. Replacement makes A superseded. NoReplay counts native A sends. |
| Usable | Under weak fairness of dependency recovery, writer isolation when needed and finite Core progress, both requests resolve, B reaches sent and the current binding becomes ready again after restart two. Permanent outages, inaccessible writers, unlimited arrivals, cancellation and arbitrary crash points are outside this bound. |

[Go store replay](../superagent/core/pkg/server/binding_recovery_test.go) uses a temporary SQLite database
and synthetic Router events. It closes and reopens the store after admitting A and queuing B,
then again after settling B. It checks actual attempt IDs, binding ID, Session ID and UID,
credential access, rejection of a second operation and a stale replacement, and late settlement.
The test supplies massd results. [TestInternalEventRestartAfterLostReceipt](../superagent/tests/componentintegration/core/internal_event_process_test.go)
drops the actual Inject response for a two-event batch A. The first restart sends B alone.
The second keeps the native call count at two until explicit Operator retry.
[TestTicketRecoveryRestartAtReplacement](../superagent/tests/componentintegration/core/work_lifecycle_process_test.go)
checks the persisted candidate across interrupted Create and response loss.

### Counterexamples

TLC 2.19 with one worker, fingerprint 0 and seed 1 generates 237 states, 90 distinct, queue empty.
The [mutation plan](binding/checks.json) reproduces these witnesses and checks each corresponding
Go assertion using a temporary overlay. The evidence directory contains the full traces.

| Fault | Witness and regression |
|---|---|
| double | Restart → claim → dependency recovery → fence → replace leaves both grants active. UniqueAuthority fails. The old Router credential passes checkBinding alongside the new one. |
| close | Dependency recovery → restart → both claims → permanent stutter on S1. Usable fails. [TestTicketPreviousBindingWithoutClose](../superagent/core/pkg/server/execution_test.go) checks ten successive reopens of one binding, retaining the credential while writer release remains required. |
| replay | Restart → claim → dependency recovery → resume → admit B without deferring A → settle B → retry A. NoReplay fails. The Go replay also restarts after B and attempts admission of A. |
| drop | Restart loses pending B → both claims and dependency recovery → resume → permanent stutter. Usable fails. The Go overlay supersedes pending records during startup and the next batch loses B. |
