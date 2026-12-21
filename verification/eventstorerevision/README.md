# EventStore 修订与回放验证

在 MASS 根目录使用仓库固定的 Go 工具链和 tla2tools.jar v1.7.4 运行。checker 校验 JAR 的 SHA-256，并在临时目录保存模型、反例、源码 overlay 和 Go 日志。

```sh
export TLA2TOOLS="$HOME/.cache/corelease-demo/tla2tools.jar"
mise exec -- python3 verification/check.py eventstorerevision
```

## 有限模型

单 Session、单写入者依次写入 A1、B1、A2，也可以重试已有 ID。A2 与 A1 同键，时间更早。模型按 WAL 顺序原位替换，因此投影追平后的历史为 [A2, B1]，同步水位指向 A2。Go 回放用实际时间戳检查这一顺序。

- `AppendFact` 按新写入回执交付，允许在 `Flush` 前发布。每个新 ID 在批内重复一次，订阅只应收到一次。
- `Flush` 确认 WAL 前缀。`Crash` 丢弃未确认尾部并结束本次订阅。`Recover` 恢复写入，允许重试崩溃前已确认的 ID。
- `Project` 每次推进一条已确认事实，或处理独立的 Service 状态观察。状态模型用两代来源表示运行替换与旧观察迟到。
- `Read` 保存当时的投影和水位。后续追加与投影可以领先该快照。历史、单次快照和单次订阅分别检查 ID 唯一性。

## 故障与证据

checker 先跑正常模型与两组 Go race 回放，再逐项要求 TLC 反例和生产源码 overlay 下的指定测试失败，最后重跑两组原版回放。

| 控制 | TLC 不变量 | Go 观察点 |
| --- | --- | --- |
| lost_flush | DurableSurvivesCrash | flush 后读回的已提交前缀 |
| duplicate_replay | ReplayIdempotent | 重启后重试 A1 触发 WAL 重复 ID 插入错误 |
| revision_rollback | HistoryMonotonic | 同步到 A2 后首行仍为 A1 |
| projection_ahead | ProjectionBounded | SQLite 水位位置超过 WAL 已提交尾位 |
| old_state | LatestDoesNotRevert | 旧运行来源将状态写入 MetaStore |
| duplicate_snapshot | SnapshotAtMostOnce | 同一历史页重复返回事件 ID |
| duplicate_live | LiveAtMostOnce | Service 订阅队列重复交付事件 ID |

Go 回放使用真实文件 Store、SQLite 和 Service 发布订阅路径，覆盖慢 flush、flush 失败、发布前 kill 和重启追赶。投影落后场景在 SQLite 写锁下确认 WAL 到 A2、历史仍在 A1，子进程以 77 退出，父进程重新打开并在重试 A1 前后核对完整 WAL、历史和水位。未刷盘尾部丢失场景由父进程显式截断尾部模拟，普通进程退出会保留操作系统缓存。

模型只枚举三条事实与六类动作的有限交错。证据范围限于这些状态和 Go 用例实际执行的退出点，未覆盖任意断电、文件系统持久化实现、多写入者并发或无限 WAL。
