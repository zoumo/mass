# Superagent

Superagent Core routes Messages to Issues. Each Issue Session can execute work in
its workspace, delegate parts to Ticket Sessions, and verify the overall result.
The DWS and GitHub Triggers collect Messages. Superagent Web reads Core state.

## Manage a deployment

The explicit `superagent supervisor` entry point runs one Core against an
existing TCP MASS endpoint. It does not start or stop massd. Use a new private
deployment directory and a separate private management token file. In Core's
YAML, set `dataDir` to the `core` subdirectory of that deployment and set
`massd.endpoint` (and `massd.tokenFile` for authenticated MASS). Keep the YAML
and token files outside the deployment directory. Supervisor controls the
Core listener and advertised origin; `listen` and `externalURL` in the Core
YAML do not control these in supervised mode.

```sh
superagent supervisor --config /absolute/run/core.yaml --state-dir /absolute/run/deployment \
  --token-file /absolute/run/management.token --listen 127.0.0.1:24370
superagent deployment status --token-file /absolute/run/management.token
superagent deployment restart-core --request-id maintenance-01 --token-file /absolute/run/management.token
```

The startup record reports `listening` before Core is ready. Use a fixed
loopback address to preserve existing Role MCP URLs across Supervisor
restarts. The [management API](docs/api/supervisor.md) remains available when
the managed Core is stopped or unavailable. Standalone `serve --config` and
`compose` are separate entry points.

