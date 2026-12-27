# Supervisor v1 API

Supervisor publishes management and Core traffic on one loopback HTTP origin.
All management requests require `Authorization: Bearer TOKEN` with the
Supervisor's private credential. Core routes continue to use Core's own
credentials and origin rules. Requests already streaming through a Core
generation disconnect when that generation retires. Core routes return
`503 unavailable` while there is no ready generation.

## Local deployment

```sh
superagent serve
superagent deployment status
```

The default listen address is `127.0.0.1:24370`. The startup JSON frame
reports the management address before Core is ready. The default state
directory is `~/.superagent` (0700); its `management.token` (0600) is generated
once and reused. The CLI uses that credential for numeric loopback endpoints.
For a custom deployment use `serve --state-dir DIR --listen 127.0.0.1:PORT`
and `deployment --state-dir DIR --endpoint http://127.0.0.1:PORT ...`.
An explicit `--token-file` selects a provisioned credential instead.

Core runs in its own supervised process. Without an explicit `massd`
reference in the Core configuration, it discovers the user-owned instance at
`~/.massd/run/massd.sock` or starts its sibling `massd` executable under the
user owner lock. That daemon outlives both Core and Supervisor. An explicit
MASS WebSocket endpoint, with an optional Unix socket and required private
token file for that socket, is connect-only; connection or credential failure
does not start the shared daemon. Configure Runtimes in MASS, not in Core YAML.
A fresh shared daemon does not synthesize default Runtime records; existing
Runtime definitions are retained.
With shared MASS, the default Session namespace is derived from the deployment
Core path; operators setting it explicitly must use a distinct namespace.

The deployment root must be new, empty, or an existing Supervisor deployment.
Do not point it at legacy `~/.mass` state, `~/.massd`, or path aliases.
Nothing imports, merges, or moves old data. Backups, conflict decisions,
migration, and rollback are external operations.

| Method and path under `/apis/supervisor/v1` | CLI under `superagent deployment` | Result |
| --- | --- | --- |
| `GET /status` | `status` | `200`, current desired and observed state |
| `GET /components/core/status` | `core-status` | `200`, Core slot observation |
| `POST /deployment/start` | `start` | `202`, persist or retain running intent |
| `POST /deployment/stop` | `stop` | `202`, persist or retain stopped intent |
| `POST /components/core/restart` | `restart-core --request-id ID` | `202`, persist a new replacement intent once per ID |
| `GET /components/core/config` | `core-config` | `200`, read the saved Core YAML and revision state |
| `PUT /components/core/config` | `save-core-config --expected-revision N --file PATH` | `200`, save a revision without restarting Core |
| `POST /components/core/config/apply` | `apply-core-config --expected-revision N --request-id ID` | `202`, roll only Core; `200` if already applied |
| `GET /components/triggers/{id}/status` | `trigger-status ID` | `200`, one Trigger's desired and observed state |
| `POST /components/triggers/{id}/start` | `start-trigger ID` | `202`, enable the Trigger |
| `POST /components/triggers/{id}/stop` | `stop-trigger ID` | `202`, disable and stop the Trigger |
| `POST /components/triggers/{id}/restart` | `restart-trigger ID --request-id KEY` | `202`, replace only the selected generation |
| `GET /components/triggers/{id}/config` | `trigger-config ID` | `200`, read the saved YAML and revision state |
| `PUT /components/triggers/{id}/config` | `save-trigger-config ID --expected-revision N --file PATH` | `200`, save without a restart |
| `POST /components/triggers/{id}/config/apply` | `apply-trigger-config ID --expected-revision N --request-id KEY` | `202`, roll only that Trigger; `200` if already applied |
| `GET /components/watchdog/status` | `watchdog-status` | `200`, intent and optional round observation |
| `POST /components/watchdog/start` | `start-watchdog` | `202`, enable the enrolled Watchdog |
| `POST /components/watchdog/stop` | `stop-watchdog` | `202`, disable and stop the Watchdog |
| `POST /components/watchdog/restart` | `restart-watchdog --request-id KEY` | `202`, replace only the Watchdog generation |
| `GET /components/watchdog/config` | `watchdog-config` | `200`, read saved settings and revision state |
| `PUT /components/watchdog/config` | `save-watchdog-config --expected-revision N --file PATH` | `200`, save without a restart |
| `POST /components/watchdog/config/apply` | `apply-watchdog-config --expected-revision N --request-id KEY` | `202`, roll only Watchdog; `200` if already applied |
| `POST /components/watchdog/check?timeout=30s` | `check-watchdog [--timeout 30s]` | `200`, one round result including incomplete outcomes; `409` if busy |

