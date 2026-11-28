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
```

Run `mise run build` to build `bin/massd`, `bin/massctl`, `bin/superagent`,
and `superagent/web/dist`. The Superagent binary includes the Web assets and
the CUA MCP. Run `mise run check` to lint, run the offline Go and browser tests,
build the binaries, and check formatting and OpenAPI. Within this check, the
Web build finishes before the embedded build and browser tests start.

Run `mise tasks` to list available tasks. See the [massd acceptance
guide](../massd/docs/acceptance.md) for the scope of each test layer.

## Migrate Make commands

Use the corresponding mise task when updating a script or a local command.

| Previous Make command | mise task |
| --- | --- |
| `make fmt` | `mise run fmt` |
| `make lint` | `mise run lint` |
| `make test` | `mise run test` |
| `make build` | `mise run build` |
| `make check` | `mise run check` |
| `make fmt-go` | `mise run massd:fmt` |
| `make lint-go` | `mise run massd:lint` |
| `make test-unit-go` | `mise run massd:test:package` |
| `make test-integration-go` | `mise run massd:test:integration` |
| `make test-simulation-go` | `mise run massd:test:replay` |
| `make test-e2e-go` | `mise run massd:record` |
| `make test-go` | `mise run massd:test` |
| `make build-massctl` | `mise run massd:build:massctl` |
| `make build-cua-mcp` | Retired. `mise run superagent:build` builds Core with its embedded CUA MCP. |
| `make build-go` | `mise run massd:build` |
| `make check-go` | `mise run massd:check` |
| `make recording-gate-go` | `mise run massd:test:replay` |
| `make fmt-massctl` | `mise run massd:fmt` |
| `make lint-massctl` | `mise run massd:lint` |
| `make test-massctl` | `mise run massd:test` |
| `make check-massctl` | `mise run massd:check` |
| `make prototype-go` | `mise run massd:test:entrypoints` |
| `make acceptance-sdk-go` | `mise run massd:test:sdk` |
| `make fmt-superagent` | `mise run superagent:fmt` |
| `make lint-superagent` | `mise run superagent:lint` |
| `make test-superagent` | `mise run superagent:test` |
| `make vet-superagent` | `mise run superagent:vet` |
| `make build-superagent-web` | `mise run superagent:web:build` |
| `make build-superagent` | `mise run superagent:build` |
| `make check-superagent-web` | `mise run superagent:web:check` |
| `make openapi-superagent` | `mise run superagent:openapi` |
| `make check-superagent-openapi` | `mise run superagent:openapi:check` |
| `make check-superagent` | `mise run superagent:check` |
