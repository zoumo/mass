# Verify massd behavior

Run commands from the repository root after completing tool and cache setup in the [development guide](../../docs/development.md).

Choose a test by its main assertion and the boundary it exercises. The [testing principles](../../harness/principles/testing.md) define the five levels. The [massd decision](../../harness/adr/0004-massd-test-layers.md) describes the system boundary, replay evidence, and candidate checks. Use the first three levels for the offline PR gate. Run `mise run massd:test` locally to execute the package, integration, and replay tasks in order. Run `mise run massd:check` to add lint, builds, and format checks. The offline suite tasks disable inherited real-recording and Codex diagnostic switches.

## Component testing

Run `mise run massd:test:package` for package-local rules and module contracts with the race detector. [TestLaunchAndConnectOwnership](../pkg/runtime/codex/config_test.go) checks that stopping a connected Codex RuntimeCore leaves the server available to another client. It also checks that the RuntimeCore that launched the server releases its process on shutdown. In [TestFileSuite](../pkg/eventstore/file/contract_test.go), `TestHistoryIdentityPaginationAndRestart` opens a real temporary EventStore and checks identity, pagination, and history after reopening it. Attribute the evidence to the rule or module under test and to the storage configuration it uses.

[TestEventStoreScaleAcceptance](../pkg/eventstore/file/scale_test.go) exercises the EventStore contract at larger sizes. In CI, it runs in the weekly/manual [offline performance workflow](../../.github/workflows/performance.yml) through `mise run test:performance`. Use a fixed environment when comparing time or memory measurements. To run it locally, use the same offline Go settings.

```sh
MASS_TEST_EVENTSTORE_SCALE=1 GOWORK=off GOPROXY=off GOSUMDB=off \
	mise exec -- go test -count=1 -v -run '^TestEventStoreScaleAcceptance$' ./massd/pkg/eventstore/file
```

## Component integration testing

### Runtime restart and history

[TestRuntimeRestart](../tests/componentintegration/runtime_restart_test.go) connects Service to a synthetic Codex server over a Unix socket and loopback WebSocket. The server drops the connection after reading an interrupt and before replying. It restarts at the same address and rejects one of four resumes. The test checks the original chat subscriptions, a revised message in live delivery and history, expiration of the old approval, retry of an unsent interrupt, and continued use of the idle session. Native request counts detect duplicate work and control requests. All workspaces and stores are temporary.

Run the focused offline checks from the repository root. Check for both `unix` and `tcp` under `TestRuntimeRestart` and a passing result for each named test. The additional cases cover explicit resume, import, configuration changes, process exit, delivery under load, history reconstruction and the Superagent boundary.

```sh
mise exec -- go test -race -count=1 -v ./massd/tests/componentintegration \
  -run '^(TestRuntimeRestart|TestLifecycleSuite|TestTicket06CodexPagedLoadAndSameConnectionInput|TestTicket20ResumeIdentityMismatchFailsBeforeInput)$'
mise exec -- go test -race -count=1 -v ./massd/tests/system/entrypoints ./massd/tests/componentintegration/service \
  -run '^(TestClaudeProcessExitSettlesOnlyOriginalSession|TestOverloadIsolatesPeerBeforeStorageRelease)$'
mise exec -- go test -race -count=1 -v ./massd/pkg/service ./massd/pkg/eventstore/file \
  -run '^(TestCoreWaitWithoutSessions|TestSessionWaitRetainsUnreleasedOwnerAndDrainsTail|TestSessionLateWaitCannotReleaseReplacement|TestHistoryBatchOrdersPublicationAndReconcilesOriginalIDs|TestHistoryRevisionsPreservePositionAndWAL|TestSlowFlushDoesNotBlockHealthyHistory)$'
mise exec -- go test -race -count=1 -v ./superagent/tests/componentintegration/core \
  -run '^(TestCurrentSessionChatBoundary|TestCurrentSessionChatReissuesOriginalPendingInteraction|TestSessionHistoryOrderThroughMASS|TestIssueSessionOwnerUnknownRetry|TestOutboxDurableResultAndRetry|TestScheduledTaskIssueMCPAndNativeDelivery)$'
```

For a local storage sample, run `mise exec -- go test -run '^$' -bench '^BenchmarkGroupCommit$' -benchtime=10x -count=1 ./massd/pkg/eventstore/file`. Each iteration appends eight facts with 8 KiB of text each, in groups of 1, 2, 4 or 8. Record `ns/fact` with the host and load conditions. This measures synchronous append time. The subsequent read-only verification runs outside the timer.

### Publication and continuous input

[TestWALPublicationAndReconnectWhileSQLiteLags](../tests/componentintegration/service/replica_publication_test.go) uses a controlled RuntimeCore and a SQLite trigger that blocks history projection. The live subscription continues to receive events while the history cursor stays at the last projected event. After reconnecting and removing the trigger, the client polls history from that cursor and recovers the missed event. The test checks that catch-up does not invoke business handlers again. Run it through `mise run massd:test:package`.

