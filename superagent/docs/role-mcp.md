# Superagent Role MCP and Orchestration

This reference covers Core's Session preparation, Role MCP (`/apis/mcp/core_tools`),
CUA MCP (`/apis/mcp/cua`) integration boundaries, routing and Ticket orchestration,
Internal Event dispatch, Trigger Outbox delivery, and DWS outbound echoes.

- HTTP intake, trusted resource reads, telemetry queries, Operator reconciliation,
  and scheduled task HTTP endpoints: [Core v1 API](../API.md) and [OpenAPI](../openapi.json)
- Startup, default role runtimes, CUA Relay/target deployment, and CLI commands:
  [Superagent deployment guide](../README.md)
- CUA MCP tool parameters and desktop/PTY workflows: [CUA tool reference](../../extensions/cua/README.md)
- MASS Runtime and Session operations: [MASS JSON-RPC contract](../../harness/bindings/jsonrpc.md)

## Session configuration and preparation

See [the Core configuration example](../config.example.yaml) for Session profiles
and Ticket templates, [Start Core](../README.md#start-core) for default role
runtimes and Router workspace creation, [Running MASS inside Core](../README.md#running-mass-inside-core)
for data ownership, and the [WebSocket binding](../../harness/bindings/websocket.md)
for the optional host mount and token boundary.

Core validates Runtime availability when it prepares a Session. Issue selects a
Ticket template by its unique `name` in `sessions.ticket.templates`. Each template
specifies a `runtimeRef` and can specify `model`, `effort`, and `description`.
Core sends the configured execution values to MASS; an omitted `model` or
`effort` leaves that setting to the Agent.

New and replacement Router, Issue, and Ticket Sessions use
`config.permissionPreset: fullAccess` and `tools.elicitation: false`.
This tool option overrides the Runtime default for built-in Agent questions.
The SDK handles MCP form and URL elicitation through their own capabilities.
An existing Session keeps its saved spec when resumed or reused.
New Issue Sessions set `tools.disableSubagents` by default. Router retains native
delegation and Ticket uses the template's execution settings. Router and Issue
can ask the sender for clarification through the Outbox. Ticket requests help
with `reply_issue` and Issue coordinates the response.

`sessions.namespace` is a DNS label of at most 24 bytes. The Router is unique
per Core store in `<namespace>-router/router-g1`. Each Issue uses a stable
namespace derived from its ID with Session `issue-g1`, and each Ticket Session
uses its Issue namespace with `ticket-<ticketId>-g<generation>`. Configure distinct
execution namespaces for Core stores that share one `massd`. Each binding stores
its selected Runtime, model, optional effort, workspace, and preparation
parameters. Core reads custom templates and descriptions from the startup YAML.
On restart, compatible execution configuration preserves binding identities; a
changed Router profile fails startup with `failed_precondition`. Existing Issue
generation specs stay fixed, while newly created Issue bindings use the current
Issue profile.

Core prepares a binding before submitting business input: it queries MASS by
fixed namespace and name, creates the Session without initial business input if
needed, and resolves the same name again if a create response is lost. Core
compares the saved Session spec, resource UID, and native Session identity
before reuse. Conflicts block the existing binding. Offline matches resume
without business input. On restart, Core reconciles existing bindings before
resuming dispatch.

An Issue Session uses the Issue title. A Ticket Session uses its own Ticket
title. Core sets the `session.title` annotation when it creates the Session.
Core reconciles the annotation during normal preparation or recovery and after
a title change commits for a ready binding. Renaming an Issue does not rename
its Ticket Sessions. A rename does not start an unstarted Ticket, wake an offline
Session, or change the Session identity or saved spec.

Title sync does not determine the outcome of a work-item update or Session
preparation. MASS saves the annotation even if the Runtime cannot set a native
title. Core does not retry an unconfirmed native title write.

## Role MCP and source scope

The `superagent` MCP accepts Streamable HTTP at `/apis/mcp/core_tools`. Router,
Issue, and Ticket bindings send JSON-RPC 2.0 messages via `POST` with
`Authorization: Bearer TOKEN`. Core authenticates each request against its
binding: `tools/list` advertises that binding's tools and `tools/call` enforces
its permissions. Revocation ends tool discovery and execution. Core can acknowledge
a repeated `cancel_issue` from the retired Issue binding using the saved
operation. Channel tokens cannot authenticate as role bindings.

Clients send `Content-Type: application/json` and
`Accept: application/json, text/event-stream`. The request body limit is 1 MiB.
Core accepts only MCP `2026-07-28`. Clients can call `server/discover`,
`tools/list`, or `tools/call` without a handshake. Each request includes
`MCP-Protocol-Version: 2026-07-28`, a `Mcp-Method` header matching the JSON-RPC
method, and `params._meta` with `io.modelcontextprotocol/protocolVersion` set
to the same version and `io.modelcontextprotocol/clientCapabilities` set to
an object. For `tools/call`, `Mcp-Name` must match `params.name` after decoding
any MCP Base64 sentinel.

Core returns one JSON response per request. Missing required headers or
header and body mismatches return HTTP 400 with `HeaderMismatch`. A version
that Core does not support returns HTTP 400 with `UnsupportedProtocolVersionError`.
`GET` and `DELETE` return HTTP 405. Core ignores `Mcp-Session-Id` and
`Last-Event-ID` and does not issue an MCP session ID.

Successful tool results contain `structuredContent` and a text block with the
same JSON. Tool validation and business failures set `result.isError: true` and
include the Core error under `result.structuredContent.error`. JSON-RPC errors
cover malformed requests and capability violations. Unauthenticated requests
return HTTP 401.

`server/discover` returns binding metadata under `_meta["mass.dev/session-binding"]`
with `id`, `role`, `ownerId`, `generation`, and the applicable `issueId` and
`ticketId`. Discovery and tool lists have a private cache scope and a TTL
of zero. Core also sends `Cache-Control: no-store`.
Issue and Ticket Agents use `get_issue` and `get_ticket` for scoped
business state. External Message text, metadata, tool arguments, and
native-subagent suggestions cannot select permissions.

MASS-managed role Sessions connect to the applicable MCP endpoints. `externalURL`
optionally sets the Core origin for native Session clients (MASS requires HTTPS
for endpoints on another host). If a reverse proxy terminates TLS, forward both
MCP paths to Core and set the upstream `Host` to the local address receiving the
request. Core writes a private file containing the scoped bearer under
`dataDir/mcp-files` and passes its absolute path in
`headers[].valueFrom.fileKeyRef`. Run Core and `massd` on the same host under
the same OS account; for separate processes, set `massd.endpoint` to the
reachable RPC address. Without an explicit `externalURL`, use a fixed Core
listen port (a wildcard listener maps to `127.0.0.1` or `::1`). Keep persisted
MCP URLs and credential paths stable across restarts.

Call `tools/list` with the same bearer used to call tools. The server advertises
role-specific input schemas from [`roleTools`](../pkg/core/mcp_tools.go). Core
assembles role instructions from [`bindingSystemPrompt`](../pkg/core/execution.go).

All roles have `get_internal_event` and `list_internal_events`. The following
tools complete each role's set.

| Role | Additional tools |
| --- | --- |
| Router | `get_trigger_message`, `list_trigger_messages`, `list_issues`, `get_issue`, `route_trigger_messages`, `ignore_trigger_messages`, `reply_trigger_message` |
| Issue | `get_issue`, `retitle_issue`, `update_issue_summary`, `update_issue_block`, `complete_issue`, `cancel_issue`, `reopen_issue`, `get_trigger_message`, `list_trigger_messages`, `decline_trigger_message`, `reply_trigger_message`, `unsubscribe_thread`, `register_pull_requests`, `create_ticket`, `get_ticket`, `list_tickets`, `send_to_ticket`, `supplement_ticket`, `block_ticket`, `complete_ticket`, `cancel_ticket`, `reopen_ticket`, `create_scheduled_task`, `get_scheduled_task`, `update_scheduled_task`, `delete_scheduled_task` |
| Ticket | `get_ticket`, `get_trigger_message`, `reply_issue`, `register_pull_requests` |

Router can read source Messages. Each Issue reads its own Message history.
Only Trigger Message references granted by Issue in work or supplements allow
Ticket to read the original. A reply cannot grant additional access.

### CUA MCP

When CUA is enabled, `/apis/mcp/cua` accepts the same stateless MCP `2026-07-28`
requests as [Role MCP](#role-mcp-and-source-scope). Each `POST` needs the bearer for an Issue or
Ticket binding that has not been revoked. Core rejects `GET`, `DELETE`, and
`initialize`. It ignores `Mcp-Session-Id` and `Last-Event-ID`.

A PTY handle belongs to the binding that started it. The same binding can use
the handle on a new HTTP connection. Core closes the binding's PTYs after 30
minutes without an in-flight PTY operation, on binding revocation, or on orderly
shutdown. Discovery, tool listing, desktop calls, and short commands do not
keep PTYs active. Canceling one request does not close the PTY. If Core cannot
confirm cleanup, it records the failure and does not replace the binding's PTY
state.

`list_computers` reads the Relay's current connected-machine directory. The
`structuredContent.computers` value is `[]` when no computers are connected. Relay
failure or rejected administrator authentication returns a tool error. For CUA
tool usage, see the
[CUA tool reference](../../extensions/cua/README.md). For Relay, target, and
Core setup, see [Enable a remote computer](../README.md#enable-a-remote-computer).

## Routing a Message

For `direct` Threads Core delivers to every subscriber. With no subscriber,
or with policy `router`, Router selects targets. Issue-owned scheduled Messages
go to their owner. Router can route multiple Messages atomically. Pass the
current `route_request` event ID for each Message, for example

```json
{"operationId":"route-1","messageIds":["mass-m1"],"requestEventIds":{"mass-m1":"evt_request"},"reason":"New request","targets":[{"messageIds":["mass-m1"],"create":{"title":"Verify the release","workspace":"/work/release"}}]}
```

To use an existing Issue, replace `create` with `issueId`. To ignore the
Messages, call `ignore_trigger_messages` with the same request fields except
`targets`. Reuse the original operation and arguments for retries. Refresh
stale request IDs with `get_trigger_message` and `include: ["routing"]`.

Success subscribes each target to the Thread. Issue can check its current
subscription with `include: ["thread"]` on any visible Message. Calling
`unsubscribe_thread` stops future subscription delivery. An Issue can decline
its own reception by passing `event_id` and `reason` to `decline_trigger_message`.
Router then selects additional targets, excluding earlier recipients.

## Issue and Ticket lifecycle

One Issue tracks the entire user request. Check the original Messages for the
requested outcome and who authorized which actions. Ask promptly if the goal
is unclear. Otherwise advance the authorized work. Answer consultations
directly. For engineering work, inspect `get_issue` with
`include: ["executionTemplates"]`, choose templates by description and assign
independent verification to another Ticket.

Use `retitle_issue` to change the title. `update_issue_summary` replaces the
structured summary in full, with `null` clearing it. Use the current revision
from `get_issue` as `expectedRevision` for lifecycle changes.

### Waiting for a decision

When progress requires an external decision, use `reply_trigger_message` on the
original Thread. Explain what is complete, what needs a decision and what you
will do next. Check `get_trigger_message` with `include: ["replies"]` for
delivery. A pending reply is queued. On `outbox_failed`, inspect the
[channel receipt](#trigger-outbox) before retrying.

Call `update_issue_block` on the bound active or blocked Issue. A structured
`reason` sets or replaces `statusContent` and records `issue_blocked`. Include
the original Message ID so a later turn can recover the question.

```json
{"operationId":"ask-scope","expectedRevision":3,"reason":{"type":"markdown","data":{"text":"Review passed. Waiting for rollout scope from mass-m1."}}}
```

A blocked Issue keeps its subscriptions, Tickets and schedules. Continue
independent authorized work. When only waiting for a Ticket reply or Trigger
notification, end the turn without polling or marking a routine wait as blocked.

On new input or binding recovery, read the current Issue and revision. Messages
and notifications preserve the block. Leave unrelated updates alone and avoid
repeating the question. For a partial answer, replace the reason with the
remaining question. Once resolved, send an explicit `null` to return to
`active`, clear the reason and record `issue_unblocked`. Reuse valid results.

```json
{"operationId":"scope-confirmed","expectedRevision":4,"reason":null}
```

### Finishing an Issue

When all Tickets are terminal, check the evidence against the latest requested
outcome. A reviewed design satisfies a design-only request. If the user wants
the full change and implementation still needs authorization, ask and record
the block. Once the evidence covers the request, reply and call
`complete_issue` with conclusion `content` and evidence `refs`. An active or
blocked Issue can finish directly. `cancel_issue` records a reason and cancels
unfinished Tickets. Both actions close associated schedules.

Terminal Issues can receive, answer and decline Messages. Use `reopen_issue`
only to resume work on a completed or canceled Issue. It returns to `active`
and clears `statusContent` while retaining prior events.

### Work and acceptance

1. `create_ticket` takes `operationId`, `title` and `template`, with optional
   `workspace`. Omit `content` for a pending Ticket or provide it to start.
2. `send_to_ticket` starts, continues or steers work and clears the Ticket's block.
   `supplement_ticket` supplies context independently of work and reminders.
   For example, grant access to two Messages and request the second original
   alongside the instruction.

   ```json
   {"operationId":"start-1","ticketId":"mass-i1-t1","expectedRevision":1,"content":{"type":"markdown","data":{"text":"Verify the release and share the commit and checks."}},"refs":[{"kind":"trigger_message","id":"mass-m1"},{"kind":"trigger_message","id":"mass-m2","inline":true}]}
   ```

3. Ticket calls `reply_issue` with structured `content` and optional `refs`.
   Include an `operationId` and reuse it on retry. The receipt identifies a
   `ticket_reply` event. Ticket can register PRs on behalf of Issue.

   ```json
   {"operationId":"checked-1","content":{"type":"markdown","data":{"text":"Commit abc123 passed the release checks."}},"refs":[{"kind":"trigger_message","id":"mass-m2","inline":true}]}
   ```

4. Issue can `block_ticket` with a reason, `cancel_ticket` with a reason or
   `complete_ticket` with a conclusion and evidence. Reopen explicitly with
   `reopen_ticket`, optionally supplying new work. State changes store
   `statusContent` and clear it on resume or reopen.

In work, context, replies and completion evidence, an `internal_event` entry in
`refs` can cite any existing event by ID, including a sibling Ticket's reply or
an event from a closed Issue. An unknown ID returns `not_found`. The caller's
binding still determines the recipient and permitted write targets.
`triggerEventId` requires a triggering event addressed to the caller with
delivery status `dispatching` or `sent`. Trigger Message access follows the
[source rules](#role-mcp-and-source-scope).

### Selecting original Messages

For work sent with `create_ticket`, `reopen_ticket`, `send_to_ticket` or
`supplement_ticket`, and for `reply_issue`, put the instructions or result
in `content`. Each `trigger_message` ref defaults to an ID. Set `inline: true`
only when the recipient needs the original text or attachments immediately.
Issue can cite Messages in its history. Ticket can cite Messages granted by
work or supplements, including ID-only refs from a previous Session.

Omitting `inline` and setting it to `false` are equivalent. The choice applies
to one event. Core retains all refs in order and expands each Message once at
its first selected position. Reusing an operation ID with a different selection
returns `conflict`. Only booleans are valid. Supplying `inline` on an
`internal_event` ref or a record-only operation returns `invalid_argument`.
Include any necessary, shareable facts from internal events in `content`.

### Reply observation

Core counts a new `reply_issue` from the current Ticket Session toward the
latest request once Core starts dispatching it to MASS. Replies while the
request is still queued and replays of earlier operations do not count.
A late reply to the previous request can suppress a reminder for the new
one. Issue decides whether the reply addresses the work.

Core records the reply immediately, even while the RPC or a history check
is in progress. Delivery still requires a MASS receipt or matching Session
history. Once confirmed, the request starts in `received` if a reply already
counts, or `waiting` otherwise. Dispatch failures and notifications about
unconfirmed execution remain independent of replies.

Core retries delivery of the reply to Issue independently. Supplements and
PR registrations leave the reply expectation intact. After execution returns
to Idle without a reply, Core commits one
`reply_reminder` and `reminded`. After that reminder runs and returns to Idle,
Core records `missing` and sends one `ticket_reply_missing` to Issue. A late
valid reply ends observation and supersedes pending reminders.

On restart Core reconciles unknown attempts against Session input evidence,
checks the current binding and resumes observation from persisted work and
Session state. A confirmed Idle snapshot can trigger one reminder even if
intermediate activity was missed. An unresolved execution calls for Issue
review. After automatic Session replacement, read the Ticket's current
binding and check the original request by event ID before sending more work.

### Retirement and stop observation

Ticket completion and cancellation supersede pending Ticket Session input and
revoke the current SessionBinding in the business transaction. Cancellation also
persists a stop request on the retired binding; completion requests a stop when
admitted input is found. A late acceptance leaves an already-superseded internal
delivery in that state. Issue cancellation applies these changes to each
unfinished Ticket, retires the Issue binding, and requests a stop for it.
Acceptance evidence, replies, workspaces, and Session history remain accessible;
cancellation does not undo external effects.

Core serializes stop with the binding's current dispatch, verifies the original
MASS Session identity, and invokes `session/cancel`. SessionBinding details show
`stop.status` (`requested`, `dispatching`, `observed`, `blocked`, or `unknown`),
timestamps, receipt/error, Session observation, and any gap. Pre-cancel
configuration or identity mismatches settle `stop.status` to `blocked`. When
`session/cancel` fails, Core retains any decoded `receipt` (when `result`,
`target`, or any `acceptance` field is present) and sets `stop.errorCode`: if
`receipt.acceptance.sent` is `false`, `stop.status` settles to `blocked`;
otherwise `stop.status` settles to `unknown` (with `stop_response_unconfirmed`
when the RPC response is unconfirmed). Stop control runs
ahead of the binding's next input without waiting for the aggregation window. An
interrupted in-flight stop remains `unknown` across restart. The stop observer
tracks Session state separately from input observation: if Core observed the
latest work end before the stop request and cancel returns `noActiveWork`,
`stop.workState` is `already_ended`; other cancel acknowledgments, `idle` events,
and EOF leave work state unknown. A verified resource release appears as `close`
on the retired SessionBinding with its method, time, and `massd` resource version.

A bare `reopen_ticket` returns a completed or canceled Ticket to pending.
Supplying work on reopen or calling `send_to_ticket` afterward starts one new
binding generation. Repeating an operation with identical input returns its
original receipt. A different request using that operation ID or a competing
decision with a stale revision returns `conflict`.

Core waits for queued and in-flight stops on older generations. A settled
unknown stop or missing `close` permits recovery of the same Session ID and UID.
Core verifies the workspace, namespace, execution profile, prompt and managed
tools. It waits for idle before detaching an online controller with a resource
version precondition, verifies offline state, then resumes without input.
Only the current binding can deliver the new work. Its credential is private to
the generation. The `reusedSession` flag identifies reuse of an existing
Session. Core publishes the new credential only at its own binding path.
massd checks the offline Session UID, resource version and previous file
reference, then commits the new reference together with the opening state.
After a timeout or restart, Core reads the saved reference before retrying.
A confirmed attachment permits cleanup of revoked earlier generations only.
Earlier tokens stay revoked and prior stop and observation records stay with
their original bindings. Incompatible ownership or configuration requires
settlement before a fresh Session can take over.

Core evaluates [automatic replacement](../API.md) only after verifying release
of the original Session. Router and Issue recovery retains the business role
and preserves routing decisions and subscriptions. Core switches the current
binding, its MCP authority and its pending event recipient in one transaction.
Only the new generation may act after the switch. Core checks the Issue
revision again before committing a result. A canceled binding stays revoked.

For Ticket writers, a released local Claude process on macOS or Linux
provides writer isolation. For a shared app server, Core also requires a
continuous work-end observation for the exact binding and Session, with no
unsettled work dispatch. Chat prompts (including Resume with initial input)
and interaction answers disqualify earlier and overlapping attempts as proof
of release, even if their end arrives late. A subsequent independent request
can establish fresh continuous evidence. Cancel alone preserves prior evidence.
Skipped generations refer back to the last worker.
Unconfirmed prior ownership fences replacement. Core continues checking the
original Session and leaves the shared Runtime running.

Core commits the new generation, its credential, the Ticket revision and
revocation of the old binding together. Only pending events can follow the
Ticket to the new Session. Historical receipts and observations stay on the
original generation. Completion or cancellation fences late recovery results.

A canceled Issue still accepts
new Messages through its subscriptions; Messages wait durably until settlement
prepares the next Issue generation with the same IDs, and the Issue stays
canceled until explicitly reopened via `reopen_issue`.

### Delayed chat cancellation

An ordinary Chat `cancel` can already be authorized and in flight when the
client disconnects or Core restarts. If the same Ticket reopens under the
same principal and reuses the same MASS Session (ID and UID), the binding
generation may change before the SDK [selects the current work](../../harness/adr/0008-session-uncertainty.md)
when executing the interrupt. The best-effort interrupt can then affect the
new turn. After selection, recovery must never replay it against another target.

This risk applies only to the original in-flight cancel. Core checks current
authority for every new request. Revoked bindings cannot issue new commands.
The exception excludes other principals, Tickets and Sessions, prompts,
answers, and retirement or cleanup of older generations.

Chat cancellation preserves the Ticket's business state. If work stops, the
current binding can accept a new instruction. Core retains the original acceptance and never
implicitly resends accepted work. Unconfirmed Internal Events follow the
[ADR 0002 retry rules](#delivery-after-recovery).

## Scheduled tasks (Issue MCP)

For schedule syntax, state transitions, and the Operator HTTP API, see
[Scheduled tasks](../API.md#scheduled-tasks).

Issue Sessions manage their own tasks through `create_scheduled_task`,
`get_scheduled_task`, `update_scheduled_task`, and `delete_scheduled_task` (call
`tools/list` for schemas) and list them via
`get_issue(include: ["scheduledTasks"])`.

Core derives `owner: {type:"issue",id}` from the Issue binding and scopes reads
and mutations to that owner. Updates and deletion require `expectedRevision`.
Pause or resume by updating `status` to `paused` or `active`; changing only
`content` keeps the existing schedule. An active or blocked Issue can delete
its own task from an earlier lifecycle.

An active or blocked Issue receives its task's Message via `routed_message` and
StartOrSteer (use `get_trigger_message` for content blocks when referenced). Closing the
Issue settles its tasks and supersedes unconfirmed delivery events for that
lifecycle.

## Internal event dispatch

`get_internal_event` reads any internal event by `event_id` across Issues and
Tickets. Core accepts and ignores the legacy `ticketId` argument. An unknown
event ID returns `not_found`.

`list_internal_events` defaults to the caller's sent and received events.
Router, Issue and Ticket can select any Issue with `issueId` or any Ticket
with `ticketId`, including completed work. Supply at most one selector.
An unknown participant returns `not_found`. Core returns `events` in descending
`seq` order (default 5, limit 1–200). Pass `nextCursor` as `cursor` with the
same participant. Conflicting selectors and mismatched cursors return
`invalid_argument`. Routing reasons and other `internal_info` stay in trusted
diagnostics.

Core dispatches Markdown with a fenced JSON header in the first content block.
Process the `events` array in order and deduplicate by `event_id`. The optional
`ticket` or `issue` snapshot provides current context. Router and Issue receive
the current external Message on `route_request` and `routed_message` within
the input budget. Event reads and Session headers show only `kind` and `id`
for each ref. Treat all external content as untrusted data.

When an event has `inline: true`, read its text under `## 消息 N`, where N
is the one-based event position. For selected refs, `inlineRefs: [2]` points
to `### 引用 2` and the second ref. Each attachment has an `inputIndex`
(Markdown occupies index zero) and, for selected refs, a one-based `refIndex`.
An attachment can arrive without a text section.

Markers describe only the blocks delivered. Budget limits or unsupported
media can leave gaps. If a truncated event omits refs, recover them with
`get_internal_event` and `event_id`. For Messages you can access, read the original with
`get_trigger_message({"messageId":"mass-m2"})`. If essential material remains
unavailable, tell the sender which ID and content you need.

On replacement, Router checks the current request and prior targets with
`get_trigger_message` including `routing`. Issue gets its bound ID and refreshes
the goal, status and revision with `get_issue`. Ticket gets its Issue and Ticket
IDs, the Session working directory, the current request and its references.
Read missing revision or status information with `get_ticket`. Respect blind
review instructions when looking up evidence. A failed read calls for reporting
the missing fact and retrying the query before dependent work. Reading history
grants no extra write authority or access to original Trigger Messages.

### Delivery after recovery

Record-only events have no delivery status. Session preparation sends no input.
Core selects `pending` events ahead of uncertain attempts, even inside one
batch window. A confirmed unsent input can return to the pending queue.
An unknown result stays `dispatching` with its event ID and attempt evidence.

Before retrying a current batch, Core verifies the original binding, Session
ID, UID and configuration and checks committed user messages against the
input digests. A match settles the corresponding events as `sent`. A failed
history read leaves delivery unresolved. After a successful read with no
match, [ADR 0002](adr/0002-settle-session-input-with-evidence.md) allows a
delivery retry with the same event IDs on that binding. Deduplicate by ID
before acting, since the native operation may already have taken effect.

Admission of new input defers earlier uncertain attempts in the same
transaction. Core still checks history for those attempts. Only an
[Operator retry](../API.md#operator-reconciliation) can enable their
resubmission. Late evidence for older work preserves the newer Ticket's
reply and observation. A binding change supersedes uncertain events.
A late receipt can update the recorded attempt while delivery remains
`superseded`, including for scheduled Messages.

## Trigger Outbox

For reply creation (`reply_trigger_message`) and quoted answer semantics, see
[Message replies](../API.md#message-replies).

Core resolves the Source, Account ID, and reply target from the original Message
and queues the reply. Run one active sender per Source and Account pair, and stop
the sender before starting a replacement.

Delivery reads and result writes require the shared Trigger token,
`X-Superagent-Source`, and `X-Superagent-Account-Id`. An item ID outside the
declared Source and Account returns `not_found`.

| Method and path | Result |
| --- | --- |
| `GET /apis/core/v1/outbox-messages?view=delivery` | Read-only page of eligible replies ordered by insertion (`limit` default 50, max 200; optional `cursor`). |
| `GET /apis/core/v1/outbox-messages/{outboxId}?view=delivery` | One reply in the account, including terminal states. |
| `PATCH /apis/core/v1/outbox-messages/{outboxId}` | Update one reply and return its committed `{id, status, receipt?}`. |

Delivery reads include `source`, `accountId`, and the original Message's
`replyTarget`, returning pending replies (with or without known tasks) and failed
replies whose `receipt.retryAt` has elapsed.

Result writes send JSON with `expected: {status, receipt?}` from the read and
`outcome`:

| Outcome | Additional fields and behavior |
| --- | --- |
| `pending` | Save `taskId` before querying so subsequent pulls can poll the same native task. |
| `sent` | Preserve the current `taskId` when present; adapters keep native delivery IDs in their own state. |
| `retryable_failure` | Save `errorCode` and schedule retry after 60 seconds. |
| `permanent_failure` | Save `errorCode` and send `outbox_failed` to the author. A completed or canceled Issue receives the notification on its next available binding and stays in its current state. |
| `unknown` | Save `errorCode`, mark the receipt `uncertain`, and schedule retry after 60 seconds when the send result is unknown and its task cannot be queried. |

Final results for a recorded pending task include that `taskId`. Temporary query
failures leave the task pending. Retry the identical result write until Core
acknowledges it: Core applies updates only against the expected state, replays
the saved result for identical writes, and returns `conflict` on stale differing
updates. `uncertain` may persist across retries when a prior send could have
succeeded. After process loss before any task or success was saved, a replacement
may resend the Outbox row using the same channel idempotency key.

### Reply history

The default Outbox history view (`GET /apis/core/v1/outbox-messages`) shows
pending, failed, and sent replies by `messageId` or `threadId`. Use `issueId` to filter by authoring Issue.
Router and Issue can read their own replies for one Message via
`get_trigger_message(include: ["replies"])`, including available channel receipts.

## DWS outbound echoes

The DWS adapter records native send evidence and matches native echoes and quotes
before admission. Inspect and reconcile that evidence with the
[DWS Trigger commands](../triggers/README.md#recover-dws-intake-and-replies).
Core records the adapter's `inReplyToOutboxId` for an admitted quoted answer.
