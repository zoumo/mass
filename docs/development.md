# Build and check MASS

Run the commands from the repository root. Install mise 2026.5.3 or newer.
Review `mise.toml` before you trust it. Then install the pinned Go, golangci-lint,
and Node versions.

```sh
mise trust
mise install
```

Prepare the Go module and npm caches while registry access is available.
Install Google Chrome to run the Playwright suite.

```sh
mise exec -- go mod download
mise exec -- npm ci --prefix superagent/web --no-audit --no-fund
mise run typespec:prepare
```

Run `mise run build` to build `bin/massd`, `bin/massctl`, `bin/superagent`,
and `superagent/web/dist`. The Superagent binary includes the Web assets and
the CUA MCP.

## Check links in the harness

Run `mise run validate-harness` to check that local Markdown links, images,
reference definitions, and frontmatter `sources[].resource` links stay inside
`harness/`. Relative paths start at the directory containing the Markdown
file. A leading slash starts at the harness root. The check includes tracked
Markdown and untracked Markdown visible to Git. Git-ignored files and directories
are skipped. External links are allowed. The check runs offline as part of
`check:static`; target existence and heading validity are outside its scope.

## Check the TypeSpec contracts

MASS uses the SDK's capability, tool, and event contracts. `mise run typespec:prepare`
installs `@zoumo/agent-sdk-typespec` from the SDK module selected by `go.mod`
and installs the locked TypeSpec compiler. Run it again after updating the SDK.
The compiler and example checks run offline after preparation.

```sh
mise run typespec:check
mise exec -- npm run format:check --prefix tools/typespec
```

The check compiles the Runtime, Service, MetaStore, EventStore, Events, and
JSON-RPC entry points with warnings treated as errors. The SDK owns the live
event and content-block samples. MASS adds application addressing to the SDK samples and replay provenance to the
retained user message. The export produces the
[wire example fixture](../massd/tests/testdata/session-events.json) used by
the offline Go tests and Superagent Web demo.

After changing either set of samples, regenerate the fixture and verify it:

```sh
mise exec -- npm run examples --prefix tools/typespec
mise exec -- npm run examples:check --prefix tools/typespec
```

