# Core v1 API

This reference covers the Core v1 HTTP behavioral contracts and invariants for
Triggers, trusted readers, Superagent Web, and Operators under `/apis/core/v1/`.

- Wire methods, JSON schemas, and credential requirements: [OpenAPI](openapi.json)
- Session preparation, Role MCP (`/apis/mcp/core_tools`), CUA MCP (`/apis/mcp/cua`),
  routing/Ticket/Report orchestration, Internal Event dispatch, and Trigger Outbox:
  [Role MCP and orchestration](docs/role-mcp.md)
- Startup, default role runtimes, health setup, and CLI commands (`observe`,
  `watchdog`, `recover-input`, `scheduled-tasks`): [Superagent deployment guide](README.md)
- MASS Runtime and Session RPC operations: [MASS JSON-RPC contract](../harness/bindings/jsonrpc.md)

## Start and ownership

One Core process owns `dataDir` at a time. A successful start prints
`status: ready` and `endpoint` (and `massdEndpoint` in embedded mode). Accepted
records survive process exit; after a lost intake response, look up or retry
using the Message's original identity. See [Restart Core](README.md#restart-core).

## Submit Message

`POST /apis/core/v1/trigger-messages` requires the shared Trigger bearer token
(`Authorization: Bearer TOKEN`), `X-Superagent-Source`, `X-Superagent-Account-Id`,
and a JSON body (`operationId`, `message`, optional `replyTarget`, and optional
`inReplyToOutboxId`). See [OpenAPI](openapi.json) for request and receipt wire
schemas.

- **Identity and reserved namespaces**: `operationId` and `sourceMessageId` are
  required. The adapter supplies the final `threadId`, which Core matches by
  exact string. Source, Account, and Thread IDs are nonempty UTF-8 strings up to
  2048 bytes with no control characters or leading/trailing whitespace; Source
  and Account IDs also exclude commas, and Source IDs exclude whitespace, `:`,
  `/`, and `%`. Core reserves the `core:` Source namespace and Thread IDs
  starting with `core%3Ascheduled-task:` for Core-generated scheduled Messages.
- **Content and metadata**: `content` is a nonempty ordered array using the
  Prompt content union (`text`, `image`, `audio`, `resource`, `resource_link`).
  Use `text` for source facts and `resource_link` with `mimeType` omitted for
  webpage URLs (the SDK passes the original URI to the Agent as text) or
  attachments. Optional `_meta` is an opaque JSON object saved for trusted
  diagnostics and omitted from Agent tools and Session input. Core generates
  `receivedAt` and rejects unknown fields or trailing JSON values.
- **Replies and quotes**: `replyTarget` is an opaque JSON object up to 16 KiB
  that enables replies and is visible in that Source/Account Outbox.
  `inReplyToOutboxId` links an answer to a sent Outbox item whose original
  Message shares the same Source, Account, and Thread.
- **Atomic commit and routing**: Message, Thread update, and the initial Internal
  Event commit together. The receipt's `eventId` is readable at
  `GET /apis/core/v1/internal-events/{eventId}`. Zero or multiple Thread
  subscriptions enqueue `route_request` to Router; exactly one enqueues
  `routed_message` to that Issue. Initial status is `pending` and becomes `sent`
  after `massd` accepts the Session input.
- **Deduplication**: Admission deduplicates by `(Source, Account ID, sourceMessageId)`.
  Duplicate intake returns the original receipt with `duplicate: true`. Changing
  `threadId`, ordered `content`, `replyTarget`, or `inReplyToOutboxId` under the
  same identity returns `conflict` (object field order is immaterial). Changing
  `_meta` alone returns the original receipt and preserves the first metadata.
  `operationId` correlates a caller's request and does not participate in
  deduplication.

`GET /apis/core/v1/trigger-messages?sourceMessageId={encoded-native-id}` requires
the same Trigger token and identity headers. It returns the stored acceptance
receipt with `duplicate: false`, or `not_found` if absent in that Source and
Account.

## Errors and uncertain responses

Errors return `{"error":{"code":"...","message":"...","retryable":false}}` with
credentials and raw storage/upstream errors redacted:

- `invalid_argument` = 400, `unauthorized` = 401, `forbidden` = 403,
  `not_found` = 404
- `conflict` / `failed_precondition` / `unsupported` / `stale_binding` = 409
- `unavailable` = 503

