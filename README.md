<div align="center">

```
 ███╗   ███╗ █████╗ ███████╗███████╗
 ████╗ ████║██╔══██╗██╔════╝██╔════╝
 ██╔████╔██║███████║███████╗███████╗
 ██║╚██╔╝██║██╔══██║╚════██║╚════██║
 ██║ ╚═╝ ██║██║  ██║███████║███████║
 ╚═╝     ╚═╝╚═╝  ╚═╝╚══════╝╚══════╝
```

### Multi-Agent Session Service

*Run and supervise AI agent sessions through a daemon, CLI, and API.*

[![Go](https://img.shields.io/badge/Go-1.26.9+-00ADD8?style=flat-square&logo=go&logoColor=white)](#build)
[![API](https://img.shields.io/badge/API-WebSocket_JSON--RPC-6366F1?style=flat-square)](harness/bindings/jsonrpc.md)
[![Status](https://img.shields.io/badge/Superagent-Experimental-F59E0B?style=flat-square)](#current-status)
[![License](https://img.shields.io/badge/License-Apache_2.0-22C55E?style=flat-square)](LICENSE)

**Create** · **Supervise** · **Interact** · **Observe**

[Quick start](#quick-start) · [Architecture](#architecture) · [Documentation](#documentation)

</div>

---

MASS runs Codex and Claude sessions as a service. Use `massctl` or the API to
send work, answer interaction requests, watch live progress, and read saved
session history.

## What is MASS?

`massd` is the mature runtime at the core of MASS. It manages Runtime and
Session lifecycles and exposes JSON-RPC 2.0 over WebSocket. Its `RuntimeCore`
and `RuntimeSession` adapters integrate the Codex and Claude clients in Agent SDK Go.

Connect an orchestrator, automation service, or agent interface directly to
`massd`. The repository also includes the experimental Superagent application
for coordinating work across sessions.

## What you get

| | Capability | What it gives you |
|:---:|---|---|
| 🔌 | **Agent as a service** | A named Runtime you can configure, start, inspect, and stop. |
| 💬 | **Session management** | Conversations with a working directory, input, cancellation, close, and resume through `RuntimeSession`. |
| 👁️ | **Live events & history** | Watch progress as it happens and query saved events when you return. |
| 🤝 | **Interactive agents** | Permission requests and questions exposed to the calling application. |
| ⚡ | **CLI + JSON-RPC API** | Use `massctl` at the terminal or connect your own application through JSON-RPC 2.0 over WebSocket. |

See [current status](#current-status) for Runtime adapter and client limits.

## Architecture

![massd architecture](docs/assets/mass-v2-architecture.svg)

`massctl` and API clients connect to `massd` over WebSocket JSON-RPC. The
transport calls Service, which coordinates session operations and dispatches
work to `RuntimeCore` and `RuntimeSession`. MetaStore saves Runtime and Session resources in
SQLite by default, with a file backend available. EventStore appends Session
events to files and maintains a rebuildable SQLite query database.

Runtime and Session are the two main resources.

| Concept | Meaning |
|---|---|
| 🔌 **Runtime** | A named agent backend and its configuration, such as a Codex or Claude Runtime adapter. |
| 💬 **Session** | A conversation owned by a Runtime, with a working directory, state, and event history. |

Subscriptions deliver new events on separate WebSocket connections. History
queries return committed events. You can end a subscription while work continues.
See the [architecture contract](harness/architecture.md).

![Superagent architecture](docs/assets/superagent-architecture.svg)

Superagent accepts messages from channel adapters. Its Router directs messages
to Issues. Each Issue can work directly in its workspace, delegate part of its
goal to Tickets, and verify the overall result. Superagent Web is
embedded in `bin/superagent` at `/console/` to inspect the business state
persisted in SQLite and support Session chat.

![Combined MASS and Superagent architecture](docs/assets/mass-superagent-architecture.svg)

Superagent embeds `massd` by default (or connects to an external `massd` when configured)
and uses the public Go client to prepare and drive Router Sessions, Issue Sessions,
and Ticket Sessions. Other API clients can connect to `massd` directly.

## Superagent business Core

Superagent is an experimental application for routing messages and coordinating
agent work. By default, Core starts an embedded `massd` instance under `<dataDir>/massd`
(or connects to an external `massd` when configured) to run Router, Issue, and Ticket
Sessions. Open `/console/` on the Core listener to use embedded Superagent Web for
inspecting message routing and Ticket progress and running Session chat.

Most of Superagent's design and core concepts were inspired by the
[DeepSeek Harness `dsh-superagent` prototype](https://github.com/deepseek-ai/dsh-superagent-prototype).

Run `mise run superagent:build` to build Core with its embedded Web assets.
For startup and data-directory instructions, see the [Superagent guide](superagent/README.md).

## Build

Prepare the pinned tools and dependency caches from the repository root.
[Build and check MASS](docs/development.md)

```sh
mise run build
```

| Build output | Role |
|---|---|
| `bin/massd` | Daemon for the WebSocket JSON-RPC API and health probes. |
| `bin/massctl` | CLI for managing Runtimes and Sessions. |
| `bin/superagent` | Message routing and work coordination with embedded Superagent Web and CUA MCP. |
| `superagent/web/dist` | Built Superagent Web assets. |

Run `mise run massd:build` to build the daemon and CLI. To
compile one command from source, run `mise exec -- go build` with its package
under `cmd/`. For example, compile the recording diagnostic CLI as follows.

```sh
mise exec -- go build -o bin/mass-record-diagnose ./cmd/mass-record-diagnose
```

The repository uses one Go module, [`github.com/zoumo/mass`](go.mod). Command
entries live in [`cmd/`](cmd/). The [`massd/`](massd/README.md) component owns
the session service, public Go client, and in-process assembly. Core, the
[Trigger packages](superagent/docs/modules/triggers.md), and Superagent Web live under
[`superagent/`](superagent/README.md).

## Quick start

Run `mise run massd:test:entrypoints` for an offline demonstration, or follow the [Quick start guide](docs/quick-start.md) to run MASS locally.

## Current status

Superagent is experimental.

| Area | Available today | Current limit |
|---|---|---|
| 🛠️ Service | WebSocket JSON-RPC API, CLI, and persistent resources and history | Direct remote access requires TLS and a token file. |
| 🧩 Runtime adapters | Codex and Claude SDK adapters | The Agent CLI must be on the daemon's `PATH` or configured by absolute path. |
| 🧪 Demonstration | Isolated end-to-end runtime scenarios | Uses mock CLIs. Real-agent checks run separately. |
| 💬 Claude input | Text input, close, and resume | Each input uses one text block. Resume requires an absolute `CLAUDE_CONFIG_DIR`. |
| 🤝 Permissions & questions | JSON-RPC `session/answer` | Answer through the API. |
| Superagent | Message routing, Ticket Session coordination, and embedded Superagent Web (including Session chat) | Experimental. Embeds `massd` by default (external `massd` optional). |

## Development

| Command | Purpose |
|---|---|
| `mise run build` | Build `bin/massd`, `bin/massctl`, `bin/superagent`, and Superagent Web assets |
| `mise run test` | Run offline Go tests with the race detector and run Superagent Web browser tests |
| `mise run check` | Run full offline lint, vet, tests, release builds, formatting, OpenAPI, and harness link checks |
| `mise run massd:test:entrypoints` | Run the isolated synthetic end-to-end demonstration |

See [Build and check MASS](docs/development.md) for tool setup, offline caches, and the complete `mise` task reference.

## Documentation

| Guide | Read it for |
|---|---|
| [Build and check MASS](docs/development.md) | Tool setup, offline caches, and the complete `mise` task reference |
| [Upgrading MASS](docs/upgrading.md) | Historical version upgrade, schema, endpoint, and configuration migration guides |
| 📘 [Go implementation](massd/README.md) | Configuration, commands, and implementation limits |
| [Glossary](GLOSSARY.md) | MASS resource, lifecycle, and event terminology |
| 🧭 [MASS harness](harness/index.md) | Session service design, contracts, and repository development principles |
| 🌐 [massd JSON-RPC contract](harness/bindings/jsonrpc.md) | JSON-RPC 2.0 methods, subscription events, and transport rules |
| [Superagent Core HTTP API](superagent/docs/api/core.md) · [Role MCP](superagent/docs/architecture/role-mcp.md) · [OpenAPI](superagent/docs/api/openapi.json) | Core HTTP contracts, Role/CUA MCP orchestration, wire schemas, and credentials |
| [Superagent guide](superagent/README.md) | Configuration, execution, and Superagent Web |
| [Documentation governance](docs/AGENTS.md) | Non-harness documentation ownership, language rules, and component ADR index |

Component architecture decisions live next to their components:

- `massd`: [ADR 0001: Give SQLite metadata authority its own layout](massd/docs/adr/0001-distinguish-sqlite-authority-from-legacy-projection.md)
- `superagent`: [ADR 0001: Use one MASS RPC boundary in both deployment modes](superagent/docs/adr/0001-use-one-mass-rpc-boundary.md) — The in-process unified RPC boundary decision remains active; embedded MASS is now mounted by default using the generated `admin.token` (see [Running MASS inside Core](superagent/README.md#running-mass-inside-core)).
- `superagent`: [ADR 0002: Settle Session input with acceptance evidence](superagent/docs/adr/0002-settle-session-input-with-evidence.md)

`massd` exposes `/jsonrpc`, `/livez`, and `/readyz`. The retired `/rpc` and
`/apis/v1` routes return `404` for authenticated requests. See
[Upgrading MASS](docs/upgrading.md#upgrade-the-massd-websocket-endpoint-rpc-to-jsonrpc).

## License

[Apache License 2.0](LICENSE). See [NOTICE](NOTICE) for third-party notices.
