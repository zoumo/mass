# Use the Go client

Use [`client.New`](client.go) with a `ws://` or `wss://` origin, mount base, or complete endpoint. The client fills in `/jsonrpc` for an origin or mount base. Set a positive `WriteTimeout` and `SubscriptionQueueCapacity`. `New` performs no network I/O. Call `Initialize` for an explicit v7 handshake or let the first typed call initialize the connection.

Set `client.Options.SocketPath` to dial an explicitly configured [local Unix socket](../../README.md#listen-on-a-local-unix-socket). Supply the WebSocket URL and Bearer token as usual. Every connection, including each subscription, uses that socket without HTTP proxying or TCP fallback.

## Observe new events before sending input

1. Call `Subscribe` and wait for it to return successfully. Each subscription owns a separate WebSocket from the one used for ordinary requests.
2. Send work on the client. Read future events with `Next`. Use `HistoryV7` to decode committed events. Keep the original interaction ID from live events when you call `AnswerV7`. Passing `nil` as the answer sends a JSON `null`.
3. Call `Subscription.Close` when you finish observing. Call `Client.Close` when you finish using the client. It closes all connections owned by that client.

An explicit clean `subscription/closed` notification yields `io.EOF`. An unexpected disconnect or queue overflow yields an error. Reconnect explicitly and query history if you need events from the gap. A connection failure or expired request context ends your wait. Reconcile an unknown side effect before repeating the call. The [WebSocket contract](../../../harness/bindings/websocket.md#连接与订阅隔离) defines isolation and closure behavior.

Both Prompt methods take `runtime.PromptInput`, which has content and an optional ID, not a source selector. Keep the value returned by `PromptInput.WithID()` or supply a stable `InputID`. An ID-less request cannot be retried as the same attempt. If a response is lost, verify the target and reconcile the outcome before retrying the exact prepared input. Reusing the ID deduplicates only while the original massd process retains the matching record; expiry, eviction or restart can permit another dispatch. Creating the Session itself is not idempotent by input ID.

## Address, open, and switch Sessions

Pass `resource.SessionRef{Namespace: namespace, Name: name}` for the permanent name, or `resource.SessionRef{NativeID: id}` for the current native target. A MASS UID is not a public reference.

- `CreateSessionV7` and `ResumeSessionV7` return ready Session snapshots; neither sends a prompt. Use `SendPromptFromSessionV7` with the returned snapshot to fence the next request to that identity and target. If the second call fails, do not repeat the lifecycle operation.
- `ArchiveSessionV7` closes and hides an inactive Session. Pass `force=true` to attempt interruption before close. `UnarchiveSessionV7` restores visibility without opening an attachment.
- `HandoffSessionV7` opens a fresh target even on the same Runtime. Inspect warnings such as `source_cleanup_unconfirmed`; it does not mean the switch failed. Existing subscriptions follow the stable Session. The first eligible separate prompt carries permitted conversation excerpts by default.

## Import retained history

Call `ImportSessionV7` with a new permanent name and the retained native ID. Success returns an offline snapshot and queryable history. Read it with `HistoryV7`, resume explicitly, then send input separately. After transport loss query by both references before attempting another import. See the [import contract](../../../harness/modules/service/import.md).

## Change live Session configuration

Use `SetSessionConfigV7` to send one `session/setConfig` request to the current online main Session. The request sets `model`, `effort`, or `title`. Wait for each call before sending the next change or input when order matters. The result contains the persisted Session and the receipt for that request. After native acceptance, MASS saves model and effort in the Session spec and saves title in `metadata.annotations["session.title"]`. A resume uses the saved model and effort. See the [configuration contract](../../../harness/modules/runtime/session-config.md) and the [Go method](websocket_receipts_v7.go) for request, receipt, and error handling.
