# Superagent

Superagent Core routes Messages to Topics and coordinates Issue Sessions through
MASS. The DWS and GitHub Triggers collect Messages. Superagent Web reads Core state.

## Start Core

1. Copy [the Core example](config.example.yaml) to a private run directory.
   Resolve relative paths from the YAML file's directory. Core creates
   `<dataDir>/credentials/admin.token` for Operators and embedded MASS, and
   `<dataDir>/credentials/triggers.token` for Triggers. Core reuses these files
   on restart.
2. Prepare the pinned tools and Web dependency cache. Then build and start Core
   from the repository root. [Development guide](../docs/development.md)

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

Omit `sessions` to use Claude for the Router Session, Codex for Topic Sessions,
and a Codex Issue template named `default`. Each Agent chooses its configured
model and effort when those fields are omitted. Core creates the Router
workspace at `<dataDir>/router-workspace` unless you specify a different path.
Specify fields under `sessions` to override individual role settings.
A custom template list supplies the complete set of Issue templates.
Use a fixed Core listen port or stable `externalURL` for the role MCP endpoint.
When MASS runs on another host, set an HTTPS `externalURL` that the MASS host
can reach. The MASS host must be able to read the Session workspaces and
`<dataDir>/mcp-files` at the absolute paths Core puts in the Session spec.
See the [Session preparation contract](API.md#session-configuration-and-preparation).

Core resource reads need no login. Keep the Core listener within a network
boundary for trusted readers. When `listen` uses a wildcard, use a
concrete numeric address to reach Core.

### Restart Core

Core creates schema 29 in an empty `dataDir`. To upgrade schema 28, stop
the Core that owns the directory and back up the entire directory, including
any SQLite sidecar files. Start the new Core with the same `dataDir`. Startup
removes the global Reports view, installs the Report event indexes and commits
the new version in one transaction. Existing Issue Reports and their retry
keys remain available. If the transaction fails, correct the startup error
and retry with the same directory.

For rollback, stop Core and run the previous binary against the saved schema
28 directory. Changes committed after the backup stay in the upgraded
directory. For stores older than schema 28, keep the original binary and
directory together and use a separate, empty directory for the new Core.

To restart the new instance, stop its current owner and start Core with the
same `dataDir`. After `/readyz` succeeds, read a previously accepted receipt
by `sourceMessageId` with the original Source and Account ID. If two Core
installations share `massd`, give them distinct `sessions.namespace` values.

For a fresh Trigger database or a restart, follow the
[Trigger data path instructions](triggers/README.md#replace-deployed-triggers).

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
    session["Topic or Issue Session"]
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

Core injects the `superagent` HTTP MCP at `/apis/mcp/core_tools` for Router,
Topic, and Issue Sessions. With CUA enabled, Core injects the `cua-mcp` HTTP
MCP at `/apis/mcp/cua` for Topic and Issue. Call `list_computers` in a Topic or
Issue Session and confirm the target ID appears. Router, Topic, and Issue
request local tool restrictions while CUA is enabled. Codex keeps the
`apply_patch` exception when the native model exposes the tool.
See the [CUA tool reference](../extensions/cua/README.md).

#### Migrate existing SessionBindings

1. Forward the Core MCP paths through the Core proxy. If the existing Core
   uses CUA, replace `remoteComputer.cua.command` and
   `remoteComputer.cua.configFile` with the static configuration above.
2. Restart Core with the same data directories and Session namespace. Core
   updates a saved binding's MCP spec before it creates the first Session.
3. If a binding already has a Session and the MCP URL, CUA transport, or local
   tool restriction differs, Core blocks further input with
   `remote_computer_configuration_changed`. Inspect each affected Router,
   Topic, and Issue binding. Reconcile uncertain input and verify release of
   the prior Session through the `replace` workflow.
   [Operator reconciliation](API.md#operator-reconciliation)

The executable `bin/cua-mcp` and the `make build-cua-mcp` target are retired.
`cua-mcp` remains the name of the HTTP MCP in Core-managed Topic and Issue
Sessions. If you upgrade standalone MASS, remove obsolete `cua-mcp` entries
from Runtime defaults and from the configuration you use to create or load
Sessions. A saved Session with an explicit stdio entry still uses that entry
on resume. Move CUA work to a Core-managed Topic or Issue Session to get the
required SessionBinding. If you need standalone stdio CUA, keep using the
earlier release's artifacts.
[MASS Runtime and Session MCP configuration](../harness/modules/runtime/session-defaults.md#mcpservers)

## Scheduled tasks

Topic Sessions manage their own scheduled tasks through MCP. For independent
tasks and triggering from a local script or CLI, use the Core admin token
and connect directly to Core. Independent schedules produce Router events.
Events remain pending while the Router is unavailable.

See the [scheduled task API](API.md#scheduled-tasks) for schedule modes,
Operator commands and history queries.

Core parses five-field cron expressions with [robfig/cron v3](https://github.com/robfig/cron).

## Running MASS inside Core

Core starts embedded MASS in `<dataDir>/massd` when you omit the `massd`
section. Set the Session role profiles and Issue templates to Runtime names
available in that instance. MASS registers missing `codex` and `claude`
Runtimes on startup.

To connect to external MASS, set `massd.endpoint` to its WebSocket RPC
address and set `massd.tokenFile` if the service requires a bearer token.
When moving the MASS data between owners, stop Core and MASS before the
handoff. Keep the same MASS metadata and recovery material. After restarting
Core, compare the Session IDs, resource UIDs, and specs against the saved
bindings. Reconcile any uncertain input before manually resubmitting it.
See [operator reconciliation](API.md#operator-reconciliation).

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

Core checks for an unaccepted, current `ready` Report whose notification
reached MASS at least 30 minutes ago. When a Report qualifies, Core creates a
Session through its embedded MASS service. The Session uses the `claude`
Runtime and its default model and permissions. Configure Claude authentication
on the Core host. The prompt asks for JSON, and Watchdog validates the final
reply.

The command prints one JSON result with a `finding`, `no_finding`, or
`incomplete` status. Use `reason` to distinguish outcomes such as no eligible
Report, invalid output, or a timeout. Core closes the Session after the check.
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
Use the Topic and Issue links to review the result in context. Core starts
with an empty snapshot after a restart.

## Run the stack with Compose

1. Copy [the Compose example](compose.example.yaml) to a private run directory.
   Keep `core` and the Trigger sections you want to run. Each DWS subscription
   needs a match rule.
   Keep `core.dataDir` separate from the adjacent `trigger-state/` directory.
2. For GitHub, set one token source under `triggers.github.auth`. For DWS, put
   `dws` on `PATH` and log in. See the [Trigger guide](triggers/README.md).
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
exits unexpectedly, Compose stops the Triggers and returns an error.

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

If you used `observerAllowedHosts`, use `readAllowedHosts` for additional
direct Core resource read hosts. Rename `telemetryQuery` or `observerTrace` to
`openobserve` in existing Core configurations. In Compose, use
`core.openobserve`. Keep the credential file on the Core host. See the
[OpenObserve setup](telemetry/README.md#query-process-and-go-runtime-metrics).

### Develop the Web locally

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

## Cut over the HTTP API

Use the [direct cutover and rollback guide](docs/migrate-single-service.md)
when deploying this release with standalone Triggers.

## Inspect delivery and recover input

Use Superagent Web or these CLI commands to query retained Core resources.

```sh
bin/superagent observe status
bin/superagent observe trigger-messages --thread-id 'dws:example'
bin/superagent observe router-messages --message-id mass-m1
bin/superagent observe outbox-messages --message-id mass-m1
bin/superagent observe topic-activity mass-t1 --filter message
bin/superagent observe issues mass-t1-i1
bin/superagent observe reports mass-t1-i1-r1 --issue-id mass-t1-i1
```

See [the Core API](API.md) for the resource contract.

- Use `inspect-session-binding` before `recover-input` to reconcile an uncertain
  dispatch, settle a retired binding, or replace a Session.
  See [operator reconciliation](API.md#operator-reconciliation).
- To trace a record across Core and MASS, see [local telemetry](telemetry/README.md).

## Checks

Run `mise run superagent:test` for the offline Core and Trigger process tests. They
use synthetic peers and do not call live models or channel accounts.
See the [Core component integration inventory](docs/core-component-integration.md)
for dispatch, recovery, and Outbox fault cases.
Run `mise run superagent:check` for the full checks, including Playwright in Chrome
against Core processes that embed the Web. Use `mise run superagent:web:check` to
run the browser tests alone. Use `mise run superagent:openapi` to export the API
contract as JSON on stdout. See the [development guide](../docs/development.md)
for prerequisite setup.

For real external interfaces and release candidates, follow the
[system integration and acceptance guide](docs/acceptance.md).

Use the [Trigger dispatch performance guide](docs/performance.md) to measure
an offline Core candidate under steady load, pressure, and recovery.
