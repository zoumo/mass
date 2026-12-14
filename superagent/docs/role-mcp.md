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
Router and Issue use the Outbox to
request clarification and receive answers through incoming Messages; Ticket
Sessions submit a `blocked` Report when they need user input, and Issue follows
up through the Outbox.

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
its permissions. A revoked Ticket SessionBinding can still discover and call
`submit_report` for historical work. A revoked Router or Issue cannot discover
or call its former tools. Channel tokens cannot authenticate as role bindings.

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

Router can read source Messages and routing rounds. Issue reads follow its
routing associations even when several Issues subscribe to the Thread. Ticket
Sessions can read Messages listed in their Ticket materials. In-scope callers can
read Internal Events addressed to their binding. Cursor scope includes the role
and filters, and an unavailable scoped record returns `not_found`.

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
    {"issueId": "mass-i42", "messageIds": ["mass-m2"]}
  ]
}
```

Each target requires exactly one `issueId` or `create` and a nonempty subset of
the requested Messages. The Router can select multiple Issues per Message. Core
checks the current routing round, which is derived from return requests; a new
selection requires pending routing. An identical active Message/Issue pair reuses
its `routed_message` event. New Issue creation, preparation, Thread subscription,
Message routing state, and event registration commit in one transaction. Success
returns the resolved Issue IDs and each target's `eventIds` map keyed by Message
ID. Reuse `operationId` when retrying an identical route, including Issue creation.

`kind: ignore` requires a reason and no targets. Core sets `routing_state` to
`ignored` when no target is active, or `routed` if an active target remains.

## Direct work and delegation

A Core Issue is identified by its Core ID (for example, `mass-i1`). Source
Messages retain the native identifiers of GitHub or other external work items.
Each delegated Ticket has its own Core ID (for example, `mass-i1-t1`).

The Issue Session owns the overall result. It can execute and verify work in
its bound workspace using the configured Runtime tools, then call `send_reply`
and `update_issue` with completion evidence. An Issue can finish with no Tickets.
For partial delegation, give each Ticket an independently verifiable goal and
continue the rest in the Issue Session. When accepting a Report by ID, Core
checks its Ticket, current SessionBinding, and goal revision in the completion
transaction. Once all Tickets are terminal, the Issue still needs an explicit
completion with evidence for the overall goal. An internal Report ID used as
Issue completion evidence must appear in the latest acceptance of a completed
Ticket in that Issue and match the Ticket's current goal revision. Workspace
paths and external evidence references remain valid.

## Declining messages and terminal Issues

An Issue that declines a Message calls `decline_message` with `{event_id,reason}`,
identifying one `routed_message` addressed to that Issue. Core atomically records
a `route_request` to Router with the Message reference, original event reference,
and reason. An unconfirmed original becomes `superseded`; a confirmed original
retains `sent` and the return is visible through its request. Retrying with the
same event ID returns the original request. Other targets and Thread
subscriptions continue to apply, and Router may explicitly select the same Issue
again.

Router can include `routing` on `get_message` for routing state and relations.
The Internal Events resource exposes saved routing deliveries.

Subscription selection includes completed and canceled Issues. Receiving,
preparing, or waking an Issue preserves its business status. Use `update_issue`
with the `complete` transition to record acceptance. Routing keeps Ticket
ownership within its original Issue.

## Ticket, SessionBinding, Report and acceptance

Core resource IDs stay fixed after creation, including when a Ticket or Issue
reopens. Treat SessionBinding IDs as opaque. A Report has its own ID and
references its Issue notification with `eventId`.

All mutations require an `operationId`. Creation tools (`create_ticket`,
`create_scheduled_task`, etc.) scope it to the authenticated SessionBinding to
return the same resource on an identical retry; reusing a creation key with
different parameters returns `conflict`.

Revision-guarded writes check the current revision and business state on every
attempt. A stale `expectedRevision` returns `conflict`, even when `operationId`
matches an earlier successful request; reusing `operationId` with the current
revision can apply another change. After a lost response, read the current
resource and any associated Internal Event before submitting another mutation.

### Issue tools

Call `get_report` with both `ticketId` and `reportId` to read a Report. The Issue
must own the Ticket and the Report must belong to that Ticket; an unmatched pair or
external Ticket returns `not_found`. To read a Ticket's Report history in
submission order, call `get_ticket` with `ticketId` and `include: ["reports"]`.
Read the Issue's PR links in registration order with
`get_issue(include: ["pullRequests"])`. Both Issue and Ticket Sessions can
register a PR with the owning Issue via `update_ticket.pullRequests.add`.
The call checks the Ticket revision and advances the Issue revision when it
adds a link. The Ticket revision advances when the call also changes the Ticket.

For tool arguments, use [Role MCP discovery](#role-mcp-and-source-scope). A new
Issue uses `create.goal` or falls back to the description or title. A Ticket
inherits the Issue workspace unless the request supplies an existing absolute
path. Message materials must belong to the Issue's reception history. A stale
`expectedRevision` returns `conflict` with `resource` and `currentRevision`.

Issue Session instructions and `get_issue(include: ["executionTemplates"])` list
each template's `name` and `description` (omitted descriptions appear as `""`).
`create_ticket` requires a template name in `template`, even when `default` is
the only template; a missing, blank, or unlisted name returns `invalid_argument`.

Core saves the template name and execution profile on the Ticket. `start_ticket`
can select a different template by name before creating a new SessionBinding;
omitting `template` reuses the saved profile even if the template changed or was
removed. Ticket reads include `template` and
`executionProfile: {runtimeRef, model, effort?}`. An identical create retry
returns the original Ticket identity and, for `start: true`, its initial
SessionBinding.

`start: true` uses the same scheduling transaction as `start_ticket`: Core saves
the Ticket's profile and `currentSessionBindingId`, creates the SessionBinding,
and registers an `ticket_session_started` event atomically (`start_ticket` also
resolves any supplied blockers in that transaction). Starting a Ticket that
already has a current SessionBinding returns `conflict`. Each SessionBinding
retains its starting goal revision, Runtime, model, and effort, and its detail
includes the `startup` event state.

Issue verifies results and records acceptance with a reason and evidence; Core
saves the author and timestamp. Issue completion requires all Tickets to be
terminal. Issue cancellation requests stops for its Sessions and cancels its
nonterminal Tickets. A reopened Ticket requires an explicit start.

### Goal, blockers and Ticket Session inputs

`expectedRevision` compares with `ticket.revision`. `goalRevision` starts at 1
and advances only when the goal text changes, whereas `ticket.revision` also
tracks blockers, materials, and lifecycle changes.

An `add` entry is `{kind:"human",reason}` or
`{kind:"dependency",reason,dependencyTicketId}` (targets must exist in the same
Issue and remain acyclic). Each `resolve` entry is
`{blockerId,reason,messageId?}`. Core validates the current Ticket and open
blocker IDs and retains the basis in `resolvedBlockers`; an associated Message
becomes Ticket material. Any remaining blocker keeps the Ticket blocked. On the
final resolution, Issue chooses `pending` (retires the current SessionBinding
for a later start) or `active` (requires a current SessionBinding). To continue
the active Ticket in the same Session, pass `sessionInput` in the same operation
or a later update.

Use `mode: "context_supplement"` with structured `content` or a material to send
background to the current Ticket Session via `session.inject`. Use
`mode: "continue"` on an active Ticket with all blockers resolved to send
`ticket_session_update` via StartOrSteer (including inside a goal or blocker edit).
Core rechecks the target SessionBinding, goal revision, and blockers before
admitting the update. `notificationEventId` holds the stable Internal Event ID.

When a Ticket completes, cancels, or reopens, Core can register an
`ticket.dependency_changed` fact in a `context_supplement` for its Issue. Ticket
detail includes `latestRequirementsNotification` (event status and goal version)
and, when a current SessionBinding exists, a read-only MASS `ticketSession`
observation with observation time or an unknown-state reason.

### Ticket Session tools

Call `tools/list` for the Ticket Session tool schemas. `get_ticket` resolves the
bound Ticket; `get_message` returns the complete `content` array for a Message in
the Ticket's materials; `submit_report` takes the `goalRevision` used during work.

Report kinds are `progress`, `ready`, `blocked`, and `failed`. Core records the
authenticated `sessionBindingId` as the source and appends the Report to
`ticket.reports` atomically with its Issue notification. Current Reports (matching
binding and goal revision, submitted before binding retirement) register
`report_submitted` referencing the Ticket and Report. A Report from a retired
binding uses its saved goal revision bounds and is marked `historical`. Both
historical Reports and Reports for a prior goal revision send
`context_supplement`. Core computes `current` at read time. Issue owns acceptance.

### Ticket Session observation and report reminder

Core opens a live Session subscription before dispatching a Ticket Session
StartOrSteer. Both Codex and Claude emit the unified `session.state_update`
event. A transition to `idle` after activity in the dispatch window qualifies
once the input receipt confirms delivery (steering receipts can use that work's
subsequent `idle` transition). Core buffers business events arriving before the
receipt and skips standalone native observations for this watcher. Replay and
initial/stale `idle` observations do not qualify, and a newer admitted prompt
supersedes the prior observation.

Core copies the receipt's optional `workId` into `workObservation` and the
stored `report_reminder` body. Claude can supply a work ID even when delivery
is best effort. A later input can join the same work, so Core keeps the attempt
ID separate. Observed `idle` can trigger a reminder without proving that the
work succeeded or stopped.

Core settles the input as `sent` from the receipt. Without a live subscription,
`workObservation` records `delivered` and an observation gap. An interruption
during live observation changes state to `unknown`, and Core restart marks
unfinished observation as `core_observation_interrupted`; a newly accepted input
establishes fresh observation.

When the current goal has no Report from the current SessionBinding, the
observed `idle` and one `report_reminder` commit together, targeting the same
SessionBinding and requesting a Report (the Ticket Session can reuse the event ID
as its Report `operationId`). The marker persists across delivery, supersession,
and replay. A current Report supersedes an unconfirmed reminder atomically. Core
rechecks SessionBinding and eligibility before dispatch, and retries preserve the
event ID.

SessionBinding details project `workObservation` (identities, attempt ID,
optional diagnostic work reference, continuity, observed `end` or gap) along with
`reminderScheduled`, `reminderEligibility`, and `reminder`.

### Retirement and stop observation

Ticket completion and cancellation supersede pending Ticket Session input and
revoke the current SessionBinding in the business transaction. Cancellation also
persists a stop request on the retired binding; completion requests a stop when
admitted input is found. A late acceptance leaves an already-superseded internal
delivery in that state. Issue cancellation applies these changes to each
unfinished Ticket, retires the Issue binding, and requests a stop for it.
Acceptance evidence, Reports, workspaces, and Session history remain accessible;
cancellation does not undo external effects.

Core serializes stop with the binding's current dispatch, verifies the original
MASS Session identity, and invokes `session.cancel`. SessionBinding details show
`stop.status` (`requested`, `dispatching`, `observed`, `blocked`, or `unknown`),
timestamps, receipt/error, Session observation, and any gap. Pre-cancel
configuration or identity mismatches settle `stop.status` to `blocked`. When
`session.cancel` fails, Core retains any decoded `receipt` (when `result`,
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

Reopening preserves historical acceptance and blocker records and moves a Ticket
to `pending` (or keeps it blocked by open blockers). A later explicit start
creates a fresh SessionBinding and credential after Core verifies that prior
preparation never began or the original native owner was released. When a
previous Session was verified reusable, Core reuses it only with the same
workspace, Runtime, model, effort, and namespace. A canceled Issue still accepts
new Messages through its subscriptions; Messages wait durably until settlement
prepares the next Issue generation with the same IDs, and the Issue stays
canceled until explicitly reopened via `update_issue`.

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
`content` keeps the existing schedule. An active lifecycle can delete its Issue's
task from an earlier lifecycle.

An active Issue receives its task's Message via `routed_message` and
StartOrSteer (use `get_message` for content blocks when referenced). Closing the
Issue settles its tasks and supersedes unconfirmed delivery events for that
lifecycle.

## Internal event dispatch

New Router, Issue, and Ticket bindings receive Markdown in `Input.Content[0]`. The
fenced JSON header lists `events` in order. Read `kind` to select the action and
deduplicate by `event_id`. If an event has `inline: true`, its quoted source
content is under `## 消息 N`, where `N` is the one-based event position. Events
without inline text have no section. An attachment's `inputIndex` is its
zero-based position in `Input.Content`. Messages that cannot be included in full
keep their reference and can be read via `get_message`.

