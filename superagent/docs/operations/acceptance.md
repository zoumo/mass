# Validate a Superagent release candidate

Run system integration tests when an external interface changes or needs
diagnosis. Run acceptance tests when a candidate is ready and the release calls
for a real smoke test or final end-to-end test. Choose the cases that cover the
change. Both test levels run on demand.
[Superagent test levels](../../../harness/adr/0005-superagent-test-layers.md)

Use the actual release binaries. Record the source SHA and binary SHA-256 for
Superagent and for standalone massd or separately deployed Triggers, when used.
Record how Core, massd, and the Triggers are deployed. Include the Agent CLI
version, Runtime, model or proxy, and the selected channel or CUA target.
Confirm authorization for the environment, accounts, and external actions in
each case. Use test-owned data directories, Session workspaces, and channel
scopes. Supply credentials through the deployment configuration and keep them
out of the evidence. Mark a case **Not run** if a required input or authorization
is missing.

## Offline checks before candidate validation

Run `mise run test` for the repository's daily suites or `mise run check` for the full checks. For focused Superagent runs, use `mise run superagent:test` for Go tests, `mise run superagent:web:check` for the browser suite, or `mise run superagent:check` for the component's full checks. The [Core integration inventory](../architecture/core-component-integration.md) lists dispatch, restart, and Outbox cases. See the [system scenarios](../../tests/system) for the controlled Agent and browser flows, and the [API](../api/core.md) for the public readbacks. The [development guide](../../../docs/development.md) covers prerequisites and task selection.

## System integration testing

Exercise the changed interface with the real external dependency. Select the
request, response, and relevant failure to verify before running the case.