To apply formatting, run `mise exec -- npm run format --prefix tools/typespec`.
Formatting and regeneration write to the harness and require the
[usual authorization](../harness/AGENTS.md#harness-写入授权).

## Run the offline pull request gate

Run `mise run test` for the offline Go race and Playwright suites.
`mise run check` uses the same `test:offline` task and adds lint, vet, release
builds, formatting, TypeSpec, and an OpenAPI check. GitHub Actions runs seven jobs
when a pull request opens, updates, or reopens. The `Build shared fixtures` job packages
the release-built massd for the controlled smoke harness, Web assets, Go
fixtures, shared race test binaries, and a single `test-plan.json`. Five
independently rerunnable jobs wait for that bundle. A failure in one group
lets the others finish.

| Group key | Selection |
| --- | --- |
| `component` | Component tests and their offline guards |
| `massd-integration` | massd component integration, including SDK probes and private Service tests |
| `core-integration` | Superagent Core component integration, including private Core server tests |
| `other-go` | Remaining component integration (Supervisor, Watchdog, Triggers) and all Go system tests |
| `web` | Playwright system tests and both browser fixtures |

The local layers and CI groups select from the same inventory. The mixed
group reports each case under its original ISTQB level. Package
discovery uses `go list -race`, and ordinary packages run with
`go test -json -race -count=1`. The `Static checks and release builds` job runs
independently and builds its own Web assets for the embedded Superagent release
build and OpenAPI check.

Use one of these commands per run. The separate package and diagnostic
tasks remain available for focused reruns.

For the same browser revision as GitHub Actions, install Chromium from the
locked Playwright version. Local runs default to installed Google Chrome.
GitHub Actions uses Ubuntu 26.04 and adds `--with-deps` to install Chromium's
system dependencies during preparation.

```sh
mise exec -- npm exec --prefix superagent/web -- playwright install --no-shell chromium
CI=true MISE_OFFLINE=true GOWORK=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
    NPM_CONFIG_OFFLINE=true MASS_PLAYWRIGHT_CHROMIUM=1 mise run check
```

Run one layer with `mise run test:component`,
`mise run test:component-integration`, or `mise run test:system`. Each task
prepares a bundle and prints its report directory. The system task uses the
locked Chromium by default. Install it with the command above before running
the system task.

To prepare one bundle for all three tasks, pass an empty directory to
`test:prepare`. Pass that directory and a separate report directory to each
task. A shared run checks the source commit, the checkout files, the Go build
configuration, and the prepared artifacts before running tests. If you share
the bundle with another checkout, install the locked npm dependencies there
before running the system task.

```sh
mise run test:prepare -- .cache/ci/shared-bundle
mise run test:component -- .cache/ci/shared-bundle .cache/ci/component
mise run test:component-integration -- .cache/ci/shared-bundle .cache/ci/component-integration
mise run test:system -- .cache/ci/shared-bundle .cache/ci/system
```

The Go scan records each case once in the race configuration. Local Core,
massd, and Trigger fixtures use temporary state and test credentials.
The DWS cutover starts the local Trigger with the repository's `testdws`
fixture. The controlled smoke harness uses a test peer with the release-built
massd. Strict replay uses the checked-in recording material. Playwright runs
its two Web-enabled Go fixtures once and runs the full browser suite.

| ISTQB level | Examples in the offline gate |
| --- | --- |
| Component Testing | Unit and module contracts, including EventStore, MetaStore, and recording material audits. |
| Component Integration Testing | Core and MASS delivery and recovery, Trigger integration including DWS cutover, bounded pressure, and massd's controlled smoke harness. |
| System Testing | massd public entrypoints and strict protocol playback, Superagent Ticket continuation by an Agent fixture, and the browser suite. |

Put component tests beside the code they exercise. Put component integration
tests under `massd/tests/componentintegration`,
`superagent/tests/componentintegration`, or
`superagent/triggers/tests/componentintegration`. The SDK probes join that
layer from `massd/examples/sdkprobe`. Put system tests under
`massd/tests/system` or `superagent/tests/system`. Go discovers new tests in
those directories through their packages. Playwright discovers its tests
under `superagent/web/tests`.

Use [the private test registry](../scripts/offline-test-private.mjs) when a
test needs private access and belongs to a different layer from its package.
Register its exact package and top-level test name, layer, configuration,
module, private access, and condition for moving the test. Each mixed
package shares one race test executable across the two jobs. The
[offline guard registry](../scripts/offline-test-levels.mjs) records the
exact skip reasons, including the two real-Agent tests that run only to
verify their offline guards. Run `mise run test:offline:verify` to check
registrations against the discovered Go tests and verify the report with
synthetic Go events. The report detects other unregistered skips and
mismatched reasons when Go emits them during a test run.

Select a scenario with `mise run test:system-integration -- SCENARIO` or
`mise run test:acceptance -- SCENARIO`. Use `--help` after either task to list
its scenarios. Use the guides to prepare the authorized Agent, model, Trigger,
channel, or deployment and verify the result.
[massd acceptance guide](../massd/docs/acceptance.md) and
[Superagent release validation](../superagent/docs/operations/acceptance.md).

## Read the case reports

Each local gate run prints its directory under `.cache/ci/offline.*`. Use
`mise run test:report -- REPORT_DIR` to rebuild its ISTQB summary. For a
GitHub artifact named `offline-reports-GROUP`, append its group key from the
table above, `build`, or `static`. For a standalone local layer, append
`component`, `component-integration`, or `system`. Use the
source commit in `REPORT_DIR/source-sha` to rebuild a saved report.
`cases.json` records the level, execution configuration, package or spec,
case and subcase name, status, elapsed time, and verified skip reason when
present. Playwright also records the
project. Use those fields to compare identities across runs. Inspect the
`go.jsonl` and `playwright.json` logs for assertions, and `go-setup.log`,
`packages.json`, `web-build.log`, and `playwright.log` for build, startup,
cleanup, and timing evidence. GitHub Actions uploads the reports and
available failure traces. The report fails for duplicate identities in a
configuration, missing required cases, and unexpected skips. Each Go job also
checks its observed test starts and package results against its selection.
The Web report matches spec and project IDs from Playwright discovery and
checks both fixtures for one start, readiness, and a clean exit.

```sh
jq -r '.[] | select(.level == "System Testing") | [.configuration, .package, .test, .status] | @tsv' REPORT_DIR/cases.json
```

To rerun one CI group locally, use a prepared bundle and a fresh report
directory. For example, run
`mise exec -- bash scripts/test-offline-layer.sh other-go .cache/ci/shared-bundle .cache/ci/other-go`.
For a clean layer rerun, use the same `test:*` entry with its bundle and a new
report directory. For Go runs, `selection.json` lists the packages and expected
top-level tests for the job. Use the package and full test name from
`cases.json` for a focused Go rerun. Follow the owning test guide for any
fixture settings.

Use `timings.json` to compare elapsed times across runs with the same execution
configuration and test identity. `summary.md` lists the slowest packages and
cases. The same `test:report` command regenerates both files from saved logs.

- `recordedStageWallSeconds` sums wall times for the available outer stages.
  It covers the logged task stages. Setup or checks outside those stages are
  outside the measurement. Nested timers show where time went within a stage.
- `levels[].caseSeconds` sums elapsed times for top-level Go tests and actual
  Playwright cases. Parallel tests can overlap. Go subtests are timed in the
  case list. Their parent already accounts for the time at the layer level.
- `fixtures` lists each Playwright fixture's time to readiness and lifetime when
  the log has them. The fixture lifetimes overlap Playwright and each other.
  Missing measurements are omitted from the JSON and displayed as a dash
  where a summary row exists.

## Run the scheduled performance suite locally

After preparing the Go and npm caches, run `mise run test:performance`.
GitHub Actions runs it every Monday at 01:23 UTC on the default branch.
It runs the five EventStore sizes, massd steady and stress modes, and
Superagent's controlled Trigger workload. It writes workload reports,
candidate digests, and logs under `.cache/ci/performance.*`. Use
`mise run test:report -- REPORT_DIR performance` to check the saved results.
See the [massd performance guide](../massd/docs/performance.md) and the
[Superagent performance guide](../superagent/docs/operations/performance.md) for
workload settings and evidence.

## Task reference

Run all tasks from the repository root with `mise run <task>`.

| Task | Purpose |
| --- | --- |
| `mise run fmt` | Format `massd` and `superagent` Go code |
| `mise run lint` | Lint `massd` and `superagent` Go code |
| `mise run build` | Build `bin/massd`, `bin/massctl`, `bin/superagent` (with embedded Web and CUA MCP), and `superagent/web/dist` |
| `mise run test` | Run the offline Go race suites and the Superagent Web browser suite |
| `mise run check` | Run all offline checks, including `test:offline` and `check:static` |
| `mise run validate-harness` | Check that local links and `sources[].resource` entries in `harness/` stay inside `harness/` |
| `mise run typespec:prepare` | Install contracts from the selected SDK Go module and the locked TypeSpec compiler |
| `mise run typespec:check` | Compile TypeSpec contracts and check the committed event examples offline |
| `mise run check:static` | Check harness links, TypeSpec, lint, vet, builds, formatting, and OpenAPI with prepared dependencies and Web assets |
| `mise run test:offline:verify` | Verify the offline Go test registrations and skip reporting |
| `mise run test:prepare` | Build one shared offline test bundle in an empty directory |
| `mise run test:component` | Run offline Component Testing against a bundle |
| `mise run test:component-integration` | Run offline Component Integration Testing against a bundle |
| `mise run test:system` | Run offline System Testing with locked Chromium against a bundle |
| `mise run test:report` | Rebuild ISTQB summaries (`summary.md`, `timings.json`) from a saved report directory |
| `mise run test:performance` | Run the scheduled offline EventStore, `massd`, and Superagent performance suite |
| `mise run test:system-integration` | Run an on-demand system integration scenario (`--help` lists scenarios) |
| `mise run test:acceptance` | Run an on-demand release acceptance scenario (`--help` lists scenarios) |
| `mise run massd:lint` | Lint `massd`, its commands, and CUA Go packages |
| `mise run massd:build` | Build `bin/massctl` and `bin/massd` |
| `mise run massd:build:massctl` | Build `bin/massctl` only |
| `mise run massd:test` | Run offline `massd` package, integration, and strict replay suites |
| `mise run massd:test:package` | Run `massd` package-level offline race tests |
| `mise run massd:test:integration` | Run `massd` integration scenarios and direct SDK probes offline |
| `mise run massd:test:replay` | Run strict fixed replays and recording audits offline |
| `mise run massd:test:entrypoints` | Run the isolated synthetic public daemon and CLI demonstration |
| `mise run massd:test:sdk` | Run the offline cross-capability SDK acceptance suite (`TestTicket08*`) |
| `mise run massd:test:perf` | Run `massd` steady or stress performance workloads against a release binary |
| `mise run massd:record` | Explicitly capture real Agent recordings with operator-provided settings |
| `mise run massd:check` | Run `massd` lint, offline tests, builds, and formatting check |
| `mise run superagent:lint` | Lint Superagent packages and the fixture builder |
| `mise run superagent:vet` | Vet Superagent packages and the fixture builder offline |
| `mise run superagent:test` | Run offline Superagent Go race tests with isolated Core binaries |
| `mise run superagent:test:perf` | Run offline Superagent Trigger dispatch performance workload |
| `mise run superagent:web:build` | Install locked Web dependencies from cache and build `superagent/web/dist` |
| `mise run superagent:build` | Build `bin/superagent` with embedded Web assets |
| `mise run superagent:web:check` | Build Web assets and run the Playwright browser suite |
| `mise run superagent:openapi` | Print the generated Superagent OpenAPI specification to stdout |
| `mise run superagent:openapi:check` | Diff generated OpenAPI against `superagent/docs/api/openapi.json` |
| `mise run superagent:check` | Run Superagent lint, Go tests, vet, Web build/Playwright, OpenAPI check, and formatting check |

To run a subset after building the Web assets, pass Playwright selectors to
`mise exec -- bash scripts/test-superagent-web.sh` from the repository root.
The suite uses one worker and starts the Core fixtures declared by the selected
scenarios. Consecutive scenarios reuse their common fixtures.
