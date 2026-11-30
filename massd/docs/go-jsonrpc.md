# Go 协议适配

[MASS Go 绑定](../../harness/bindings/go-jsonrpc.md)规定调用者可观察的行为。[JSON-RPC 消息](../../harness/bindings/jsonrpc.md)与 [WebSocket 承载](../../harness/bindings/websocket.md)定义线上合同。

Go 组件用 sourcegraph/jsonrpc2.Conn 关联 Call、Notify 和 Reply。通过 ObjectStream 适配 WebSocket，在消息进入 Conn 前校验文本类型、重复键、版本、信封与 ID。必须在库解码前区分缺失 ID 和显式 null，保留开放 JSON 数值的精度。库不处理 batch；入口按 MASS profile 拒绝。无需维护库 fork 或另建正常请求关联器。

耗时 Handler 异步派发。先同步检查初始化状态、在途 ID 并预留订阅位置；AsyncHandler 自身不提供这些保证。预校验错误、正常响应和通知走同一有写入期限的串行路径，不能让独立 goroutine 绕过就绪或关闭通知的次序。广播回调不直接等待网络写入。每个任务和缓冲都要有明确归属与界限。

连接的 Handler context 用于准入和等待。Service 接纳后使用自己的工作生命周期。检查固定库版本在等待取消和连接退出时回收 pending 调用，写阻塞由期限或关闭唤醒。

显式映射 OperationError 与内部错误，避免默认 HandlerWithError 把未经脱敏的 err.Error() 发给客户端。验证 profile 拒绝、请求与订阅竞争、context 取消、多个连接的慢消费隔离、序列化错误和清理。Go 订阅可使用单个有界 channel 作为队列 Handler 的缓冲，发送与关闭需协调。

库参考：[sourcegraph/jsonrpc2](https://github.com/sourcegraph/jsonrpc2)。