For a Router `route_request`, use the Message ID from `refs` and pass the current
round in `route_messages.rounds`. After a stale round error or when only a
reference is present, call `get_message(include: ["routing"])`.
Core delivers an unsubmitted `route_request` only for the current, undecided
round. An earlier round or a recorded decision supersedes the unsubmitted
request. A routing decision does not settle an input whose delivery is unknown.

````markdown
# Router Session 输入

```json
{"events":[{"event_id":"evt_router","kind":"route_request","refs":[{"kind":"trigger_message","id":"mass-m1"}],"checkReplyRequired":true,"inline":true,"threadId":"opaque/42","routing":{"round":1,"state":"pending"}}]}
```

## 消息 1

> 来源 · dws
>
> Please check the release.
````

If `checkReplyRequired` is true, call `get_message` and check the current
`replyRequired` value. The flag asks you to check, even when the Message body is
absent. It does not mean a reply is due.

For Issue `routed_message` batches, the header may carry one bound Issue
snapshot. A matched `quotedReply` identifies an Outbox item and may reference a
human blocker. Call `get_message` for full content and source facts, and
`get_ticket` for current blocker details. A Report's associated Ticket is still
part of `report_submitted`. Pass the Report reference's `ticket_id` as
`ticketId` and `id` as `reportId` to `get_report`, and compare `goal_revision`
against `get_ticket`.

