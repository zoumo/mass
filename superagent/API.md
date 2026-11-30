# Core v1 API

This reference covers the Core interfaces for Triggers, trusted readers,
Operators, and role MCP clients. Core serves business resources, role MCP, and
browser telemetry under `/apis/core/v1/`. The [OpenAPI document](openapi.json)
defines methods, schemas, and credential requirements. See the
[deployment guide](README.md) for startup and configuration.
MASS Runtime and Session operations follow the
[MASS JSON-RPC contract](../harness/bindings/jsonrpc.md).

## Start and ownership

One Core process owns `dataDir` at a time. A successful start returns
`status: ready` and `endpoint`. Embedded mode also reports `massdEndpoint`.
Accepted records survive process exit. For a lost intake response, use the
Message's original identity.
See [data directory requirements](README.md#reuse-an-existing-core-data-directory).

## Submit Message

Send `POST /apis/core/v1/trigger-messages` with these headers.

| Header | Value |
| --- | --- |
| `Content-Type` | `application/json` |
| `Authorization` | `Bearer TOKEN`, using the shared Trigger token |
| `X-Superagent-Source` | The external Source declared by the Trigger |
| `X-Superagent-Account-Id` | The Account ID declared by the Trigger |

The shared token authenticates the caller as a Trigger. The headers declare
the Message identity. The JSON body retains the same wire format.

```json
{
  "operationId": "stable-adapter-operation-17",
  "message": {
    "sourceMessageId": "native-message-id",
    "threadId": "https://github.example/org/repo/pull/42",
    "content": [
      {"type": "text", "text": "Review requested."},
      {"type": "resource_link", "uri": "https://github.example/org/repo/pull/42", "name": "URL"},
      {"type": "resource_link", "uri": "https://github.example/org/repo/pull/42#comment", "name": "URL"},
      {"type": "resource_link", "uri": "file:///logs/checks.log", "name": "checks.log"}
    ],
    "_meta": {"observationId": "obs-17"}
  }
}
```

`operationId` and `sourceMessageId` are required. The adapter supplies the
final `threadId`. Core stores it and matches subscriptions by exact string.
A Thread ID is at most 2048 UTF-8 bytes and has no control characters or leading
or trailing whitespace. Triggers can use any valid external Source, Account
ID, and Thread ID. Core reserves the `core:` Source namespace and Thread IDs
that start with `core%3Ascheduled-task:` for Core-generated scheduled Messages.

Source and Account IDs are nonempty strings of at most 2048 UTF-8 bytes.
Both exclude control characters, commas, and leading or trailing whitespace.
Source IDs also exclude whitespace and the characters `:`, `/`, and `%`.

`content` is a nonempty ordered array using the same content union as Prompt.
The supported types are `text`, `image`, `audio`, `resource`, and `resource_link`.
Use text for source facts. For a webpage URL, use a `resource_link` with
`mimeType` omitted. The SDK passes the original URI to the Agent as text.
`resource_link` can also reference attachments. Optional `_meta` is an opaque
JSON object. Core saves it for trusted diagnostics and omits it from Agent
tools and Session input.
Core generates `receivedAt`. Unknown fields and trailing JSON values fail.

The request can include `replyTarget` and `inReplyToOutboxId` beside `message`.
`replyTarget` is an opaque JSON object of at most 16 KiB. It enables replies
and is visible in that Source and Account's Outbox. To link an answer
to a prior reply, supply the `inReplyToOutboxId` of a sent item whose original
Message has the same source, account and Thread.

Success HTTP 200:

```json
{"status":"accepted","duplicate":false,"messageId":"mass-m1","threadId":"https://github.example/org/repo/pull/42","acceptedAt":"2026-11-18T01:02:03.000000000Z","eventId":"evt_..."}
```

Message, Thread update and the initial internal event commit together.
The receipt identifies the accepted Message and Thread. Its `eventId` is the initial event ID. Read it through
`GET /apis/core/v1/internal-events/{eventId}`.

Zero or multiple Thread subscriptions enqueue a `route_request` to Router.
Exactly one queues a `routed_message` to that Topic. Both reference the
stored original Message. Initial event status is `pending`. The event
becomes `sent` after massd accepts the Session input.

Admission deduplicates by the declared Source, Account ID, and
`sourceMessageId`. Duplicate intake returns the original Message ID, Thread
ID, acceptance time, and initial event ID with `duplicate=true`. Changing
the Thread ID, ordered content, reply target or Outbox reference under that
identity returns `conflict`.
Object field order is immaterial. Changing `_meta` alone returns the original
receipt and preserves the first metadata. `operationId` correlates a caller's
request and does not participate in Message deduplication.

`GET /apis/core/v1/trigger-messages?sourceMessageId={encoded-native-id}` requires the
shared Trigger token, `X-Superagent-Source`, and `X-Superagent-Account-Id`.
Use the same identity as the submission. The lookup returns the stored
acceptance receipt with `duplicate=false`. An absent Message in that Source
and Account returns `not_found`.

## Errors and uncertain responses

Errors are JSON `{"error":{"code":"...","message":"...","retryable":false}}`.
HTTP mapping: invalid_argument=400, unauthorized=401, forbidden=403,
not_found=404, conflict/failed_precondition/unsupported/stale_binding=409,
and unavailable=503.
All error bodies omit credentials and raw storage/upstream errors.

Missing or invalid identity fields return `invalid_argument`. A missing or
incorrect shared Trigger token returns `unauthorized`. Claiming a reserved
Core Source or Thread returns `forbidden`. After an unavailable storage
result or lost connection, retry with the same `operationId` and native
identity. The retry can recover an acceptance after restart.

## Trusted resource reads

The Core and telemetry paths below support `GET` and `HEAD` for trusted reads.
Brackets indicate an optional detail path.

| Resource | Path |
| --- | --- |
| Trigger Messages | `/apis/core/v1/trigger-messages[/{messageId}]` |
| Router view | `/apis/core/v1/trigger-messages?view=router` |
| Outbox history | `/apis/core/v1/outbox-messages[/{outboxId}]` |
| Threads | `/apis/core/v1/threads[/{threadId}]` |
| Topics | `/apis/core/v1/topics[/{topicId}]` |
| Topic activity and conversation | `/apis/core/v1/topics/{topicId}/activity` |
| Issues | `/apis/core/v1/issues[/{issueId}]` |
| Current Issue facts | `/apis/core/v1/issues/{issueId}?view=summary` |
| Issue Report | `/apis/core/v1/issues/{issueId}/reports/{reportId}` |
| Internal Events | `/apis/core/v1/internal-events[/{eventId}]` |
| Session Bindings | `/apis/core/v1/session-bindings[/{bindingId}]` |
| Stored Session history | `/apis/core/v1/session-bindings/{bindingId}/history` |
| Live Session preview | `/apis/core/v1/session-bindings/{bindingId}/live` |
| Trace | `/apis/core/v1/telemetry/traces/{traceId}` |
| Performance | `/apis/core/v1/telemetry/performance` |
| Watchdog | `/apis/core/v1/watchdog` |

Percent-encode the Thread ID as one path segment. Topic and Issue details
contain PR links. Thread details contain subscriptions. Trigger Message
details contain routing relations.

Issue details return `reports` in submission order across Session Bindings. Issue lists omit Report bodies. To read one Report,
supply its Issue ID and full Report ID in the detail path. A missing Issue or
a Report outside that Issue returns `not_found`. The former top-level Reports
collection and detail paths return HTTP 404.

The Issue summary includes the current goal, its revision, and the current
Session Binding ID. It exposes blockers and completion as `blocked` and
`completed`. The title and goal are limited to 1,500 characters each.

The Watchdog snapshot includes `enabled`, `running`, and the latest completed
scheduled check. Core keeps the snapshot in memory.

`POST /apis/core/v1/watchdog/check` runs one check through Core's embedded
MASS service. It requires the Core operator credential. The optional
`timeout` query parameter accepts a positive Go duration and defaults to
`2m`. A completed request returns the check result, including
`status: incomplete` if the check could not finish.

Core redirects `/` to `/console/` and serves Web assets under
`/console/assets/`. The browser reads Core resources at the same origin.

### Session chat

The Topic and Issue avatars open the current Topic or Worker Session.
Anyone who can reach Superagent Web can use Session chat. Core uses its
configured MASS client and checks the current binding and MASS Session
identity on each request.

| Method | Path suffix under `/apis/core/v1/session-bindings/{bindingId}` | Result |
| --- | --- | --- |
| GET | `/chat/history` | MASS history page with an optional `cursor` query |
| GET | `/chat/live` | NDJSON stream beginning with `connected` and the Session state, then `event` and `heartbeat` frames |
| POST | `/chat` | MASS receipt for a `prompt`, `cancel`, or `answer` command |

A command is a JSON object with `action` and its fields. `prompt` takes `text`.
`cancel` takes no other fields and requires a running Session. `answer` takes
`interaction` and `answer`. An offline Session resumes with the submitted
prompt as its initial input. A caller should inspect the stream before
resubmitting a command whose outcome is unknown.

`session.unsupported_native_event` remains live-only. The `event` frame retains
the MASS event envelope and the SDK payload with `agentType` and `raw`.
Core applies its response credential
redaction to chat responses.

### Telemetry and resource associations

`trace=true` includes saved Trace associations in supported Core resource
reads. Topic activity timelines include the associations with each event.
An Issue has a creation Trace link when Core saved its creation association.

`GET /apis/core/v1/telemetry/traces/{traceId}` returns spans from the backend
configured under `traceQuery`. Specify a 32-character hexadecimal Trace ID.
Lookup covers the past seven days by default, or seven days on either side of
an optional RFC3339 `at` timestamp. The response includes at most 1,000 spans and marks
partial results. Superagent Web links to `/console/trace?id={traceId}`.

`GET /apis/core/v1/telemetry/performance` queries the Prometheus-compatible
backend configured under `metricsQuery`. `window` accepts `15m`, `1h`, `6h`, and
`24h` and defaults to `1h`. Each endpoint returns `409` for a valid request
when its query section is omitted.

- `metric=process` is the default and returns `cpu`, `rss`, `goroutines` and
  `file_descriptors`. Select a single chart using one of those IDs. Filter by
  `service` or `instance`. `groupBy` accepts `instance` (default), `service`
  and `all`. Service totals sum the available process instances.
- `metric=mcp_rate`, `mcp_failure_rate` and `mcp_p95` query the MCP tool duration
  histogram. Filter by `role`, `tool`, `action` or `outcome` and group by one of
  those dimensions, or use `groupBy=all`. The default group is `role`. Failure
  rate supports grouping and filtering by `role`, `tool` or `action` and uses
  all outcomes in the denominator.

The response includes `from`, `until` and `stepSeconds`. Each series has a
`dimensions` object and `points` containing `[unixSeconds, value]` pairs.
Values are cores for `cpu`, bytes for `rss`, counts for `goroutines` and
`file_descriptors`, calls per second for `mcp_rate`, a fraction from 0 to 1 for
`mcp_failure_rate`, and seconds for `mcp_p95`. An empty series list indicates
no samples. An `unavailable: true` metric indicates a query failure.

`GET /apis/core/v1/telemetry/capabilities` returns the `traces` and `metrics`
booleans for browser startup. The response uses `Cache-Control: no-store`.

`POST /apis/core/v1/telemetry/traces` and `POST /apis/core/v1/telemetry/metrics`
accept uncompressed OTLP Protobuf for the corresponding enabled signal.
Core filters and forwards browser data using its exporter settings.
A disabled signal returns HTTP 404.
[Telemetry deployment guide](telemetry/README.md#enable-superagent-web-telemetry).

Topic activity merges routing events and saved Issue facts in descending
`(at, id)` order. Use `filter=all`, `filter=message`, or `filter=issue` to
select entries before pagination. `limit` defaults to 20 and accepts 1–200.
`nextCursor` binds the Topic, filter, and first-page watermark. Each row
identifies its source record. An `issue_snapshot` describes the saved state
at `updatedAt`. Lifecycle entries use the timestamp on the saved transition.

`GET /apis/core/v1/topics?view=conversation` lists Topics by their latest
conversation message, newest first. Topics without messages follow in
creation order, newest first. Equal timestamps sort by Topic ID descending.
Use `search` to match a substring of the title or ID. Use
`/apis/core/v1/topics/{topicId}/activity?view=conversation` to list the Topic's
conversation timeline in descending `(at, id)` order. Use `filter`
with `all`, `router_routed`, `thread_direct`, `issue_created`, `issue_session_dispatch`
or `report`.
Ingress rows identify the saved Message and event and include the source
`threadId` when present. Issue creation appears on the timeline while activity
ordering uses conversation messages. Issue Session dispatch rows identify the saved
event, its Issue and the recipient `sessionBindingId`. Their
`dispatchKind` identifies startup, continuation, goal notification or context
supplement. Read the internal event for its full content and references.
Report rows identify the saved Report, Issue, SessionBinding and notification
event. Use the row's `issueId` and `reportId` to read the complete Report.
Read the Issue for recorded acceptance. A notification retry keeps the
same Report row.
An exact `eventId` within a Topic returns a single row in the standard page
envelope. `limit` defaults to 20 and accepts 1–200. Continuation cursors bind the
query scope and first-page watermarks.

## Health and massd

`GET /livez` checks whether Core can respond. `GET /readyz` checks Core
admission and database access. It returns `503` when admission is closed.
`GET /status` returns Core, massd, and the built-in GitHub and DWS Trigger
states. Core includes Router preparation, Topic and Issue states, unknown
native stops and echoes, Internal Event and Outbox counts, and
`core.scheduledTaskStates`. Standalone Core reports the Trigger states as `not_managed`. Compose
adds their observed states. An unavailable component can make `/status`
report `degraded` while `/readyz` remains ready.

When Core runs embedded MASS, `GET /apis/massd/livez` and
`GET /apis/massd/readyz` check MASS. `GET /apis/massd/jsonrpc` upgrades to a
WebSocket with the Core admin token. When Core connects to external MASS,
its Core listener returns `404` for these endpoints.

## Read projections and pagination

Router is `not_started` when execution is
omitted, or its persisted `pending/ready/blocked` preparation state. Messages
include current `routing: {round,state}`. Trusted HTTP reads and Router MCP projections also include
source reception/return relations. Topic-role Message queries omit other Topics'
relations. Thread details expose the identifier as `id` and include timestamps. SessionBindings expose fixed
role, owner, generation, workspace, namespace/name, `runtimeRef`, `model`,
optional `effort`, actual Session IDs,
preparation state and any error, and the next attempt time. Credentials and MCP capability files stay private.
Internal event details expose sender, recipient, content references, status
and the Session acceptance timestamp.

Lists return `{"items":[...],"nextCursor":"opaque"}`. Default limit 50,
valid range 1–200. Trigger Messages and Outbox history accept an exact
`threadId`. Issues and Outbox history accept `topicId`. Session Bindings
and Internal Events accept `issueId`. Internal Events and
Outbox history accept `messageId`. Issues accept `messageId` to select Issues
with matching materials across Topics. Supply one parent filter at a time.
Message-filtered Issue and Internal Event previews include available Topic
names. Internal Event previews mark recorded goal updates with `goalUpdate`
and include the target revision. Supported lists accept `preview=true` for
compact rows. Message and reply previews contain up to 240
characters. A Message preview uses the first nonblank text block or lists
its content types. Open a record by ID for its
full `content` and diagnostic `_meta` when present. Continuation
cursors bind collection, filter and the first page's sequence high-water mark.
Rows accepted later never enter that traversal. Ordering uses fixed nanosecond
UTC Core timestamps plus stable ID (Thread ID for Threads). Thread ordering
uses immutable `createdAt`. `lastMessageAt` reflects the last accepted Message
and is `null` until the Thread receives its first source input.
Router Messages default to 20 rows and accept an exact `messageId`. Rows represent
distinct Messages with a request to or delivery from the Router. They sort by the
most recent qualifying event registration time and Message ID, newest first.
The event sequence watermark limits activity before grouping and pagination.
Rows expose the source event ID, current routing state, target event IDs,
and reason previews. Read the Message's routing events for full reasons and
return references. An ignored Message has no persisted ignore reason or decision
timestamp.

A fresh first-page request refreshes the snapshot. Cursors are opaque reader
state. Malformed or scope-mismatched cursors fail. Set `order=newest` on
supported collections for descending time and ID order. Follow a continuation
cursor with the same order.

Run `superagent observe --help` for available commands. To read a single
Report, use `superagent observe reports REPORT_ID --issue-id ISSUE_ID`. To
read that Issue's Report history, use `superagent observe issues ISSUE_ID`.
The CLI accepts an HTTP or HTTPS origin and uses the same read API without
loading the Trigger configuration or tokens.

`Host` must match the connection's local endpoint or the hostname configured in
`listen` with the listener's actual port. `readAllowedHosts` adds exact `Host`
values for `GET` and `HEAD` resource reads. Use DNS names, IPv4 addresses, or
bracketed IPv6 addresses. Include the port when clients send one.
`externalURL` sets the address that role Sessions use for MCP.

Core rejects foreign Origins and cross-site Fetch Metadata. Limit access to
trusted readers at the network boundary. Core sends `Cache-Control: no-store` for reads and preserves business state. Source receipt lookups and the
Outbox delivery view require the shared Trigger token and their identity
headers on `GET` and `HEAD`.

Session preview resolves a recorded SessionBinding, then verifies the Session
identity through massd. The history endpoint reads up to 50 durable events and
accepts the previous page's `nextCursor` as `cursor`. It also returns
`observedAt` and massd's `syncedEventId`. The live endpoint streams
`application/x-ndjson`. Frames report `connected`, `heartbeat`, or a
`preview` event. A `history_changed` frame tells the client to query stored
history again. On reconnect the client reads history and its cursor again.
Activity between live connections can be missing. Stored history belongs to
the Session, which can span several binding generations. The projection omits
raw tool values, Runtime configuration and event metadata. Text previews
longer than 16 KiB carry a truncation flag. HEAD reads the SessionBinding and returns
headers without opening a massd connection.


## Session configuration and preparation

See the [Core configuration example](config.example.yaml) for Session profiles
and Issue templates, the [embedded deployment guide](README.md#running-mass-inside-core)
for data ownership, and the [WebSocket binding](../harness/bindings/websocket.md)
for the optional host mount and token boundary. Core validates Runtime availability
when it prepares a Session. Both `serve` and `compose` default to `claude` for the
Router, `codex` for Topics, and a `default` Issue template with `runtimeRef: codex`.
Core creates the Router workspace at `<dataDir>/router-workspace` unless you
set `sessions.router.workspace`. Configure any role field to override its
default. A configured Issue template list supplies the complete set. Topic selects
an Issue template by its unique `name` in `sessions.issue.templates`. Each
template specifies a `runtimeRef` and can specify `model`, `effort`, and
`description`. Core sends the configured execution values to MASS. An omitted
model or effort leaves that setting to the Agent.

New Router Sessions, Topic Sessions and Issue Sessions use `config.permissionPreset: fullAccess`
and `features.agentQuestions: false`. This applies to replacement Sessions and
overrides the Runtime default for native questions. An existing Session keeps
its saved spec when resumed or reused.

Router and Topic use the Outbox to request clarification and receive answers
through incoming Messages. Issue Sessions submit a `blocked` Report when they need
information from the user, and Topic follows up through the Outbox.

Namespace is a DNS label of at most 24 bytes. The Router is unique per Core
store, in `<namespace>-router/router-g1`. Each Topic has a stable namespace derived from its ID and Session `topic-g1`.
Configure distinct execution namespaces for Core stores that share one massd.
An Issue Session uses its Topic namespace and a fixed
`issue-<issueId>-g<generation>` name.
Each binding stores the selected Runtime, model and any effort, along with the
workspace and other Session preparation parameters. Core sends `runtimeRef`
and includes configured `model` or `effort` in the MASS Session spec.
Core reads custom templates and their descriptions from the startup YAML. On restart, compatible execution
configuration preserves binding identities. A changed Router profile fails
startup with `failed_precondition`. Existing Topic generation specs stay
fixed. A newly created Topic binding uses the current Topic profile.

Core prepares a binding before submitting business input. It queries MASS by
fixed namespace and name, then creates the Session without initial business
input if needed. If a create response is lost, Core resolves the same name again.
It compares the saved Session spec, resource UID, and native Session identity
before reuse. Conflicts block the existing binding. Offline matches resume
without business input. On restart, Core reconciles existing bindings before
resuming dispatch.

## Role MCP and source scope

The `superagent` MCP accepts Streamable HTTP at `/apis/mcp/core_tools`. Router,
Topic, and Issue bindings send JSON-RPC 2.0 messages via POST with
`Authorization: Bearer TOKEN`.
Core authenticates each request against its binding. `tools/list` advertises
that binding's tools and `tools/call` enforces its permissions. A revoked
Issue SessionBinding can discover and call `submit_report` for historical work.
A revoked Router or Topic cannot discover or call its former tools.
Channel tokens cannot authenticate as role bindings.

Clients send `Content-Type: application/json` and
`Accept: application/json, text/event-stream`. Requests can be up to 1 MiB.
Start with `initialize`, send
`notifications/initialized`, then use `tools/list`, `tools/call` or `ping`.
Send the negotiated version in `MCP-Protocol-Version` after initialization.
Core recognizes protocol versions 2024-11-05, 2025-03-26, 2025-06-18 and
2025-11-25. An unknown initialization version negotiates 2025-11-25. Core
returns one JSON response per request and an empty HTTP 202 for accepted
notifications. `GET /apis/mcp/core_tools` returns HTTP 405. The business MCP is stateless.

Successful tool results contain `structuredContent` and a text block with the
same JSON. Tool validation and business failures set `result.isError` to true
and include the Core error under `result.structuredContent.error`. JSON-RPC
errors cover malformed requests and capability violations. Unauthenticated
requests return HTTP 401.

`initialize` returns binding metadata under `_meta["mass.dev/session-binding"]` with
`id`, `role`, `ownerId`, `generation` and the applicable `topicId` and `issueId`.
Topic and Issue Agents use `get_topic` and `get_issue` for scoped business state.
External Message text, metadata, tool arguments and native-subagent suggestions
cannot select permissions.

MASS-managed role Sessions connect to both MCP endpoints as applicable.
`externalURL` optionally sets the Core origin for native Session clients.
MASS requires HTTPS for endpoints on another host. If a reverse proxy
terminates TLS, forward both MCP paths to Core and set the upstream `Host`
to the local address that receives the request.

Core writes a private file containing the scoped bearer under
`dataDir/mcp-files` and passes its absolute path in
`headers[].valueFrom.fileKeyRef` for each MCP. Run Core and massd on the same
host under the same operating-system account. For separate processes, set
`massd.endpoint` to the RPC address reachable from Core. Without an explicit
`externalURL`, use a fixed Core listen port. A wildcard Core listener maps to
`127.0.0.1` or `::1` for native Session MCP connections. Core persists the MCP
URLs and credential path in the Session spec. Keep them stable across restarts.

Call `tools/list` with the same bearer used to call tools. The server advertises
role-specific input schemas from [`roleTools`](pkg/core/mcp_tools.go). Core
assembles the role instructions from [`bindingSystemPrompt`](pkg/core/execution.go).

### CUA MCP

When CUA is enabled, Topic and Issue bindings use the stateful
`/apis/mcp/cua` endpoint. POST `initialize` to obtain a `Mcp-Session-Id`.
Include it and the same binding Authorization on subsequent POST, GET, and
DELETE requests. GET opens the MCP event stream. DELETE closes the session.
Core also closes sessions after 30 minutes without MCP POST traffic, when the
binding is revoked, and at orderly Core shutdown. Initialize a new MCP session
when the previous session ID has expired.

`list_computers` takes an empty object and returns `structuredContent.computers`.
Each row has `computer_id`, `online: true`, and `name` when supplied by the
Relay. Each call reads the Relay's current connected-machine directory. An
empty directory returns `computers: []`. Relay failure or rejected
administrator authentication returns a tool error. Router, revoked bindings,
and credentials for a different binding cannot use the session.


Router can read source Messages and routing rounds. Topic reads follow its
routing associations even when several Topics subscribe to the Thread. Issue
Sessions can read Messages listed in their Issue materials. In-scope callers can
read Internal Events addressed to their binding. Cursor scope includes the role
and the filters. An unavailable scoped record returns `not_found`.

## Atomic RouteDecision

```json
{
  "operationId": "router-decision-17",
  "messageIds": ["mass-m1", "mass-m2"],
  "rounds": {"mass-m1": 1, "mass-m2": 2},
  "kind": "route",
  "reason": "Two explicit independent requests",
  "targets": [
    {"create": {"title": "First request", "workspace": "/absolute/existing/workspace"}, "messageIds": ["mass-m1"]},
    {"topicId": "mass-t42", "messageIds": ["mass-m2"]}
  ]
}
```

Each target requires exactly one `topicId` or `create` and a nonempty subset
of the requested Messages. The Router can select multiple Topics per Message.
Core checks the current routing round, which is derived from return requests.
A new selection requires pending routing. An identical active Message/Topic
pair reuses its `routed_message` event. New Topic creation, preparation,
Thread subscription, Message routing state and event registration commit
in one transaction. Success returns the resolved Topic IDs and each target's
`eventIds` map keyed by Message ID. Reuse `operationId` when retrying an
identical route, including Topic creation.

`kind: ignore` requires a reason and no targets. Core sets `routing_state`
to `ignored` when no target is active. If an active target remains, the
state is `routed`.

## Declining messages and terminal Topics

A Topic that declines a Message calls `decline_message` with `{event_id,reason}`. The ID identifies
one `routed_message` addressed to the calling Topic. Core atomically records
a `route_request` to Router with the Message reference, original event
reference and reason. An unconfirmed original becomes `superseded`. A
confirmed original retains `sent` and the return is visible through its
request. Retrying by the same event ID returns the original request.
Other targets and Thread subscriptions continue to apply. The Router can
explicitly select the same Topic again.

Router can include `routing` on `get_message` for its routing state and
relations. The Internal Events resource exposes the saved routing deliveries.

Subscription selection includes completed/canceled Topics. Receiving, preparing
or waking a Topic preserves its business status. Use `update_topic` with the `complete` transition to record acceptance. Routing keeps Issue ownership within its original Topic.

## Issue, SessionBinding, Report and acceptance

Core resource IDs stay fixed after creation, including when an Issue or Topic
reopens. Treat SessionBinding IDs as opaque. A Report has its own ID and references
its Topic notification with `eventId`.

All changes require an `operationId`. Creation tools such as `create_issue`
and `create_scheduled_task` use it within the authenticated SessionBinding to
identify the same resource on an identical retry. Reusing a creation key
with different parameters returns `conflict`.

Revision-guarded writes check the current revision and business state on every
attempt. A stale `expectedRevision` returns `conflict`, even when the operation
ID matches an earlier successful request. Reusing the operation ID with the
current revision can apply another change. After a lost response, read the
current resource and any associated internal event before submitting another
mutation.

### Topic tools

Call `get_report` with both `issueId` and `reportId` to read a Report. The
Topic must own the Issue, and the Report must belong to that Issue. An
unmatched pair or an Issue outside the Topic returns `not_found`. To read
the Issue's Report history in submission order, call `get_issue` with
`issueId` and `include: ["reports"]`.

For tool arguments, use [role MCP discovery](#role-mcp-and-source-scope). A
new Topic uses `create.goal` or falls back to the description or title.
An Issue inherits the Topic workspace unless the request supplies an existing
absolute path. Message materials must belong to the Topic's reception history.
A stale `expectedRevision` returns `conflict` with `resource` and `currentRevision`.

Topic Session instructions and `get_topic(include: ["executionTemplates"])`
list each template's `name` and `description`. An omitted description appears
as an empty string. `create_issue` requires the template name in `template`,
including when `default` is the only template. A missing, blank, or unlisted
name returns `invalid_argument`.

Core saves the template name and its execution profile in the Issue.
`start_issue` can select a different template by name before it creates a new
SessionBinding. Omitting `template` reuses the saved profile, even if the
template changed or was removed. Issue reads include the saved `template`
and `executionProfile: {runtimeRef, model, effort?}`. An
identical create retry returns the original Issue identity and, for
`start: true`, its initial SessionBinding.

`start: true` uses the same scheduling transaction as `start_issue`. Core
saves the Issue's profile and `currentSessionBindingId`, creates the
SessionBinding and registers an `issue_session_started` event in one
transaction. `start_issue` also resolves any supplied blockers in that
transaction. Another start with a current SessionBinding returns `conflict`.
Each SessionBinding retains its starting goal revision, Runtime, model and
effort. The Session Binding detail includes the `startup` event state.

Topic verifies the result and records acceptance with a reason and evidence.
Core saves the author and timestamp. Topic completion also requires all Issues
to be terminal. Topic cancellation requests stops for its Sessions and cancels
its nonterminal Issues. A reopened Issue requires an explicit start.

### Goal, blockers and Issue Session inputs

`expectedRevision` compares with `issue.revision`. `goalRevision` starts at 1
and advances only when the goal text changes. The Issue revision also tracks
changes to blockers, materials and lifecycle state.

An `add` entry is `{kind:"human",reason}` or
`{kind:"dependency",reason,dependencyIssueId}`. Dependency targets must exist
in the same Topic, and the edit must preserve acyclic dependencies.
Each `resolve` entry is `{blockerId,reason,messageId?}`. Core validates the
current Issue and open blocker IDs and retains the basis in `resolvedBlockers`.
An associated Message can serve as the basis and becomes Issue material.
Any remaining blocker keeps the Issue blocked. On the final resolution, the
Topic chooses `pending` or `active`. Pending retires the current SessionBinding
so the Topic can arrange a later start. Active requires a current SessionBinding.
To continue the active Issue in the same Session, call `update_issue` with
`sessionInput` in the same operation or in a later update.

Use `mode: "context_supplement"` with structured `content` or a material to send background
to the current Issue Session via Inject. Use `mode: "continue"` on an active Issue
with all blockers resolved to send `issue_session_update` via StartOrSteer.
Include `sessionInput.mode: "continue"` in a goal or blocker edit to send a
work update. Core rechecks the target SessionBinding, goal revision and blockers
before admitting that update. The receipt field `notificationEventId` holds
the stable internal event ID.

When an Issue completes, cancels or reopens, Core can register an
`issue.dependency_changed` fact in a `context_supplement` for its Topic.
The Topic reads current dependencies and decides whether and how to proceed.

Issue detail includes the most recent explicit goal notification in
`latestRequirementsNotification`, with event status and goal version.
An Issue with a current SessionBinding also has a read-only MASS `issueSession` observation,
including observation time or an unknown-state reason.

### Issue Session tools

Call `tools/list` for the Issue Session tool schemas. `get_issue` resolves the
bound Issue. `get_message` returns the complete `content` array for a Message
in the Issue's materials. Use `submit_report` with the `goalRevision` used
during work.

Report kinds are `progress`, `ready`, `blocked` and `failed`. The Issue Session
supplies the goal revision it used. Core records the authenticated
`sessionBindingId` as the source.

The Report is appended to `issue.reports` in the same transaction as its
Topic notification. Current Reports register `report_submitted` with a
reference to the Issue and Report. A Report is current when its binding and
goal revision match the current Issue and it was submitted before the binding
retired. A Report from a retired binding uses its saved goal revision bounds
and is marked `historical`. Both historical Reports and Reports for a prior
goal revision send `context_supplement`. Core computes `current` at read time
for single Reports and for Reports in an Issue's history.
Topic owns acceptance.

### Issue Session observation and report reminder

Core opens a live Session subscription before dispatching an Issue Session
StartOrSteer. Both Codex and Claude use the unified `session.state_update`
event. A transition to `idle` after activity in the dispatch window qualifies
once the input receipt confirms delivery. A receipt for steering existing
work can use that work's subsequent transition to `idle`. Events that arrive
before the receipt stay buffered. Subscription replay and initial or stale
idle observations do not qualify. A newer admitted prompt supersedes the
prior observation.

Core settles the input as `sent` from the receipt. Without a live subscription,
`workObservation` records `delivered` and an observation gap. An interruption
during live observation changes the state to `unknown`. Core restart marks
unfinished observation as `core_observation_interrupted`. A newly accepted
input can establish fresh observation.

When the current goal has no Report from the current SessionBinding, the
observed `idle` and one `report_reminder` commit together. It targets the same
SessionBinding and
asks for a Report about existing work. The Issue Session can use the event ID
as its Report operation ID. The marker stays set after delivery, supersession
or replay. A current Report supersedes an unconfirmed reminder in the same
transaction. Core rechecks the SessionBinding and current Report eligibility
before dispatch. A retry preserves the event ID.

SessionBinding detail projects `workObservation` with the binding and Session
identities, attempt ID, optional diagnostic work reference, continuity, and
the observed idle under `end` or the observation gap. They also project `reminderScheduled`,
`reminderEligibility` and `reminder` with its event status when scheduled.
Superagent Web links to the event and separately shows Issue, Topic and stop status.

### Retirement and stop observation

Issue completion and cancellation supersede pending Issue Session input and revoke
the current SessionBinding in the business transaction. Cancellation also
persists a stop request on the retired binding. Completion requests a
stop when it finds admitted input. A late acceptance leaves an internal
delivery that was already superseded in that state. Topic cancellation performs these changes for each
unfinished Issue, retires the Topic binding and requests a stop for it. Existing
acceptance evidence, reports, workspaces and Session history remain accessible.
Cancellation does not undo external effects.

Core serializes stop with the binding's current dispatch, verifies the original
MASS Session identity and uses public `session.cancel`. SessionBinding details
show `stop.status` (`requested`, `dispatching`, `observed`, `blocked` or
`unknown`), request and observation times, receipt/error, Session observation
and any gap. Stop control is scheduled ahead of the binding's next input and
does not wait for the input aggregation window. An interrupted in-flight stop
remains unknown across restart. The stop observer records Session state
separately from the Issue Session's input observation. If Core observed the
Issue Session's latest work end before the stop request and cancel returns
`noActiveWork`, `stop.workState` is `already_ended`. Other cancel acknowledgments,
idle events, and EOF leave the work state unknown. A verified resource release
appears as `close` on the retired SessionBinding with its method, time, and
massd resource version.

Reopening preserves historical acceptance and blocker records. An Issue moves
to pending or stays blocked by open blockers. A later explicit start creates
a fresh SessionBinding and credential after Core verifies that prior
preparation never began or that the original native owner was released.
When the previous Session was verified reusable, Core can reuse it only with
the same workspace, Runtime, model, effort and namespace.
A canceled Topic still accepts new Messages through its subscriptions.
Messages wait durably while the Topic has no current Session. After settlement,
they reach the next Topic generation with the same IDs. The Topic stays
canceled until that owner explicitly reopens it with `update_topic`.

## Internal event dispatch

Core sends the ordered `events` JSON as the first text block of Session
`Input.Content`. Read `kind` to select the action. Deduplicate by `event_id`.
An event's `messageContent` lists the `messageId` and `blockCount` for each
attached Message. The blocks after the header follow event order and then
`messageContent` order. Each block retains its Prompt content type. A Message
that exceeds the budget keeps its reference. `get_message` returns its full
`content` array.

For a Router `route_request`, use the Message ID from `refs`. Pass the current
round in `route_messages.rounds`. After a stale round error or when the event
contains only a reference, use `get_message` with `include: ["routing"]`.

```json
{"events":[{"event_id":"evt_router","kind":"route_request","refs":[{"kind":"trigger_message","id":"mass-m1"}],"messageContent":[{"messageId":"mass-m1","blockCount":2}],"threadId":"opaque/42","routing":{"round":1,"state":"pending"}}]}
```

For a Topic `routed_message`, Core may inline short content, matched quoted
answers, and associated Issue context. Use `get_message` to read a referenced
Message, its source facts, and any available quote association. When handling
`report_submitted`, check whether the Report is current and verify its evidence
against the current Issue goal. Pass the Report reference's `issue_id` as
`issueId` and its `id` as `reportId` to `get_report`. Compare the reference's
`goal_revision` with the current goal revision from `get_issue`.

Issue Session startup and update events can include the current Issue
snapshot, with goal, `goalRevision`, blockers, and material references.
`messageContent` identifies any attached blocks. A `context_supplement`
attaches only material Messages linked to that event. These events share the
same content budget. Use `get_issue` for current Issue state and `get_message`
for referenced material. If `truncated` is true, use
`get_internal_event` with `event_id` to read the complete Agent view. See the
[role instructions](pkg/core/execution.go) for the actions associated with
individual event kinds. Pass `event_id` as `triggerEventId` on supported
mutations that respond to an event.

Batches of `context_supplement` use `session.inject`. A batch containing any
other kind uses `session.prompt`. Core records `sent` after it confirms input
acceptance, and may redeliver an unsettled event with the original ID. Core
records input acceptance separately from work completion. See
[ADR 0002](docs/adr/0002-settle-session-input-with-evidence.md).

### Operator reconciliation

Use the admin token from `<dataDir>/credentials/admin.token`. Inspection uses
`GET /apis/core/v1/session-bindings/{bindingId}/runtime-evidence` to read the saved
binding, its stop evidence, and a live identity-checked massd snapshot. Submit
recovery with `POST /apis/core/v1/session-bindings/{bindingId}/recoveries`. The path
selects the binding. Both require the admin token and a direct Core
connection from a non-browser client.

```sh
superagent inspect-session-binding SESSION_BINDING_ID --config /absolute/run/core.yaml
superagent recover-input SESSION_BINDING_ID --config /absolute/run/core.yaml \
  --operation-id incident-123 \
  --mode retry --reconciliation 'Compared original native trace and affected work' \
  --accept-possible-duplicate
```

For a remote Core, pass `--endpoint` and `--operator-token-file`.
For a local listener configured with port zero, pass the ready record's
`endpoint` with `--endpoint`.

`retry` targets a current blocked Router, Topic or Issue Session binding. The operator
records facts checked and accepts the possibility of duplication. Core
checks the persisted Session identity/spec through massd. It closes an
applied online owner and verifies offline readback before resuming. A Session
already offline or unknown uses public resume on the same authority, without
recording a close. If the previous native owner was unconfirmed, that gap
survives same-authority recovery and fences any subsequent replacement. Core
reschedules unknown input after reconciliation on the same authority.
Input still uses normal massd admission. The recovery
record retains the operator note and observed resource versions. Seeing
idle alone is insufficient.

`settle` releases a retired Issue Session or Topic binding. For an Issue Session, the next
explicit start creates the next SessionBinding. For a Topic, settlement prepares its
next owner so queued source Messages can reach it. Core prefers reusing an
identity-checked local Claude Session on macOS/Linux after its online native
process has closed and massd verifies the same resource offline. Before
resuming, Core atomically publishes the next generation credential at the
same file path. massd reads it when it opens the same native Session. Preparation retries ambiguous resume outcomes against
the original Session.

During normal Issue Session dispatch, Core resumes the same Session and retries
pending input. Sent events stay settled. If massd records
`session_recovery_missing` after verifying release of the original control
and settling the failed resume, Core retires that SessionBinding and starts a fresh Issue Session when the
Issue can continue. The new Issue Session receives
`issue_session_started` in the same workspace. It uses the Issue and materials in the
event when available and calls `get_issue` if it needs current Issue
facts. An opening or unreachable Session stays pending while
Core reconciles the original identity.

`replace` requests a fresh Session after verified release. A current Issue Session
replacement retires the old SessionBinding and schedules a fresh Issue Session.
A retired Issue Session replacement records the release policy for its next explicit
start. Router and Topic replacement retain valid unsubmitted facts with their
stable IDs, apply current event eligibility and enqueue a recovery notification.
A canceled Topic receives that recovery notification as context. Sent
internal events keep their original ID and timestamp.

Codex Session close releases the SDK attachment to its shared app server.
To settle or replace its authority, pass `--stop-runtime` after inspecting the
target. This stops the shared local Runtime and interrupts its other Sessions.
Core checks resolved ownership, the completed Runtime stop and resource readback
before accepting the release. A restart-time unknown owner or an unconfirmed
close stays blocked. The same settled stop can account for additional retired
bindings whose saved Runtime instance and offline Session readback match. Each
verified binding gets its own release evidence. Session status alone cannot determine a particular turn's
outcome or account for tools outside the locally owned Runtime.

When a saved role MCP URL, CUA transport, or local tool restriction differs
from the current policy, a binding with an existing Session blocks with
`remote_computer_configuration_changed`. Inspect the affected binding and
use `replace` after settling any uncertain input. Core uses the original spec
to verify the old Session before releasing it.

```sh
superagent recover-input SESSION_BINDING_ID --config /absolute/run/core.yaml \
  --operation-id migrate-role-mcp \
  --mode replace --reconciliation 'Checked original Session ownership and affected input' \
  --accept-possible-duplicate
```

Core records the operation before issuing lifecycle calls. A pending recovery
holds the current binding in `recovering`. Inspect the binding for its latest recovery or retry with the same
arguments. The latest completed recovery returns its saved result on replay.

## Scheduled tasks

A `ScheduledTask` generates a Trigger Message at each planned time. Core
stores the task's `content` as the same ordered content blocks accepted by
Trigger Message submission. Core gives the task a stable Thread and stores
one Trigger Message and its initial Internal Event per activation. The
Trigger Message source is `core:scheduled-task`.

### Schedule and state

| Type | Example | Meaning |
| --- | --- | --- |
| `once` | `{"type":"once","runAt":"2030-01-01T09:00:00+08:00"}` | Run once at an RFC3339 instant with a zone offset. |
| `interval` | `{"type":"interval","every":"30m"}` | Run after each fixed Go duration from activation of the rule. |
| `daily` | `{"type":"daily","times":["09:00","18:00"],"timezone":"Asia/Shanghai"}` | Run at the selected local times. |
| `weekly` | `{"type":"weekly","weekdays":["mon","fri"],"times":["09:00"],"timezone":"Asia/Shanghai"}` | Run on the selected weekdays. |
| `monthly` | `{"type":"monthly","days":[1,-1],"times":["09:00"],"timezone":"Asia/Shanghai"}` | Run on the selected dates. Negative dates count back from month end. Dates absent from a month are skipped. |
| `cron` | `{"type":"cron","expression":"0 9 * * 1-5","timezone":"Asia/Shanghai"}` | Run on the five-field cron rule. If both the day-of-month and weekday fields are restricted, either may match. |

Calendar rules accept a positive `every` count of days, weeks or months and
default to `1`. They count periods from the activation of the rule, with weeks
starting on Monday. Calendar and cron rules use explicit IANA time zones. Core
skips missing wall-clock times during daylight saving changes and uses the
first occurrence of a repeated wall-clock time. A valid past `once.runAt`
is eligible on the next scan when created while Core is online.

`active` tasks have a `nextRunAt`. Pausing a task clears `nextRunAt`, and
resuming it selects the next valid time. On restart or resume, Core skips
elapsed times. A one-time task reaches `completed` when its scheduled time is
accepted or skipped, or when its Topic lifecycle closes. `completed` describes
scheduling. Follow the Message's Internal Event for delivery evidence.

### Topic MCP

Use `create_scheduled_task`, `get_scheduled_task`, `update_scheduled_task`,
and `delete_scheduled_task`. Call `tools/list` for their schemas. Use
`get_topic` with `include: ["scheduledTasks"]` to list task definitions.

Core derives `{type:"topic",id}` in `owner` from the Topic binding. Topic
reads and mutations are scoped to this owner. Use `expectedRevision` for
updates and deletion. To pause or resume, update `status` to `paused` or
`active`. Changing only `content` keeps the existing schedule. A currently
active lifecycle can delete its Topic's task from an earlier lifecycle.

An active Topic receives its task's Message through `routed_message` and
StartOrSteer. When the event carries a reference, use the existing
`get_message` tool for the content blocks. Closing the Topic settles its
tasks and supersedes unconfirmed delivery events for that lifecycle.

### Operator HTTP and CLI

Connect directly to Core and send the configured Operator Bearer.
An Operator can create and manage tasks with an omitted `owner`, read all
task definitions and histories, and trigger an active task immediately.
Independent task messages route to a sole active subscriber or to the Router.

| Method and path | Input or behavior |
| --- | --- |
| `GET` or `HEAD /apis/core/v1/scheduled-tasks` | List task definitions. Filter by `ownerType=topic` with `ownerId`. |
| `POST /apis/core/v1/scheduled-tasks` | Create a task with `operationId`, `schedule`, and `content`. |
| `GET` or `HEAD /apis/core/v1/scheduled-tasks/{scheduledTaskId}` | Read a task definition. |
| `PATCH /apis/core/v1/scheduled-tasks/{scheduledTaskId}` | Supply `expectedRevision` and one or more of `schedule`, `content`, or `status`. |
| `DELETE /apis/core/v1/scheduled-tasks/{scheduledTaskId}?expectedRevision=1` | Delete an independent task definition. |
| `POST /apis/core/v1/scheduled-tasks/{scheduledTaskId}/trigger` | Supply `operationId`. Return a Trigger Message acceptance receipt. |
| `GET` or `HEAD /apis/core/v1/scheduled-tasks/{scheduledTaskId}/trigger-messages` | List a task's messages, including for a deleted task. An unknown task ID returns `404`. |
| `GET` or `HEAD /apis/core/v1/trigger-messages?scheduledTaskId=…` | Filter the default Trigger Message list by task. |
| `GET` or `HEAD /apis/core/v1/trigger-messages?source=core:scheduled-task` | Filter the default list by exact source. Combine with `scheduledTaskId` to narrow it. |

A manual trigger leaves the planned time intact and replays the same receipt
for the same task and `operationId`. Trigger Message history returns the
content and task ID captured at acceptance. Use `eventId` to inspect the
Internal Event. The Web shows normal messages and delivery records, with task
counts by state in its status summary.

Pass the local Core or Compose YAML with `--config` to `superagent scheduled-tasks`.
For remote calls, pass `--endpoint` and `--operator-token-file`.
Use `list`, `get TASK_ID`, `trigger-messages TASK_ID`, or
`trigger TASK_ID --operation-id OPERATION_ID`.

## Pull request registration and subscriptions

Use `pullRequests.add` in `update_topic` for a Topic association or in
`update_issue` for an Issue association. The Issue Agent can register a PR for
its bound Issue before submitting its Report. Core checks current ownership
before writing or reusing the association.

Core saves the canonical URL in the Topic's `pullRequests` and, when scoped
to an Issue, in that Issue's `pullRequests`. The PR links, Thread, and Topic
subscription share a transaction. A link returns
`id`, `canonicalUrl`, `threadId`, `topicId`, `subscriptionId` and
`createdAt`. Issue links also carry `issueId` and the initiating
`sessionBindingId` if an Issue Session registered that link. Registration reuses the link for the same canonical URL and Topic or Issue,
including across Issue Session generations. Multiple Issues can share one parent Topic–Thread
subscription. Each further Topic has its own subscription.

Each entry in `pullRequests.add` is the final, absolute HTTP(S) PR URL without
embedded credentials. Core validates the URL and uses the supplied string
verbatim as both `canonicalUrl` and `threadId`. The caller must normalize the
URL to the same Thread ID used by the Trigger for that PR.

For public GitHub, use `https://github.com/{owner}/{repo}/pull/{number}` with
lowercase owner and repository and a positive decimal number without leading
zeros. Submit the PR page URL without a trailing slash, port, query, fragment,
or comment permalink. For other platforms, follow the corresponding Trigger's
normalization rules.

Admission after one
subscription routes directly to its Topic. Admission with zero or multiple
subscriptions targets Router. When a Message arrived earlier, registration
reuses its Thread and any existing Topic subscription. The earlier routing
history stays as recorded. PR registration does not scan Reports. Source
updates leave Issue and Topic states under explicit business control, and
cancellation leaves the PR and subscription in place. The integration covers
the source contract using synthetic Messages.

## Message replies

`send_reply` atomically creates one pending Outbox item. Use the same
`operationId` and parameters to retrieve the same item with its current state.
Use `get_message` with `include: ["replies"]` to read authorized replies.
A successful queue receipt confirms local persistence.

Call `tools/list` for the `send_reply` content schema. The content type can be
`markdown` or `options`.

Router may give one explicit `messageId` or the distinct `messageIds` of its
current routing input. Topic may give an explicit associated Message or omit
the target to use its oldest associated Message. Core orders the candidates by
its own `receivedAt` then the stable SQLite acceptance sequence. It checks the
chosen Message's reply target after selection. No match, missing reply target or
an out-of-scope target returns an error. Issue Session has no reply capability.

An Outbox item carries `id`, `messageId`, `content` and `status`, with optional
`receipt` and `blockerRef`. The status is `pending`, `sent` or `failed`.
A Topic can set `blockerRef: {issueId, blockerId}` for one open human blocker
in its own Issue. Router replies cannot set this field.

### Quoted answers

`inReplyToOutboxId` records the adapter's match at
admission. Topic `get_message` on an associated Message can return
`quotedReply: {outboxId, blockerRef?}`. The Topic Session receives the related
blocker context while the blocker remains open and belongs to that Topic.

A match identifies the original blocker. The Topic reads the current Issue
and decides whether the answer is sufficient. With no match, the Topic
evaluates which questions the user has clearly answered and requests
clarification when needed. Unanswered blockers stay open. Pass the reply
Message ID as the basis in `update_issue.blockers.resolve`. Core rejects a
matched quoted Message as the basis for any other blocker, including a
replacement blocker for the same question. To explicitly continue the current
Issue Session after resolving the last blocker, set `blockers.unblockedStatus` to
`"active"` and `sessionInput.mode` to `"continue"`. The resolution and `issue_session_update` commit together.

## Trigger Outbox

Core resolves the Source, Account ID, and reply target from the original
Message and queues the reply. Run one active sender for each Source and
Account pair. Stop the sender before starting a replacement.

Delivery reads and result writes require the shared Trigger token,
`X-Superagent-Source`, and `X-Superagent-Account-Id`. The token authenticates
the Trigger and the two headers select the queue. An item ID outside the
declared Source and Account returns `not_found`.

| Method and path | Result |
| --- | --- |
| GET `/apis/core/v1/outbox-messages?view=delivery` | A page of eligible replies ordered by insertion. Pass optional `limit` (default 50, max 200) and `cursor`. Pull is read-only. |
| GET `/apis/core/v1/outbox-messages/{outboxId}?view=delivery` | One reply in the account, including terminal states. |
| PATCH `/apis/core/v1/outbox-messages/{outboxId}` | Update one reply and return its committed {id, status, receipt?}. |

Delivery reads include `source`, `accountId` and the original Message's
`replyTarget`.
Query results include pending replies with and without known tasks.
Failed replies with an elapsed `receipt.retryAt` are eligible for retry.

Result writes take the item ID from the path. Send `Content-Type: application/json`
with `expected: {status, receipt?}` from the read, and `outcome`.

| Outcome | Additional fields and behavior |
| --- | --- |
| `pending` | Save `taskId` before querying. Subsequent pulls can query the same native task. |
| `sent` | Preserve the current task ID when present. Adapters preserve native delivery identifiers in their own state. |
| `retryable_failure` | Save `errorCode` and schedule retry after 60 seconds. |
| `permanent_failure` | Save `errorCode` and notify the author through Core event dispatch. |
| `unknown` | Save `errorCode`, mark the receipt uncertain, and schedule retry after 60 seconds. Use when the send result is unknown and its task cannot be queried. |

Final results for a recorded pending task include that task's ID. Temporary
query failures leave this task pending. Retry the identical result write until
Core acknowledges it. Core applies the update only to the expected state and
returns the saved result for an identical replay. Stale updates with a
different result return `conflict`. The receipt can retain `uncertain` across
retries when a previous send could have succeeded. After process loss before
any task or success was saved, a replacement can send the same Outbox row
again using the same channel idempotency key.

### Reply history

The default Outbox history view shows pending, failed and sent replies by
`messageId` or `threadId`.
The author can request reply history for one Message via `get_message`. Details show
the original Message, any blocker reference and available channel receipt.

## DWS outbound echoes

The DWS adapter records native send evidence and matches native echoes and
quotes before admission. Inspect and reconcile that evidence with the
[DWS Trigger commands](triggers/README.md#recover-dws-intake-and-replies). Core records
the adapter's `inReplyToOutboxId` for an admitted quoted answer.