Lifecycle writes have no request body. Restart and apply require
`Idempotency-Key` (1–96 ASCII letters, digits, periods, underscores or
hyphens, starting with a letter or digit). Replaying an accepted ID returns
its original `operationRevision` and the current observation without causing
another restart, including after Supervisor restarts. A new request to restart
a stopped deployment is rejected with `409 conflict`. There is no operation
to stop only Core.

Responses distinguish `desiredRunning` and `revision` from `core.state`.
Observe `starting`, `ready`, `stopping`, `stopped`, `backoff`, or
`blocked`. A `202` acknowledges intent, not readiness. Backoff includes
`retryAt`; invalid Core configuration and occupied slots require intervention
before restarting. To correct a blocked configuration, stop the deployment,
wait for cleanup, save a corrected revision, and start it again.
`GET /status` also reports `executionState` while Core is ready:
`not_configured` means a referenced Runtime does not exist; `unavailable`
means the observation could not be confirmed; `configured` confirms Runtime
references only, not provider credentials or Agent execution. Zero config
does not provision or start Agents. Supervisor preserves intent on shutdown and waits
for Core cleanup. After unexpected Supervisor loss, it waits for evidence that
the old Core settled and exited. With no such evidence, or if process cleanup
reported uncertainty, it reports `cleanup_unknown` and rejects replacement
with `409 conflict`. Do not start another owner or remove lock and state
files to bypass the check.

## Core configuration

Save takes `{"expectedRevision":1,"configYaml":"..."}`. Apply takes
`{"expectedRevision":2}` and uses its own idempotency-key space. Writes with a
stale revision return `409`. Use credential file references, never literal
secrets. Relative paths resolve against the original bootstrap file's directory,
or against the deployment directory when starting without `--core-config`.
After initialization Core uses its private revision record; changing the
bootstrap file does not edit the deployment.

`savedRevision` is the editable revision. `appliedRevision` is the version
serving requests (zero when stopped). `lastEffectiveRevision` remains visible
when stopped. `pendingRestart` indicates a saved revision different from the
last effective one. On startup, Core tries the saved revision. If it fails
and an effective revision exists, Core records `lastFailure` and starts the
last effective revision without overwriting the saved YAML when recovery does
not revert an explicit MASS connection to shared discovery. MASS connection
and credential failures while starting a saved revision report
`massd_unavailable` and retry the saved
revision without fallback. Save a corrected revision before applying again.
A request accepted with `202` still requires
readback after the replacement becomes ready.

Config I/O uses the running Core while ready, or the same Core configuration
owner under the slot lock after the deployment has stopped. During a transition
with neither owner available, retry the read after readiness or confirmed
stop. With no Supervisor running and saved deployment intent stopped, use
`superagent core-config read --state-dir DIR` or
`superagent core-config save --state-dir DIR --expected-revision N --file PATH`.
Pass `--config BOOTSTRAP` only when initializing offline from a bootstrap file.
The offline command neither starts Core nor changes deployment intent.

New Tickets record the selected template name, version and resolved profile
in their initial Session Binding. Restart, resume and automatic replacement
do not look up the mutable template catalog for an existing Ticket. A legacy
binding without a recorded template uses its persisted execution parameters;
if they cannot identify an execution profile, creating a replacement Session
requires operator confirmation.

## Trigger instances

On first enrollment, pass one `--trigger ID:KIND:CONFIG` per instance to
`superagent serve`. IDs match `[a-z0-9][a-z0-9-]{0,47}`; the limit is
16 instances. Kind is `dws` or `github` and does not have to be unique.
Use distinct bootstrap files outside the deployment. Duplicate IDs, file
aliases and existing unowned Trigger state are rejected. The inventory is
saved; omit the flags on subsequent starts, or pass the same declarations.
Start and stop change saved enablement, not inventory membership.

Each Trigger uses its own slot under `STATE_DIR/triggers/ID` for saved
configuration, SQLite state, evidence and locks. Bootstrap uses the
[adapter YAML](../modules/triggers.md), but paths for mutable state and the
stable Core origin are Supervisor-owned. Use distinct DWS profiles for
separate accounts; the existing account owner check still prevents a
second DWS reader for the same account and Core. Supervised GitHub requires
`auth.tokenFile` outside the deployment, relative to the bootstrap file or
absolute. Standalone adapter credentials and state are unchanged.

