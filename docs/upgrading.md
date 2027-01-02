# Upgrading MASS

This guide collects version-to-version upgrade and migration steps for `massd`,
Superagent Core, Telemetry, and Triggers. Stop active writers and back up data
directories before performing any in-place upgrade.

## Upgrade the per-user shared instance

The in-place steps below are for compatible data formats only. For the release
that moves from MASS JSON-RPC v4 to v6, follow the
[fresh-directory cutover](#cut-over-from-mass-json-rpc-v4-to-v6) instead. Do not
start the new shared daemon on the old `~/.massd/data`.

1. Drain Sessions and stop all consumers that can launch the shared daemon.
   With the installed old binary, run `massd shared stop`. Do not proceed
   if shutdown cannot be confirmed; check `~/.massd/run/massd.log`.
2. Back up `~/.massd/data` (including its ownership marker) and any native
   Agent state needed to resume Sessions. Save both old executables.
3. Install the new companion `massd` and `superagent` together, restart
   one consumer, and verify its MASS status and the saved Runtime and
   Session identities before starting other consumers.
4. To roll back a failed upgrade, stop the new instance with its matching
   binary, then restore the matching old binaries and the verified backup.
   Do not delete an unknown socket or lock to force a takeover.

Older embedded or standalone data is not imported by shared discovery.
Any transfer from a different data layout is an external operation.

## Cut over from MASS JSON-RPC v6 to v7

Upgrade massd, massctl, Go clients, and Core together. Connections require
protocolVersion `7`; a v6 client is rejected before it can dispatch work.
Do not retry incompatible calls on another endpoint or translate an old
MASS UID into a native ID.

1. Pause intake. Reconcile outstanding writes and finish or settle any v6
   asynchronous loads with the old installation. Stop all writers, retain both
   old binaries and use consistent copies of the MASS and Core data roots
   (including SQLite sidecars and WALs); retain the configuration and native
   stores separately. Perform the first trial on that isolated copy.
2. For SQLite authority format 5, run the v7 binary explicitly:
   `massd migrate-metastore --data /absolute/path/to/copy`. The migration
   backfills only the saved native ID into the new indexed column. Duplicate
   native IDs abort the transaction. Do not edit rows or markers to get past
   a conflict. File metadata stays at format 4. See the
   [storage contract](../harness/bindings/storage.md#元数据提交与读取).
3. Start massd against the copy. Supported WALs retain their stable event
   identities; reject unsupported old layouts without replacing them. Discard
   old public history cursors and fetch a new page. An incomplete v6 load keeps
   its original identity and evidence, is not reported as a successful import
   and cannot be resumed or handed off as a completed Session. Keep the
   earlier backup for those cases. v7 discards only its own pending import
   reservations.
4. Check the Session by namespace/name and current native ID, the retained
   history, and Core's saved binding. A binding without independently confirmed
   native identity is not writable. Do not rewrite it to use an old UID.
   Check the connected versions before reopening intake.
5. Roll back by stopping v7 and restoring the verified pre-upgrade copies
   with their matching old binaries. Do not run v6 against a migrated database
   or merge the two WAL directories. Reconcile any native or external side
   effects performed after the backup before reopening intake.

`session import` replaces v6 load. It returns an offline Session; use
`session resume` and a separate prompt to continue. See the
[v7 contract](../harness/bindings/jsonrpc.md#方法与寻址).

The v7 Prompt contract has no `purpose` field and accepts only `sessionId`
inside `precondition`. Follow-up prompts address the Session by its stable
name and use the native ID from the same snapshot as the precondition. After a
restart or cache eviction, submitting the same Prompt ID may send it again.
Reconcile uncertain work before retrying. Keep matched backups and binaries
even when rolling back between v7 builds: earlier builds do not decode the
new private history records.

Core now makes the replacement Issue or Ticket summary available through the
current binding's Role MCP `get_internal_event`, not in the work Prompt. A
replacement Session that was already created with the old role instructions
may become `blocked` with `replacement_summary_guide_missing` when it has work
that needs an unconfirmed summary. Its pending work stays queued across a
restart. This does not block original bindings, standalone reminders, or a
binding with evidence that its old summary was already sent.

To recover, verify the current binding and inspect any uncertain effects.
Use the operator's explicit replacement action on that binding
(`POST /apis/core/v1/session-bindings/{id}/replacements` with a new
`operationId` and current `expectedConfigRevision`). If Core requires
reconciliation, acknowledge possible duplication only after inspecting the
evidence. Wait for confirmed release and the new binding; it can read its
own summary before working the queued items. Do not use a blind retry or edit
the saved binding's system prompt or identity digest.

## Cut over from MASS JSON-RPC v4 to v6

This release changes both the wire protocol and the MASS storage identity.
The v4 baseline uses SQLite authority format 4 or file MetaStore format 3.
The v6 release requires SQLite authority format 5 or file format 4 and
rejects the old formats without converting their records. There is no
in-place upgrade of those MASS directories. The v5-to-v6 wire change alone
does not require a storage cutover if the data already uses the new formats.
See the [storage contract](../harness/bindings/storage.md).

If you tested an earlier v6 candidate, preserve its original root or a full
snapshot taken before the newer binary wrote to it. Earlier candidates that
lack local working-directory recovery metadata reject Session records with
that metadata on both backends, even when their format versions match. Run
the earlier binary only against its untouched root or that pre-write snapshot,
never against the newer writer's root.

1. Pause intake from all clients and Triggers. Reconcile in-flight inputs and
   delivery effects, then stop the old writers, Core, and `massd`. If using
   the shared instance, stop its launching consumers first and confirm
   shutdown with the old `massd shared stop`. Keep the old data directory
   intact and make a consistent backup of the whole directory, including
   metadata authority files and markers, SQLite sidecars, event WALs, and
   cursor keys. Keep the matching binaries, configuration, credentials, and
   any Core and Trigger state together. Back up native Agent stores separately
   if you depend on their history.
2. Start the matching v6 `massd` with a new empty absolute `dataDir` (or
   `--data`) and the intended `metaStore.backend`. Do not copy old metadata
   or WAL files into the new root or edit their version markers. For a
   shared-instance upgrade that leaves `~/.massd/data` in place, run the new
   daemon as a [standalone instance](../massd/README.md#configure-a-standalone-instance)
   on a separate endpoint. Configure Core to
   [connect explicitly](../superagent/README.md#connect-core-to-mass) to that
   endpoint; do not use shared discovery during this cutover.
3. Upgrade `massctl`, Go clients, Core, and other direct MASS RPC clients
   together. Check `/readyz` and run `massctl runtime list` against the new
   endpoint. Verify the defaults and recreate the needed custom Runtimes.
   Create new Sessions for new work. Use fresh Core state configured for
   this daemon and let Core create new SessionBindings as needed; keep old
   bindings and Trigger queues with the old deployment. Verify required
   bindings and their new MASS Session IDs before resuming intake.
4. The old MASS Sessions, their event history, and input receipts remain in
   the old directory; they do not carry over. If you need retained native
   history in the new instance, use
   `session load` (on v6) with a new MASS
   Session name, the matching Runtime, and the native store and working
   directory that can read the original native session. The ID supplied to
   `load --session-id` is the **native** ID (`status.nativeId` in v6).
   Use the new MASS ID (`status.sessionId`, also `metadata.uid`) for
   `get`, `resume`, `handoff`, and other Session operations. Loading native
   history is not a migration of MASS history, receipts, or bindings.
5. To roll back, pause intake and stop the new clients and writers. Preserve
   the new directories and reconcile any deliveries or changes to shared
   native Agent state before restarting the old deployment. Use the old
   binaries with their original directories, configuration, and endpoints.
   Verify the old Session and binding identities and outstanding inputs
   before reopening intake. Do not merge the two data directories or point
   either release at the other's directory.

For direct RPC clients, initialize with protocol version `6`; v4 and v5
clients cannot initialize. Send a top-level `session` reference and optional
`prompt` to `session/resume` and `session/handoff`. Handoff takes `target`
without a client generation; resume keeps `systemPrompt` and
`credentialRotation` as top-level options. Read the nested `session` snapshot
and inspect `promptError`, `promptReceipt`, and `warnings` separately. Do not
retry automatically or fall back to the old request shape. See the
[v7 cutover procedure](#cut-over-from-mass-json-rpc-v6-to-v7) when leaving v6.
Custom Runtime factories must implement `ValidateInitialInput` before startup.

## Upgrade MASS JSON-RPC from v3 to v4

Upgrade massd and its clients, including massctl and Superagent Core, together.
Initialize with protocol version `4` and omit `input.requireUnarchived` from
`session/resume`. Resume restores the original session and may unarchive it.

## Migrate MASS JSON-RPC methods

Upgrade clients and servers together. Use a slash between the resource and
action for all [business requests and notifications](../harness/bindings/jsonrpc.md),
including `session/setConfig`, `session/event` and `subscription/closed`.
After initialization, dotted request names return `-32601` (Method not found).

## Upgrade GitHub state from v7 to v8

Stop the old sender. Drain pending input if possible. For rollback, save a
consistent backup of the database, its SQLite sidecars, matching Core state,
configuration and binaries. Allow temporary disk space for the transaction.
Keep the original state file paired with its Core.

`check` probes the main file read-only. On first `serve`, SQLite recovers
the database under the owner lock. A verified v7 database upgrades in one
transaction, even when the new token belongs to a different account. All
Outbox evidence stays with the original numeric account. The upgrade drops
pending and rejected input, rate limits, delivery counters and backoff,
polling checkpoints and snapshots. Check stderr for counts. Unsubmitted
work can be lost. Historical changes can trigger work again because v8
uses new observation IDs. Later starts resume each account independently.

If startup fails, preserve the entire file group and investigate the error.
Never remove a WAL or start with an empty replacement to bypass recovery.
Restarting retries a rolled-back v7 upgrade or resumes committed v8 state.
If evidence is missing, pause sends and reconcile prior comments manually.

Prefer fixing forward. To roll back after commit, stop all writers, retain
the complete v8 state and reconcile each account's new input and outgoing
effects, including future retries. Resolve uncertain sends before restoring
the matching backup and old binaries together. The old sender cannot use
v8. Discarded data cannot be recovered without a backup. Reconcile any
intervening changes before reusing the saved v8 state.

## Replace retired Superagent entry points

`superagent compose`, interim `superagent supervisor`, and direct
`superagent serve --config` are no longer accepted. For deployments use
`superagent serve` with an optional `--core-config` and separate
`--trigger ID:KIND:CONFIG` declarations. For a standalone Core use
`superagent core serve --config CORE.yaml` with explicit MASS or
`--shared-massd`. See
[Supervisor v1](../superagent/docs/api/supervisor.md) for the command and API
mapping. The independent Docker Compose telemetry stack is unchanged.

Treat legacy aggregate YAML and runtime data as inputs to an external
operator-led migration, not to the new deployment. Pause intake, settle
in-flight deliveries and stop the old writers. Keep a consistent backup of
configuration, databases and sidecars, credentials, workspaces, and adapter
state. Start the candidate against a new state directory and a separately
verified MASS instance. No product command imports, merges, backs up, moves,
or rolls back the old data. Resolve conflicts and validate any external
conversion before cutover. To return to the previous release, stop the new
deployment and follow the operator's external rollback plan; do not point the
new binary at the old root or its aliases.

## Upgrade a deployment that used Watchdog

1. Disable periodic or external invocations and use the old release to stop
   Watchdog and confirm that it has released any review Session. Stop the old
   Supervisor or standalone service before replacing its binary. If cleanup
   is unconfirmed, resolve it with the old release before proceeding.
2. Back up the deployment and remove `--watchdog` from the service's launch
   arguments. Retire any standalone Watchdog service definition, CLI jobs and
   Watchdog API clients. There is no replacement command or API.
3. Start the new version with the same deployment directory and verify that
   Core and the enrolled Triggers are ready. Old Watchdog enrollment and its
   Core `watchdogEvidenceTokenFile` setting are ignored. The setting can be
   removed from Core YAML; no token file is needed for upgrade. Existing
   Watchdog files and MASS Session history are not imported or deleted.

## Cut over to Issues

Core schema 41, GitHub queue 7 and DWS queue 6 require a fresh cutover from
earlier layouts. Use the matching binaries and role clients together.
Core schema 41 reserves one current binding per role and owner. Each Session UID
has a unique binding and credential across restarts and reopenings. Replacement
preserves the old binding and its recovery receipts. Core rejects schemas through
40. Stop the old writer and retain its directory, including SQLite WAL files.
Start the new binary with an empty directory. To roll back, stop the new writer
and pair the original binary with its original directory.

Update Issue and Ticket clients that rely on automatic Message expansion.
Ticket work, supplements and replies now send IDs by default. Set `inline: true`
on each `trigger_message` ref whose original content the recipient needs
immediately. Check the delivered blocks and retrieve missing content with
`get_trigger_message`. See [Selecting original Messages](../superagent/docs/architecture/role-mcp.md#selecting-original-messages).

1. Pause intake and stop the old Trigger and Core owners. Record
   pending inputs, Outbox receipts, scheduled tasks and unconfirmed remote
   writes. Preserve the entire old directories including SQLite sidecars,
   credentials, configuration and binaries.
2. Select a new empty Core `dataDir`. Isolate Trigger
   state with new database paths to keep queued payloads with their original Core. Use a distinct `sessions.namespace` if sharing standalone MASS.
   Retain the old deployment for historical reads and rollback.
3. Start Core. Check `/readyz`, `core.schemaVersion` in `/status`, Router
   readiness and the configured Issue and Ticket templates. Reconcile earlier
   work and schedules before enabling intake to avoid duplicate effects.
4. For a same-version restart, reuse the same data and endpoint. Verify prior
   events, outstanding attempts and upcoming schedules. For rollback stop
   the new owners, preserve new writes separately and restart the matching
   old binaries with their original directories.

## Cut over to structured capabilities and tools

Start the new release with empty MASS and Core data directories. Keep the old
directories and binaries for rollback. Recreate the MASS Runtimes and Sessions
and let Core build new SessionBindings. The new deployment starts with fresh
MASS event history. Resume depends on the native Agent store.

1. Pause intake and stop the previous Core and MASS owners. Record the client
   endpoints, the Runtime configuration, and the Core role profiles you need
   to recreate.
2. For standalone `massd`, set `dataDir` or `--data` to a new, empty absolute
   path. Choose `metaStore.backend` as `sqlite` or `file` before startup.
   Give Core a separate empty data directory and configure the MASS endpoint.
3. Configure the Router, Issue, and Ticket profiles with the Runtime names you plan to use.
4. Start standalone MASS and check `/readyz`.
   Recreate custom Runtimes. Set their default tools with
   `massctl runtime create --tools-json` or
   `massctl runtime update --tools-json`. For example, pass
   `--tools-json '{"elicitation":true,"restrictLocal":false}'` to request
   native elicitation and leave local tools available by default.
5. Start Core. Wait for the Router binding to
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

## Remove the Superagent exporter

The standalone `superagent-exporter` binary, `superagent/exporter` module, and
legacy `exporter` configuration have been removed. The current entry points reject unknown
sections. Stop any external `superagent-exporter` processes or service units.
If you need to retain prior sync records, archive the existing
`exporter-state/state.sqlite` file and its SQLite sidecars. Core's change list
and `/meta/{namespace}` HTTP APIs remain unchanged.

## `massd` upgrades

### Cut over to RuntimeCore, launch and connect config, and current WAL

Before upgrading `massd` or an embedding Core process, stop all active writers
and back up the entire `dataDir` (including `metadata-authority.sqlite` and
`.metadata-sqlite.json` or file MetaStore records, EventStore WAL segments, and
the native Agent store if you need to resume existing Sessions).

#### Migrate Runtime configuration to `launch` and `connect` (config-only migration)

Runtime configurations use `{}` (local CLI defaults), a `launch` object, or
(for Codex only) a `connect` object:

- Move local process settings (`executable`, `dir`, `args`, `env`, and
  `envFrom`, plus Codex `launch.listen`) under `launch` in the
  [Runtime configuration](../massd/README.md#configure-runtime-and-session-defaults).
  For external Codex servers, use `connect.url`. `massd` does not convert
  legacy top-level process settings automatically.
- **Complete removal of `envPolicy` stripping:** PR #126 retired `envPolicy`,
  and this release ends automatic stripping of `envPolicy` on read, list, and
  save. Existing persisted Runtime records remain readable via
  `massctl runtime get` and `massctl runtime list`, and unrelated Runtimes are
  unaffected, but `massd` rejects any Runtime configuration containing
  `envPolicy` (either at top level or under `launch`) on validation,
  `runtime update`, and Runtime start (including on-demand Session creation or
  resume) with `invalid_argument` before spawning the Agent process.
- If your deployment only has legacy `envPolicy` or top-level launch fields
  and does not hit incompatible WAL records:
  1. Keep your existing `dataDir`.
  2. If any Runtime previously used `envPolicy: "replace"`, review the daemon
     process environment before starting Runtimes: the SDK inherits the daemon
     environment, applies `launch.envFrom` imports in order, and then applies
     `launch.env` entries as overrides (and MASS no longer filters `OTEL_*`
     variables). Remove any variable from the daemon environment that must not
     reach the Agent.
  3. Read each affected Runtime config, remove `envPolicy` completely (**do NOT
     move `envPolicy` under `launch`**), place process fields under `launch` (or
     `connect.url` for external Codex), and replace the complete Runtime config
     with `massctl runtime update NAME --config-file FILE`.
  4. Verify the updated configuration with `massctl -o json runtime get NAME`
     before starting the affected Runtime.

#### Handle incompatible event WAL records (`legacy_event_schema`)

Live tool events (`agent.tool_call`, `agent.tool_call_chunk`, and
`agent.tool_result`) now use `payload.toolCallId` instead of `payload.id`.
On persisted EventStore WAL segments, startup decodes each record against the
current event schema and separates incompatible legacy schemas from corrupt
data:

- Records containing the retired top-level `work` field trigger `legacy_event_schema`. Keep the old binary and its matching directory together for rollback.
- Persisted legacy `agent.tool_call` and `agent.tool_result` records that use
  `payload.id` without `toolCallId` (as well as records missing `provider` or
  `toolName`, or removed `agent.plan` records) trigger `legacy_event_schema` on
  startup (`unsupported: legacy_event_schema`).
- Malformed or truncated WAL records (such as missing both `id` and
  `toolCallId`, empty or non-string `toolCallId`, or incomplete binary frames)
  are diagnosed separately as corrupt WAL rather than `legacy_event_schema`.

If startup fails with `legacy_event_schema` against an existing `dataDir`, do not
delete the original directory. Keep the original `dataDir` intact and start the
new release with a fresh, empty `dataDir` (starting with a fresh `dataDir`
loses direct access in MASS to previous Runtime/Session metadata and EventStore
history; use [`massctl session load`](../massd/README.md#retained-history-load)
with a new MASS Session name if you need to re-import retained native history
from the Agent store). To roll back, stop the new process, preserve both
directories, and restart the matching prior release using the pre-upgrade backup
and original `dataDir` — never delete the original directory.

#### Review API and recovery contract changes

- **`session/cancel` receipt and error shape:** `CancelReceipt.acceptance` is
  now required, and `session/cancel` business errors return
  `error.data.receipt` (`CancelFailure`, carrying `acceptance` and optional
  `target`). JSON-RPC and Go `Client.Cancel(ctx, ref, out)` callers should
  inspect the receipt on both success and business failure.
- **Native-only Session recovery:** MASS private recovery material has been
  removed. `session/resume` and `session/load` now depend solely on the native
  Agent store (resolved via the Runtime's effective `CLAUDE_CONFIG_DIR` or
  `HOME` for Claude, or `CODEX_HOME` / shared app-server for Codex) and require
  the returned native `sessionId` to match the persisted Session.

### Read Session archive visibility from `spec.archived`

Update response readers from `archived` to `spec.archived` and Go callers from
`Session.Archived` to `Session.Spec.Archived`. Omit the field on creation.
Both metadata backends read existing archive flags automatically. Back up the
data directory before upgrading because older readers may reject the nested
field after a write.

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

### Upgrade Session identity indexes (SQLite format 5 to 6)

Stop all writers and take a verified backup of the complete data directory,
including cursor keys and the event WAL. Run the matching new binary with
`bin/massd migrate-metastore --data /absolute/path/to/data` before starting it on
the format 5 directory. Normal startup does not migrate the database.

The migration preserves the internal UID and reads the current native ID from
each stored Session. Missing or empty native IDs become SQL `NULL`. A duplicate
current native ID rejects the migration without changing the authority format.
Do not resolve a conflict by substituting a MASS UID.

If interrupted after the database commits but before the marker is updated,
rerun the same command with the writer still stopped. Before resuming traffic,
check existing Runtimes, both Session references and event history using the
matching protocol version. To roll back, restore the matching binaries and the
whole verified backup. This migration does not upgrade formats 2, 3 or 4 to
format 6.

### Upgrade a SQLite MetaStore (format 2 to format 3)

When startup reports that SQLite authority needs an upgrade, use the new `massd`
binary to upgrade the format 2 directory in place.

1. Stop the daemon or embedding process that writes to the directory.
2. Back up the entire stopped data directory, preserving
   `metadata-authority.sqlite`, `.metadata-sqlite.json`, EventStore event files
   and their recovery materials together.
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

### Remove `envPolicy` from Runtime config files

PR #126 retired `envPolicy`, and the current release removes automatic
stripping of `envPolicy` on read, list, and save. Existing records can still be
read via `massctl runtime get` and `massctl runtime list`, but `massd` rejects
`envPolicy` (both at top level and under `launch`) on configuration validation,
`runtime update`, and Runtime start (`invalid_argument`).

If an existing Runtime only has legacy `envPolicy` (and no incompatible WAL
records), keep your existing `dataDir`, remove `envPolicy` from the complete
Runtime config (do NOT move it under `launch`), update the Runtime with
`massctl runtime update NAME --config-file FILE`, and verify with
`massctl -o json runtime get NAME` before starting the affected Runtime.

On Runtime start, the SDK inherits the daemon environment even if the old
record used `replace` (and MASS no longer filters `OTEL_*` variables), then
applies `launch.envFrom` imports and `launch.env` overrides. Before starting,
review which variables are available to the daemon, remove any variable from the
daemon environment that must not reach the Agent, and use `launch.env` and
`launch.envFrom` for Runtime overrides.

### Convert Runtime `env` object to array format

Runtime configuration requires `launch.env` to be an array of
`{name, value | valueFrom}` entries rather than a map/object (with
`launch.envFrom` for file imports). Convert an existing `env` object to the
`launch.env` array format with `massctl runtime update` before starting the
Runtime on the new version. See
[Configure Runtime and Session defaults](../massd/README.md#configure-runtime-and-session-defaults).

## Superagent Core upgrades

### Cut over to Core schema 42

Core 42 stores Issues and Tickets in one work item table and puts execution
configuration on each Session Binding. The binary rejects earlier Core
schemas. Start with an empty Core directory and retain the previous one for
rollback. Work item IDs, Router names, revisions, subscriptions and delivery
records start fresh in the new store. Keep the old binaries and configuration
with the original database and SQLite sidecars for historical inspection.

1. Pause intake and Trigger sends. Reconcile in-flight input and external
   effects, then stop the old Core. Verify the old Issue, Ticket and Router
   Sessions can no longer write before reopening intake. When using a shared
   standalone `massd`, check the old Session identities and stop the old
   writers in that instance as needed. Preserve historical Sessions.
2. Set a new empty `dataDir`. If you reuse the same standalone `massd`, keep
   the working `massd.endpoint` and set a fresh `sessions.namespace` on the new
   Core. Use a DNS label of at most 24 bytes, distinct from the namespace
   assigned to the old Core.

   ```yaml
   dataDir: /absolute/run/core-v42
   massd:
     endpoint: wss://massd.example.com/jsonrpc
   sessions:
     namespace: core-v42
   ```

   Use the old directory and its original namespace, for example
   `core-v41`, as a pair. Each Core store sharing a `massd` must exclusively
   own its namespace. Retain the existing massd authentication settings and
   choose separate Trigger state paths for the new Core.
3. Start the new Core. Check `/readyz` and `core.schemaVersion: 42` in
   `/status`. Check that the Router uses the new namespace by reading its
   current binding and the matching `massd` Session. An occupied name at
   first preparation blocks the new binding. Check the namespace and
   ownership before proceeding. Point clients and the new Trigger state
   at the new Core after reconciling pending work from the prior store.
   Reuse the same directory and namespace for subsequent restarts.
4. To roll back, pause intake again and stop the new Core and its writers.
   Preserve the new Core directory and namespace for reconciliation.
   Start the old binaries with the original directories, configuration
   and namespace. Verify the original Router ownership and receipts before
   resuming intake. Reconcile effects produced during the cutover separately.

### Cut over to the single-service HTTP API

Use matching Core and Trigger binaries. Prepare a new Core data directory and
new Trigger database paths. Keep the previous deployment's files and MASS
Session history available for rollback.

#### Start the new stack

1. Pause intake. Confirm the outcome of in-flight delivery and Outbox sends
   before stopping the old Triggers and Core. Keep their configuration and data
   available, including any SQLite journals.
2. Prepare a fresh [Supervisor deployment](../superagent/README.md#manage-a-deployment).
   Provision MASS and configure the Core and Trigger components independently.
3. Start Supervisor, confirm the Core slot is ready, then check `/readyz`,
   `/status`, and the Web homepage at `/console/`. Verify MASS RPC at the
   selected daemon's own endpoint using its own credential.
4. Point ingress and API clients at the Core listener. Forward `/` so Core can
   redirect it to `/console/`. Route these paths to the same listener:

   | Previous path | Replacement path |
   | --- | --- |
   | `/superagent/` and `/superagent/<page>` | `/console/` and `/console/<page>` |
   | `/superagent/assets/*` | `/console/assets/*` |
   | `/v1/core/*` | `/apis/core/v1/*` |
   | CUA stdio server | `/apis/mcp/cua`, when enabled |
   | `/v1/telemetry/{traces,metrics,performance}` | `/apis/core/v1/telemetry/{traces,metrics,performance}` |
   | Embedded `/massd/{jsonrpc,livez,readyz}` | Endpoints on the selected MASS daemon |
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

1. Pause intake and reconcile in-flight deliveries. Forward the three
   [role paths](../superagent/docs/architecture/role-mcp.md#role-mcp-and-source-scope) and,
   when enabled, `/apis/mcp/cua` through the proxy. Replace
   `remoteComputer.cua.command` and `remoteComputer.cua.configFile` with the static
   [CUA configuration](../superagent/README.md#configure-core).
2. Remove prior Core services and conflicting entries from Runtime defaults
   and native client configuration. MASS merges servers by name, so a differently
   named default survives a Session override. For schemas through 40, follow the
   [historical Issues cutover](#cut-over-to-issues) if installing schema 41.
   When installing schema 42, follow [its cutover](#cut-over-to-core-schema-42).
   For configuration-only changes on the current schema, restart Core with
   the same data directories and Session namespace. Core assembles a
   never-attempted creation request using the current policy.
3. A changed role server, CUA transport or local tool policy blocks existing
   Sessions and uncertain creation attempts with
   `remote_computer_configuration_changed`. Use `inspect-session-binding` to
   verify the UID, native identity and pending input. If an interrupted
   `recover-input --mode retry` is still `reconciling`, repeat the exact request
   with its original operation ID. On a configuration mismatch, Core rejects
   the retry and records the operation as `blocked` without replaying input.
   Confirm that status, reconcile uncertain input and verify owner release.
   Use a new operation ID for `recover-input --mode replace` under
   [Operator reconciliation](../superagent/docs/api/core.md#operator-reconciliation).
   Replacement may lose native context. Router and Issue get new generations.
   Issue must resend the complete work request for a retired Ticket Session.
4. Verify each effective Session has only its own role server, check discovery
   against its binding and confirm retired credentials are revoked before
   resuming intake.

The standalone executable `bin/cua-mcp` and the retired `make build-cua-mcp`
target have been removed; `cua-mcp` remains the name of the HTTP MCP in
Core-managed Issue and Ticket Sessions. If you upgrade standalone MASS, remove
obsolete `cua-mcp` entries from Runtime defaults and from the configuration you
use to create or load Sessions. A saved Session with an explicit stdio entry
still uses that entry on resume. Move CUA work to a Core-managed Issue or Ticket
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
stream. Set both sections in Core YAML.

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
   [Core telemetry API](../superagent/docs/api/core.md#telemetry-and-resource-associations).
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
[Enable Core telemetry](../superagent/docs/operations/telemetry.md#enable-core-telemetry)
for both server and browser telemetry. If you previously configured a dedicated
browser receiver, remove it and its pipelines after Core begins forwarding to
the shared receiver.

## Superagent Triggers upgrades

### Migrate `SUPERAGENT_GITHUB_TOKEN`

To migrate a launch that previously set `SUPERAGENT_GITHUB_TOKEN`, configure
`tokenEnv: SUPERAGENT_GITHUB_TOKEN` under `auth:` for a standalone Trigger.
For a supervised Trigger, use the private `auth.tokenFile` reference.

```yaml
auth:
  tokenEnv: SUPERAGENT_GITHUB_TOKEN
```

See
[Follow GitHub account notifications](../superagent/docs/modules/triggers.md#follow-github-account-notifications).

### Upgrade DWS Trigger state to SQLite schema v6

Use a fresh DWS state directory (`trigger-state/dws.sqlite` beside the
configuration file for standalone Triggers) for SQLite schema v6. Keep the
previous state directory if you need its history. See
[DWS discussion threading and state](../superagent/docs/modules/triggers.md#dws-discussion-threading-and-state).
