# Core component integration tests

These cases belong to Component Integration Testing. Their main assertions
cover the handoff between Core and MASS or between Core and a Trigger client.
Component tests verify one module's contract in isolation, such as the
classification of an input receipt. System tests verify business outcomes from
actions a fake Agent process makes through its injected role MCP.
[Superagent test levels](../../../harness/adr/0005-superagent-test-layers.md)

## Runtime configurations

Each case launches a race-built Core process with an isolated SQLite data directory.
The [fixture builder](../../integration/testsupport/corefixture/testdata/corebuild/main.go) uses a
temporary Go build overlay for crash boundaries, controlled clocks and the
loopback GitHub server. A Core restart reuses the same data directory.
Listeners use loopback addresses. Each case's test controller submits Messages
or calls role operations where required.

| Configuration | Components and controls |
| --- | --- |
| Standalone massd | The race-built massd process uses its own temporary data and runs the production Codex RuntimeCore. A relay connects RuntimeCore to a controlled native CLI peer. Cases can drop a real MASS RPC response over a WebSocket proxy or hold a native reply at the peer. |
| Embedded MASS | The Core binary runs MASS in-process through the production JSON-RPC dispatcher. The production Codex RuntimeCore uses the same relay and native peer. A commit gate controls the interval after Core receives an acceptance and before it saves settlement. |
| Controlled RuntimeCore | The Core MASS client connects over WebSocket to real MASS transport and Service with temporary file-backed stores. The `runtimefixture` boundary supplies the controlled RuntimeCore and can reject preparation or discard a successful RPC response. It records submitted inputs by Session. |
| Trigger client | The test uses the authenticated Trigger HTTP API to pull Outbox items and write results. Core uses the controlled RuntimeCore for role input. A test clock controls retry eligibility in the durable retry case. |

## Case ownership

| Test | Runtime configuration | Main assertion |
| --- | --- | --- |
| [`TestInternalEventBatchProcess`](../../tests/componentintegration/core/internal_event_process_test.go) | Standalone massd, Issue `supplement_ticket` calls | Ordered size- and count-limited batches use Inject for context supplements and Prompt for mixed batches. Large content remains readable through role MCP. |
| [`TestInternalEventRestartAfterLostReceipt`](../../tests/componentintegration/core/internal_event_process_test.go) | Standalone massd, Issue `supplement_ticket` calls, WebSocket proxy, commit gate | The peer accepts an Inject batch and the proxy drops the successful MASS response. Public reads show the original IDs still `dispatching` without `sentAt`. After Core exits and restarts, the same Session and UID get one retry with the original payload. A separate pending batch follows. A second restart preserves all three settlements and the proxy observes no further Inject call. |
| [`TestInternalEventRetiredSessionBinding`](../../tests/componentintegration/core/internal_event_process_test.go) | Standalone massd, Issue `supplement_ticket` calls and a seeded stale row | A late Inject acceptance and restart leave retired binding inputs superseded. Starting a replacement sends only its own start event. |
| [`TestTraceAssociationsRestartEvent`](../../tests/componentintegration/core/trace_associations_process_test.go) | Controlled RuntimeCore, WebSocket proxy, local OTLP receiver | Trigger HTTP admission exposes the pending event IDs before restart. The controlled RuntimeCore observes two submissions of the same Prompt batch on one Session after the first successful MASS response is dropped. The dispatch trace reports the unknown outcome and both public event records settle as `sent`. |
| [`TestRoutingLostCreateAndPreparationRetry`](../../tests/componentintegration/core/routing_process_test.go) | Controlled RuntimeCore, WebSocket proxy | Core reconciles the fixed Session name after a lost create response. It retries a failed Issue preparation after restart and refuses to adopt an unrelated Session at a conflicting name. |
| [`TestRoutingRestartWithPendingEvents`](../../tests/componentintegration/core/routing_process_test.go) | Controlled RuntimeCore, unavailable MASS endpoint before restart | Core preserves public ingress and the pending Router binding until MASS becomes reachable. Delivery and binding identity survive a subsequent restart. |
| [`TestRoutingTargetRecoveryAndLateReceipt`](../../tests/componentintegration/core/routing_process_test.go) | Standalone massd, held native reply | Restart replays only the unsettled Issue target. A later acceptance preserves supersession after that target returns the Message. The confirmed target keeps its original event. |
| [`TestEmbeddedMASSRestartAfterLostSettlement`](../../tests/componentintegration/core/massd_process_test.go) | Embedded MASS, commit gate | After public ingress and native acceptance, Core exits before persisting settlement. On restart a blocked binding requires operator recovery. One authorized retry goes to the original Session, and the next restart preserves history and skips settled input. |
| [`TestEmbeddedMASSDispatchDuringShutdown`](../../tests/componentintegration/core/massd_process_test.go) | Embedded MASS, input admission gate | Shutdown closes new MASS admission and drains already admitted input. The resumed Core exposes its settled output. |
| [`TestTicketStopDispatchCrashStaysUnknown`](../../tests/componentintegration/core/work_process_test.go) | Controlled RuntimeCore, stop gate | A crash after Core records stop dispatch leaves a public unknown stop on restart. Replaying the Ticket completion preserves the original stop record. |
| [`TestOutboxDurableResultAndRetry`](../../tests/componentintegration/core/outbox_process_test.go) | Trigger client, controlled clock, local OTLP receiver | A pending task receipt survives restart. Replaying the same result is idempotent, a mismatched task conflicts, and retry eligibility follows the saved deadline. A final result removes the item from delivery. |
| [`TestOutboxPermanentFailureEvent`](../../tests/componentintegration/core/outbox_process_test.go) | Trigger client | A terminal failure survives restart and produces one failure event for the author. The item remains ineligible for delivery. |

