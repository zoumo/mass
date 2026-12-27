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

Management writes have no request body. The restart endpoint requires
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
