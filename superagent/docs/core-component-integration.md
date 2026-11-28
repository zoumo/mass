# Core component integration tests

These cases belong to Component Integration Testing. Their main assertions
cover the handoff between Core and MASS or between Core and a Trigger client.
Component tests verify one module's contract in isolation, such as the
classification of an input receipt. System tests verify business outcomes from
actions a fake Agent process makes through its injected role MCP.
[Superagent test levels](../../harness/adr/0005-superagent-test-layers.md)

## Runtime configurations

All cases launch the race-built Core process with the `coretest` build tag
and an isolated SQLite data directory. A Core restart reuses that directory.
Listeners use loopback addresses. Each case's test controller submits Messages
or calls role operations where required.

| Configuration | Components and controls |
| --- | --- |
| Standalone massd | The race-built massd process uses its own temporary data and runs the production Codex Driver. A relay connects the Driver to a controlled native CLI peer. Cases can drop a real MASS RPC response over a WebSocket proxy or hold a native reply at the peer. |
| Embedded MASS | The Core binary runs MASS in-process through the production JSON-RPC dispatcher. The production Codex Driver uses the same relay and native peer. A commit gate controls the interval after Core receives an acceptance and before it saves settlement. |
| Controlled Driver | The Core MASS client connects over WebSocket to real MASS transport and Service with temporary file-backed stores. The fixture supplies the Driver and can reject preparation or discard a successful RPC response. It records submitted inputs by Session. |
| Trigger client | The test uses the authenticated Trigger HTTP API to pull Outbox items and write results. Core uses the controlled Driver for role input. A test clock controls retry eligibility in the durable retry case. |

## Case ownership

| Test | Runtime configuration | Main assertion |
| --- | --- | --- |
| [`TestInternalEventBatchProcess`](../pkg/core/internal_event_process_test.go) | Standalone massd, test-only event producer | Ordered size- and count-limited batches use Inject for context supplements and Prompt for mixed batches. Large content remains readable through role MCP. |
| [`TestInternalEventRestartAfterLostReceipt`](../pkg/core/internal_event_process_test.go) | Standalone massd, test-only event producer, WebSocket proxy, commit gate | The peer accepts an Inject batch and the proxy drops the successful MASS response. Public reads show the original IDs still `dispatching` without `sentAt`. After Core exits and restarts, the same Session and UID get one retry with the original payload. A separate pending batch follows. A second restart preserves all three settlements and the proxy observes no further Inject call. |
| [`TestInternalEventRetiredSessionBinding`](../pkg/core/internal_event_process_test.go) | Standalone massd, test-only event producer and a seeded stale row | A late Inject acceptance and restart leave retired binding inputs superseded. Starting a replacement sends only its own start event. |
| [`TestTraceAssociationsRestartEvent`](../pkg/core/trace_associations_process_test.go) | Controlled Driver, WebSocket proxy, local OTLP receiver | Trigger HTTP admission exposes the pending event IDs before restart. The Driver observes two submissions of the same Prompt batch on one Session after the first successful MASS response is dropped. The dispatch trace reports the unknown outcome and both public event records settle as `sent`. |
| [`TestRoutingLostCreateAndPreparationRetry`](../pkg/core/routing_process_test.go) | Controlled Driver, WebSocket proxy | Core reconciles the fixed Session name after a lost create response. It retries a failed Topic preparation after restart and refuses to adopt an unrelated Session at a conflicting name. |
| [`TestRoutingRestartWithPendingEvents`](../pkg/core/routing_process_test.go) | Controlled Driver, unavailable MASS endpoint before restart | Core preserves public ingress and the pending Router binding until MASS becomes reachable. Delivery and binding identity survive a subsequent restart. |
| [`TestRoutingTargetRecoveryAndLateReceipt`](../pkg/core/routing_process_test.go) | Standalone massd, held native reply | Restart replays only the unsettled Topic target. A later acceptance preserves supersession after that target returns the Message. The confirmed target keeps its original event. |
| [`TestEmbeddedMASSRestartAfterLostSettlement`](../pkg/core/massd_process_test.go) | Embedded MASS, commit gate | After public ingress and native acceptance, Core exits before persisting settlement. On restart a blocked binding requires operator recovery. One authorized retry goes to the original Session, and the next restart preserves history and skips settled input. |
| [`TestEmbeddedMASSDispatchDuringShutdown`](../pkg/core/massd_process_test.go) | Embedded MASS, input admission gate | Shutdown closes new MASS admission and drains already admitted input. The resumed Core exposes its settled output. |
| [`TestIssueStopDispatchCrashStaysUnknown`](../pkg/core/work_process_test.go) | Controlled Driver, stop gate | A crash after Core records stop dispatch leaves a public unknown stop on restart. Replaying the Issue completion preserves the original stop record. |
| [`TestOutboxDurableResultAndRetry`](../pkg/core/outbox_process_test.go) | Trigger client, controlled clock, local OTLP receiver | A pending task receipt survives restart. Replaying the same result is idempotent, a mismatched task conflicts, and retry eligibility follows the saved deadline. A final result removes the item from delivery. |
| [`TestOutboxPermanentFailureEvent`](../pkg/core/outbox_process_test.go) | Trigger client | A terminal failure survives restart and produces one failure event for the author. The item remains ineligible for delivery. |

The standalone Inject case exercises the production MASS service and Driver
after a native peer accepts input. Its test-only producer fixes the batch
boundary. The Prompt case starts with public Trigger admission and records
input at the controlled Driver. The embedded case covers a Core process loss
that also ends its in-process MASS instance, with operator reconciliation
required before retry. The [settlement contract](adr/0002-settle-session-input-with-evidence.md)
defines what the public states mean.

## Run the cases

`mise run superagent:test` includes every row above. To run these rows alone
after preparing the Go dependency cache, run this command from the repository
root.

```sh
events='InternalEvent(BatchProcess|RestartAfterLostReceipt|RetiredSessionBinding)'
routing='Routing(LostCreateAndPreparationRetry|RestartWithPendingEvents|TargetRecoveryAndLateReceipt)'
embedded='EmbeddedMASS(RestartAfterLostSettlement|DispatchDuringShutdown)'
outbox='Outbox(DurableResultAndRetry|PermanentFailureEvent)'
run="^Test(${events}|${routing}|${embedded}|${outbox}|TraceAssociationsRestartEvent|IssueStopDispatchCrashStaysUnknown)$"
GOWORK=off GOPROXY=off GOSUMDB=off GOFLAGS=-mod=readonly \
  SUPERAGENT_ACCEPTANCE_OTLP_ENDPOINT= go test -race -count=1 -v -timeout=600s \
  ./superagent/pkg/core -run "$run"
```

The process fixture waits for Core to exit and checks that its listener stops
responding. In standalone cases, cleanup also waits for massd, checks its RPC
endpoint, and closes the controlled native listener and connections. The
controlled Driver fixture shuts down its transport, Service, and stores.
Verbose test output records the cleanup checks.