The standalone Inject case exercises the production MASS service and RuntimeCore
after a native peer accepts input. The Issue sends supplements through role MCP while the native
peer holds the preceding Ticket input. The Prompt case starts with public Trigger admission and records
input at the controlled RuntimeCore. The embedded case covers a Core process loss
that also ends its in-process MASS instance, with operator reconciliation
required before retry. The [settlement contract](../adr/0002-settle-session-input-with-evidence.md)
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
run="^Test(${events}|${routing}|${embedded}|${outbox}|TraceAssociationsRestartEvent|TicketStopDispatchCrashStaysUnknown)$"
GOWORK=off GOPROXY=off GOSUMDB=off GOFLAGS=-mod=readonly \
  SUPERAGENT_ACCEPTANCE_OTLP_ENDPOINT= go test -race -count=1 -v -timeout=600s \
  ./superagent/tests/componentintegration/core -run "$run"
```

The process fixture waits for Core to exit and checks that its listener stops
responding. In standalone cases, cleanup also waits for massd, checks its RPC
endpoint, and closes the controlled native listener and connections. The
controlled RuntimeCore fixture shuts down its transport, Service, and stores.
Verbose test output records the cleanup checks.

## Shared test fixtures

Import [corefixture](../../integration/testsupport/corefixture) from another Superagent test
package. Call `corefixture.Run(m)` from `TestMain` to give fallback builds a
temporary directory. Go tests can run from their own package directory.

| Fixture | Use |
| --- | --- |
| `New(t)`, `Fixture.Start` | Create a case-owned config, data directory, and Trigger credential. The fixture starts Core on a loopback listener and verifies release during test cleanup. Use the same fixture for a restart that needs the original data. |
| `BuildCore(t)`, `BuildCoreWithGates(t)` | Pick the ordinary race build or the instrumented fixture build. `Fixture.Start` uses the gated build by default. Set `Fixture.Executable` to use a specific binary. |
| `BuildMASSD(t)`, `StartNativeMASSD(t, executable, runtimeSpec)` | Start race-built massd with its own data and the supplied production Runtime. The helper returns the RPC endpoint, client, and data path. Call `Fixture.ConfigureExecution(endpoint)` to point Core at massd. |
| `BuildClaudeMCPPeer(t, dir)`, `BuildCodexRelay(t)` | Install the fake Claude Agent at a case-owned path or select the protocol relay used by the controlled Codex peer. Supply the executable and the case environment through the Runtime config. |
| `NewRouteBoundary(t)`, `ProxyRPC` | Start the controlled `runtimefixture` RuntimeCore behind real MASS transport and Service. Point Core at `boundary.URL`. Use the proxy to control replies after the upstream RPC runs. |
| `Request`, `SubmitTriggerInput`, `ReadRecord`, `RoleWork` | Submit public Trigger requests, read public records, and call role MCP tools from the test controller when the scenario calls for it. |
| `OTLPReceiver(t, "")`, `TraceTestEnv` | Capture Core spans in a case-owned HTTP receiver. |
| `NewDispatchPressure(t, executable)` | Start the shared Core and controlled MASS load fixture. Pass the release binary for the independent performance test. The bounded race test uses the default gated Core. |

The offline bundle and `mise run superagent:test` prepare shared executables
before either test package runs. `SUPERAGENT_CORE` and `SUPERAGENT_CORE_CLOCK`
select the plain and gated Core binaries. `MASS_OFFLINE_FIXTURES` supplies the
standalone massd and Agent peers. With `superagentweb` enabled, the gated Core
fallback also embeds Web assets. Each package caches its own direct Go fallback
builds.

The Ticket system test runs in `superagent/tests/system`, and both browser entry
points run in `superagent/tests/system/browserfixture`. The browser audit and
its scenario-specific seeding live beside those entry points. Playwright supplies
the Web-enabled Core and the browser process-group setting. The independent load
test remains at `mise run superagent:test:perf`.
