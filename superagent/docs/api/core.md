# Core v1 API

This reference covers the Core v1 HTTP behavioral contracts and invariants for
Triggers, trusted readers, Superagent Web, and Operators under `/apis/core/v1/`.

- Wire methods, JSON schemas, and credential requirements: [OpenAPI](openapi.json)
- Session preparation, Role MCP (`/apis/mcp/router`, `/apis/mcp/issue`, `/apis/mcp/ticket`), CUA MCP (`/apis/mcp/cua`),
  routing and Ticket orchestration, Internal Event dispatch, and Trigger Outbox:
  [Role MCP and orchestration](../architecture/role-mcp.md)
- Startup, default role runtimes, health setup, and CLI commands (`observe`,
  `watchdog`, `recover-input`, `scheduled-tasks`): [Superagent deployment guide](../../README.md)
- MASS Runtime and Session RPC operations: [MASS JSON-RPC contract](../../../harness/bindings/jsonrpc.md)

## Start and ownership

One Core process owns `dataDir` at a time. A successful start prints
`status: ready` and `endpoint` (and `massdEndpoint` in embedded mode). Accepted
records survive process exit; after a lost intake response, look up or retry
using the Message's original identity. See [Restart Core](../../README.md#restart-core).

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
- **Routing**. Set `message.routingPolicy` to `direct` or `router`. The first
  explicit declaration wins except for the GitHub Issue upgrade below. A
  conflicting declaration is recorded in
  `routingPolicyConflict`. Undeclared Threads default to Router. For `direct`,
  Core delivers separately to every subscribed Issue or asks Router when there
  are no subscribers. Message, Thread update and initial events commit together.
  Inspect the receipt's `eventId` with `GET /apis/core/v1/internal-events/{eventId}`
  and list all destinations with `?messageId=...`. Acceptance by MASS changes
  delivery status to `sent`.
- **GitHub Issue upgrade**. The built-in GitHub Trigger declares `direct` for
  canonical Issue thread IDs (`https://github.com/owner/repo/issues/123`,
  with a lowercase repository and a positive decimal issue number). It has
  no routing policy setting. Core upgrades a stored `router` policy only
  when it accepts a new `direct` message for such a Thread and both the
  stored and incoming Source are `github`. An omitted or explicit
  `router` declaration never triggers an upgrade. PRs, custom thread IDs,
  and other Sources retain the normal policy rules.
  Old adapter defaults and explicit `router` declarations were stored
  identically, so a historical explicit declaration with the same Source and
  key can also be upgraded. Core authenticates the Trigger token, not the
  adapter process; custom senders using that same Source and key share this
  behavior. Existing messages and subscriptions are not rewritten.
- **Deduplication**: Admission deduplicates by `(Source, Account ID, sourceMessageId)`.
  Duplicate intake returns the original receipt with `duplicate: true`. Changing
  `threadId`, `routingPolicy`, ordered `content`, `replyTarget`, or `inReplyToOutboxId` under the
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
- `request_too_large` = 413. Trigger submissions, Session chat commands, Role MCP,
  CUA MCP and OTLP exports accept up to 32 MiB each. Outbox updates (32 KiB),
  recovery (8 KiB), metadata (64 KiB) and scheduled tasks (1 MiB) have smaller limits.
  MCP and OTLP return status 413 without a Core error envelope.
- `too_many_requests` = 429 with `retryable: true`. Wait for `Retry-After`
  before retrying. Each Core instance accepts 256 concurrent business requests.
  Probes, stack status, live chat streams, embedded massd and OTLP ingestion
  operate independently.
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
| Internal Events | `/apis/core/v1/internal-events[/{eventId}]` |
| Session Bindings | `/apis/core/v1/session-bindings[/{bindingId}]` |
| Stored Session history | `/apis/core/v1/session-bindings/{bindingId}/history` |
| Live Session preview | `/apis/core/v1/session-bindings/{bindingId}/live` |
| Trace | `/apis/core/v1/telemetry/traces/{traceId}` |
| Performance | `/apis/core/v1/telemetry/performance` |
| Watchdog | `/apis/core/v1/watchdog` |

