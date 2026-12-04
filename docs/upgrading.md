# Upgrading MASS

This guide collects version-to-version upgrade and migration steps for `massd`,
Superagent Core, Telemetry, and Triggers. Stop active writers and back up data
directories before performing any in-place upgrade.

## Cut over to structured capabilities and tools

Start the new release with empty MASS and Core data directories. Keep the old
directories and binaries for rollback. Recreate the MASS Runtimes and Sessions
and let Core build new SessionBindings. The new deployment starts with fresh
MASS event history and Driver recovery records.

1. Pause intake and stop the previous Core and MASS owners. Record the client
   endpoints, the Runtime configuration, and the Core role profiles you need
   to recreate.
2. For standalone `massd`, set `dataDir` or `--data` to a new, empty absolute
   path. Choose `metaStore.backend` as `sqlite` or `file` before startup.
   For embedded MASS, set the Core `dataDir` to a new, empty absolute path.
   Core creates MASS under `<dataDir>/massd`.
   For Core that connects to standalone MASS, give Core its own new, empty
   `dataDir`. Set `massd.endpoint` and `massd.tokenFile` for the new daemon.
3. Before starting Core, configure the Router, Topic, and Issue profiles
   with the Runtime names you plan to use.
4. Start standalone MASS and check `/readyz`. For embedded MASS, start Core
   and connect through its
   [MASS WebSocket mount](../superagent/README.md#accessing-embedded-mass-with-massctl).
   Recreate custom Runtimes. Set their default tools with
   `massctl runtime create --tools-json` or
   `massctl runtime update --tools-json`. For example, pass
   `--tools-json '{"elicitation":true,"restrictLocal":false}'` to request
   native elicitation and leave local tools available by default.
5. Start Core if you use standalone MASS. Wait for the Router binding to
   reach `ready`. Core sets `tools.elicitation` to `false` for Role Sessions.
   With the remote computer configured, Core also sets `tools.restrictLocal`
   to `true`. For directly managed Sessions, pass explicit overrides to
   `massctl session create --tools-json`. Use the new contract in Go clients
   and JSON-RPC requests.
6. Use `massctl -o json runtime get NAME` to check `spec.tools`. Read the ready
   binding through `GET /apis/core/v1/session-bindings`. Use the binding's
   `sessionId` with `massctl -o json session get SESSION_ID` to check
   `spec.tools` and `status.effectiveTools`. After a clean restart with the
   new paths, verify the same Runtime, Session, and binding identities before
   reopening intake.

To import history retained by the native Agent, use
[`session load`](../massd/README.md#retained-history-load). Use a new MASS
Session name and the original native Session ID.

For rollback, pause intake and stop the new owners. Restore the previous
client endpoints and start the previous binaries with their original
configuration and directories. Keep the new deployment's directories for
reconciliation.

## `massd` upgrades

### Check for `archived` Sessions before reusing an older data directory

Before reusing a data directory from an older release, check whether it contains
Sessions stored as `archived`. `massd` rejects such a directory at startup with
either MetaStore backend.

- To keep access to those Sessions, retain the previous binary and data
  directory.
- To reuse the directory with the current release, first run a release that
  converts `archived` to `offline` and verify the Sessions before switching
  binaries.

If a directory contains a legacy `metadata.sqlite` projection, arrange a
separate migration before reusing it with SQLite authority. See
[massd ADR 0001](../massd/docs/adr/0001-distinguish-sqlite-authority-from-legacy-projection.md).

### Upgrade a SQLite MetaStore (format 2 to format 3)

When startup reports that SQLite authority needs an upgrade, use the new `massd`
binary to upgrade the format 2 directory in place.

1. Stop the daemon or embedding process that writes to the directory.
2. Back up the entire stopped data directory, preserving
   `metadata-authority.sqlite`, `.metadata-sqlite.json`, EventStore event files
   and recovery materials, and `private/` Driver recovery records together.
3. Run `bin/massd migrate-metastore --data /absolute/path/to/data`. The command
   requires an explicit absolute path and rejects a directory with an active
   writer.
4. Start the new daemon with the same data directory. Check `/readyz` and read
   back the existing Runtimes, Sessions, and Session history. A Session list
   cursor issued for format 2 remains valid for the same query.

If the upgrade stops after the database commits, rerun the same command while
the writer is stopped. It verifies the format 3 database and finishes the marker
update. Running the command on a completed upgrade verifies the directory again.

### Upgrade the `massd` WebSocket endpoint (`/rpc` to `/jsonrpc`)

`massd` serves `/jsonrpc`, `/livez`, and `/readyz`. The retired `/rpc` and
`/apis/v1` routes return `404` for authenticated requests.

Upgrade `massd`, `massctl`, Go clients, and Superagent Core together. Change
explicit endpoints from `/rpc` to `/jsonrpc`, including reverse proxy Upgrade
routes. Check `/readyz` and `massctl runtime list` through the configured client
address. To run two versions simultaneously, give each its own endpoint and data
directory.

### Convert Runtime `env` object to array format

Runtime configuration requires `env` to be an array of `{name, value | valueFrom}`
entries rather than a map/object. Convert an existing `env` object to the array
format with `massctl runtime update` before starting the Runtime on the new
version. See [Configure Runtime and Session defaults](../massd/README.md#configure-runtime-and-session-defaults).

## Superagent Core upgrades

### Upgrade Core SQLite schema 30 to 31

1. Stop the Core that owns the directory. Back up the entire `dataDir`,
   including SQLite sidecar files.
2. Start the new Core with the same `dataDir`. Core adds indexed Topic and Issue
   change timestamps, backfills existing resources, and creates the new query
   indexes in one transaction.
3. Verify existing Topics and Issues through the Core read API before resuming
   writes. If startup fails, correct the reported error and retry with the same
   directory.

To roll back, stop Core and start the previous binary with the saved schema 30
directory. Writes after the backup stay in the upgraded directory.

### Upgrade Core SQLite schema 29 to 30

1. Stop the Core that owns the directory. Back up the entire `dataDir`,
   including SQLite sidecar files.
2. Start the new Core with the same `dataDir`. Core moves historical Issue PR
   links into their Topics and removes the global PR view in one transaction.
3. Check the migrated Topic PR links and Issue Reports before resuming writes.
   If startup fails, correct the reported error and retry with the same directory.

To roll back, stop Core and start the previous binary with the saved schema 29
directory. Writes after the backup stay in the upgraded directory.

### Cut over to the single-service HTTP API

Use matching Core and Trigger binaries. Prepare a new Core data directory and
new Trigger database paths. Keep the previous deployment's files and MASS
Session history available for rollback.

#### Start the new stack

1. Pause intake. Confirm the outcome of in-flight delivery and Outbox sends
   before stopping the old Triggers and Core. Keep their configuration and data
   available, including any SQLite journals.
2. Copy the new [Compose example](../superagent/compose.example.yaml). Keep the
   new Core and Trigger data paths separate from the previous deployment. Core
   creates its embedded MASS data under `<dataDir>/massd` and its two
   credentials under `<dataDir>/credentials`. To use a standalone MASS,
   configure its endpoint and choose a new `sessions.namespace` for Core.
3. Start Compose. Read its ready record, then check `/readyz`, `/status`, and
   the Web homepage at `/console/`. In embedded mode, use
   `credentials/admin.token` to verify MASS RPC and Core management commands.
4. Point ingress and API clients at the Core listener. Forward `/` so Core can
   redirect it to `/console/`. Route these paths to the same listener:

   | Previous path | Replacement path |
   | --- | --- |
   | `/superagent/` and `/superagent/<page>` | `/console/` and `/console/<page>` |
   | `/superagent/assets/*` | `/console/assets/*` |
   | `/v1/core/*` | `/apis/core/v1/*` |
   | `/v1/mcp` and `/apis/core/v1/mcp` | `/apis/mcp/core_tools` |
   | CUA stdio server | `/apis/mcp/cua`, when enabled |
   | `/v1/telemetry/{traces,metrics,performance}` | `/apis/core/v1/telemetry/{traces,metrics,performance}` |
   | Embedded `/massd/{jsonrpc,livez,readyz}` | `/apis/massd/{jsonrpc,livez,readyz}` |
   | `/livez`, `/readyz`, and `/status` | `/livez`, `/readyz`, and `/status` |

5. For an existing Core with role Sessions, follow
   [Migrate CUA and existing SessionBindings](#migrate-cua-and-existing-sessionbindings)
   below.
6. For each standalone Trigger, set `SUPERAGENT_CORE_ENDPOINT` to the new Core
   origin and set `SUPERAGENT_TRIGGER_TOKEN` to the token in
   `credentials/triggers.token` in the Trigger process environment. Start the
   matching Trigger version and check its status. Read back a Trigger receipt
   before reopening intake.

#### Roll back the cutover

Pause intake and stop the new Triggers and Core. Keep their data for
reconciliation. Restore client addresses and start the previous binaries with
their original configuration, credentials, and data directories. Verify the
previous owners, checkpoints, and outstanding deliveries before reopening
intake.

### Migrate CUA and existing SessionBindings

1. Forward the Core MCP paths through the Core proxy. If the existing Core uses
   CUA, replace `remoteComputer.cua.command` and `remoteComputer.cua.configFile`
   with the static `remoteComputer.cua` configuration in
   [Configure Core](../superagent/README.md#configure-core).
2. Restart Core with the same data directories and Session namespace. Core
   updates a saved binding's MCP spec before it creates the first Session.
3. If a binding already has a Session and the MCP URL, CUA transport, or local
   tool restriction differs, Core blocks further input with
   `remote_computer_configuration_changed`. Inspect each affected Router, Topic,
   and Issue binding. Reconcile uncertain input and verify release of the prior
   Session through the `replace` workflow. See
   [Operator reconciliation](../superagent/API.md#operator-reconciliation).

The standalone executable `bin/cua-mcp` and the retired `make build-cua-mcp`
target have been removed; `cua-mcp` remains the name of the HTTP MCP in
Core-managed Topic and Issue Sessions. If you upgrade standalone MASS, remove
obsolete `cua-mcp` entries from Runtime defaults and from the configuration you
use to create or load Sessions. A saved Session with an explicit stdio entry
still uses that entry on resume. Move CUA work to a Core-managed Topic or Issue
Session to get the required SessionBinding. If you need standalone stdio CUA,
keep using the earlier release's artifacts. See
[MASS Runtime and Session MCP configuration](../harness/modules/runtime/session-defaults.md#mcpservers).

### Rename `observerAllowedHosts` to `readAllowedHosts`

If an existing Core configuration sets `observerAllowedHosts`, rename it to
`readAllowedHosts` for additional direct Core resource read hosts.

## Superagent Telemetry upgrades

### Migrate OpenObserve query configuration

Replace the legacy `openobserve` section with `metricsQuery` and `traceQuery`
before starting the new binary. Core rejects the legacy key even when its value
is empty or the new sections are present. Core also rejects a base URL for
`metricsQuery.endpoint`; remove any trailing slash and append
`/api/v1/query_range`.

The following example keeps the original OpenObserve backend and a custom trace
stream. For Compose, indent both sections under `core`.

```yaml
metricsQuery:
  endpoint: http://127.0.0.1:15080/api/default/prometheus/api/v1/query_range
  credentialFile: ./secrets/openobserve-login.txt
traceQuery:
  backend: openobserve
  endpoint: http://127.0.0.1:15080/api/default
  stream: mass_traces
  credentialFile: ./secrets/openobserve-login.txt
```

| Legacy field | New configuration |
| --- | --- |
| `endpoint` | Keep the original URL and any proxy prefix. Append `/api/<organization>` for `traceQuery.endpoint`. Append `/prometheus/api/v1/query_range` to that URL for `metricsQuery.endpoint`. |
| `organization` | Use the organization name in each endpoint. Use `default` if the old field was empty or omitted. |
| `stream` | Copy a custom stream to `traceQuery.stream`. Omit the field for the `default` stream. |
| `credentialFile` | Copy the path into each section that needs Basic Auth. Resolve relative paths from the YAML location. Both sections may use the same private regular file with the username and password on separate lines. |

1. Save the old binary and YAML as a pair. Prepare a separate copy of the YAML
   with the new sections. Include either section independently if you only need
   one query. Query configuration is independent of OTLP export.
2. Start the new binary with the new YAML and an isolated data directory. Read a
   known Trace ID and a Metrics window with samples through the
   [Core telemetry API](../superagent/API.md#telemetry-and-resource-associations).
   A valid request to an omitted query returns `409`.
3. Deploy the new binary and YAML together. Read both configured queries again.
   If validation fails, restore the old binary and old YAML together.

With the same OpenObserve endpoints and stream, existing spans and metrics
remain available from their original backend. A different backend can only return
data that it has received.

### Migrate Superagent Web telemetry environment variables

When upgrading an existing deployment, remove `VITE_SUPERAGENT_WEB_TELEMETRY`
from the build environment and `SUPERAGENT_WEB_OTLP_ENDPOINT` from the runtime
environment. Use the standard OTLP variables in
[Enable Core telemetry](../superagent/telemetry/README.md#enable-core-telemetry)
for both server and browser telemetry. If you previously configured a dedicated
browser receiver, remove it and its pipelines after Core begins forwarding to
the shared receiver.

## Superagent Triggers upgrades

### Migrate `SUPERAGENT_GITHUB_TOKEN`

To migrate a launch that previously set `SUPERAGENT_GITHUB_TOKEN`, configure
`tokenEnv: SUPERAGENT_GITHUB_TOKEN` directly under `auth:` (standalone config)
or under `triggers.github.auth:` (Compose), or switch to `tokenFile` or `ghUser`
instead of `tokenEnv`.

Standalone config:

```yaml
auth:
  tokenEnv: SUPERAGENT_GITHUB_TOKEN
```

Compose config:

```yaml
triggers:
  github:
    auth:
      tokenEnv: SUPERAGENT_GITHUB_TOKEN
```

See
[Follow GitHub account notifications](../superagent/triggers/README.md#follow-github-account-notifications).

### Upgrade DWS Trigger state to SQLite schema v5

Use a fresh DWS state directory (`trigger-state/dws.sqlite` beside the
configuration file for standalone Triggers) for SQLite schema v5. Keep the
previous state directory if you need its history. See
[DWS discussion threading and state](../superagent/triggers/README.md#dws-discussion-threading-and-state).

## Upgrade the Superagent Exporter

Stop the previous exporter before switching from JSON state to SQLite. Keep
the original JSON file and the source ID, Multica server, workspace, project,
and Topic filter used by the previous configuration.

1. Copy the [current configuration example](../superagent/exporter/config.example.json).
2. Set `stateFile` to a new SQLite path. Set `legacyStateFile` to the original
   JSON path. With the default state directory, the exporter picks up its
   original `state.json` automatically.
3. Set `operatorTokenFile` to the Core operator credential and run the
   [current exporter](../superagent/exporter/README.md#configure-and-run).

The exporter reads the original file, imports its pending write, and scans
the configured scope to register existing cards and backfill Reports. Keep
the original file available if `legacyStateFile` remains configured. If a
pending create has no exact match in Multica, it stays pending for recovery.
