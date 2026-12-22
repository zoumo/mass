# Record or replay Agent sessions

Run the commands from the repository root. `mise run massd:test:replay` replays the selected exports through MASS and runs the artifact and receipt checks. Use the [simulation registry](../../massd/tests/testsupport/recordingtest/registry.go) to find the inputs.

Check the Replay library version with `GOWORK=off mise exec -- go list -m github.com/zoumo/agent-sdk-go`. The tests verify that the daemon and the MASS stdio peer use the pinned SDK version. The peer calls the Replay library to capture and replay the native protocol.

## Check the native executable

Use the absolute path to an authenticated native executable and a fresh absolute output path. Select an available model explicitly. The example expects `MASS_RECORD_MODEL` to contain that model.

```sh
mise exec -- go run ./cmd/mass-record-diagnose \
  --provider codex --executable /absolute/path/to/codex \
  --model "$MASS_RECORD_MODEL" --output /var/tmp/mass-codex-preflight
```

Read `diagnosis.json` for the preflight result. `preflight_only` confirms metadata and redacted authentication checks. Add `--smoke` with a new output path if you intend to make a real model call. `ready` requires native completion and an assistant message. Use `--help` for selectors and [the diagnosis command](../../cmd/mass-record-diagnose/command.go) for option definitions.

For the MASS/SDK diagnostic, set `MASS_RECORD_MODEL` and select an authorized
Codex CLI through `MASS_RECORD_CODEX` or `PATH`. Set a fresh absolute
`MASS_RECORD_DIAGNOSTICS` path to retain the diagnostic. The command runs one
real model turn through the test daemon. Read `diagnosis.json` for the
completed stages and cleanup.

```sh
mise run test:system-integration -- massd-codex-diagnosis
```

## Capture a new recording

Supply credentials through the recording process environment or the native CLI's supported sign-in mechanism. The Replay library isolates the native home. If Claude auth requires `ANTHROPIC_BASE_URL` or a token configured in user settings, supply the needed values to the recording environment. Treat private source sessions and diagnostics as sensitive.

Set `MASS_RECORD_MODEL` to the model to record and select an absolute binary path. Use a fresh output directory outside the checkout. For example, run the Codex basic case.

```sh
MASS_RECORD_CODEX=/absolute/path/to/codex \
  MASS_RECORD_OUTPUT=/var/tmp/mass-new-codex-basic \
  mise run test:system-integration -- massd-record -run '^TestRecordCodexBasic$'
```

For Claude, use `MASS_RECORD_CLAUDE` and the appropriate `MASS_RECORD_CLAUDE_BASIC_OUTPUT` or `MASS_RECORD_CLAUDE_PERMISSION_OUTPUT` with a fresh path. Choose the basic or permission test in the [recording tests](../tests/systemintegration/recording/recording_test.go). The `massd:record` task sets `MASS_RECORD=1` and builds the tests with `-tags=e2e` to enable real Agent and model calls. A permission recording requires an actual native interaction and verifies its result.

Read the export index for recording provenance and inspect the artifact before sharing it. New exports use the existing `versions.testify` field for the Replay library version and `toolSHA256.testify` for the MASS stdio peer digest. The `testify` field in diagnostic reports gives the Replay library version. The recorder publishes only after strict replays and audit checks. If recording stops early, inspect `diagnosis.json` and the logs in the test's private scratch directory. Set `MASS_RECORD_DIAGNOSTICS` to choose a separate evidence directory. Preserve the previous export while diagnosing a failed recording.

## Record a MASS behavior

Set `MASS_BEHAVIOR_PROVIDER` to `codex` or `claude`. Choose one behavior in
`MASS_BEHAVIOR_CASE`. For a behavior with variants, use either a bracketed
selector or the separate `MASS_BEHAVIOR_VARIANT` variable. The shared SDK
catalog rejects an ambiguous selector and lists the valid choices.

The following command records one Codex MCP behavior. Set `MASS_RECORD_CODEX`
and `MASS_RECORD_MODEL` before running it. For Claude, set
`MASS_RECORD_CLAUDE` and change the provider and output path.

```sh
MASS_BEHAVIOR_PROVIDER=codex \
	MASS_BEHAVIOR_CASE='tools.call-external-mcp[stdio]' \
	MASS_BEHAVIOR_OUTPUT=/var/tmp/mass-codex-mcp-stdio \
	mise run test:system-integration -- massd-record -run '^TestRecordBehavior$'
```

The six recording selectors are:

- `history.read-main-messages`
- `session.resume-with-context`
- `config.append-system-instruction-at-open`
- `config.replace-system-instruction-at-resume`
- `tools.call-external-mcp[stdio]`
- `tools.call-external-mcp[streamable-http]`

Use `decision.cancel-command` for Codex command approval. The behavior runner selects
the offered cancel option, checks that the command leaves no marker, and
verifies the interrupted turn and completed follow-up on the same session.
Claude retains the `decision.deny-command` selector.

For model switching, set `MASS_RECORD_OTHER_MODEL` to a second native model.
For initial effort, set `MASS_RECORD_EFFORT`. For effort switching, also set
`MASS_RECORD_OTHER_EFFORT`. Each setting takes the provider's native value.

An export includes one Replay material per native connection. The history
case derives its import from the original native session and uses a fresh
massd data directory for the import. Claude can open a second native process
on resume. Each process produces its own material and consumption receipt.
The MCP server writes a service-side receipt for the selected transport.
The shared index binds the behavior and variant, material hashes, SDK
identity, MASS revision, native executable identity, and product observations.
New captures use the SDK version in the root `go.mod` and its commit suffix
for a pseudo-version, or the version itself for a release. Registered
historical captures retain their exact full SDK commit and version.

Replay one export with the same selector and absolute export path:

```sh
MASS_RECORD=0 GOWORK=off \
	MASS_BEHAVIOR_PROVIDER=codex \
	MASS_BEHAVIOR_CASE='tools.call-external-mcp[stdio]' \
	MASS_BEHAVIOR_OUTPUT=/var/tmp/mass-codex-mcp-stdio \
	mise run massd:test:replay
```

To register a verified export, copy its entire directory to
`massd/tests/testdata/behavior-recordings/<provider>/<case-or-case[variant]>`.
The default strict replay gate discovers that location. Case identity,
required connection phases, inventory hashes, product observations, complete
consumption, EOF, and cleanup must pass. Keep private diagnostic directories
outside the registry. On failure, inspect the reported scratch directory
and the last stage in `diagnosis.json`.

To save a selected export's offline replay receipts, set
`MASS_BEHAVIOR_REPLAY_EVIDENCE` to a new absolute directory.

Set `MASS_BEHAVIOR_COVERAGE` to a fresh absolute file to write the MASS
coverage table during `mise run massd:test:replay`. The table identifies
each behavior by provider, case, variant and contract version.
The SDK admission version and digest describe
the current policy. MASS keeps its optional regression paths in the table.
A registered material still needs a passing replay for the current execution.
