# Verify massd behavior

Use the test that matches the claim you need to verify. Run commands from the repository root. Install mise 2026.5.3 or newer and run `mise trust` after reviewing the repository configuration. Run `mise install` to install the pinned tools, then `mise exec -- go mod download` to prepare the Go module cache. The [mise configuration](../../mise.toml) defines package selection and timeouts.

## Run offline checks

| Claim | Command | Evidence |
| --- | --- | --- |
| Package behavior | `mise run massd:test:package` | Package-local assertions with the race detector. |
| Product behavior with controlled inputs | `mise run massd:test:integration` | Constructed scenarios through the daemon, client, and CLI, plus direct [SDK protocol probes](../examples/sdkprobe/README.md). |
| Compatibility with captured native traffic | `mise run massd:test:replay` | MASS replays preserved consumer material. The gate checks the original hashes and requires `nativeLaunched=false` in the replay receipt. |

Run `mise run massd:test` for all three layers or `mise run massd:check` to add lint, builds, and format checks. Run `mise run massd:test:entrypoints` for the isolated product demonstration. Its authored protocol peers exercise both drivers without native credentials or model calls. Run `mise run massd:test:sdk` for the constructed cross-capability SDK scenarios. The offline test tasks turn off inherited real-recording and Codex diagnostic switches.

`mise run massd:build` produces `bin/massctl`, `bin/cua-mcp`, and `bin/massd`. Run `mise run massd:build:massctl` or `mise run massd:build:cua-mcp` to build a single command. `mise run massd:record` explicitly enables real recording with the inputs described in the [recording guide](recording.md). `mise run massd:diagnose:codex` runs the opt-in Codex diagnostic with its test-built daemon.

Read the [simulation registry](../../internal/recordingtest/registry.go) for the selected cases and their matching material. The [recording indexes](../tests/testdata/simulation/) give the original capture provenance. Replay results establish behavior against those inputs. Native CLI behavior, current credentials, model behavior, and a deployed proxy need separate evidence.

## Verify a real deployment

Run the [candidate smoke check](candidate-smoke.md) to verify a release binary with one real Codex or Claude turn. Use the steps below for deployment-specific scenarios.

Use an authenticated native executable, an explicit model, and fresh test-owned data and working directories. Start the daemon with a dedicated loopback listener and read back its reported URL. Identify the commit, binaries, native CLI versions, model, and scenarios you run. Keep secrets out of evidence.

Subscribe before sending work. Observe native identity and completion separately from the input receipt. For a permission or question scenario, answer a live interaction with an option the Agent actually offers. Confirm that close and resume use the same native identity. For a load scenario, use only the native history created for the check. Verify durable delivery through `session get` and `session history` before continuing on the restored connection.

After each run, stop the owned Runtime and daemon. Check the process and listener after exit. Report failures, skipped conditions, and unconfirmed cleanup with their actual evidence. See the [test and acceptance principles](../../harness/principles/testing.md) and [recording guide](recording.md) for the test contract and capture entry points.

## Measure component performance

Use the [performance guide](performance.md) to measure a release-built massd with real storage and a controlled native peer.