Missing or invalid identity fields return `invalid_argument`, a bad Trigger token
returns `unauthorized`, and claiming a reserved Core Source or Thread returns
`forbidden`. After `unavailable` or a lost connection, retry with the same
`operationId` and native identity; retries can recover an acceptance after
restart.

## Trusted resource reads

The Core and telemetry paths below support `GET` and `HEAD` for trusted reads
(brackets indicate an optional detail path; see [OpenAPI](openapi.json) for full
schemas):

| Resource | Path |
| --- | --- |
| Trigger Messages | `/apis/core/v1/trigger-messages[/{messageId}]` |
| Router view | `/apis/core/v1/trigger-messages?view=router` |
| Outbox history | `/apis/core/v1/outbox-messages[/{outboxId}]` |
| Threads | `/apis/core/v1/threads[/{threadId}]` |
| Issues | `/apis/core/v1/issues[/{issueId}]` |
| Issue activity and conversation | `/apis/core/v1/issues/{issueId}/activity` |
| Tickets | `/apis/core/v1/tickets[/{ticketId}]` |
| Current Ticket facts | `/apis/core/v1/tickets/{ticketId}?view=summary` |
| Ticket Report | `/apis/core/v1/tickets/{ticketId}/reports/{reportId}` |
| Internal Events | `/apis/core/v1/internal-events[/{eventId}]` |
| Session Bindings | `/apis/core/v1/session-bindings[/{bindingId}]` |
| Stored Session history | `/apis/core/v1/session-bindings/{bindingId}/history` |
| Live Session preview | `/apis/core/v1/session-bindings/{bindingId}/live` |
| Trace | `/apis/core/v1/telemetry/traces/{traceId}` |
| Performance | `/apis/core/v1/telemetry/performance` |
| Watchdog | `/apis/core/v1/watchdog` |

Percent-encode `threadId` as one path segment. Issue and Ticket details include PR
links, Thread details include subscriptions, and Trigger Message details include
routing relations.

Ticket details return `reports` in submission order across SessionBindings. Ticket
lists omit Report bodies. Reading a single Report requires both `ticketId` and the
full `reportId` (a missing Ticket or Report outside that Ticket returns `not_found`,
and former top-level Reports paths return 404). The Ticket summary exposes current
goal, revision, `currentSessionBindingId`, `blocked`, and `completed` (title and
goal are limited to 1,500 characters each).

