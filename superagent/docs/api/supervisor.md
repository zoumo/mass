# Supervisor v1 API

Supervisor publishes management and Core traffic on one loopback HTTP origin.
All management requests require `Authorization: Bearer TOKEN` with the
Supervisor's private credential. Core routes continue to use Core's own
credentials and origin rules. Requests already streaming through a Core
generation disconnect when that generation retires. Core routes return
`503 unavailable` while there is no ready generation.

| Method and path under `/apis/supervisor/v1` | CLI under `superagent deployment` | Result |
| --- | --- | --- |
| `GET /status` | `status` | `200`, current desired and observed state |
| `POST /deployment/start` | `start` | `202`, persist or retain running intent |
| `POST /deployment/stop` | `stop` | `202`, persist or retain stopped intent |
| `POST /components/core/restart` | `restart-core --request-id ID` | `202`, persist a new replacement intent once per ID |
| `GET /components/core/config` | `core-config` | `200`, read the saved Core YAML and revision state |
| `PUT /components/core/config` | `save-core-config --expected-revision N --file PATH` | `200`, save a revision without restarting Core |
| `POST /components/core/config/apply` | `apply-core-config --expected-revision N --request-id ID` | `202`, roll only Core; `200` if already applied |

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
before restarting. Supervisor normally preserves intent on shutdown and waits
for Core cleanup. After unexpected Supervisor loss, it waits for evidence that
the old Core settled and exited. With no such evidence, or if process cleanup
reported uncertainty, it reports `cleanup_unknown` and rejects replacement
with `409 conflict`. Do not start another owner or remove lock and state
files to bypass the check.

## Core configuration

Save takes `{"expectedRevision":1,"configYaml":"..."}`. Apply takes
`{"expectedRevision":2}` and uses its own idempotency-key space. Writes with a
stale revision return `409`. Use credential file references, never literal
secrets. Relative paths resolve against the original bootstrap file's directory.
After initialization Core uses its private revision record; changing the
bootstrap file does not edit the deployment.

`savedRevision` is the editable revision. `appliedRevision` is the version
serving requests (zero when stopped). `lastEffectiveRevision` remains visible
when stopped. `pendingRestart` indicates a saved revision different from the
last effective one. On startup, Core tries the saved revision. If it fails
and an effective revision exists, Core records `lastFailure` and starts the
last effective revision without overwriting the saved YAML. Save a corrected
revision before applying again. A request accepted with `202` still requires
readback after the replacement becomes ready.

Config I/O uses the running Core while ready, or the same Core configuration
owner under the slot lock after the deployment has stopped. During a transition
with neither owner available, retry the read after readiness or confirmed
stop. With no Supervisor running and saved deployment intent stopped, use
`superagent core-config read --state-dir DIR --config BOOTSTRAP` or
`superagent core-config save --state-dir DIR --config BOOTSTRAP --expected-revision N --file PATH`.
The offline command neither starts Core nor changes deployment intent.

New Tickets record the selected template name, version and resolved profile
in their initial Session Binding. Restart, resume and automatic replacement
do not look up the mutable template catalog for an existing Ticket. A legacy
binding without a recorded template uses its persisted execution parameters;
if they cannot identify an execution profile, creating a replacement Session
requires operator confirmation.