To add optional Triggers to the deployment, repeat
`--trigger ID:KIND:/absolute/path/to/config.yaml` at first enrollment.
For example, `--trigger team-a:dws:/absolute/run/team-a.yaml` and
`--trigger team-b:dws:/absolute/run/team-b.yaml` use separate state and
can be stopped, restarted, or reconfigured independently. See
[Trigger instances](docs/api/supervisor.md#trigger-instances) for the
management commands and configuration rules.

## Start Core

1. Copy [the Core example](config.example.yaml) to a private run directory.
   Resolve relative paths from the YAML file's directory. Core creates
   `<dataDir>/credentials/admin.token` for Operators and embedded MASS, and
   `<dataDir>/credentials/triggers.token` for Triggers. Core reuses these files
   on restart.
2. After completing tool and cache setup in the [development guide](../docs/development.md),
   build and start Core from the repository root:

   ```sh
   mise run superagent:build
   bin/superagent serve --config /absolute/run/core.yaml
   ```

3. Read `endpoint` from the ready record. Check Core intake
   from another terminal. Use the printed Core endpoint if you changed `listen`.

   ```sh
   curl --fail http://127.0.0.1:24370/readyz
   curl --fail http://127.0.0.1:24370/status
   ```

   `/livez` checks whether Core can respond. `/readyz` reports whether Core
   can accept requests. `/status` reports Core and massd health. Standalone
   Core lists the built-in Triggers as `not_managed`. Run
   `bin/superagent observe --help` for Core record queries.

Omit `sessions` to use Claude for the Router Session, Codex for Issue Sessions,
and a Codex Ticket template named `default`. Each Agent chooses its configured
model and effort when those fields are omitted. Core creates the Router
workspace at `<dataDir>/router-workspace` unless you specify a different path.
Specify fields under `sessions` to override individual role settings.
A custom template list supplies the complete set of Ticket templates.
Set `disableNativeEvents: true` on a Router or Issue profile or a Ticket
template to disable live native events for Sessions created with that profile.
Sessions retain their creation setting when resumed.
Use a fixed Core listen port or stable `externalURL` for the role MCP endpoints.
When MASS runs on another host, set an HTTPS `externalURL` that the MASS host
can reach. The MASS host must be able to read the Session workspaces and
`<dataDir>/mcp-files` at the absolute paths Core puts in the Session spec.
See the [Session preparation contract](docs/architecture/role-mcp.md#session-configuration-and-preparation).

Core resource reads need no login. Keep the Core listener within a network
boundary for trusted readers. When `listen` uses a wildcard, use a
concrete numeric address to reach Core.

### Restart Core

Core creates schema 42 in an empty `dataDir`. For an earlier schema, follow
[Cut over to Core schema 42](../docs/upgrading.md#cut-over-to-core-schema-42).
Stop the current Core before starting another owner with the same `dataDir`.
After `/readyz` succeeds, read a previously accepted receipt by
`sourceMessageId` with the original Source and Account ID. If two Core
installations share `massd`, give them distinct `sessions.namespace` values.

For a fresh Trigger database or a restart, follow the
[Trigger data path instructions](docs/modules/triggers.md#replace-deployed-triggers).

`storageMaxPages` limits the main SQLite database. Leave room for WAL and
other filesystem overhead. When the budget runs out, ingestion returns
`unavailable` without an acceptance receipt.

### Enable a remote computer

Superagent provides Core and its embedded CUA MCP in `bin/superagent`.
Install the official `cua-relay` on a separate Relay host and the official
`cua-spacesd` on each target computer. Use version 0.18.0 of the Cua components
for the configuration below.
[Cua Spaces release](https://github.com/trycua/cua/releases/tag/cua-spacesd-v0.18.0)

```mermaid
flowchart LR
    session["Issue or Ticket Session"]
    subgraph coreHost["Core host · Superagent"]
        core["Core · embedded CUA MCP"]
    end
    subgraph relayHost["Relay host · Cua"]
        relay["cua-relay · online directory and tunnel routing"]
    end
    subgraph targetHost["Target computer · Cua, one per target"]
        target["cua-spacesd · ProcessService and DriverService"]
    end
    session -->|"HTTP MCP · SessionBinding token"| core
    core -->|"GET /relay/v1/machines · Relay administrator token"| relay
    core -->|"/m/{machine-id}/… · shared access token"| relay
    relay -->|"Tool calls over the established tunnel"| target
    target -.->|"Outbound WSS registration · target registration token"| relay
```

| Credential | Where to configure it | What it authorizes |
| --- | --- | --- |
| SessionBinding token | Core creates it and injects a file reference into the Session spec | Session requests to Core's HTTP MCP |
| Relay administrator token | Relay `CUA_RELAY_ADMIN_TOKEN` and Core `auth.adminTokenFile` | Core reads the online directory |
| Shared access token | Core `auth.accessTokenFile` and every target's `--token-file` | Core calls a target through Relay. The target validates the token |
| Target registration token | Relay `CUA_RELAY_TOKEN_FILE` and the target's `--relay-token-file` | The target establishes its outbound Relay connection |

Use separate values for the Relay administrator token, the shared access
token, and the target registration credentials.

#### Configure the Relay host

Put the registration tokens in `/etc/cua-relay/registration.tokens`, one per
line. Put the Relay administrator token in `/etc/cua-relay/admin.token`.
Run the following on the Relay host.

```sh
CUA_RELAY_LISTEN=127.0.0.1:8080 \
  CUA_RELAY_ADMIN_TOKEN="$(cat /etc/cua-relay/admin.token)" \
  CUA_RELAY_TOKEN_FILE=/etc/cua-relay/registration.tokens \
  cua-relay
```

Expose the listener over HTTPS at `https://relay.example.com`. Forward
`/relay/v1/machines`, WebSocket upgrades on `/relay/v1/connect`, and tool
requests under `/m/<machine-id>/`. Keep Relay path routing enabled by leaving
`CUA_RELAY_HOST_DOMAIN` unset.
[Cua Relay configuration](https://github.com/trycua/cua/blob/cua-spacesd-v0.18.0/libs/cua-spacesd/crates/cua-relay/README.md#configuration)

#### Register each target computer

Give each target a unique machine ID. Put a registration token from the Relay
list in `/etc/cua-spacesd/registration.token`. Put the shared access token in
`/etc/cua-spacesd/access.token`. Run the following on the target as the account
that will run tools.

```sh
cua-spacesd join --relay wss://relay.example.com \
  --machine-id studio-mac --listen 127.0.0.1:3211 \
  --relay-token-file /etc/cua-spacesd/registration.token \
  --token-file /etc/cua-spacesd/access.token
```

For desktop tools on macOS, run `cua-spacesd` in the logged-in user's GUI
session and grant its signed app Accessibility and Screen Recording access.
Core calls the target's native DriverService. The Core host needs only the
`superagent` binary for CUA.
[Cua Spaces daemon and platform setup](https://github.com/trycua/cua/blob/cua-spacesd-v0.18.0/libs/cua-spacesd/README.md#platforms)

#### Configure Core

Add the following at the root of the YAML for `superagent serve`. For
`superagent compose`, add it under `core`. See the
[Core example](config.example.yaml) or [Compose example](compose.example.yaml).

```yaml
remoteComputer:
  cua:
    relayURL: https://relay.example.com
    auth:
      mode: static
      adminTokenFile: ./secrets/relay-admin.token
      accessTokenFile: ./secrets/cua-access.token
```

Give the Core account exclusive access to both token files, for example mode
`0600`. If a reverse proxy mounts Relay under a prefix, include it in
`relayURL` and use the same prefix in the target's `--relay` URL. Use HTTPS
and WSS across hosts. Loopback can use HTTP and WS. For a private Relay CA,
set `caFile` to the PEM certificate and configure the target to trust the CA.
Relative file paths start at the Core or Compose YAML directory.

Core injects one [Role MCP](docs/architecture/role-mcp.md#role-mcp-and-source-scope) per Session.
Forward `/apis/mcp/router`, `/apis/mcp/issue`, and `/apis/mcp/ticket` to Core.
Check Runtime defaults and native client configuration for conflicting services
before [upgrading](../docs/upgrading.md#migrate-cua-and-existing-sessionbindings). With CUA enabled, Core injects the `cua-mcp` HTTP
MCP at `/apis/mcp/cua` for Issue and Ticket. Call `list_computers` in an Issue or
Ticket Session and confirm the target ID appears. While CUA is enabled,
Core sets `tools.restrictLocal` to `true` for Router, Issue, and Ticket
Sessions. Check `status.effectiveTools.restrictLocal` on the attached MASS
Session. Codex keeps the `apply_patch` exception when the native model
exposes the tool.
See the [CUA tool reference](../extensions/cua/README.md). Upgrading from
`remoteComputer.cua.command` or retiring `bin/cua-mcp`? See
[Migrate CUA and existing SessionBindings](../docs/upgrading.md#migrate-cua-and-existing-sessionbindings).

## Scheduled tasks

Issue Sessions manage their own scheduled tasks through MCP. For independent
tasks and triggering from a local script or CLI, use the Core admin token
and connect directly to Core. Independent schedules produce Router events.
Events remain pending while the Router is unavailable.

See the [scheduled task API](docs/api/core.md#scheduled-tasks) for schedule modes,
Operator commands and history queries.

Core parses five-field cron expressions with [robfig/cron v3](https://github.com/robfig/cron).

## Running MASS inside Core

Core starts embedded MASS in `<dataDir>/massd` when you omit the `massd`
section. Set the Session role profiles and Ticket templates to Runtime names
available in that instance. MASS registers missing `codex` and `claude`
Runtimes on startup.

To reuse a running Codex App Server on the first Issue or Ticket, set
`core.runtimes` in Compose (`runtimes` at the top level for standalone Core).
This example uses the built-in name for Issues and a custom name for Tickets.
Both connect to the same host socket. Stopping Compose closes the connections
and leaves the App Server running.

```yaml
rootDir: ./superagent-state
core:
  runtimes:
    - name: codex
      type: codex
      config: {connect: {url: unix:///run/codex/app-server-control.sock}}
    - name: worker
      type: codex
      config: {connect: {url: unix:///run/codex/app-server-control.sock}}
  sessions:
    issue: {runtimeRef: codex}
    ticket:
      templates:
        - {name: coder, runtimeRef: worker, description: Implement code changes}
```

Each entry requires a unique `name`, a `type` and a `config` object. Follow
the [MASS Runtime rules](../massd/README.md#configure-runtime-and-session-defaults)
for `launch` and `connect`. Use `{}` for default local launch. Core checks the
entire list before registering missing entries, filling in undeclared defaults
or serving requests. The first Session opens the connection. Startup does
not check socket availability.

On restart, the stored type and complete configuration must match each
declaration. Object key order does not matter. Matching entries keep their
UID, generation, permissions and other settings. Removing a declaration leaves
the saved Runtime in place. A mismatch stops startup. To keep an administrator's
changes, match or remove the declaration. To change the stored settings,
start with that declaration omitted, update the Runtime with `massctl`, then
restore the matching declaration and restart.

To connect to external MASS, set `massd.endpoint` to its WebSocket RPC
address and set `massd.tokenFile` if the service requires a bearer token.
For a [local Unix socket](../massd/README.md#listen-on-a-local-unix-socket),
also set `massd.socket` to its absolute path. Keep the logical WebSocket URL
in `massd.endpoint`; `massd.tokenFile` is required with `massd.socket`.
Omit `runtimes` entirely and manage Runtimes on the external instance.
When moving the MASS data between owners, stop Core and MASS before the
handoff. Keep the same MASS metadata and recovery material. After restarting
Core, compare the Session IDs, resource UIDs, and specs against the saved
bindings. Reconcile any uncertain input before manually resubmitting it.
See [operator reconciliation](docs/api/core.md#operator-reconciliation).

### Connect to the per-user shared MASS

On macOS and Linux, install `superagent` and its companion `massd` in
the same executable directory. Run `superagent serve --config core.yaml
--shared-massd` without `massd` or `runtimes` in the Core configuration.
This attaches to one ready instance for the current user, or starts it
if no verified owner is present. Stopping Core does not stop the
[shared daemon](../massd/README.md#use-the-per-user-shared-instance).
Configure Runtimes on the shared instance instead of provisioning them
from Core; a namespace does not isolate clients that share its credential.

Explicit TCP and Unix socket connections are connect-only. An external
failure does not start or switch to the per-user instance.

### Accessing embedded MASS with massctl

Use `<dataDir>/credentials/admin.token`. It authorizes all MASS Runtime and
Session operations, including operations on Sessions managed by Core.

```sh
MASS_TOKEN="$(cat /absolute/run/superagent-core-data/credentials/admin.token)" \
	bin/massctl --url ws://127.0.0.1:24370/apis/massd session list
```

For remote access, use a trusted TLS reverse proxy. Forward `/apis/massd/`, the
Bearer header, and the WebSocket Upgrade. Set upstream `Host` to the Core
listen address with its port. Native clients use `wss://<proxy-host>/apis/massd`.
Embedded MASS rejects upgrades containing an `Origin` header.
In embedded mode, both `superagent serve` and `superagent compose` print
`massdEndpoint` with the full WebSocket RPC path in the ready record.

## Run one Watchdog check

Run the command with the Core or Compose configuration file.

```sh
bin/superagent watchdog --config path/to/stack.yaml
```

For a remote Core, pass `--endpoint` and `--operator-token-file`. Use
`--timeout` to set the time limit. The default is two minutes.

Core looks for a current Ticket reply delivered at least 30 minutes ago
while both Ticket and Issue are active. A newer work request supersedes
the candidate. When a reply qualifies, Core creates a
Session through its embedded MASS service. The Session uses the `claude`
Runtime and its default model and permissions. Configure Claude authentication
on the Core host. The prompt asks for JSON, and Watchdog validates the final
reply.

The command prints one JSON result with a `finding`, `no_finding`, or
`incomplete` status. Use `reason` to distinguish outcomes such as no eligible
reply, invalid output, or a timeout. Core closes the Session after the check.
MASS keeps its history under the `superagent-watchdog` namespace. The result
includes `releaseUnconfirmed` when Core cannot confirm Session release.

To run periodic checks, add a top-level `watchdog` section to the Compose file.

```yaml
watchdog:
  interval: 10m
```

Use a positive Go duration such as `10m` or `1h`. Core starts the first check
on startup and waits for the configured interval after each round. On
shutdown, Core cancels the active check and closes its Session before
stopping embedded MASS.

Open **Watchdog** at `/console/watchdog` to see the latest scheduled check.
Use the Issue and Ticket links to review the result in context. Core starts
with an empty snapshot after a restart.

## Run the stack with Compose

1. Copy [the Compose example](compose.example.yaml) to a private run directory.
   Keep `core` and the Trigger sections you want to run. Each DWS subscription
   needs a match rule.
2. For GitHub, set one token source under `triggers.github.auth`. For DWS, put
   `dws` on `PATH` and log in. See the [Trigger guide](docs/modules/triggers.md).
   Compose waits for Core readiness and reads
   `<core.dataDir>/credentials/triggers.token` for each Trigger subprocess.
3. Start Compose from the repository root.

   ```sh
   bin/superagent compose --config /absolute/run/stack.yaml
   ```

4. Read `endpoint` from the ready record and request `/status` at that origin.
   The response lists Core, massd, GitHub, and DWS. Scheduled task counts appear under
   `core.scheduledTaskStates`. A Trigger failure can make `/status` report `degraded`
   while `/readyz` continues to report Core admission. For adapter details,
   use the corresponding address in `triggerEndpoints`. Compose reports the
   actual bound port and uses a loopback address for a wildcard listener.
5. When Core runs embedded MASS, the ready record includes `massdEndpoint`.
   Connect with the Core admin token. Use `/apis/massd/livez` and `/apis/massd/readyz`
   at the Core origin to check the embedded instance.

Press Ctrl-C to stop the Triggers before Core and embedded MASS. After startup,
Compose logs a Trigger exit and keeps the other processes running. If Core
exits unexpectedly, Compose stops its dependents and returns an error.

### Choose Compose state paths

For a new Core-only deployment, the entire Compose YAML can be `core: {}`.
The optional top-level `rootDir` defaults to `~/.mass/superagent`. Use a
different `rootDir` for each deployment under the same OS user.

| Field | Default under `rootDir` |
| --- | --- |
| `core.dataDir` | `data` |
| `core.sessions.router.workspace` | `router-workspace` |
| `triggers.github.stateFile` | `trigger-state/github.sqlite` |

Each explicit path overrides only its own default. For example, set
`core.dataDir: /mnt/core` to move Core state without changing the Router
workspace. Relative paths use the directory of the Compose YAML path supplied
to `--config`, even when that path is a symlink. These paths accept `~` or
`~/…` for the current user's home. Default paths must stay inside `rootDir`
after symlink resolution. Explicit paths may point outside the root.

Before starting Core, Compose checks the configured paths and creates missing
directories with mode `0700`. It prepares the GitHub Trigger path only when its
section is present. DWS still stores state beside its YAML, and
standalone commands keep their existing defaults.

If you use an older deployment's state, follow the
[Compose upgrade and rollback steps](../docs/upgrading.md#preserve-compose-state-when-upgrading).

## Start Superagent Web

Run `mise run superagent:build` and start `bin/superagent serve` or
`bin/superagent compose`. Open `/console/` on the printed Core endpoint, for
example `http://127.0.0.1:24370/console/`. Core redirects `/` to `/console/`.
The same listener serves the Core API, probes, and embedded MASS. To deploy
a Web update, replace the binary and restart it.

Use your deployment ingress to terminate TLS and control access. Keep the
Core listener private. At the ingress, validate browser Origin against the
public origin and forward the request using the upstream Core authority as
`Host`. If a validated browser request includes `Origin` on a Core API request,
rewrite it to the upstream Core origin and retain `Sec-Fetch-Site`. Keep
Operator clients on a direct trusted Core connection. Set `externalURL` to
the origin role Sessions use for MCP.

Use `readAllowedHosts` for additional direct Core resource read hosts, and
configure `metricsQuery` and `traceQuery` (under `core` in Compose) for
telemetry queries. For migrating legacy `observerAllowedHosts` or `openobserve`
configs, see [Upgrading MASS](../docs/upgrading.md#superagent-core-upgrades).

### Develop the Web locally

Use the [Bento Grid 2.0 layout guide](docs/modules/web-ui.md#bento-grid-20-layout)
in the Superagent Web UI and UX standard to choose a page layout and check
responsive behavior, interaction and accessibility.

Start Core on `127.0.0.1:24370`. You can use a Go-only build for the Vite
workflow.

```sh
go run ./cmd/superagent serve --config /absolute/run/core.yaml
```

In another terminal, run these commands and open the Vite origin at `/console/`.

```sh
cd superagent/web
npm ci
npm run dev
```

Vite proxies API and probe requests to
`SUPERAGENT_CORE_ORIGIN`, which defaults to `http://127.0.0.1:24370`.

## Upgrading

For version-to-version upgrades, single-service HTTP API cutover and rollback,
storage cutover, and configuration changes, see
[Upgrading MASS](../docs/upgrading.md#superagent-core-upgrades).

## Inspect delivery and recover input

Use Superagent Web or these CLI commands to query retained Core resources.

```sh
bin/superagent observe status
bin/superagent observe trigger-messages --thread-id 'dws:example'
bin/superagent observe router-messages --message-id mass-m1
bin/superagent observe outbox-messages --message-id mass-m1
bin/superagent observe issue-activity mass-i1 --filter message
bin/superagent observe tickets mass-i1-t4
bin/superagent observe internal-events --ticket-id mass-i1-t4
```

See [the Core API](docs/api/core.md) for the HTTP resource contract and
[Role MCP and orchestration](docs/architecture/role-mcp.md) for Role/CUA MCP, routing,
Ticket lifecycle and replies, Internal Events, and Trigger Outbox rules.

- Use `inspect-session-binding` before `recover-input` to reconcile an uncertain
  dispatch, settle a retired binding, or replace a Session.
  See [operator reconciliation](docs/api/core.md#operator-reconciliation).
- To view execution settings and pending changes, open the current binding in
  Superagent Web. To change model or effort or replace an execution binding,
  use the [Operator API](docs/api/core.md#adjust-or-replace-an-execution-binding).
- To trace a record across Core and MASS, see [local telemetry](docs/operations/telemetry.md).

## Checks

Run `mise run superagent:test` for the offline Core and Trigger process tests. They
use synthetic peers and do not call live models or channel accounts.
See the [Core component integration inventory](docs/architecture/core-component-integration.md)
for dispatch, recovery, and Outbox fault cases.
Run `mise run superagent:check` for the full checks, including Playwright in Chrome
against Core processes that embed the Web. Use `mise run superagent:web:check` to
run the browser tests alone. Use `mise run superagent:openapi` to export the API
contract as JSON on stdout. See the [development guide](../docs/development.md)
for prerequisite setup.

For real external interfaces and release candidates, follow the
[system integration and acceptance guide](docs/operations/acceptance.md).

Use the [Trigger dispatch performance guide](docs/operations/performance.md) to measure
an offline Core candidate under steady load, pressure, and recovery.

## Architecture decisions

- [ADR 0001: Use one MASS RPC boundary in both deployment modes](docs/adr/0001-use-one-mass-rpc-boundary.md) — The in-process unified MASS RPC boundary decision remains active; embedded MASS is now mounted by default using the generated `admin.token` (see [Running MASS inside Core](#running-mass-inside-core) and [Accessing embedded MASS with massctl](#accessing-embedded-mass-with-massctl)).
- [ADR 0002: Settle Session input with acceptance evidence](docs/adr/0002-settle-session-input-with-evidence.md) — Core marks delivery `sent` only with acceptance evidence. See [delivery after recovery](docs/architecture/role-mcp.md#delivery-after-recovery) for same-binding retries and Operator reconciliation.
