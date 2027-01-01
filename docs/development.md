# Build and check MASS

## Verification gates

Before planning, assigning, starting or resuming work, identify each required
check, gate, owner, environment, expected outcome and evidence location.
User restrictions and task freezes take precedence across handoffs and restarts.
During a test freeze, record gaps and defer execution.

### Ready for PR

Before committing, cover each applicable row through the affected entry points
and callers. Reuse completed evidence when the tested revision or artifact,
inputs, assertions and environment match. Check which cases ran and which
were skipped. Wait for matching pre-submission checks already in progress.

| Change | Minimum evidence |
| --- | --- |
| Go behavior | Add or update regression coverage for the changed outcome and relevant failure paths. Run the focused cases and confirm the expected public result. Include targeted race coverage for concurrency changes. |
| Registration or skip policy | Run `mise run test:offline:verify`. Inspect the affected layer, group and exact skip reason. Exercise the affected guard when its behavior changes. |
| Web | Exercise the changed journey on matching assets. Check the visible result with a focused Playwright spec or candidate preview and cover regressions in the relevant spec. |
| Public interface | Compare the contract with affected consumers. Exercise existing and new inputs and check compatibility of outputs, errors and persisted data as applicable. Check changed TypeSpec or OpenAPI artifacts against their definitions. |
| Documentation only | Read the instructions against their sources and follow links and anchors. Record any local verification restriction and arrange remote document review on the PR. |
| Other behavior | Exercise a focused scenario through the affected interface. |

At integration, check additional risks introduced by combining changes.
Before opening or updating the PR, record the base, head, tested version,
command or run link, inputs, platform, configuration, assertions, results and skips. List each
deferred case, expected outcome, owner and target CI job or runner. Defer a
core scenario only when it requires a PR environment. A missing or failed
required pre-submission check blocks publication.

### Ready for Merge

After publication and each update, the PR owner tracks CI alongside
independent review and acceptance. Record
checks already running or assigned to a named owner as **pending** with the
job or evidence location. Avoid duplicate runs.

- The reviewer examines the remote base-to-head diff and affected callers.
- The independent verifier fills unassigned automation gaps and personally
  exercises the required user paths. Use a matching preview for UI interactions
  and the target native platform for platform behavior. For external scenarios,
  an authorized operator explicitly enables the real Agent, channel, service
  or deployment. Check the actual instance, receipts, public outcome and
  cleanup. For documentation, inspect the rendered PR revision, links and
  instructions against the workflow and task definitions.
- The verifier returns a verdict on their scope, observations and outstanding
  owners or jobs, then exits without waiting for CI. Any missing check in
  their own scope precludes a pass.

Before merging, the PR owner checks all seven jobs on every PR, including
documentation changes. Compare the final base and head with each report's
`source-sha` (possibly a PR merge commit) and the accepted candidate.
Trace every required assertion to actual cases, skips, logs and acceptance
records. When either revision changes, reassess the diff and integration risk
and refresh only affected evidence. Pending checks block merge until verified. Failures and
gaps, including missing jobs, filtered or skipped requirements and stale
results, block merge. Require independent acceptance, resolved review blockers,
all required checks and approvals, and merge authorization.

## CI Coverage

