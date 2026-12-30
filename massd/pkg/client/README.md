# Use the Go client

Use [`client.New`](client.go) with a `ws://` or `wss://` origin, mount base, or complete endpoint. The client fills in `/jsonrpc` for an origin or mount base. Set a positive `WriteTimeout` and `SubscriptionQueueCapacity`. `New` performs no network I/O. Call `Initialize` for an explicit handshake or let the first typed call initialize the connection.

Set `client.Options.SocketPath` to dial an explicitly configured [local Unix socket](../../README.md#listen-on-a-local-unix-socket). Supply the WebSocket URL and Bearer token as usual. Every connection, including each subscription, uses that socket without HTTP proxying or TCP fallback.

## Observe new events before sending input

1. Call `Subscribe` and wait for it to return successfully. Each subscription owns a separate WebSocket from the one used for ordinary requests.
2. Send work on the client. Read future events with `Next`. Use `History` for committed events. Keep the original interaction ID from live events when you call `Answer`. Passing `nil` as the answer sends a JSON `null`.
3. Call `Subscription.Close` when you finish observing. Call `Client.Close` when you finish using the client. It closes all connections owned by that client.

An explicit clean `subscription/closed` notification yields `io.EOF`. An unexpected disconnect or queue overflow yields an error. Reconnect explicitly and query history if you need events from the gap. A connection failure or expired request context ends your wait. Reconcile an unknown side effect before repeating the call. The [WebSocket contract](../../../harness/bindings/websocket.md#连接与订阅隔离) defines isolation and closure behavior.

Before sending input, keep the value returned by `Input.WithID()` or set a stable `InputID` yourself. `SendPrompt` and `CreateSessionWithInput` reject an input without an ID. If the response is lost, use `InputEvidence` on the same Session or retry with the exact prepared input; do not generate a new ID for the same request. Creating the Session itself is not idempotent by input ID.

## Archive and resume a Session

Use `ArchiveSession(ctx, ref, &session)` to close an inactive Session and hide it from the default list. To interrupt active work before closing, use `ArchiveSessionWithForce(ctx, ref, true, &session)`. Inspect `session.Spec.Archived` and read committed events with `History`. Use `UnarchiveSession` to restore visibility or `ResumeSession` to reconnect and restore visibility in one call. A successful MASS archive can outlive a failed native update. Repeat the explicit archive or unarchive to retry the Codex operation.

## Resume a Session

Use `ResumeSession` with a `*resource.Session` to reuse the current attachment or reopen the saved Session without sending input. To submit a new input after restoration, call `ResumeSessionWithOptions` with a `*resource.SessionTransition`. Set `SessionResume.Prompt`, then check the returned Session state, `PromptError`, and `PromptReceipt` separately. A retry with a known input ID can return the original result without reopening the Session. See the [resume contract](../../../harness/modules/service/session.md#恢复后的显式输入).

## Switch the current Session target

Run `massctl session handoff review -n demo --to claude` to switch without sending a question, or use `massctl -o json session handoff review -n demo --to claude --model MODEL_ID --effort high --text 'Continue' --input-id continue-1` to configure the target and submit the first question. Choose a configured, trusted Runtime and a model and effort supported by that Runtime (see `runtime/listModels`). Use `--without-history` to avoid sharing conversation excerpts. After switching, massd attempts to stop and release the original attachment without closing its shared Runtime. The `source_cleanup_unconfirmed` warning means the original may still be running, not that the switch failed.

In Go, call `HandoffSession` by namespace/name or ID with `resource.SessionHandoff{Target: resource.SessionHandoffTarget{RuntimeRef: target}}` and a `*resource.SessionTransition`. There is no preliminary get. Set `Target.Model`, `Target.Effort` and `Prompt` as needed. Inspect `PromptError`, `PromptReceipt`, and `Warnings` separately from the Session snapshot. A prompt failure prints the snapshot and exits nonzero. The snapshot does not establish which Runtime is current when it arrives. The existing Session ID, history and subscription remain valid.

Both `ResumeSessionWithOptions` and `HandoffSession` accept a prompt without an `InputID`. In that case, massd generates an ID and reports it in the receipt. If the reply is lost, retrying the original ID-less request is not idempotent; it has no input ID to deduplicate. To reconcile by ID after a lost reply, save a stable ID and the exact request before the first submission. Check the current target and call `InputEvidence` on the same Session with that ID before deciding whether to retry. Do not resend an ambiguous request with an omitted or new ID.

## Load retained history

Call `LoadSession` to start a load and receive a `loadId` and accepted Session. Poll `GetSession` until load completion before sending input on the retained connection, read imported events via `History` with its opaque cursor, and pass `loadId` to `CancelHistoryLoad` to cancel an unfinished load. Replayed interactions carry no live answer authority. See the [load contract](../../../harness/modules/service/load.md) for completion, delivery, and cleanup fields (`historyLoad.completed`, `deliveryCompleted`, `cleanupCompleted`).

## Change live Session configuration

Use `SetSessionConfig` to send one `session/setConfig` request to the current online main Session. The request sets `model`, `effort`, or `title`. Wait for each call before sending the next change or input when order matters. The result contains the persisted Session and the receipt for that request. After native acceptance, MASS saves model and effort in the Session spec and saves title in `metadata.annotations["session.title"]`. A resume uses the saved model and effort. See the [configuration contract](../../../harness/modules/runtime/session-config.md) and the [Go method](websocket_session.go) for request, receipt, and error handling.