`GET /status` includes a `triggers` object keyed by ID and indicates
`degraded` when an enabled Trigger is not ready in a running deployment
or any Trigger has unconfirmed cleanup. Per-ID status can include
`observation` from the ready adapter; it omits it if the adapter cannot
be queried. Enabling while the deployment is stopped records intent for
the next deployment start. Restart requires a running deployment and an
enabled Trigger. Restart and apply keys are scoped by Trigger ID and
operation. Deployment stop drains Trigger processes before stopping Core.
During Core replacement, live Triggers keep their processes and retry pending
deliveries through the stable Core origin. Unconfirmed cleanup prevents only
the affected Trigger's replacement and is reported on Supervisor exit.

Save and apply use the same bodies and revision fields as Core. Online
writes go to the current adapter. When a Trigger is disabled or the
deployment is stopped and the slot is settled, configuration is edited by
the same owner under its offline slot lock. While a generation is starting
or stopping, wait for readiness or confirmed stop before editing. With no
Supervisor running, use `superagent trigger-config read ID --state-dir DIR`
or `superagent trigger-config save ID --state-dir DIR --expected-revision N --file PATH`.
After the first saved revision, changing bootstrap YAML does not change the
deployment. A failed apply can restore the last effective revision for that
instance while retaining the failed saved revision for diagnosis.

## Watchdog

Enroll the optional Watchdog with `superagent serve --watchdog`. Enrollment persists in a separate slot under
`STATE_DIR/watchdog`; repeating the flag does not reenable a disabled slot.
An unenrolled deployment omits `watchdog` from status and its Watchdog
management paths return `404`. The settings YAML accepts `runtime`,
`timeout`, and `interval` (Go durations). An interval of zero, the default,
disables periodic checks without disabling manual rounds or pending cleanup.
Start and stop persist slot enablement; disabled slots do not run checks.
Save and apply use the Core revision bodies. When fully stopped or disabled,
the configuration is read or written under the Watchdog instance lock.
With Supervisor offline after a confirmed stop, use
`superagent watchdog config --deployment-dir DIR`, adding
`--expected-revision N --file PATH` to save.

Supervisor starts Watchdog after Core is ready and drains Watchdog and Triggers
before stopping Core. Core replacement leaves Watchdog running: it reports
`evidence_unavailable` during the gap and resumes via the stable origin. If
Core changes its effective MASS connection reference, restart Watchdog to
pick up that reference; mismatched evidence cannot dispatch new rounds.
Pending cleanup remains fenced to its original MASS endpoint and socket.
Observe `pendingRound`, `outcomeUnknown` and `releaseUnconfirmed` to distinguish
an incomplete result from an unreleased Session. Unconfirmed process cleanup
also blocks replacement of that Watchdog generation.

## Standalone components

| Component | Foreground entry |
| --- | --- |
| Core | `superagent core serve --config CORE.yaml` with explicit `massd`, or `--shared-massd` |
| DWS or GitHub Trigger | `superagent triggers KIND serve --config TRIGGER.yaml` with the standalone adapter's Core endpoint and Trigger credential |
| Watchdog | `superagent watchdog serve --state-dir DIR --core-endpoint ORIGIN --massd-endpoint URL --token-file CONTROL --evidence-token-file EVIDENCE` |

Standalone components own their own state and do not follow Supervisor
start, stop, or restart. Keep their mutable paths separate from managed slots.
Standalone Watchdog requires an explicit
Core origin, external MASS endpoint, private Watchdog control token file and
private evidence token file. Set Core's `watchdogEvidenceTokenFile` to the
corresponding file; this token does not grant operator or Trigger permissions.
Use `superagent watchdog run` for a single check and `superagent watchdog config`
against the stopped component's state directory.

## Caller migration

Switch callers of the old direct Core entry to `core serve`, and callers of
the interim explicit Supervisor command to `serve --core-config CORE.yaml`.
Replace Compose invocations with `serve` and its component-specific
configuration and deployment actions above. Deployment API actions use
the same result/error envelope for CLI, Web and App; Core business routes
remain on the same origin with independent Core authorization. Retire all
legacy entry points in the same release as the caller switch.