Percent-encode `threadId` as one path segment. Issue details include PR links,
Thread details include subscriptions and Message details include routing relations.

Issues expose `title`, optional structured `summary` and `statusContent`.
A `blocked` Issue can still receive messages and run work. Its `statusContent`
holds the latest reason if supplied by the Issue. Clearing the reason restores `active` and removes
`statusContent`. Completion or cancellation replaces the reason with the
conclusion or cancellation explanation. Read `/apis/core/v1/issues/{id}/activity`
for the history in newest-first order. Each `issue_blocked` event preserves
its reason in `content`. Each explicit clear records `issue_unblocked`, even
when already active. Board events instead record the before/after states without
a reason. Use `eventId` to read the corresponding Internal Event.

Issue IDs have the form `mass-i<seq>`. Ticket IDs have the form
`<issueId>-t<seq>`. Both kinds draw from one increasing sequence, so
`mass-i1`, `mass-i1-t2`, `mass-i3`, and `mass-i1-t4` can be consecutive
creations. Treat IDs and cursors as opaque and use the returned `issueId`
for Ticket ownership. Persist IDs within the scope of the Core store that
issued them.

Tickets expose their owning Issue, status, revision and current binding.
Read execution settings from the binding identified by
`currentSessionBindingId` on a Ticket or `sessionBindingId` on an Issue.
`view=summary` includes the first 1,500 title characters,
`blocked` and `completed` flags, and the current status explanation.
Read `GET /apis/core/v1/internal-events?ticketId=mass-i1-t4` for work,
supplements, replies and lifecycle history across bindings. Follow `nextCursor`
in sequence order. Each `ticket_reply` carries structured `content`, its own
`event_id` and the submitting `sessionBindingId`.

### Board status changes

Use `POST /apis/core/v1/issues/{id}/status` or
`POST /apis/core/v1/tickets/{id}/status` with `Content-Type: application/json`:

```json
{"targetStatus":"blocked","expectedRevision":2,"operationId":"board-move-1"}
```

Use the same direct Core Host and same-origin boundary as Session Chat. These
requests require no credentials, reason or evidence. Read-only Host aliases
cannot write. Both kinds move between `active` and `blocked`, from either state
to `completed` or `canceled`, and from either terminal state back to `active`.
A Ticket can also move from `pending` to any of these targets. Its parent Issue
must be `active` or `blocked`.

Before a terminal Issue change, call
`GET /apis/core/v1/issues/{id}/status-preview?targetStatus=completed` (or
`canceled`). The response contains the Issue revision, every nonterminal Ticket
as `{id,status,revision}` without pagination, and an opaque `confirmation`.
Show the affected count and ask for confirmation if any Tickets will change.
Submit the preview's revision as `expectedRevision` and its `confirmation`
even when the set is empty. Core rechecks the Issue revision and the entire
affected set in the commit transaction. On `409`, obtain a fresh preview and
confirm again instead of retrying a stale snapshot.

Success increments the revision, advances `updatedAt`, clears `statusContent`,
and returns `id`, `status`, `revision`, and `eventId`. The same transaction stores
one non-deliverable Core Internal Event per changed item. Metadata moves
create no Session work, stop or archive requests and do not change child statuses.
Reopening a Ticket whose unassigned binding retired at completion or cancellation
restores its execution settings in a new unassigned binding. A Ticket with no
binding history can change status without an execution binding.
A terminal Ticket change also supersedes queued work and reminders and, if a
Session exists or preparation has started, commits stop and archive intent in
that transaction. Read `GET /apis/core/v1/session-bindings/{bindingId}` using
the returned `sessionBindingId` for current progress. Its `stop` is the request
and receipt, not proof of quiescence. Its `archive` shows pending cleanup and
any retry diagnostic, and `lastError: "session_archived"` records verified
archive. Without a binding or preparation, no Session RPC is needed and the
receipt omits `sessionBindingId`.