The in-memory Watchdog snapshot includes `enabled`, `running`, and the latest
completed scheduled check. `POST /apis/core/v1/watchdog/check` runs one check
through embedded MASS using the Core operator credential; optional `timeout`
accepts a positive Go duration (default `2m`) and returns the check result
(including `status: incomplete` if unfinished). See
[Run one Watchdog check](README.md#run-one-watchdog-check) for CLI and periodic
scheduling setup.

Core redirects `/` to `/console/` and serves Superagent Web assets under
`/console/assets/` so the browser reads Core resources at the same origin.

### Change lists and visibility

List `/apis/core/v1/issues` or `/apis/core/v1/tickets` with `updatedSince`
to read changes strictly after an RFC 3339 timestamp. Change lists run in
ascending `(updatedAt, id)` order. The first page freezes the upper bound.
Use the same filters and timestamp on each subsequent page. When there is no
`nextCursor`, use `updatedThrough` as the next scan's `updatedSince`. An
empty collection with no history may omit `updatedThrough`. Ticket changes
include new Reports. Ticket change lists also support `issueCreatedAtFrom`,
an inclusive RFC 3339 filter on the parent Issue's creation time. List all
Tickets under one parent, without change bounds, using `/tickets?issueId=…`.

`/apis/core/v1/tickets/{ticketId}?view=sync` returns bounded current facts
without the Report history. Add `includeSummaries=true` to include the
bounded goal, up to five blocker summaries, and the current Report summary.
Fetch the full Ticket detail to read its complete Report history.

### Resource metadata

Use `GET` or `PUT` on `/apis/core/v1/issues/{id}/meta/{namespace}` or
`/apis/core/v1/tickets/{id}/meta/{namespace}` with the operator credential.
A namespace starts with a lowercase letter and contains at most 64 lowercase
letters, digits, underscores, or hyphens. `GET` returns the namespace object
or `{}` if it is unset. `PUT` replaces only that namespace with a JSON object
up to 64 KiB and returns `204`. Writes do not change the business revision
or `updatedAt`.

### Session chat

`/console/sessions?id={bindingId}` opens one Session Binding. Web lists bindings
with `GET /apis/core/v1/session-bindings?view=workspace`. The list orders Core
activity newest first and accepts `role`, `search`, `limit`, and `cursor`.
`GET /apis/core/v1/session-bindings/{bindingId}?view=workspace` returns the
selected binding and its owner independently of the list filters.

For read-only history, use `/history?view=workspace` under the binding and
include its `sessionId` and `sessionUid`. Core returns a text projection of
the verified Session events. If a newer binding reused the same MASS Session,
Core does not expose that shared history as the older binding's transcript.
`/live?view=workspace` accepts the same identity fields and streams only the
current Router binding. Neither read starts or resumes a Session.

Anyone able to reach Superagent Web can control the current Issue or Ticket
Session through chat. Core verifies the current binding and MASS Session
identity through its configured MASS client on each request.

| Method | Path suffix under `/apis/core/v1/session-bindings/{bindingId}` | Result |
| --- | --- | --- |
| `GET` | `/chat/history` | MASS history page with optional `order` and `cursor` |
| `GET` | `/chat/live` | NDJSON stream starting with `connected` and Session state, then `event` and `heartbeat` frames |
| `POST` | `/chat` | MASS receipt for a `prompt`, `cancel`, or `answer` command |

Both `/chat/history` and `/history?view=workspace` accept `order=asc` or
`order=desc` in persistent append order. Omit `order` to keep the default
oldest-first behavior. Start with `desc` to read the latest page. Pass `next`
from chat, or `nextCursor` from workspace, as `cursor` with the same order
to continue in that direction. The first `desc` page and every explicit `asc`
page also return `resumeAfter`. Pass it as `cursor` with `order=asc` to read
newer events, even when there was no next page. If workspace Core confirms
that history does not belong to the requested identity, it returns
HTTP 503 with `retryable: false`.

Commands are JSON objects with `action`: `prompt` takes `text` (an offline
Session resumes with the prompt as initial input), `cancel` takes no other fields
and requires a running Session, and `answer` takes `interaction` and `answer`.
Inspect the stream before resubmitting a command with an unknown outcome.
When native events are enabled, live `event` frames may contain a top-level
`native` with `agentType` and the original JSON object in `raw`. A standalone
`session.native_event` carries a payload with `reason` set to `consumed`,
`unsupported`, or `expanded`. Business events can carry the same `native`
shape alongside their usual payload. Core applies its response credential
redaction to both forms. History and read-only previews omit the field.
For read-only live previews, Core skips standalone native events before they
enter the client queue. Set `disableNativeEvents: true` on the Session execution
profile to omit native frames and fields for new Sessions using that profile.

### Telemetry and resource associations

`trace=true` includes saved Trace associations on supported Core resource reads.
Issue activity timelines include associations per event, and Tickets carry a
creation Trace link when saved.

- `GET /apis/core/v1/telemetry/traces/{traceId}` queries `traceQuery` for a
  32-character hexadecimal Trace ID over the past 7 days (or ±7 days around
  optional RFC3339 `at`). Responses return at most 1,000 spans and mark partial
  results. Superagent Web links to `/console/trace?id={traceId}`.
- `GET /apis/core/v1/telemetry/performance` queries `metricsQuery` over `window`
  (`15m`, `1h` default, `6h`, `24h`). Both endpoints return `409` for valid
  requests when their query section is omitted.
  - `metric=process` (default) returns `cpu`, `rss`, `goroutines`, and
    `file_descriptors` (or select one ID), filterable by `service` or `instance`,
    with `groupBy` in `instance` (default), `service`, or `all`.
  - `metric=mcp_rate`, `mcp_failure_rate`, and `mcp_p95` query the MCP tool
    duration histogram, filterable and groupable by `role` (default), `tool`,
    `action`, `outcome`, or `groupBy=all`. `mcp_failure_rate` supports `role`,
    `tool`, or `action` and uses all outcomes in the denominator.
  - Responses include `from`, `until`, `stepSeconds`, and series with
    `dimensions` and `[unixSeconds, value]` points: cores (`cpu`), bytes (`rss`),
    counts (`goroutines`, `file_descriptors`), calls/sec (`mcp_rate`), 0–1
    fraction (`mcp_failure_rate`), and seconds (`mcp_p95`). Empty series mean no
    samples; `unavailable: true` marks a query failure.
- `GET /apis/core/v1/telemetry/capabilities` returns `traces` and `metrics`
  booleans with `Cache-Control: no-store`.
- `POST /apis/core/v1/telemetry/traces` and `POST /apis/core/v1/telemetry/metrics`
  accept uncompressed OTLP Protobuf for enabled signals (HTTP 404 when disabled)
  and forward filtered browser data using Core's exporter settings. See
  [Enable Superagent Web telemetry](telemetry/README.md#enable-superagent-web-telemetry).

### Issue activity and conversation

`GET /apis/core/v1/issues/{issueId}/activity` merges routing events and saved
Ticket facts in descending `(at, id)` order (`filter=all|message|ticket`, `limit`
1–200 default 20, `nextCursor` bound to Issue, filter, and watermark). Each row
identifies its source record; `ticket_snapshot` reflects saved state at
`updatedAt`, and lifecycle entries use saved transition timestamps.

`GET /apis/core/v1/issues?view=conversation` orders Issues by latest conversation
message (newest first, then Issues without messages by creation time newest
first, tie-breaking by Issue ID descending) and supports `search` on title or ID.
`GET /apis/core/v1/issues/{issueId}/activity?view=conversation` lists the
conversation timeline in descending `(at, id)` order with `filter` in `all`,
`router_routed`, `thread_direct`, `ticket_created`, `ticket_session_dispatch`, or
`report`:

- Ingress rows identify the saved Message, event, and optional `threadId`. Ticket
  creation appears on the timeline while Issue list ordering uses conversation
  messages.
- Dispatch rows identify the event, Ticket, recipient `sessionBindingId`, and
  `dispatchKind` (startup, continuation, goal notification, context supplement).
- Report rows identify the Report, Ticket, SessionBinding, and notification event;
  notification retries keep the same row.
- Supplying an exact `eventId` returns a single row in the standard envelope
  (`limit` 1–200 default 20, continuation cursors bound to scope and watermarks).

## Health and massd

`GET /livez` checks Core liveness; `GET /readyz` checks admission and database
access (`503` when admission is closed). `GET /status` returns Core (Router
preparation, Issue/Ticket states, unknown native stops/echoes, Internal Event and
Outbox counts, `core.scheduledTaskStates`), `massd`, and built-in GitHub/DWS
Trigger states (`not_managed` in standalone Core; observed in Compose). An
unavailable component can make `/status` report `degraded` while `/readyz` stays
ready.

In embedded MASS mode, `GET /apis/massd/livez` and `GET /apis/massd/readyz`
check MASS, and `GET /apis/massd/jsonrpc` upgrades to WebSocket with the Core
admin token. With external MASS, Core returns `404` for `/apis/massd/*`. See
[Superagent deployment guide](README.md#start-core) for probe setup.

## Read projections and pagination

- **Projections**: Router is `not_started` (when execution is omitted) or its
  persisted `pending`/`ready`/`blocked` preparation state. Messages expose
  `routing: {round,state}` plus source reception/return relations (Issue-role
  queries omit other Issues' relations). Thread details expose `id`, `createdAt`,
  and `lastMessageAt` (`null` before first source input). SessionBindings expose
  role, owner, generation, workspace, namespace/name, `runtimeRef`, `model`,
  optional `effort`, Session IDs, preparation state/error, and next attempt time
  while keeping credentials and MCP files private. Internal Events expose sender,
  recipient, content references, status, and Session acceptance timestamp.
- **Pagination and filters**: Lists return `{"items":[...],"nextCursor":"opaque"}`
  with default `limit` 50 (range 1–200). Supply one parent filter at a time:
  `threadId` (Trigger Messages, Outbox), `issueId` (Tickets, Outbox), `ticketId`
  (SessionBindings, Internal Events), or `messageId` (Tickets across Issues,
  Internal Events, Outbox). Message-filtered Ticket/Event previews include Issue
  names, and Event previews mark goal updates with `goalUpdate` and target
  revision. Supported lists accept `preview=true` (240-char Message/reply
  previews). Cursors bind collection, filter, order, and first-page sequence
  high-water mark so later rows never enter traversal; malformed or mismatched
  cursors fail. Ordering uses nanosecond UTC timestamps plus stable ID (Thread
  ordering uses immutable `createdAt`); set `order=newest` on supported
  collections for descending order.
- **Router view**: `GET /apis/core/v1/trigger-messages?view=router` defaults to
  20 rows, accepts an exact `messageId`, groups distinct Messages with Router
  activity sorted by most recent qualifying event time and Message ID descending,
  and exposes source event ID, routing state, target event IDs, and reason
  previews (ignored Messages have no persisted ignore reason or decision
  timestamp). For a single `messageId` lookup without a cursor, set
  `includeDirect=true` to include Core direct routing.
- **Host, Origin, and caching**: `Host` must match the local listener or
  configured `listen` hostname and port; `readAllowedHosts` adds exact `Host`
  entries (DNS, IPv4, or bracketed IPv6, with port when sent) for `GET`/`HEAD`
  reads. Core rejects foreign Origins and cross-site Fetch Metadata and sends
  `Cache-Control: no-store`. Receipt lookups and Outbox delivery reads require
  the Trigger token and identity headers on `GET`/`HEAD`.
- **Session preview**: `/history` reads up to 50 durable events (`cursor`,
  `observedAt`, `syncedEventId`); `/live` streams `application/x-ndjson`
  (`connected`, `heartbeat`, `preview`, and `history_changed` prompting a fresh
  history read). A `history_changed` frame carries the durable event's identity
  without its text. Previews and notifications retain the delivery `id`, optional
  `itemId`, work scope (`workId`, `childWork`) when available, and applicable
  `messageId` or `toolCallId` for grouping. Stored history spans binding generations, omits raw tool values,
  Runtime config, and event metadata, and flags text previews longer than
  16 KiB. `HEAD` checks the SessionBinding without opening a `massd` connection.

For CLI read commands, see [Inspect delivery and recover input](README.md#inspect-delivery-and-recover-input).

## Operator reconciliation

Operator endpoints require a direct non-browser connection to Core with the admin
token from `<dataDir>/credentials/admin.token`:

- `GET /apis/core/v1/session-bindings/{bindingId}/runtime-evidence` returns the
  saved binding, stop evidence, and a live identity-checked `massd` snapshot.
  If Core attempted to resume an Issue Session from `unknown`, the optional
  `issueResume` field reports the classification and any diagnostic `code`
  and `reason`. It omits error text and internal attempt metadata.
- `POST /apis/core/v1/session-bindings/{bindingId}/recoveries` submits recovery
  for that binding with required fields `operationId`, `mode`, `reconciliation`
  note, and `acceptPossibleDuplicate: true` (required for `retry`, `settle`, and
  `replace`; omitting it or setting `false` returns HTTP 400), plus optional
  `stopRuntime`. Before confirming `acceptPossibleDuplicate: true` (or
  `--accept-possible-duplicate` in the `recover-input` CLI), the operator must
  first verify whether the previous input already took effect. See
  [OpenAPI](openapi.json) for request/response schemas and
  [Inspect delivery and recover input](README.md#inspect-delivery-and-recover-input)
  for CLI usage (`inspect-session-binding`, `recover-input`).

Core periodically rechecks current Issue bindings blocked with
`session_native_owner_unknown`. Core checks the Session identity and configuration
and requires that no prior owner or `dispatching` input remains unconfirmed.
When MASS reports `offline` with `session_owner_released`, Core can resume the
original Session. When MASS reports `unknown`, Core attempts to resume the
original Session once without input. After MASS accepts the attempt, the binding
stays blocked until MASS reports the same Session online with its configuration
generation applied. Resuming an `unknown` Session does not confirm that the
previous owner released it. A failed or unconfirmed attempt leaves the binding
blocked with a diagnostic. The automatic recheck does not replay input or
replace the binding. Ordinary Issue binding reads expose only the optional
`issueResumeStatus` classification while blocked. Possible values are
`attempting`, `waiting_online`, `temporarily_unavailable`, `owner_conflict`,
`recovery_material_missing`, `outcome_unknown`, and `failed`. The operator
diagnostic also reports `recovered` after Core observes the original Session
online. Missing material does not confirm release. Neither a temporary failure
nor a lost reply resets the attempt budget.

Only a settled `conflict/session_recovery_missing` result admits a replacement.
Core durably records the close intent, conditionally closes the same Session
with its inspected `resourceVersion`, and requires the matching identity to
read back `offline` before one transactional replacement creates a new binding
and Session. The retired binding keeps its history, receives no further input,
and never replays old input. A version or identity conflict, unsettled close,
pending `dispatching` input, or any other resume result leaves the binding
blocked. Ordinary Issue binding reads expose `issueRebuildStatus` as
`rebuilding` while the replacement is pending and `rebuilt` on the new ready
binding.

Operator recovery modes:

- `retry`: Targets a current blocked Router, Issue, or Ticket binding after the
  operator records checked facts and accepts possible duplication. Core verifies
  Session identity/spec through `massd`, closes an applied online owner and
  verifies offline readback before resuming (or resumes an already offline/unknown
  Session on the same authority without recording a close; unconfirmed prior
  ownership fences future replacement), and reschedules unknown input under
  normal `massd` admission. Seeing `idle` alone is insufficient.
- `settle`: Releases a retired Ticket or Issue binding so the next explicit Ticket
  start or Issue generation can proceed. On macOS/Linux, Core prefers reusing an
  identity-checked local Claude Session after verified offline close, atomically
  publishing the next-generation credential at the same path before resuming.
  During normal Ticket dispatch, if `massd` reports `session_recovery_missing`
  after verified release, Core retires the binding and starts a fresh Ticket
  Session in the same workspace.
- `replace`: Requests a fresh Session after verified release (retiring a current
  Ticket binding and scheduling a fresh one, recording release policy for a
  retired Ticket binding, or preserving valid unsubmitted facts and enqueuing a
  recovery notification for Router/Issue). Sent Internal Events keep their
  original IDs and timestamps.

For Codex Sessions, closing releases only the SDK attachment to the shared app
server; settling or replacing authority requires stopping the shared local
Runtime (`stopRuntime: true` / `--stop-runtime`), which interrupts its other
Sessions and requires verified Runtime stop and offline readback (covering other
matching retired bindings with per-binding release evidence). When saved role MCP
URLs, CUA transport, or local tool restrictions differ from current policy,
bindings block with `remote_computer_configuration_changed` until inspected and
replaced.

Core persists recovery operations before issuing lifecycle calls, holding the
current binding in `recovering`; replaying the latest completed recovery returns
its saved result.

## Scheduled tasks

Each `ScheduledTask` reuses a single stable Thread (and its Thread subscriptions)
across all activations, with Thread ID derived from the fixed prefix
`core%3Ascheduled-task:` plus `task.ID`. Each activation creates a new Trigger
Message (Source `core:scheduled-task`, using the same `content` blocks as Trigger
Message submission) and an initial Internal Event on that Thread.

### Schedule and state

| Type | Example | Meaning |
| --- | --- | --- |
| `once` | `{"type":"once","runAt":"2030-01-01T09:00:00+08:00"}` | Run once at an RFC3339 instant with offset. |
| `interval` | `{"type":"interval","every":"30m"}` | Run after each fixed Go duration from rule activation. |
| `daily` | `{"type":"daily","times":["09:00","18:00"],"timezone":"Asia/Shanghai"}` | Run at local times. |
| `weekly` | `{"type":"weekly","weekdays":["mon","fri"],"times":["09:00"],"timezone":"Asia/Shanghai"}` | Run on weekdays (weeks start Monday). |
| `monthly` | `{"type":"monthly","days":[1,-1],"times":["09:00"],"timezone":"Asia/Shanghai"}` | Run on month dates (negative counts from month end; absent dates skipped). |
| `cron` | `{"type":"cron","expression":"0 9 * * 1-5","timezone":"Asia/Shanghai"}` | Five-field cron (if both DOM and weekday restricted, either matches). |

Calendar rules accept a positive `every` count (default `1`) and require explicit
IANA time zones; Core skips missing DST wall-clock times and uses the first
occurrence of repeated times. A valid past `once.runAt` is eligible on the next
scan when created online. `active` tasks carry `nextRunAt`; pausing clears it,
and restart/resume skips elapsed times. One-time tasks become `completed` when
accepted, skipped, or when their Issue closes (`completed` reflects scheduling;
follow the Internal Event for delivery).

### Operator HTTP API

Connect directly to Core with the Operator Bearer token. Operators manage
independent tasks (omitted `owner`, whose messages route to a sole active
subscriber or Router), read all task definitions/histories, and trigger active
tasks immediately:

| Method and path | Behavior |
| --- | --- |
| `GET`/`HEAD /apis/core/v1/scheduled-tasks` | List tasks; filter by `ownerType=issue` with `ownerId`. |
| `POST /apis/core/v1/scheduled-tasks` | Create a task with `operationId`, `schedule`, and `content`. |
| `GET`/`HEAD /apis/core/v1/scheduled-tasks/{scheduledTaskId}` | Read a task definition. |
| `PATCH /apis/core/v1/scheduled-tasks/{scheduledTaskId}` | Supply `expectedRevision` and `schedule`, `content`, or `status`. |
| `DELETE /apis/core/v1/scheduled-tasks/{scheduledTaskId}?expectedRevision=1` | Delete an independent task definition. |
| `POST /apis/core/v1/scheduled-tasks/{scheduledTaskId}/trigger` | Supply `operationId`; returns a Trigger Message receipt without altering `nextRunAt` (replays on identical `operationId`). |
| `GET`/`HEAD /apis/core/v1/scheduled-tasks/{scheduledTaskId}/trigger-messages` | List task messages (including for deleted tasks; unknown ID returns 404). |
| `GET`/`HEAD /apis/core/v1/trigger-messages?scheduledTaskId=…` | Filter Trigger Messages by task (combinable with `source=core:scheduled-task`). |

For Issue MCP task tools, see [Scheduled tasks (Issue MCP)](docs/role-mcp.md#scheduled-tasks-issue-mcp).
For CLI usage, run `bin/superagent scheduled-tasks --help` or see
[Scheduled tasks](README.md#scheduled-tasks).

## Pull request registration and subscriptions

Register PR URLs with an Issue through `update_issue.pullRequests.add` or with
the owning Issue through `update_ticket.pullRequests.add`. Core checks the
caller's scope and commits links, Threads, Issue subscriptions, and any Ticket
changes in one transaction. A registration by itself only changes the Issue.
Each new link gets the next Issue-local ID (for example, `mass-i2-pr1`).
Repeating a canonical URL in an Issue reuses its link and subscription.

Read links in registration order in `GET /apis/core/v1/issues/{issueId}` or
in Issue MCP with `get_issue(include: ["pullRequests"])`.

Each entry must be an absolute HTTP(S) PR URL without embedded credentials; Core
stores it verbatim as both `canonicalUrl` and `threadId`, so callers must match
the Trigger's Thread ID normalization. For public GitHub, use
`https://github.com/{owner}/{repo}/pull/{number}` (lowercase owner/repo, positive
decimal without leading zeros, no trailing slash, port, query, fragment, or
comment permalink).

Admission with one subscription routes directly to that Issue; zero or multiple
subscriptions route to Router. Registering after earlier Messages reuses their
Thread and preserves prior routing history. PR registration does not scan
Reports, source updates do not implicitly change Ticket/Issue states, and
cancellation leaves PR links and subscriptions intact.

## Message replies

`send_reply` atomically creates one pending Outbox item with `markdown` or
`options` content. Retry with the same `operationId` and parameters to retrieve
the same item. Router and Issue each supply one explicit `messageId`. An Issue
can reply to a Message in its routing history. Core rejects missing IDs,
Messages outside the caller's scope, and Messages without a `replyTarget`.
Ticket Sessions cannot send replies.

An Outbox item carries `id`, `messageId`, `content`, `status` (`pending`, `sent`,
or `failed`), and optional `receipt` and `blockerRef`. An Issue (not Router) may
set `blockerRef: {ticketId, blockerId}` for one open human blocker in its own
Ticket. The default Outbox history view (`GET /apis/core/v1/outbox-messages`)
exposes pending, failed, and sent replies by `messageId`, `issueId`, or
`threadId`. For Trigger Outbox delivery pulls and result writes, see
[Trigger Outbox](docs/role-mcp.md#trigger-outbox).

### Quoted answers

`inReplyToOutboxId` records the adapter's quote match at admission so Issue
`get_message` can return `quotedReply: {outboxId, blockerRef?}` and supply
related blocker context while that blocker remains open in the Issue.

When resolving a blocker via `update_ticket.blockers.resolve` with a reply Message
ID as basis, Core rejects a matched quoted Message as the basis for any other
blocker (including a replacement blocker for the same question). To continue the
current Ticket Session after resolving the last blocker, set
`blockers.unblockedStatus: "active"` and `sessionInput.mode: "continue"` in the
same update.