For [TestTicket08ContinuousInputWithApproval](../tests/componentintegration/integrated_continuity_ticket08_test.go), the in-process Service, transport, and RuntimeCore handle three inputs around an approval from a controlled Codex or Claude peer. Run `mise run massd:test:sdk` to select integration cases named `TestTicket08*` with the race detector. The selector spans component integration and system scenarios, including [load through the daemon and CLI](../tests/system/entrypoints/integrated_load_ticket08_test.go). The full `mise run massd:test:integration` task includes these cases, `TestRuntimeRestart`, and the [direct SDK protocol probes](../examples/sdkprobe/README.md), which exercise the SDK and authored protocol peers without starting massd.

## System testing

Start the real daemon with its own temporary store and a controlled peer. Drive a Session through public RPC or `massctl`. For example, [`TestPublicHistoryAfterDaemonCrash`](../tests/system/entrypoints/store_broadcast_test.go) reads an answer through public history, kills the daemon, then checks that the old listener closed and that the restarted daemon preserves the Session identity, history, and cursor. A new input requires explicit resume. The full integration task runs this scenario with both SQLite and file metadata backends.

| Command | Selection and evidence |
| --- | --- |
| `mise run massd:test:integration` | Runs the massd integration scenarios and direct SDK probes with the race detector. The [public daemon package](../tests/system/entrypoints) runs the default SQLite `TestEntrypointSuite`, the file-backed `TestFileEntrypointSuite`, and the remaining daemon scenarios. |
| `mise run massd:test:entrypoints` | Runs only `TestEntrypointSuite` without the race detector. The controlled Codex and Claude peers exercise the public RPC and CLI with the default metadata configuration. |
| `mise run massd:test:replay` | Runs strict replay scenarios and supporting recording audits with the race detector. For example, [TestCodexBasicReplay](../tests/system/replay/codex_test.go) drives a real daemon with captured Codex traffic. |

Use `entrypoints` and `sdk` for focused reruns. Include the full integration coverage and strict replay in PR CI. Run each integration case once per configuration in the standard gate.

Use strict replay to check for regressions against a saved protocol trace. The gate checks original material hashes. Each replay checks protocol matching, complete consumption, public results, and a receipt with `nativeLaunched=false`. Check the [replay registry](../../superagent/integration/testsupport/recordingtest/registry.go) for the selected cases and the [recording indexes](../tests/testdata/simulation/) for capture provenance. The result applies to the selected trace and configuration. Use system integration testing for the current native executable and external services.

Keep bounded concurrency, overload, and recovery assertions in the PR gate. Run longer steady and stress workloads locally with `mise run massd:test:perf`; in CI, they run in the weekly/manual [offline performance workflow](../../.github/workflows/performance.yml) through `mise run test:performance`. Use a release-built daemon, real storage, and a controlled native peer. Read the [performance guide](performance.md) for workload settings, report fields, and recovery criteria. Compare capacity and tail latency under the same workload and environment.

## System integration testing

When an external connection changes or needs diagnosis, select the actual Agent CLI, model endpoint, or proxy and identify the interface behavior to check. Verify the relevant protocol exchange, authentication, receipt, or failure handling. Record the executable version, endpoint and model where applicable, and the completed assertions. Reuse the evidence from an acceptance run if that run checks the same interface behavior with the required configuration.

Run `mise run test:system-integration -- massd-codex-diagnosis` on demand to investigate the real Codex connection through a test-built daemon. Record each diagnostic stage that completed. Run `mise run test:system-integration -- massd-record -run PATTERN` when a scenario or protocol change needs a new recording. Follow the [recording guide](recording.md) to supply authenticated inputs, select scenarios, and verify the export. An assertion that checks a live interface provides evidence for the combination it exercised.

## Acceptance testing

Use `mise run test:acceptance -- massd-smoke` for minimum release acceptance when a release or change calls for it. Supply the candidate binary, provider, native CLI, and model for one real turn. To build local artifacts, run `mise run massd:build` for both binaries or `mise run massd:build:massctl` for the CLI alone. Check the candidate digest, CLI version, and requested model. Require input receipt, completion, history readback, and cleanup for the selected turn. Apply the result to the tested candidate, CLI, and environment. The report identifies the observed model when the public event stream supplies it. Follow the [candidate smoke guide](candidate-smoke.md).

For final end-to-end acceptance, use the target deployment when the release requires it. Identify the candidate, target environment, user scenarios, and pass criteria before running the selected checks. Record the source commit, candidate and CLI identities, model and proxy configuration where applicable, and the result of each check. Keep secrets out of the evidence.

1. Use an authenticated native executable, an explicit model, and fresh test-owned data and working directories. Start the daemon with a dedicated listener and read back its reported URL.
2. Subscribe before sending work. Observe native identity and completion separately from the input receipt. For a permission or question, answer with an option the Agent actually offers.
3. If the scenario covers close and resume, check that the native identity stays the same. If it covers load, use only the native history created for the check. Verify durable delivery with `session get` and `session history` before continuing on the restored connection.
4. Stop the owned Runtime and daemon. Check the processes and listener after exit. Mark each scenario passed, failed, or unexecuted, and record cleanup evidence. Follow the [test and acceptance principles](../../harness/principles/testing.md).