Bindings with the known legacy Role Prompt continue to receive bare JSON in the
first block. Their `messageContent` entries list `messageId` and `blockCount`.
Following blocks use event order and then `messageContent` order.

Ticket Session startup and update ask the Session to begin or continue work.
Their header may include one bound `ticket` snapshot with the goal, revision,
blockers, and material references. `context_supplement` adds only the materials
linked to that event. A batch of supplements does not carry the snapshot.
Structured `content` stays in the event JSON. `inlineMaterials` lists the
one-based positions shown under `### 材料 N` in the event's Markdown section.
For startup and update, look up each position in the header's `ticket.materials`.
For a supplement, look it up in the event's `body.materials`. An attachment's
`materialIndex` uses the same positions. A material with only an attachment
does not have a Markdown subsection. `report_reminder` asks the Session to report
work already performed without repeating it.

If `truncated` is true, call `get_internal_event` with `event_id` for the
complete Agent view. See
[role instructions](../pkg/core/execution.go) for per-kind actions, and pass
`event_id` as `triggerEventId` on supported mutations responding to an event.

Batches of `context_supplement` use `session.inject`; batches containing any
other kind use `session.prompt`. Core marks delivery `sent` only after confirming
input acceptance and may redeliver unsettled events with the original ID. Input
acceptance is recorded separately from work completion; see
[ADR 0002](adr/0002-settle-session-input-with-evidence.md) and
[Operator reconciliation](../API.md#operator-reconciliation).

## Trigger Outbox

For reply creation (`send_reply`) and quoted answer semantics, see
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
| `permanent_failure` | Save `errorCode` and notify the author through Core event dispatch. |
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
pending, failed, and sent replies by `messageId` or `threadId`. Authors can also
read reply history for one Message via `get_message(include: ["replies"])`.
Details expose the original Message, any `blockerRef`, and available channel
receipt.

## DWS outbound echoes

The DWS adapter records native send evidence and matches native echoes and quotes
before admission. Inspect and reconcile that evidence with the
[DWS Trigger commands](../triggers/README.md#recover-dws-intake-and-replies).
Core records the adapter's `inReplyToOutboxId` for an admitted quoted answer.