[Offline checks](../.github/workflows/offline.yml) runs on Ubuntu 26.04 when
a PR opens, reopens or updates, and on manual dispatch. Static checks run
independently. Five test groups consume the build bundle with fail-fast
disabled. Each row describes expected selection. Open `offline-reports-KEY`
using the key below and [inspect actual results](#read-the-case-reports).

| Job and key | Selection and scope | Report evidence and limits |
| --- | --- | --- |
| Build shared fixtures (`build`) | Release massd, Web assets, Go fixtures, mixed-package race binaries, discovery and Node report/fixture process tests | `go-fixture-build.log`, `fixture-builds.tsv`, `test-plan.json`. The plan lists expected Go cases. Execution belongs to downstream jobs. |
| Static checks and release builds (`static`) | Web build and `check:static` including registration, harness links, TypeSpec, lint, Superagent vet, formatting, massctl and embedded Superagent builds and OpenAPI diff | `web-build.log`, `static-checks.log`. Synthetic reporting checks cannot establish runtime skips or product behavior. |
| Component Testing (`component`) | Default Go component cases, browser fixture guards and the Codex diagnostic guard | `selection.json`, `cases.json`, `go.jsonl`. Excludes private cases assigned to integration and live Codex execution. |
| massd Component Integration Testing (`massd-integration`) | Integration cases under `massd/`, including `massd/tests/componentintegration`, `massd/examples/sdkprobe` and registered private Service cases | `selection.json`, `cases.json`, `go.jsonl`. Controlled smoke uses a peer. System replay runs in `other-go`. |
| Superagent Core Component Integration Testing (`core-integration`) | Integration cases in `superagent/tests/componentintegration/core` and its descendants or under `superagent/core/`, including private server cases | `selection.json`, `cases.json`, `go.jsonl`. Check the deployment-address skip when no non-loopback IPv4 interface exists. Excludes Core system tests. |
| Other Component Integration and Go System Testing (`other-go`) | Remaining integrations including Supervisor and Triggers, plus all Go system cases in `massd/tests/system` and `superagent/tests/system` | `selection.json`, `cases.json`, `go.jsonl`. Browser fixtures have separate component and Web roles. |
| Web System Testing (`web`) | Locked Chromium, discovered Playwright specs in `superagent/web/tests` and both Web-enabled Go fixtures | `playwright.json`, `playwright.log`, `cases.json` and available traces. Verify new page behavior explicitly when existing specs omit it. |

[Go discovery](../scripts/offline-ci-go.mjs) applies the [private registry](../scripts/offline-test-private.mjs)
and [layer, guard and group rules](../scripts/offline-test-levels.mjs).
[Group execution](../scripts/run-offline-ci.sh) feeds the [report generator](../scripts/offline-test-report.mjs).

The `other-go` group discovers `superagent/tests/componentintegration/supervisor`
as component integration tests. The shared build prepares `superagent`,
`superagent-instrumented`, `testdws` and `massd-race` from the same revision.
The runner sets `MASS_OFFLINE_FIXTURES` to the bundle's fixture directory and
exports `SUPERAGENT_CORE`, `SUPERAGENT_CORE_CLOCK` and `SUPERAGENT_CUTOVER_DWS`
for the first three binaries. Shared daemon tests use `massd-race` from that
directory.

Confirm Linux-specific cases ran on native Linux. Other platforms need matching
runners. Real providers and deployment acceptance require explicitly enabled
scenarios. For performance, stress or repeatability, check the candidate,
workload and repetition count in the separate [performance workflow](../.github/workflows/performance.yml)
or arrange a suitable run.

## Test Cost and Execution

Cost estimates describe resource use independently of the [test level](../harness/principles/testing.md).
The execution environment sets budgets, scheduling, concurrency and isolation.
Prefer matching CI results, reports and prepared artifacts for expensive work.

| Typical cost | Example | Main resources and execution advice |
| --- | --- | --- |
| Light | `mise exec -- go test -count=1 -run '^TestName$' ./path/to/package` | With warm caches, select an exact unit case and confirm it ran. Cold compilation can dominate CPU and memory. |
| Light | One interaction on an existing candidate preview | Reuse the running browser and fixtures. Check the revision and record the visible outcome. |
| Medium | `mise run test:offline:verify` | Repository-wide Go discovery and Node report tests use CPU and filesystem caches. Reuse the static report when applicable. |
| Medium to Heavy | Add `-race` to a focused Go test | Instrumentation raises compile time and memory use. Scope by package and case before widening coverage. |
| Medium to Heavy | Focused integration or multi-process lifecycle test, up to `mise run test:component-integration` | Account for fixture builds, child processes, ports, databases and shutdown. Reuse a compatible bundle. |
| Heavy | `mise run superagent:web:check` | Asset build, browser processes and Core fixtures consume CPU and memory. Use a spec selector for a narrow gap on built assets. |
| Heavy | `mise run test:acceptance -- SCENARIO` for deployment E2E | Reserve the candidate, external endpoints and time for receipts and cleanup. Confirm authorization and prerequisites. |
| Heavy | Cross-architecture container run | Image pulls, VM startup and instruction translation can multiply runtime. Prefer a native target runner when it covers the requirement. |
| Heavy | `mise run test` or `mise run check` | Full race and browser suites, plus static checks and release builds for `check`. Consult CI group reports before repeating work. |

For a necessary local run, state the evidence gap. Bound scope, concurrency
and elapsed time under the environment policy, including setup, internal
workers, subprocesses and repetitions. Isolate temporary state and ports.
Verify cleanup even on failure. After interruption, inspect remaining resources
and diagnose the cause before retrying. Expand or repeat only for an identified
coverage gap or reproducibility requirement.

## Prepare a build environment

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
event and content-block samples. MASS adds application addressing, projects raw
user observations into public dialogue, and retains replay provenance. The export produces the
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

`mise run test` covers the offline Go race and Playwright suites.
`mise run check` uses the same `test:offline` task and adds lint, vet, release
builds, formatting, TypeSpec, and an OpenAPI check. The local layers and [CI groups](#ci-coverage)
share an inventory. Each case retains its original ISTQB level across groups.
Discovery uses `go list -race`. Ordinary packages run with
`go test -json -race -count=1`.

MASS protocol tests must use the production v7 handshake and method shapes.
Older wire shapes are valid only as explicit rejection cases. Exercise upgrade
fixtures in a fresh data directory containing a controlled old metastore/WAL
copy; never run protocol acceptance against operator data.

For the same browser revision as GitHub Actions, install Chromium from the
locked Playwright version. The Web script defaults to installed Google Chrome.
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
GitHub artifact named `offline-reports-KEY`, append the [job key](#ci-coverage)
to the command. For a standalone local layer, append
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

To rerun one CI group, use a prepared bundle and a fresh report
directory. For example, run
`mise exec -- bash scripts/test-offline-layer.sh other-go .cache/ci/shared-bundle .cache/ci/other-go`.
For a clean layer rerun, use the same `test:*` entry with its bundle and a new
report directory. For Go runs, `selection.json` lists the packages and expected
top-level tests for the job. Use the package and full test name from
`cases.json` for a [focused Go check](#test-cost-and-execution). Follow the owning test guide for any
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

## Scheduled performance suite

With prepared Go and npm caches, use `mise run test:performance`.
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

With built Web assets, pass Playwright selectors to
`mise exec -- bash scripts/test-superagent-web.sh` from the repository root.
The suite uses one worker and starts the Core fixtures declared by the selected
scenarios. Consecutive scenarios reuse their common fixtures.