A terminal Issue change stops its own current Session without scheduling its
archive. It applies the same target status to every confirmed Ticket, with the
same stop-before-archive policy as a direct Ticket change. Already terminal
Tickets are unchanged. The Issue result includes `affectedTickets` entries
with each changed Ticket's ID, new revision, event ID and cleanup binding ID
when applicable. The Issue event records the direct decision and each child
event records the cascade and references the root event. All status, cleanup
and event writes commit or roll back together. The Issue stop fences queued
input from before the decision; a metadata reopen does not resume that work.

Core checks the original Session identity, waits for an idle/offline readback
before requesting archive (or verifies that it is already archived), and reads
back the archive result. Reopening an Issue with a stopped Session also requires
verified quiescence. Ambiguous cancellation is reconciled by readback only;
Core does not cancel again and leaves a still-busy Session unarchived.
Reopening cannot bypass pending cleanup and does not wake the old Session.
An activation that would release old input or a reminder, an unsettled Session
stop/archive/recovery or configuration change, a disallowed transition (including same status), or a
stale revision returns `409` without changing state or adding an event. Read
the current state on conflict before deciding again. A missing object returns
`404`; invalid or extra request fields return `400`.

The event also serves as a durable receipt. After an unconfirmed response,
retry the same operation ID and exact parameters, including the old
`expectedRevision` and any `confirmation`, to retrieve the original result even after a restart or a
later status change. Reusing an operation ID with other parameters or on a
different object returns `409`. Read current state after every successful
response; a replay is not a new snapshot. Role MCP keeps its own policy.

