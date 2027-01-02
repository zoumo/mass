# Superagent Role MCP and Orchestration

This reference covers Core's Session preparation, [Role MCP](#role-mcp-and-source-scope),
CUA MCP (`/apis/mcp/cua`) integration boundaries, routing and Ticket orchestration,
Internal Event dispatch, Trigger Outbox delivery, and DWS outbound echoes.

- HTTP intake, trusted resource reads, telemetry queries, Operator reconciliation,
  and scheduled task HTTP endpoints: [Core v1 API](../api/core.md) and [OpenAPI](../api/openapi.json)
- Startup, default role runtimes, CUA Relay/target deployment, and CLI commands:
  [Superagent deployment guide](../../README.md)
- CUA MCP tool parameters and desktop/PTY workflows: [CUA tool reference](../../../extensions/cua/README.md)
- MASS Runtime and Session operations: [MASS JSON-RPC contract](../../../harness/bindings/jsonrpc.md)

## Session configuration and preparation

See [the Core configuration example](../../config.example.yaml) for Session profiles
and Ticket templates, [Start Core](../../README.md#start-core) for default role
runtimes and Router workspace creation, [Connect Core to MASS](../../README.md#connect-core-to-mass)
for data ownership, and the [WebSocket binding](../../../harness/bindings/websocket.md)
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
its selected Runtime, model, optional effort, workspace, and creation evidence.
Core resolves a Ticket template when creating its binding. A Ticket without
initial work gets a current `unassigned` binding. It waits for the first
`send_to_ticket` to record its start intent before Core contacts MASS or
publishes its role credential. The work item and binding have independent
revisions. The operator can adjust one setting or replace the binding using
the [Core API](../api/core.md#adjust-or-replace-an-execution-binding).
On restart, compatible execution configuration preserves binding identities; a
changed Router Runtime, model, effort, workspace, or namespace fails startup
with `failed_precondition`. Core checks tool policy separately during preparation
and dispatch.

Core prepares a binding before submitting business input: it queries MASS by
fixed namespace and name, rejects an occupied name before its first Create,
and records the creation intent and versioned digests before publishing
credentials. The full Spec is assembled in memory. MASS creates the Session
without business input. After a lost response, Core reads the reserved name,
checks the binding and generation annotations and the creation digests, and
fixes the permanent Session name and native Session ID. If MASS confirms the name is
absent, Core retries only when it can regenerate the same creation request.

After attachment, Core uses both identities and a stable digest that excludes the
archive flag, model, and effort. A tool policy mismatch blocks that binding
after settling its original identity. An Operator can replace it once Core
verifies release of the original writer.

Background preparation resumes eligible offline Sessions without business
input. An archived Session stays archived during idle checks. When Ticket work
requires restoration, Core starts the recovery window and resumes the Session
without input. Core verifies the restored binding before dispatching the queued
work. Router and Issue prompt delivery and interactive Chat also resume without
input, then send a separate Prompt to the verified target. If ownership becomes unconfirmed while rejected work
waits for idle, Core resumes without input and waits for idle before submitting
the work. A follow-up alone preserves the Issue status. On restart, Core
reconciles existing bindings before resuming dispatch.

Core sets the `session.title` annotation when it creates the Session. Router
Sessions use `[R]`. Issue Sessions use `[I <id>] <title>`
and Ticket Sessions use `[T <id>] <title>` with each work item’s own ID
and title.
Core reconciles the annotation during normal preparation or recovery and after
a title change commits for a ready binding. Renaming an Issue does not rename
its Ticket Sessions. A rename does not start an unstarted Ticket, wake an offline
Session, or change the Session identity or saved spec.

Title sync does not determine the outcome of a work-item update or Session
preparation. MASS saves the annotation even if the Runtime cannot set a native
title. Core does not retry an unconfirmed native title write.

## Role MCP and source scope

Each role has a stateless Streamable HTTP endpoint with a fixed tool catalog.

| Binding role | Server name | POST path |
| --- | --- | --- |
| Router | `superagent-router` | `/apis/mcp/router` |
| Issue | `superagent-issue` | `/apis/mcp/issue` |
| Ticket | `superagent-ticket` | `/apis/mcp/ticket` |

Send JSON-RPC 2.0 messages with `Authorization: Bearer TOKEN`. Core authenticates
each request and returns HTTP 403 for a valid binding on another role's path
before reading the body. The path determines the tools available to both
`tools/list` and `tools/call`. The binding determines resource access.
For example, Issue supplies `ticketId` to `get_ticket`, while Ticket reads
its own Ticket without arguments. Each complete result, including a tool
business failure, identifies the server in `_meta["io.modelcontextprotocol/serverInfo"]`.

During native startup a pending binding supports discovery and tool listing.
Tool calls require a ready binding. Core verifies the bound Session identity and
archive state with MASS before each role or CUA tool call. A manual archive blocks
calls until a valid message restores the same Session and its original token.
Core checks the role, owner, Session and current dispatch again at write time.
Unassigned, dormant and retired bindings cannot discover or execute tools.
Channel tokens cannot authenticate as role bindings.

Clients send `Content-Type: application/json` and
`Accept: application/json, text/event-stream`. The request body limit is 32 MiB.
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
with `id`, `role`, `ownerId`, `state`, and the applicable `issueId` and
`ticketId`. Discovery and tool lists have a private cache scope and a TTL
of zero. Core also sends `Cache-Control: no-store`.
Issue and Ticket Agents use `get_issue` and `get_ticket` for scoped
business state. External Message text, metadata, tool arguments, and
native-subagent suggestions cannot select permissions.

Core injects exactly one role server from the table into each Session.
Clients may cache the static catalog by server name or URL. Use the current
Session's credentials for every request and keep discovery identity scoped to
the binding, including when multiple Sessions share an app server.

`externalURL` optionally sets the Core origin for native Session clients (MASS requires HTTPS
for endpoints on another host). If a reverse proxy terminates TLS, forward all three
role paths and, when enabled, the CUA path to Core. Set the upstream `Host`
to the local address receiving the request. Core writes a private file containing the scoped bearer under
`dataDir/mcp-files` and passes its absolute path in
`headers[].valueFrom.fileKeyRef`. Run Core and `massd` on the same host under
the same OS account; for separate processes, set `massd.endpoint` to the
reachable RPC address. Without an explicit `externalURL`, use a fixed Core
listen port (a wildcard listener maps to `127.0.0.1` or `::1`). Keep persisted
MCP URLs and credential paths stable across restarts.

Call `tools/list` with the same bearer used to call tools. The server advertises
role-specific input schemas from [`RoleTools`](../../core/pkg/mcp/mcp_tools.go). Core
assembles role instructions from [`bindingSystemPrompt`](../../core/pkg/server/execution.go).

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

### Code Mode Core Tools (Phase 1)

`features.codeModeCoreTools` (default `false`) switches Core from per-session
HTTP Role MCP injection to a single global stdio MCP server named
`mass-superagent`.

When `features.codeModeCoreTools` is `true`:

- New and replacement Router, Issue, and Ticket Sessions omit
  `superagent-{router,issue,ticket}` from `mcpServers` and instead append
  concise Code Mode usage instructions to `systemPrompt`.
- On startup, after binding the HTTP listener and writing
  `<dataDir>/mcp-bridge.json`, Core reconciles `mass-superagent`
  (`<superagent-bin> mcp --bridge-file <dataDir>/mcp-bridge.json`) for active
  local `codex` and `claude` runtimes via the native CLIs (`codex mcp` and
  `claude mcp -s user`), honoring each runtime's `CODEX_HOME` or
  `CLAUDE_CONFIG_DIR` and deduplicating targets by provider and config
  directory.
- Reconciliation is idempotent when the existing entry matches, updates stale
  Superagent-managed entries (`mcp --bridge-file <path>`) when the binary path
  or bridge file changes, skips `codex` runtimes configured with `connect`,
  refuses to overwrite unmanaged `mass-superagent` entries, and refuses to
  auto-install local global config for a non-loopback external `massd`.
- Toggling `features.codeModeCoreTools` changes Session specs smoothly through
  the existing block/replacement flow (`code_mode_configuration_changed`) rather
  than failing Core startup on the Router spec check.

Core always mounts `POST /apis/mcp/code-mode` (stateless Streamable HTTP MCP
`2026-07-28`) regardless of `features.codeModeCoreTools`. Requests authenticate
with the dedicated bearer credential in `<dataDir>/credentials/mcp-bridge.token`
(mode `0600`, distinct from `admin.token`, `triggers.token`, external `massd`,
and `cap_*` role tokens). The endpoint exposes three Phase 1 tools:

- `search_tools({ keyword? })` returns compact summaries (`name`, `summary`,
  `category`) without `inputSchema` for the bound role.
- `describe({ tools })` returns full definitions and schemas for tools in the
  bound role's catalog.
- `execute({ tool, arguments? })` delegates to the existing role tool handler
  and records telemetry under the underlying role tool name.

Caller session identity is taken from `tools/call` `params._meta` (`threadId`,
`antigravity.google/conversation_id`, `ai.opencode/sessionID`, or
`mass.dev/claudeSessionId` injected by the stdio bridge from
`CLAUDE_CODE_SESSION_ID`). Unbound sessions receive `{ bound: false, tools: [] }`
from `search_tools` and an error from `describe`/`execute` without leaking role
tool schemas.

`<dataDir>/mcp-bridge.json` (mode `0600`) is updated atomically with the
current `coreURL` (`externalURL` when set, otherwise derived from the listener
address) and absolute `tokenFile` path on every Core startup. The
`superagent mcp --bridge-file <path>` stdio bridge serves discovery and
`tools/list` locally without contacting Core, and reloads `mcp-bridge.json` on
change or connection failure so running sessions reconnect seamlessly after a
Core port change.

Setting `features.codeModeCoreTools` back to `false` skips startup
reconciliation without removing `mass-superagent` from user config, and keeps
`POST /apis/mcp/code-mode` mounted so in-flight sessions can finish cleanly.

Known limitations:

- `cua-mcp` (`/apis/mcp/cua`) is not yet folded into Code Mode.
- `pi` runtime is not yet supported in Phase 1 (planned via Pi Extension).

### CUA MCP

When CUA is enabled, `/apis/mcp/cua` accepts the same stateless MCP `2026-07-28`
requests as [Role MCP](#role-mcp-and-source-scope). Each `POST` needs the bearer for an Issue or
Ticket binding that is ready for tool calls. Core rejects `GET`, `DELETE`, and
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
[CUA tool reference](../../../extensions/cua/README.md). For Relay, target, and
Core setup, see [Enable a remote computer](../../README.md#enable-a-remote-computer).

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
subscription with `include: ["thread"]` on any visible Message. Call
`unsubscribe_thread` with `threadId` to stop future subscription delivery to
the bound Issue. The result includes the `threadId` and `subscribed: false`,
including when the Issue has no subscription to that Thread. If the Issue
subscribes again, a retry removes the new subscription. An Issue can decline
its own reception by passing `event_id` and `reason` to `decline_trigger_message`.
Router then selects additional targets, excluding earlier recipients.

## Issue and Ticket lifecycle

Issue and Ticket share a creation sequence. A Ticket's `issueId` identifies
its parent and can differ from the preceding Issue in creation order.
Use the full returned ID when referring to either work item.

One Issue tracks the entire user request. The Issue Session acts as the Issuer
and coordinates project progress, dependencies, lifecycle decisions and
external replies. Check the original Messages for the requested outcome and who
authorized which actions. Ask promptly if the goal is unclear. Otherwise
advance the authorized work. Answer consultations directly. Engineering
implementation, tests, builds, lint, code review and independent acceptance
belong to Ticket Sessions. For engineering work, inspect `get_issue` with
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
After dispatch, the Issuer relies on system events to drive further progress.
While waiting, it preserves the current coordination state. It does not
actively query execution progress, impose an artificial wait, repeat the same
reminder or change the Issue status because a reply is temporarily absent.
When a relevant Ticket reply, failure or blocked event arrives, the Issuer
resumes coordination, reads the necessary state and decides the next step. A
Ticket execution failure or blocked status is established by the Ticket or a
system notification with supporting evidence. Silence never establishes either
state. The Issuer may still use `block_ticket`, `cancel_ticket`,
`complete_ticket` or `reopen_ticket` for an explicit lifecycle decision with the
required reason or evidence.

On new input or binding recovery, read the current Issue and revision. Messages
and notifications preserve the block. Leave unrelated updates alone and avoid
repeating the question. For a partial answer, replace the reason with the
remaining question. Once resolved, send an explicit `null` to return to
`active`, clear the reason and record `issue_unblocked`. Reuse valid results.

```json
{"operationId":"scope-confirmed","expectedRevision":4,"reason":null}
```

### Finishing an Issue

Check the evidence against the latest requested
outcome. A reviewed design satisfies a design-only request. If the user wants
the full change and implementation still needs authorization, ask and record
the block. Once the evidence covers the request, reply and call
`complete_issue` with conclusion `content` and evidence `refs`. An active or
blocked Issue can finish directly. `cancel_issue` records a reason and cancels
unfinished Tickets. Schedules retain their own lifecycle.

Completion records the conclusion and evidence on each unfinished Ticket in
the same transaction, preserving prior terminal decisions. Core stops admitted
Ticket work and archives each current and historical Issue and Ticket Session
independently. The shared Router stays available. Core waits for pending
Outbox replies, eligible input settlement and idle Sessions. Each archive
request belongs to one binding and work revision. Core discards obsolete
requests and checks the permanent Session name and native target; a reused native ID is not a
retired binding's cleanup target. After a restart Core reads back whether MASS
already archived the Session before issuing another idle-only archive request.
A follow-up or scheduled message takes priority. If a late archive has
already taken effect, preparation restores the Session before dispatch. Core
archives it again after the turn if the Issue is still completed. Inspect
the binding's `archive` operation for the expected revision, next attempt and
latest diagnostic.

Terminal Issues can receive, answer and decline Messages. Use `reopen_issue`
only to resume work on a completed or canceled Issue. It returns to `active`
and clears `statusContent` while retaining prior events.

### Work and acceptance

The lifecycle has distinct stages. A successful `create_ticket` or
`send_to_ticket` receipt means dispatch succeeded and Core accepted the request.
The Ticket is executing while its work is in progress. A successful
`supplement_ticket` receipt confirms context delivery and does not start work or
require a reply. Ticket execution failure or blocked status is established by
the Ticket or a system notification with evidence. The Issuer can also make an
explicit lifecycle decision with `block_ticket`, `cancel_ticket`,
`complete_ticket` or `reopen_ticket`, using the required reason or evidence. A
Ticket is completed after it supplies its result and evidence and the Issuer
records the corresponding lifecycle decision. The Issue is completed
only after the Issuer has confirmed that the whole requested outcome is covered
and recorded the conclusion. The Issuer coordinates acceptance and aggregates
evidence by reading Ticket replies and dispatching an independent acceptance
Ticket. The Issuer does not enter Ticket workspaces or run implementation,
test, build, lint, review or acceptance commands itself.

1. `create_ticket` takes `operationId`, `title` and `template`, with optional
   `workspace`. Omit `content` for a pending Ticket or provide it to start.
2. `send_to_ticket` starts, continues or steers work and clears the Ticket's block.
   `supplement_ticket` supplies context independently of work and reminders.
   For example, grant access to two Messages and request the second original
   alongside the instruction.

   ```json
   {"operationId":"start-1","ticketId":"mass-i1-t4","expectedRevision":1,"content":{"type":"markdown","data":{"text":"Verify the release and share the commit and checks."}},"refs":[{"kind":"trigger_message","id":"mass-m1"},{"kind":"trigger_message","id":"mass-m2","inline":true}]}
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

Core saves the dispatch event ID with the reply transaction. Delivery of
that reply to Issue proceeds independently. Before sending a request, Core
subscribes to Session changes. After delivery, on each live state change and
after recovery, Core checks the current attachment. A disconnected stream,
an input receipt or a timeout cannot establish Idle.

If the foreground is idle, Core checks the active Ticket, binding, latest
delivered request and its replies in one transaction. It queues at most one
`reply_reminder` per request, even across restarts. A prior Running event is
unnecessary. Activity from other clients can delay the reminder. Before
sending, Core checks again. A reply or replacement invalidates the reminder,
and a busy Session defers it. A missing receipt for an independent input does
not establish a newer delivered request or an obligation to replay it.
Reminders and context alone do not restore an offline Ticket Session.
An uncertain reminder is never replayed
implicitly. Another Idle cannot trigger a second reminder or imply failure.

### Retirement and stop observation

Ticket completion and cancellation supersede pending Ticket Session input and
set the current SessionBinding to `dormant`. Cancellation requests a stop.
Completion requests one when Core finds admitted work. A late receipt stays
attached to its original attempt. Canceling an Issue suspends its binding,
requests a stop and cancels its unfinished Tickets.

Core serializes stop with the binding's current dispatch, verifies the original
MASS Session identity, and invokes `session/cancel`. SessionBinding details show
`stop.status` (`requested`, `dispatching`, `observed`, `blocked`, or `unknown`),
timestamps, receipt/error, Session observation, and any gap. Pre-cancel
configuration or identity mismatches settle `stop.status` to `blocked`. When
`session/cancel` fails, Core sets `stop.errorCode` and retains the decoded
`receipt` when it contains `result` or any `acceptance` field. If
`receipt.acceptance.sent` is `false`, `stop.status` settles to `blocked`;
otherwise `stop.status` settles to `unknown` (with `stop_response_unconfirmed`
when the RPC response is unconfirmed). Stop control runs
ahead of the binding's next input without waiting for the aggregation window.
It can target the old work while a Chat cancel is still in flight. Preparation
of the reopened Session still waits for that in-flight control to finish.
An interrupted in-flight Stop remains `unknown` across restart. Core reads
back the original Session if it still owns the target; it does not resend
Cancel, which cannot be conditioned on the original native turn. Idle,
offline and `noActiveWork` do not establish termination of that turn or
isolation of its writer. A verified resource release appears as `close` on
the binding with its method, time, and massd resource version.

A bare `reopen_ticket` returns the Ticket to pending. Supplying work on reopen or
calling `send_to_ticket` starts a new dispatch, even if the reopened Ticket was
blocked before receiving work. The binding ID, token, Session ID
and UID stay fixed. Replies and reminders refer to the current dispatch event.
The same operation ID and arguments return the saved receipt. Conflicting
arguments or a stale revision produce a conflict.

Core drains stops and checks the saved Session identity and configuration. If
massd confirmed creation never started because the target Runtime was missing,
and no earlier creation attempt remains unresolved, reopening can prepare the
same binding once the Runtime is available. A missing Session on readback alone
does not establish that creation was rejected.

An observed, versioned `offline/session_owner_released` on the same Session can
permit resuming that Ticket without a Core `close` record. It does not prove
isolation for a different writer. If Stop was blocked against an offline
Session on a shared Runtime, the released attachment does not settle the old
work; the handoff still requires explicit release. For a queued request, Core
unarchives the Ticket Session, reads it back, and resumes without input if
needed. Core verifies the online owner and applied configuration before
delivering the request.
An online handoff still requires release: for local Claude on macOS and Linux,
Core closes the idle controller with a version precondition. For shared Codex,
Idle, a reply and attachment disconnect leave the writer unverified. An Operator
can stop a verified local Runtime and confirm the Session offline.
A holder of the same Session token can use it again once the binding is ready.

Replacement retires the old binding and reserves a new name, ID and token in
one transaction after verified release. A retry checks the reserved name before
creation. Only the current binding can act. Historical credentials stay disabled.
Core supersedes uncertain dispatches and preserves their receipts for inspection.
A canceled Issue keeps its subscriptions and remains canceled until `reopen_issue`.
Queued and new messages can resume its local Claude Session after Core observes
the stop and confirms release through the same
version-checked handoff. Shared Codex requires Operator reconciliation.

### Delayed chat cancellation

An ordinary Chat `cancel` can already be authorized and in flight when the
client disconnects or Core restarts. If the same Ticket reopens under the
same principal and reuses the same MASS Session (ID and UID), the binding
generation may change before the SDK [selects the current work](../../../harness/adr/0008-session-uncertainty.md)
when executing the interrupt. The best-effort interrupt can then affect the
new turn. After selection, recovery must never replay it against another target.

This risk applies only to the original in-flight cancel. Core checks current
authority for every new request. Revoked bindings cannot issue new commands.
The exception excludes other principals, Tickets and Sessions, prompts,
answers, and Session handoff.

Chat cancellation preserves the Ticket's business state. If work stops, the
current binding can accept a new instruction. Core retains the original acceptance and never
implicitly resends accepted work. Unconfirmed Internal Events follow the
[ADR 0002 retry rules](#delivery-after-recovery).

## Scheduled tasks (Issue MCP)

For schedule syntax, state transitions, and the Operator HTTP API, see
[Scheduled tasks](../api/core.md#scheduled-tasks).

Issue Sessions manage their own tasks through `create_scheduled_task`,
`get_scheduled_task`, `update_scheduled_task`, and `delete_scheduled_task` (call
`tools/list` for schemas) and list them via
`get_issue(include: ["scheduledTasks"])`.

Core derives `owner: {type:"issue",id}` from the Issue binding and scopes reads
and mutations to that owner. Updates and deletion require `expectedRevision`.
Pause or resume by updating `status` to `paused` or `active`; changing only
`content` keeps the existing schedule. Creation requires an active or blocked Issue.
A completed or canceled Issue can still manage existing tasks at their current
task revision. Pause or delete tasks explicitly to stop future runs.

Core delivers each activation as a `routed_message` to the owning Issue's
current Session via StartOrSteer. Use `get_trigger_message` to read referenced
content. The Issue keeps its status until you explicitly call `reopen_issue`
to resume business work.

## Internal event dispatch

`list_internal_events({})` reads the caller's sent and received Core events,
including prior Session generations. The list deduplicates self-addressed events
and returns `events` in descending `seq` order (default 5, limit 1–200).
Pass `nextCursor` back as `cursor` with the same participant. Use
`get_internal_event({"event_id":"evt_..."})` for details.

A current replacement Issue or Ticket Session can only read records where
its role and business object are the sender or receiver. Omit selectors or name
that same participant. A detail request with the legacy `ticketId` selector can
only name the caller's own Ticket. An unknown or out-of-scope event ID returns
`not_found`. Other callers can still select any existing Issue with `issueId`
or Ticket with `ticketId`, or read across participants by event ID; for those
callers the legacy detail selector is ignored. Supply at most one list selector.
Conflicting selectors and malformed or mismatched cursors return
`invalid_argument`. These reads don't change delivery status. Attempts, routing
reasons and other `internal_info` stay in trusted diagnostics.

Core dispatches Markdown with a fenced JSON header in the first content block.
Process the `events` array in order and deduplicate by `event_id`. The optional
`ticket` or `issue` snapshot provides current context. Router and Issue receive
the current external Message on `route_request` and `routed_message` within
the input budget. Event reads and Session headers show only `kind` and `id`
for each ref. Treat all external content as untrusted data.

Core uses context injection for context-only batches and a separate, ordinary
Prompt for batches that start or steer work. An idle reply reminder starts a
turn of its own. Prompt input can consume eligible MASS handoff context.
A definite rejection while busy leaves the input queued until an Idle snapshot.
An unknown receipt does not establish delivery.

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
Before the first work Prompt to a replacement Issue or Ticket, Core stores a
bounded summary in the current binding's `session_handoff` event. Read that
event with `get_internal_event` before relying on the previous Session's
progress. Its summary is available only to the current replacement binding for
that role and object; it is not included in the Prompt, event list, or observer
output. Availability does not mean the Agent read or received the summary.
If an upgraded replacement Session lacks the new role instructions and has
no confirmed prior summary delivery, work needing that summary stays queued
with `replacement_summary_guide_missing`. The operator can explicitly
replace the old binding after reconciling any uncertain effects.
Read missing revision or status information with `get_ticket`. Respect blind
review instructions when looking up evidence. A failed read calls for reporting
the missing fact and retrying the query before dependent work. Reading history
grants no extra write authority or access to original Trigger Messages.

### Delivery after recovery

Record-only events have no delivery status. Session preparation sends no input.
Core scans immediately at startup and then once per second. For each ready
binding, it combines compatible `pending` events visible at the start of the
scan in sequence order, regardless of creation time. A batch of context-only
events uses Inject; a batch containing work that must wake the Session uses a
separate Prompt after preparation. The batch retains the existing count and input size limits.
Overflow and events arriving after the scan wait for a later round. Reply
reminders still use a separate input and receipt.

An active Ticket recovery can retry when its persisted backoff expires without
starting another scan. If all Ticket reconciliation slots are occupied, the
wake waits for a slot or Core shutdown without reserving the binding. It
rechecks the current binding and persisted deadline before retrying. Once
ready, it can deliver the batch from its originating round's snapshot, without
admitting newer events or changing the recovery window.
Router replacement notices (`binding_recovered`) can share a batch with fresh
pending route requests visible in the same round.

Core selects `pending` events ahead of uncertain attempts. A confirmed unsent
input can return to the pending queue. An unknown result stays `dispatching`
with its event ID and attempt evidence.

Core settles Issue and Ticket delivery per event. Confirmed acceptance of
the same event stops resubmission without deleting older attempt evidence.
Acceptance of one event says nothing about another, and acceptance alone
does not establish business completion. A positive rejection with no other
uncertain attempts can return a current event to the queue. Unknown work does not
block independent input. After a lost response, Core can retry the Prompt
without an evidence query, using the same Prompt ID and input only when the
permanent name, native target, binding generation and start event still match.
Only a matching successful Prompt result with `sent: yes` and no explicit
rejection confirms sending. `accepted: unknown` remains unknown; this does
not confirm native acceptance or execution. A Prompt error or missing receipt
cannot settle the event even if partial evidence shows a complete write. Missing
deduplication evidence may allow an additional input. A missing or zero binding
generation is historical evidence, not authority to retry.

For Issues and Tickets, when later input settles or becomes obsolete, its
deferral is removed. An [Operator retry](../api/core.md#operator-reconciliation)
can explicitly enable same-Session replay of context supplements or Router
input on the verified binding. This starts a new Prompt ID. Retrying the original
Prompt ID reuses its result or uncertainty only while the original massd process
still holds the matching record. Expiry, eviction or process restart can allow
another dispatch even with the original ID. Inspect the original input and its
effects before approving a
retry. Replacement retains uncertain
attempts as evidence and does not send them as work to the successor. A successor
cannot use a history-only `triggerEventId` to authorize a new Role MCP
mutation. For operations keyed to the binding, Core rejects resubmission
if a predecessor already committed that operation ID. Check the existing
result and reuse applicable business idempotency keys; an unknown native side effect still requires independent
verification. Late evidence does not reset newer reply or reminder eligibility.

## Trigger Outbox

For reply creation (`reply_trigger_message`) and quoted answer semantics, see
[Message replies](../api/core.md#message-replies).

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
[DWS Trigger commands](../modules/triggers.md#recover-dws-intake-and-replies).
Core records the adapter's `inReplyToOutboxId` for an admitted quoted answer.
