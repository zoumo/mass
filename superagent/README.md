# Superagent

Superagent Core routes Messages to Issues. Each Issue Session can execute work in
its workspace, delegate parts to Ticket Sessions, and verify the overall result.
The DWS and GitHub Triggers collect Messages. Superagent Web reads Core state.

## Manage a deployment

Run the deployment Supervisor with its default loopback listener and new
private state directory (`~/.superagent`). Build both binaries together so the
Supervisor can start a matching sibling `massd` when needed:

```sh
mise run build
bin/superagent serve
bin/superagent deployment status
```

The startup record reports `listening` before Core is ready. Use a fixed
loopback address to preserve Role MCP URLs across Supervisor restarts.
The [management API](docs/api/supervisor.md) stays available while Core
is unavailable or stopped. The CLI reads the deployment's separate
`management.token` for loopback requests.

For a custom deployment, pair `--state-dir` with a separate
`--core-config` file. Use the [managed Core example](core.bootstrap.example.yaml).
Core's mutable state is under the deployment's `core/` directory, and its
advertised origin is Supervisor's. Save and apply later edits through the
[management API](docs/api/supervisor.md#core-configuration).

To add optional Triggers to the deployment, repeat
`--trigger ID:KIND:/absolute/path/to/config.yaml` at first enrollment.
For example, `--trigger team-a:dws:/absolute/run/team-a.yaml` and
`--trigger team-b:dws:/absolute/run/team-b.yaml` use separate state and
can be stopped, restarted, or reconfigured independently. See
[Trigger instances](docs/api/supervisor.md#trigger-instances) for the
management commands and configuration rules.

## Start Core

1. Copy [the Core example](config.example.yaml) to a private run directory.
   Resolve relative paths from the YAML file's directory. Choose explicit external MASS instead of
   `--shared-massd` if configured in the file. Core creates
   `<dataDir>/credentials/admin.token` for Operators, and
   `<dataDir>/credentials/triggers.token` for Triggers. Core reuses these files
   on restart.
2. After completing tool and cache setup in the [development guide](../docs/development.md),
   build and start Core from the repository root:

   ```sh
   mise run build
   bin/superagent core serve --config /absolute/run/core.yaml --shared-massd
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

Add the following at the root of the Core YAML. Use it for standalone Core
or the Supervisor's Core bootstrap/configuration API. See the
[Core example](config.example.yaml).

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
Relative file paths start at the Core YAML directory.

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

## Connect Core to MASS

Supervisor and standalone Core can connect to the per-user shared MASS.
On macOS and Linux, install `superagent` alongside the companion `massd`.
Without a `massd` reference, Supervisor discovers or starts that instance.
Standalone Core requires `--shared-massd` to do the same. Stopping either
does not stop [the shared daemon](../massd/README.md#use-the-per-user-shared-instance).
Create Runtimes in MASS; a fresh shared daemon does not create Runtime records.
Namespace each deployment separately; credentials grant access beyond a namespace.

For an external daemon, set `massd.endpoint` to its WebSocket RPC address
and `massd.tokenFile` when authentication is required. A local Unix socket
also requires `massd.socket` and a private token file. The external setting
is connect-only: an unavailable endpoint or credential error does not fall
back to the shared daemon. Use the daemon's address and credentials with
`massctl`, not Core's listener.

## Run one Watchdog check

Enroll Watchdog with `bin/superagent serve --watchdog` on first use. Run:

```sh
bin/superagent deployment check-watchdog --timeout 30s
bin/superagent deployment watchdog-status
```

The independent Watchdog reads limited evidence from Core and, when there is
an eligible reply, runs one review Session through MASS. Configure its Runtime
in MASS. The result distinguishes `finding`, `no_finding`, and `incomplete`.
Check `releaseUnconfirmed` before treating the Session as released.

To schedule periodic rounds, save and apply a Watchdog revision with an
`interval` such as `10m`; zero disables scheduling. See the
[Watchdog API and CLI](docs/api/supervisor.md#watchdog). The Web Watchdog view
reads the same status with a management token provided for the current page.

## Start Superagent Web

Run `mise run superagent:build` and start `bin/superagent serve`. Open
`/console/` on the printed deployment origin, for
example `http://127.0.0.1:24370/console/`. Core redirects `/` to `/console/`.
The same listener serves the management API, Core API, and probes. To deploy
a Web update, replace the binary and restart it.

Use your deployment ingress to terminate TLS and control access. Keep the
Core listener private. At the ingress, validate browser Origin against the
public origin and forward the request using the upstream Core authority as
`Host`. If a validated browser request includes `Origin` on a Core API request,
rewrite it to the upstream Core origin and retain `Sec-Fetch-Site`. Keep
Operator clients on a direct trusted Core connection. Set `externalURL` to
the origin role Sessions use for MCP.

Use `readAllowedHosts` for additional direct Core resource read hosts, and
configure `metricsQuery` and `traceQuery` in Core for
telemetry queries. For migrating legacy `observerAllowedHosts` or `openobserve`
configs, see [Upgrading MASS](../docs/upgrading.md#superagent-core-upgrades).

### Develop the Web locally

Use the [Bento Grid 2.0 layout guide](docs/modules/web-ui.md#bento-grid-20-layout)
in the Superagent Web UI and UX standard to choose a page layout and check
responsive behavior, interaction and accessibility.

Start Core on `127.0.0.1:24370`. A Go-only build can serve the Vite workflow; build both the Superagent
and its sibling MASS binary when using shared MASS.

```sh
bin/superagent serve --core-config /absolute/run/core.yaml --state-dir /absolute/run/deployment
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

- [ADR 0001: Use one MASS RPC boundary in both deployment modes](docs/adr/0001-use-one-mass-rpc-boundary.md) — Core still uses the unified MASS RPC boundary. Current deployments connect to a shared or explicit daemon; see [Connect Core to MASS](#connect-core-to-mass).
- [ADR 0002: Settle Session input with acceptance evidence](docs/adr/0002-settle-session-input-with-evidence.md) — Core marks delivery `sent` only with acceptance evidence. See [delivery after recovery](docs/architecture/role-mcp.md#delivery-after-recovery) for same-binding retries and Operator reconciliation.