| Interface | Entry point and readback |
| --- | --- |
| Agent, model, or proxy | Use the [Agent smoke procedure](#agent-smoke-with-controlled-ingress) with the selected CLI and account. Inspect the SessionBinding, the dispatched Internal Event, and the MASS-backed Session history. Compare the actual input acceptance, result, or error with the Runtime contract. |
| Watchdog with real Claude Code | Run `mise run test:system-integration -- superagent-watchdog-claude` following [Watchdog with real Claude Code](#watchdog-with-real-claude-code). |
| Trigger or channel | Use the matching [Trigger CLI](../modules/triggers.md) to check configuration, start the Trigger, and inspect its status. For intake, look up the [Core receipt](../api/core.md#submit-message) using the original `sourceMessageId`, Source, and Account ID. For egress, match the Outbox item to the native send result and verify the message in the intended conversation. Check the selected error or retry against the [Outbox contract](../architecture/role-mcp.md#trigger-outbox). |
| CUA Relay or target | In an authorized Issue or Ticket Session, call `list_computers` through the injected `cua-mcp` and verify the selected online `computer_id`. Call the [changed tool](../../../extensions/cua/README.md) on that ID and verify its result or the expected error. For a command path, use `space_bash` with `printf cua-check` and require exit code 0 and stdout `cua-check`. For a desktop read, use `list_windows` and verify a known test window. |

Reuse an acceptance run's evidence when it used the same candidate, external
instance, and configuration and captured the required interface assertion.
Record the run ID beside each conclusion. Run a separate check for any
remaining assertion, such as the error response for a rejected request.

### Watchdog with real Claude Code

Set `SUPERAGENT_WATCHDOG_REAL_CLAUDE` to the authorized Claude Code executable.
Supply the account's supported Claude authentication. Set `SUPERAGENT_CORE`
to reuse a Superagent binary. The test starts a local Core with temporary
state, a separate MASS fixture, and standalone Watchdog. It seeds the target Watchdog event.

```sh
mise run test:system-integration -- superagent-watchdog-claude
```

Or run the Go test directly:

```sh
go test ./superagent/tests/systemintegration/watchdog -run '^TestWatchdogRealClaude$' -count=1
```

Verify the Watchdog result cites the seeded event and reports confirmed
release. Record the Agent version, model and account configuration, and
test result.

## Acceptance testing

Run the smallest smoke case that covers the release condition.

| Release condition | Smoke case and pass condition |
| --- | --- |
| Agent CLI, RuntimeCore, Runtime, model, or proxy | Run the [Agent smoke](#agent-smoke-with-controlled-ingress). Read back the same Message, completed Session turn, and reply in Core. |
| Real Trigger or reply-capable channel | Start the candidate with the [selected Trigger](../modules/triggers.md). Wait for its intake to be ready. Use one authorized test message and follow the [DWS readback checklist](#final-end-to-end-test-with-dws) for a reply-capable DWS deployment. For an ingress-only Trigger such as GitHub, use one qualifying event and require its Core receipt, Session execution, and expected Core result. |
| CUA | Start the candidate with the [CUA configuration](../../README.md#enable-a-remote-computer). In an Issue or Ticket Session, ask the Agent to run the selected CUA check and report its result. Verify the tool call, target, and output in the Session evidence, then read back the Agent's result. For a PTY case, read its terminal status. |
| Deployment or ingress change | Start the selected [Supervisor deployment or standalone Core](../../README.md#manage-a-deployment). Verify readiness on the effective Core and MASS addresses. Then complete one selected message flow through the changed deployment path and read back its result. |

### Agent smoke with controlled ingress

1. Prepare an isolated [Core configuration](../../config.example.yaml). Configure
   `sessions.router.runtimeRef` and `sessions.router.model` for the selected
   Agent. Make the native CLI and its test credentials available in the MASS
   process environment. If you need a custom Runtime, configure it in MASS
   and select it by name. Set `SUPERAGENT` to the absolute candidate path
   and `CORE_CONFIG` to the YAML path. Specify the test daemon in the file (or
   add `--shared-massd` for an isolated user instance). Start Core on its own and read
   `endpoint` from the ready record. [MASS Runtime configuration](../../../massd/README.md#configure-runtime-and-session-defaults)

   ```sh
   "$SUPERAGENT" core serve --config "$CORE_CONFIG"
   ```

2. In another shell, set `SUPERAGENT` to the absolute candidate path,
   `CORE_URL` to the isolated Core origin, and `TRIGGER_TOKEN_FILE` to its
   `credentials/triggers.token` file. Set `SMOKE_ID` to a new ID for this run.
   Pass the trigger credential through curl's header input. Keep shell tracing
   off while reading it.

   ```sh
   : "${SUPERAGENT:?set the candidate path}" "${CORE_URL:?set the Core origin}"
   : "${TRIGGER_TOKEN_FILE:?set the Trigger token file}" "${SMOKE_ID:?set a run ID}"
   "$SUPERAGENT" observe status --endpoint "$CORE_URL"

   submit_smoke() (
       trigger_token=$(cat "$TRIGGER_TOKEN_FILE") || return
       [ -n "$trigger_token" ] || return 1
       payload=$(jq -nc --arg id "$SMOKE_ID" '{
           operationId: $id,
           message: {
               sourceMessageId: $id,
               threadId: ("smoke:" + $id),
               content: [{type: "text", text: ("Acceptance check " + $id +
                   ". Use reply_trigger_message once for this Message. " +
                   "Include the check ID and the sum of 17 and 25. " +
                   "Then mark routing ignored with the reason acceptance check completed.")}]
           },
           replyTarget: {type: "smoke"}
       }') || return
       printf 'Authorization: Bearer %s\nX-Superagent-Source: acceptance-smoke\nX-Superagent-Account-Id: isolated\n' "$trigger_token" |
           curl --fail --silent --show-error --max-time 15 --header @- \
               --header 'Content-Type: application/json' --data-binary "$payload" \
               "$CORE_URL/apis/core/v1/trigger-messages"
   )
   submit_smoke
   ```

3. Set `MESSAGE_ID` and `EVENT_ID` from the receipt's `messageId` and
   `eventId`. Run the first three commands below. Verify that the event
   recipient has kind `router` and set `BINDING_ID` to the current Router
   binding ID. Then run the history and Outbox reads. Repeat reads within the
   time budget chosen for the run. Follow `nextCursor` in history if needed.

   ```sh
   "$SUPERAGENT" observe trigger-messages "$MESSAGE_ID" --endpoint "$CORE_URL"
   "$SUPERAGENT" observe internal-events "$EVENT_ID" --endpoint "$CORE_URL"
   "$SUPERAGENT" observe session-bindings --endpoint "$CORE_URL"
   curl --fail --silent --show-error --max-time 15 \
       "$CORE_URL/apis/core/v1/session-bindings/$BINDING_ID/history"
   "$SUPERAGENT" observe outbox-messages --message-id "$MESSAGE_ID" --endpoint "$CORE_URL"
   ```

   Require an accepted Message, a `sent` initial event, and a Session turn that
   processed the input and invoked the reply tool. Confirm turn completion
   in the Session history or use `superagent inspect-session-binding` with
   the Core admin token file to observe the Session return to `idle`.
   Require one Outbox item for the Message ID with the check ID and `42`.
   Require the final routing state to be `ignored`. The controlled reply
   target leaves the item pending until cleanup.

### Final end-to-end test with DWS

Use the release configuration in the target deployment after all selected
components are ready. Use an authorized DWS test conversation with replies
enabled and one Trigger owner for the Source and Account. For self chat,
configure the exact native conversation ID and an intake rule that matches the
test input. Check the DWS Trigger's `consumerReady` status before sending.

Send one message from the selected conversation. Include a unique check ID,
ask the Issue to calculate `17 + 25`, and ask for one reply containing the
check ID and the result. Ask the Issue to complete with the check ID in its
completion reason and evidence of the overall result. For a fresh Thread, give
Router the test Issue title and an existing absolute test workspace. If the
release requires Ticket execution, ask the Issue to delegate the calculation,
verify the Ticket's reply and complete the Ticket, and then complete the Issue.

- [ ] **Core admission.** Look up the native input ID through the
  [Trigger receipt API](../api/core.md#submit-message) using the Trigger's Source
  and Account ID. Match the returned Message ID, Thread ID, and initial event
  to the test input. In `superagent observe trigger-messages MESSAGE_ID`, record
  the routing relation and its Issue.
- [ ] **Session execution.** Run `superagent observe internal-events
  --message-id MESSAGE_ID`. Verify the event sent to the Issue and, if Router
  handled the input, the sent route request. Read the corresponding
  SessionBinding and its [stored history](../api/core.md#trusted-resource-reads). Verify the
  selected Runtime and an Agent turn for the check ID.
- [ ] **Business result.** Run `superagent observe issues ISSUE_ID` for the Issue
  in the routing relation. Require `status: completed` and read
  `statusContent` and the `issue_completed` event references. Verify that they identify the
  check ID and substantiate the overall result of `42`. Run
  `superagent observe outbox-messages --message-id MESSAGE_ID` and require exactly
  one reply to the test input with the check ID and `42`.
- [ ] **Delegated result, if applicable.** Run
  `superagent observe tickets --issue-id ISSUE_ID` to find the delegated Ticket.
  Run `superagent observe tickets TICKET_ID`. Require `status: completed` and
  check `statusContent`. Run `superagent observe internal-events --ticket-id TICKET_ID`.
  Resolve each `internal_event` reference in `ticket_completed` with
  `superagent observe internal-events EVENT_ID`. Match reply content and
  SessionBinding to the assigned work and verification history.
- [ ] **Channel confirmation.** Require `sent` on that Outbox item with no
  uncertain receipt. Match any native task ID to the DWS send result. For
  stopped test-owned Triggers, `superagent triggers dws inspect-evidence
  --config DWS_CONFIG` exposes saved send evidence by Outbox ID. Record the
  native conversation and message IDs when the channel supplies them.
- [ ] **User-visible reply.** Read back the reply in the original conversation
  as the receiving account. Match the check ID and `42`, and match the native
  message ID when available. Record the channel readback separately from
  Core's Outbox state.

Use `--endpoint` with each `observe` command to specify the target Core origin.

## Record the result and verify cleanup

Record one result for each selected case. Include the run ID, test level,
scenario, time, candidate SHA and binary digests, deployment arrangement,
configuration revision, actual dependencies, expected result, and observed
IDs or redacted readbacks. Use **Passed**, **Failed**, or **Not run** and record
the reason for each failed or unrun check.

Even if a check fails, stop the test-owned processes and verify their listeners
and Agent or Trigger workers have exited. In a running target deployment,
verify that test-owned Sessions have stopped or closed and any CUA handles
have reached their terminal state. Remove or retain test-owned data according
to the environment's retention policy. Record the observed cleanup result and
any outstanding resources before closing the run.
