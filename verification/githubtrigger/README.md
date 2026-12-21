# GitHub Trigger 账号隔离与 outbox 重试验证

从 MASS 根目录运行完整检查：

```sh
export TLA2TOOLS="$HOME/.cache/corelease-demo/tla2tools.jar"
python3 verification/check.py githubtrigger
```

该场景把两个账号 `A`、`B`，两个 repository `R1`、`R2`，pending delivery、
delivery backoff、GitHub rate limit、outbox evidence、restart、账号切换和 Core
credential identity 放进有限状态模型。正常模型固定使用 TLC v1.7.4、单 worker、
fingerprint 0 和 seed 1。当前模型正常检查覆盖 3,844 个 distinct states、
19,855 个 generated states，最大深度为 23。

## 性质与实现

| 性质 | 实现观察点 |
|---|---|
| `AccountIsolation` | `store.go` 中 pending、repository status、rate limit 和 `outbox_store.go` 中 evidence 均带 `account_id`。 |
| `CredentialIsolation` | `run.go` 的 `checkDeliveryIdentity` 同时校验 Core source/account 和 SQLite store owner。 |
| `RepositoryBinding` | `store.go` 的 `finishDelivery` 同时匹配 account、repository、sequence 和未拒绝状态。 |
| `NoDuplicateComment` | `outbox.go` 在 POST 前保存 unknown evidence，restart 后走 reconciliation，不直接再次 POST。 |
| `RateLimitKeepsPending` | `outbox.go` 保存 retryable evidence，持久化 GitHub rate limit，并把 retryable result 交回 Core。 |
| `SettledAfterComment` | outbox sent evidence 与 Core sent settlement 一起完成。 |
| `OneCoreDelivery` | pending delivery 通过 account、repository 和 sequence 的事务条件完成。 |

## Go replay

`superagent/triggers/pkg/github/verification_test.go` 提供五个独立 replay：

- `TestGitHubTriggerAccountIsolationReplay` 验证账号 B 在重启后不能读取账号 A 的 pending、rate limit、delivery 或 evidence，账号 A 能恢复原状态。
- `TestGitHubTriggerDeliveryRetryReplay` 验证两个 repository 的 FIFO pending 和 delivery backoff 跨重启保留，错误 repository 的 sequence 不能完成。
- `TestGitHubTriggerOutboxRestartReplay` 验证已有 unknown evidence 时不会重复 POST，重启只会产生一次 unknown settlement。
- `TestGitHubTriggerRateLimitRecoveryReplay` 验证 rate limit、retryable evidence 和 retry settlement 持久化，恢复后只发送一次并得到 sent evidence。
- `TestGitHubTriggerCredentialBindingReplay` 验证旧账号 Core credential 不能提交新账号 pending，也不能处理新账号 outbox。

## Fault 与 mutation

| Fault | 模型反例 | Go mutation |
|---|---|---|
| `crossAccount` | 把账号 B 的读取投影到账号 A | 移除 `pendingHead` 的 account predicate |
| `duplicateDelivery` | restart 后丢失 evidence，重复产生 comment | 跳过 unknown evidence reconciliation |
| `oldCredential` | Core credential 与 store account 不一致仍允许写入 | 跳过 `checkOwner` |
| `rateLimitDrop` | rate limit 后没有 retryable evidence | 移除 rate-limited 分支的 evidence 保存 |
| `wrongRepository` | delivery sequence 与另一个 repository 绑定 | 移除 `finishDelivery` 的 repository predicate |

`checks.json` 中的 mutation 使用唯一源码替换。检查器会先验证 TLC fault 反例，
再用 Go race replay 验证对应断言确实拒绝该 mutation，最后执行 restored replay
确认原始实现仍通过。

该模型只覆盖有限账号、repository、delivery、restart 和交错步骤。它没有证明任意
并发度、真实 GitHub 服务、任意 crash point、所有网络错误组合，或 TLA+ 模型与 Go
实现的完全等价。真实 Agent 验收也不属于该离线场景。
