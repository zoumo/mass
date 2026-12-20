# EventStore revision TLA+ 与回放

该场景把 EventStore 的 append、flush、crash、recover、project、read 六类动作抽象为有限状态模型。模型只保存 durable、pending、projection、history、snapshot、live 和 latest 的 revision，不复制文件布局或 SQLite 细节。

在 MASS 根目录运行

```sh
export TLA2TOOLS="$HOME/.cache/corelease-demo/tla2tools.jar"
python3 verification/check.py eventstorerevision
```

Go 回放使用 `massd/pkg/eventstore/file` 的真实 Store，覆盖进程退出后的 reopen、未 flush 尾部丢失、WAL 重复 Append 去重、revision bounds、projection 读取和 restart 后状态顺序。checks.json 中的 mutation controls 以临时源码 overlay 注入对应反例，最后由 checker 再跑原版测试。

模型边界是单 session、单 writer、有限 revision 和顺序动作。它不证明多 session 并发、任意 crash 点、操作系统 fsync 语义、SQLite 实现细节或无限长度 WAL。