The in-memory Watchdog snapshot includes `enabled`, `running`, and the latest
completed scheduled check. `POST /apis/core/v1/watchdog/check` runs one check
through embedded MASS using the Core operator credential; optional `timeout`
accepts a positive Go duration (default `2m`) and returns the check result
(including `status: incomplete` if unfinished). See
[Run one Watchdog check](../../README.md#run-one-watchdog-check) for CLI and periodic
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
include new replies. A replay of the same reply preserves the timestamp. Ticket change lists also support `issueCreatedAtFrom`,
an inclusive RFC 3339 filter on the parent Issue's creation time. List all
Tickets under one parent, without change bounds, using `/tickets?issueId=…`.

`/apis/core/v1/tickets/{ticketId}?view=sync` returns bounded current facts
and accepts `includeSummaries=true` to include structured `statusContent`.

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
The view includes current `unassigned` Ticket bindings. An unassigned
binding has no native Session and becomes eligible for preparation when
Core accepts the first dispatch. The summary and full binding read expose
`runtimeRef`, `config`, `configRevision` and any unresolved `configChange`.
Web displays these settings read-only.
The workspace distinguishes current and historical bindings from archive
visibility. Its `lastError` field reports `archive_pending` during completion
and `session_archived` after Core observes the archive. Read the full binding
for the pending `archive` operation and retry diagnostics.

For read-only history, use `/history?view=workspace` under the binding and
include its `sessionId` and `sessionUid`. Core returns a text projection of
the verified Session events. If a newer binding reused the same MASS Session,
Core does not expose that shared history as the older binding's transcript.
`/live?view=workspace` accepts the same identity fields and streams only the
current Router binding. Neither read starts or resumes a Session.

Use `GET /apis/core/v1/session-bindings/{bindingId}/usage?sessionId=…&sessionUid=…`
for the latest saved usage of a current or historical workspace Session.
Core verifies the binding before and after one MASS Session read, without
waking the agent or paging through history. Responses use `Cache-Control: no-store`.
An unconfirmed identity or unavailable MASS Session returns HTTP 503.
The response echoes `sessionId` and `sessionUid`. Optional `contextUsage` contains
`usedTokens` and optional `windowTokens`. An explicit unknown observation
returns `"contextUsage": null` to clear the previous value. When no context
observation has been saved, Core omits the field.
Optional `tokenUsage` contains `totalTokens` and optional `cacheReadTokens`
and `cacheWriteTokens`. Totals can be estimated from reported turns.
Missing counts are unavailable. Explicit zeros are preserved.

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
or archived Session resumes without input before Core sends the prompt), `cancel` takes no other fields
and requires a running Session, and `answer` takes `interaction` and `answer`.
An in-flight cancel can interrupt later work on a reopened Ticket that reuses
the Session. See [delayed chat cancellation](../architecture/role-mcp.md#delayed-chat-cancellation).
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
  [Enable Superagent Web telemetry](../operations/telemetry.md#enable-superagent-web-telemetry).

### Issue activity and conversation

`GET /apis/core/v1/issues/{issueId}/activity` lists events sent or received by
the Issue and board changes to its own Tickets in descending `seq` order. Use `filter=all|message|ticket` and
`limit` from 1 to 200 (default 20). Follow `nextCursor` within the same scope.
Use `eventId` with the row ID (`kind/eventId`), no cursor and the default
`all` filter to find an exact row. Board rows for a Ticket use the same
underlying Internal Event as Ticket history. Ticket-only events such as Core
reminders remain exclusive to Ticket history; board changes are not conversation.

`GET /apis/core/v1/issues?view=conversation` orders Issues by latest conversation
message (newest first, then Issues without messages by creation time newest
first, tie-breaking by Issue ID descending) and supports `search` on title or ID.
`GET /apis/core/v1/issues/{issueId}/activity?view=conversation` lists the
conversation timeline in descending `seq` order with `filter` in `all`,
`router_routed`, `thread_direct`, `ticket_created`, `ticket_session_dispatch`, or
`ticket_reply`:

- Ingress rows identify the saved Message, event, and optional `threadId`. Ticket
  creation appears on the timeline while Issue list ordering uses conversation
  messages.
- Dispatch rows identify the event, Ticket, recipient `sessionBindingId`, and
  `dispatchKind` (startup, continuation, context supplement).
- Reply rows identify the reply, Ticket, SessionBinding, and notification event;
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
[Superagent deployment guide](../../README.md#start-core) for probe setup.

## Read projections and pagination

- **Projections**: Router is `not_started` (when execution is omitted) or its
  persisted `pending`/`ready`/`blocked` preparation state. Messages expose
  `routing: {state,requestEventId?}` plus source reception/return relations (Issue-role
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
  Internal Events, Outbox). Message-filtered Ticket and event previews include Issue names. Supported lists accept `preview=true` (240-char Message/reply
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
  `itemId`, provider thread or agent source when available, and applicable
  `messageId` or `toolCallId` for grouping. Stored history follows the stable binding ID, omits raw tool values,
  Runtime config, and event metadata, and flags text previews longer than
  16 KiB. `HEAD` checks the SessionBinding without opening a `massd` connection.

For CLI read commands, see [Inspect delivery and recover input](../../README.md#inspect-delivery-and-recover-input).

### Board lanes

The Board uses two Observer reads under the same Host and Origin policy as the
resource lists.

- `GET /apis/core/v1/board/revision` returns the Board's shared opaque
  `revision`. Clients can poll it and skip loading cards when the value matches
  their current snapshot. The revision identifies the committed Issue and
  Ticket fields that affect the Board. Unrelated writes and Core restarts
  preserve the revision while those fields stay the same.
- `GET /apis/core/v1/board/lane?status=active` returns
  `{revision, total, baseTotal, items, nextCursor?}` for one lane. Each card carries its own numeric
  `revision` for status changes. Supply `status=pending|active|blocked|completed|canceled`.
  The pending lane contains Tickets only. The default `filter=current`
  allows all statuses when `completed=1` and excludes both terminal statuses
  when `completed=0`. `filter=all` allows all statuses and `filter=attention`
  includes blocked Issues and Tickets and active Issues.
- Each page contains up to 50 cards, ordered by creation time and ID descending
  with Issues first for equal keys. `kind=all|issue|ticket` defaults to `all`.
  `search` trims whitespace and matches a case-insensitive literal substring
  of each card's title or ID, or a Ticket's parent title or ID. `baseTotal`
  counts cards after status and display mode. `total` adds the kind and search
  filters. Excluded lanes return zero counts and an empty array.
- Issue cards include `ticketCount` and `completedTickets` across all children.
  Ticket cards include `issueId` and `issueTitle`, with the ID as a title
  fallback. Neither count depends on the page size.
- To continue, pass `nextCursor` as `cursor` with the same lane and normalized
  filters. Invalid queries or mismatched cursors return `400`. When the
  version has changed, a valid cursor returns `409` and the client can restart
  at the first page. Compare page revisions when combining results from
  multiple lanes.

## Operator reconciliation

Operator endpoints require a direct non-browser connection to Core with the admin
token from `<dataDir>/credentials/admin.token`:

- `GET /apis/core/v1/session-bindings/{bindingId}/runtime-evidence` returns the
  saved binding, stop evidence, and a live identity-checked `massd` snapshot.
  For automatic recovery, `sessionBinding.recovery.resume` reports the
  classification and sanitized diagnostic `code` and `reason` when available.
- `POST /apis/core/v1/session-bindings/{bindingId}/recoveries` submits recovery
  for that binding with required fields `operationId`, `mode`, `reconciliation`
  note, and `acceptPossibleDuplicate: true` (required for `retry`, `settle`, and
  `replace`; omitting it or setting `false` returns HTTP 400), plus optional
  `stopRuntime`. Before confirming `acceptPossibleDuplicate: true` (or
  `--accept-possible-duplicate` in the `recover-input` CLI), the operator must
  first verify whether the previous input already took effect. See
  [OpenAPI](openapi.json) for request/response schemas and
  [Inspect delivery and recover input](../../README.md#inspect-delivery-and-recover-input)
  for CLI usage (`inspect-session-binding`, `recover-input`).

### Adjust or replace an execution binding

Read the current Issue or Ticket and retrieve its binding. Use the binding's
`configRevision`, which starts at 1 and advances on a confirmed configuration
change independently of the work item's revision. These actions are
Operator-only. Browser and Role MCP credentials cannot authorize them.

Set `CORE_ENDPOINT` to the direct Core origin and `CORE_DATA_DIR` to its
data directory. The examples use the ID and revision from a binding read.

```sh
binding_url="$CORE_ENDPOINT/apis/core/v1/session-bindings/$BINDING_ID"
operator_token="$(cat "$CORE_DATA_DIR/credentials/admin.token")"

curl --fail-with-body --request PATCH "$binding_url/config" \
  --header "Authorization: Bearer $operator_token" \
  --header 'Content-Type: application/json' \
  --data '{"expectedConfigRevision":3,"model":"model-b"}'
```

`PATCH /config` requires exactly one of `model` or `effort` and rejects unknown
fields. An unassigned binding can change its saved configuration without
starting a Session. A verified online Session can change a supported setting
without replacing the binding or changing the Session UID. HTTP 200 returns
`bindingId`, `config` and `configRevision`. Setting the same value avoids a
native update. HTTP 409 reports conflicting state such as an obsolete
revision, a retired binding, an operation in flight, or an update that
requires replacement. Invalid requests return HTTP 400.

HTTP 202 includes a `configChange` with `status: "outcome_unknown"`. The
returned `config` is the last confirmed configuration. Read the binding
and, if needed, its `/runtime-evidence` until Core confirms the outcome.
Seeing the old native value while the call may still take effect leaves the
operation unresolved.

Use `POST /replacements` to change Runtime or explicitly replace the current
execution arrangement. Read the binding again for its current revision
before calling it.

```sh
curl --fail-with-body --request POST "$binding_url/replacements" \
  --header "Authorization: Bearer $operator_token" \
  --header 'Content-Type: application/json' \
  --data '{"operationId":"replace-001","expectedConfigRevision":4,"runtimeRef":"claude","config":{"model":"model-c","effort":"high"}}'
```

`runtimeRef` and `config` are optional. An explicit `config` specifies
the complete model and effort selection. The completed receipt includes
`bindingId`, `replacementBindingId`, `replacementGeneration` and `status`.
Reuse the operation ID and arguments after a lost response. A replay returns
the original receipt even when the old binding is now retired. Reusing the
ID with different arguments returns HTTP 409.

Core verifies the previous writer's release before handing off authority.
An unassigned replacement stays unassigned. For an existing Session,
review prior input and native history before replacing it. If input remains
unsettled, the request requires a `reconciliation` note and
`acceptPossibleDuplicate: true`. If you cannot confirm the current
configuration, supply an explicit target. A replacement can lose native
conversation context. Obtain the new binding from the work item after the
replacement.

### Recover delivery

Router, Issue and Ticket use the same automatic recovery operation. A restart
returns a ready binding to `pending`. Core verifies the current binding, Session
ID and UID, workspace and tools. It reuses an attached Session with the correct
applied generation or resumes the original Session without input. An applied
attachment may still be waiting for its first state event. A detached
`unknown` Session needs a successful attachment. Readiness and input delivery
are separate decisions.

For a Router or Issue with missing native material, Core rechecks a saved
missing-material observation by resuming the original Session. If MASS reports
a missing-material conflict on a detached `unknown` Session, Core records
`closeExpectedVersion` and `closeGeneration` before conditional close. A
restart continues from that precondition. Replacement requires an offline
readback with a new version and matching identity, generation and configuration.
A reopened Session, a different UID, or a prior unconfirmed owner fences the
switch. Core rechecks Issue revision and binding ownership before commit.
Cancellation suspends the binding and takes precedence over a late result.

The binding's `recovery.resume.classification` can be `attempting`,
`waiting_online`, `temporarily_unavailable`, `owner_conflict`,
`recovery_material_missing`, `outcome_unknown`, `failed` or `recovered`.
The new binding points to its predecessor via `previousSessionBindingId`.
Router decisions, Issue subscriptions and business history survive replacement.
Pending work follows the current role. An uncertain dispatch stays on the old
generation as `superseded`. A retry follows the [delivery rules](../architecture/role-mcp.md#delivery-after-recovery)
and retains the original binding, Session identity and event ID. Before each Router
submission, Core verifies that the message still needs that routing request.
A committed decision supersedes the request even if its receipt was lost.

Operator recovery modes:

- `retry`: Targets a current Router, Issue, or Ticket binding with unresolved input or blocked recovery after the
  operator records checked facts and accepts possible duplication. Core verifies
  Session identity/spec through `massd`, closes an applied online owner and
  verifies offline readback before resuming (or resumes an already offline/unknown
  Session on the same authority without recording a close; unconfirmed prior
  ownership fences future replacement), and releases deferred attempts on
  that binding for history reconciliation and possible retry. Inspect the
  affected event IDs and external effects first. This action applies to the
  binding as a whole. Reuse the same operation ID for a lost response. Seeing `idle` alone is insufficient.
- `settle` verifies release for a dormant binding or queued handoff. The same
  Session resumes with its existing credential when work continues.
- `replace` atomically retires the original binding and reserves a new binding
  and credential after verified release. The original exposes `retiredAt` and
  `retiredReason`. Router and Issue receive a recovery notification.

When preparing a known Session, Core records an automatic recovery with `mode: automatic`,
`status: observing` and a stable operation ID. Immediately before the first
Resume call, Core persists `resumeStartedAt`. This starts the 12-second
replacement deadline shared by retries and restarts. Observations, idle
archives and read failures before Resume consume none of that time.
Core retries at two-second intervals. A settled `offline/session_recovery_missing` qualifies for
immediate evaluation. After the deadline, capacity or temporary Runtime
admission failures qualify only with a matching
`offline/session_owner_released` readback. In every case Core
requires [writer isolation](../architecture/role-mcp.md#retirement-and-stop-observation).
An idle archived Session waits for input. When MASS rejects an archived
Chat's first Resume for capacity or Runtime availability and there is no
queued or in-flight input, Core discards that attempt's deadline. A later
prompt starts a fresh attempt. An unconfirmed response retains the deadline.

After 12 seconds of unresolved failures Core reports `operator_review_required`
and backs off to 15 seconds. Before Resume, this review interval starts at
the recovery's `createdAt`, including time spent waiting for writer isolation.
Once Resume starts, the interval uses `resumeStartedAt`. Review alone grants
no replacement authority. Inspect `nextAttemptAt` and `lastError` on the binding.

The retired binding's completed recovery identifies the committed candidate
by `replacementSessionBindingId`, `replacementGeneration` and `replacementName`.
The current Router, the Issue's `sessionBindingId` or the Ticket's
`currentSessionBindingId` identifies the successor. Check the new binding's
`state` for readiness. A restart looks up that same name before attempting
creation. The business identity, workspace, grants, history and pending requests
survive the switch. Core supersedes unresolved dispatches on the old binding.

For Codex Sessions, closing releases only the SDK attachment to the shared app
server. Core keeps work queued with `handoffPending` until writer release
is verified. Operator settlement requires stopping the shared local
Runtime (`stopRuntime: true` / `--stop-runtime`), which interrupts its other
Sessions and requires verified Runtime stop and offline readback (covering other
matching dormant bindings with per-binding release evidence). When saved role MCP
names or URLs, CUA transport, or local tool restrictions differ from current policy,
bindings block with `remote_computer_configuration_changed` until inspected and
replaced.

Core persists Operator recovery operations before issuing lifecycle calls and
holds the current binding in `recovering`. Each binding retains the request and
completed receipt for each Operator `operationId`. Identical retries return the
original receipt across restarts, automatic recovery and replacement. Reusing
the ID with different valid parameters returns HTTP 409. To authorize another
recovery for a later uncertain input, review it and supply a new ID.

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
accepted or skipped. Follow the Internal Event for delivery.

Issue-owned tasks deliver directly to the current Session of the owning Issue
on the original Thread. Completing, canceling or reopening the Issue preserves
task status, revision, next run and accepted Messages. A scheduled or manual
trigger can resume an archived Session without reopening the Issue. Session
replacement preserves the task and its Thread. After cancellation, messages
queue until the current binding is ready. For local Claude on macOS and Linux,
Core automatically resumes queued work after confirming the stop, settling
in-flight input and verifying writer release. For shared Codex or uncertain
ownership, use [Operator reconciliation](#operator-reconciliation) to verify
release and settle or replace the binding.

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

For Issue MCP task tools, see [Scheduled tasks (Issue MCP)](../architecture/role-mcp.md#scheduled-tasks-issue-mcp).
For CLI usage, run `bin/superagent scheduled-tasks --help` or see
[Scheduled tasks](../../README.md#scheduled-tasks).

## Pull request registration and subscriptions

Issue and Ticket call `register_pull_requests` with `operationId` and `urls`.
Core records the caller in `pull_request_registered` and commits the links,
Threads and owning Issue subscriptions together. Read `pullRequests` on the
Issue detail or request it with `get_issue`. A new operation restores missing
subscriptions. Replaying an older operation preserves later unsubscriptions.

Use absolute HTTP(S) URLs without credentials. GitHub PRs use lowercase owner
and repository names and a positive decimal PR number. AntCode PR page URLs
drop the query and fragment. The canonical URL identifies the Thread. A
pre-created Thread waits for the first explicit routing policy. Registration
preserves earlier routing decisions.

## Message replies

Router and each Issue in a Message's routing history can call
`reply_trigger_message` with an explicit `messageId`, `operationId` and
`markdown` or `options` content. The Message must have a `replyTarget`.
Each author can send multiple replies. Each new operation queues one pending
Outbox item. Reusing the same operation and parameters returns its current
state, including after restart. Changing the parameters causes a conflict.
Different authors can use the same operation ID independently.

Each item has an `id`, `messageId`, `content`, `status` (`pending`, `sent` or
`failed`) and optional `receipt`. The history view of
`GET /apis/core/v1/outbox-messages` supports filters by `messageId`,
authoring `issueId` or `threadId`. For delivery pulls and result writes, see
[Trigger Outbox](../architecture/role-mcp.md#trigger-outbox).

### Quoted answers

The adapter can supply `inReplyToOutboxId` for a sent reply from the same
Source, Account and Thread. Core retains that exact ID in `quotedReply.outboxId`
for the routed input and `get_trigger_message`. Thread policy determines routing.
