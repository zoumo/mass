# Run a Superagent Trigger

DWS collects DingTalk Messages and sends replies through the Core Outbox.
GitHub collects Issue and PR changes from GitHub.com notifications. Build both
with `mise run superagent:build` from the repository root. Use
[`superagent serve`](../../README.md#manage-a-deployment) to manage Core
and the Triggers together.

## Bind a Trigger to Core

Standalone Triggers store state under `trigger-state/` beside their YAML.
Set `SUPERAGENT_CORE_ENDPOINT` to the Core origin and
`SUPERAGENT_TRIGGER_TOKEN` to the Core Trigger credential.
[Supervised Triggers](../api/supervisor.md#trigger-instances) own separate
deployment slots and receive their Core origin and credential from Supervisor.
Keep each adapter's database and sidecars together.

Use one DWS adapter per Core source and account. The same adapter collects all
configured conversations and consumes their Outbox. Keep the adapter's database
and its adjacent `dws.sqlite.dws-sends` directory together on persistent
storage. The local owner lock rejects another process under the same OS user
with the same Core origin, source, and account, even when the profile or state
path differs. Deploy one owner across hosts, OS users, and Core endpoint aliases.
The lock operates on one host under one OS user and compares the configured
origins. For replies, the adapter uses the shared Trigger token and declares
its `source` and `accountId`.

### Connect to Core on another host

Set `SUPERAGENT_CORE_ENDPOINT` to an HTTP or HTTPS origin. HTTP carries the Core token
and Message contents in clear text.

For direct access, use the address and port that receive the request or the
hostname configured in Core's `listen`. For HTTPS through a reverse proxy, set
the upstream `Host` to that Core address and port. Trigger requests ignore redirect responses and proxy environment
settings. The status server binds to a system-assigned loopback port. Read
the published `statusEndpoint` before running the status command.

## Configure the DWS Trigger

1. Copy [the DWS example](../../triggers/pkg/config.example.yaml) to your run directory. Put
   `dws` on `PATH` and log in. Set `profile` to an existing `corpId:userId`
   to override the current profile. The Trigger resolves the account and
   its native openDingTalk ID at startup.
2. Add the scopes you need. `direct` collects messages from the other
   participant. `selfChat` looks up the native self conversation ID. Each
   group uses its configured native conversation ID. Every matched message
   carries a reply target for its original conversation and message.
3. Configure at least one match rule per enabled scope. Rules apply before the
   optional group prompt is appended. Quote a prefix with trailing whitespace.
4. Check the configuration and start the Trigger. Query the local status origin
   printed by `serve`. `consumerReady` becomes true after every configured
   subscription reports ready.

   ```sh
   bin/superagent triggers dws check --config /absolute/run/dws.yaml
   bin/superagent triggers dws serve --config /absolute/run/dws.yaml
   bin/superagent triggers dws status --endpoint "$STATUS_ENDPOINT"
   ```

The adapter includes the native sender and available source time in the text
content block. The adapter saves native reply and quote identities, then sends
Core an opaque reply target and any confirmed Outbox reference.

### DWS discussion threading and state

The DWS Trigger applies the configured `prefix`, `contains`, and `regex` rules
to ordinary messages. A matching message starts a discussion whose Thread is
identified by its source, account, conversation, and root native message ID.

A quoted reply joins the original discussion. The Trigger first checks its local
record of confirmed submissions. On a miss, it reads the quoted messages from
DWS to find the root. A reply bypasses text matching after the Trigger has
confirmed a submission in that discussion. If nobody in the discussion has been
forwarded, the reply can start work by matching its own text and still uses the
root message ID for its Thread. If DWS cannot establish the root within the
lookup budget, a reply that matches its own text starts an independent Thread,
and the Trigger records the resolution outcome in its diagnostics.

Use a fresh DWS state directory (`trigger-state/dws.sqlite` beside the
configuration file for standalone Triggers) for SQLite schema v6. The local
forwarding index starts empty; keep the previous state directory if you need its
history. The Trigger writes the confirmed forwarding record and clears or
settles the queue entry in one SQLite transaction. An interrupted submission
retries with the prepared message and Thread ID, and the forwarding index stores
message identities and an input digest.

### Recover DWS intake and replies

Check the Trigger's local status for `stopReason`, backlog, and
`permanentFailures`. Core admission settles a queued Message only after a
complete accepted or duplicate receipt. The Trigger retries uncertain intake
with its original identity. At capacity, it stops subscription intake and
attempts to drain the queue. On restart, the adapter begins processing durable input before subscribing.
It can resume subscriptions while unresolved matches are held. Recovery starts at the SQLite queue commit. Messages that
arrive during a subscription interruption or before that commit depend on DWS
redelivery.

The adapter saves each send intent, native task, and result before updating Core.
After a restart, it polls the saved task or resubmits the saved result. A missing
native task permits another attempt after the Core retry deadline. The adapter
holds potential echoes and quoted replies while their native identity is unclear.
Unrelated input can still reach Core. `held` and `outboundEchoes` report local
matching activity.

Stop the adapter before inspecting or changing its state. Inspect evidence to
find a native input ID or send attempt ID. After checking native DWS history, use
`release-input` to admit one verified input. Use `dismiss-send` if you have
verified that an unknown send did not deliver. Both commands retain the reason.

```sh
bin/superagent triggers dws inspect-evidence --config /absolute/run/dws.yaml
bin/superagent triggers dws release-input <native-id> --reason "<reason>" --config /absolute/run/dws.yaml
bin/superagent triggers dws dismiss-send <attempt-id> --reason "<reason>" --config /absolute/run/dws.yaml
```

The Trigger adds the built-in DingTalk reaction `思考` after Core accepts
a Message. It switches the reaction to `Done` after the first confirmed reply.
The Trigger confirms `Done` before removing `思考`. It saves the feedback state
and allows up to five attempts per reaction step across restarts.

On shutdown, the Trigger stops its owned DWS consumers and attempts to admit
pending Messages and save known reply results. If it reports an unconfirmed
consumer exit, check that consumer through DWS before restarting.

## Follow GitHub account notifications

1. Copy [the GitHub example](../../triggers/github.config.example.yaml) to your run directory.
   Use `repos` to limit the repositories. Each entry uses `repo` for its
   `owner/name` and can add a `prompt` for newly queued Messages. Omit `repos`
   or set it to `[]` to accept all accessible repositories.
   `pollIntervalSeconds` defaults to 60.
2. Configure one token source under `auth`. Supervised GitHub supports
   `tokenFile` and `ghUser`; `tokenEnv` is standalone-only.

   | Field | Value |
   | --- | --- |
   | `tokenFile` | A private regular file containing a GitHub access token. Relative paths start at the directory containing the YAML file. |
   | `ghUser` | A GitHub.com username already authenticated with [GitHub CLI](https://cli.github.com/manual/gh_auth_login). Put `gh` on the service user's `PATH`. |
   | `tokenEnv` | The name of an environment variable containing a GitHub access token. |

   Use a token with `notifications` or `repo` scope. Private repositories and
   their Actions readback require `repo` access and any organization
   authorization. (Upgrading from `SUPERAGENT_GITHUB_TOKEN`? See
   [Upgrading MASS](../../../docs/upgrading.md#migrate-superagent_github_token).)

   Startup resolves the token once for serving. With `ghUser`, the service
   looks up the specified GitHub.com login non-interactively and verifies
   that `GET /user` matches it. It does not fall back to environment tokens
   or the active GitHub CLI account. Restart after rotating a token or
   refreshing the GitHub CLI login.
   In a supervised deployment, Supervisor rejects reuse of its management token
   before forwarding a request to Core. The running Core generation also checks
   that the GitHub token (and file, if used) is distinct from its effective external MASS
   credential, including aliases and a replacement at the configured MASS path.
   Saving Core configuration does not change that check until the new generation starts.

   To switch accounts, stop the sender, change only the credential and restart
   with the same Core and state file. One process owns the file at a time.
   The numeric `/user` ID selects the queue, polling history, rate limits,
   retry state and reply evidence. Switching back resumes that account.
   Token rotation for the same ID resumes the same state. Before upgrading,
   review [GitHub state migration](../../../docs/upgrading.md#upgrade-github-state-from-v7-to-v8).

3. Run `check` and `serve`. The Trigger identifies the token owner through
   `GET /user`. `check` also reads the Notifications API. Query the local
   status origin printed by `serve` for successful polls, failed readbacks, PR
   tracking, backlog, and Core receipts.

   ```sh
   bin/superagent triggers github check --config /absolute/run/github.yaml
   bin/superagent triggers github serve --config /absolute/run/github.yaml
   bin/superagent triggers github status --endpoint "$STATUS_ENDPOINT"
   ```

A fresh database considers notification versions from its startup boundary.
Restart with the same database to retain checkpoints and pending deliveries.
Notifications are the only way the Trigger discovers Issues and PRs. It
accepts mentions, direct review requests, and other supported Issue or PR
notifications, including updates to a previously followed discussion. The
notification reason describes the thread, not whether each comment mentions the
account. A new notification version can yield several changes after the Trigger
reads the object and its discussion. Closed Issues and closed or merged PRs
do not trigger discussion reads. The Trigger can recover only the history
GitHub exposes. It leaves read status and the inbox unchanged.

Each repository listed under `repos` allows Markdown replies to Issue and PR
main discussions by default. Set `replyEnabled: false` on an entry to disable
replies for that repository. If you omit `repos` or set it to `[]`, the Trigger
accepts notifications without enabling replies for any repository. These
settings apply to standalone and supervised deployments.

In repositories with replies enabled, new Issue, PR, and main discussion
comment messages carry a reply target for `reply_trigger_message`. Inline review, Actions,
and existing messages do not get reply targets. Only an explicit external reply queues a comment.
A reply becomes `sent` when the Trigger confirms the GitHub comment and Core
records the delivery result.

Give the dedicated GitHub account permission to comment on each enabled
repository. Run one sender for each GitHub Source and Account on the same Core.
When you replace a sender, follow [Replace a GitHub sender on an existing
Core](#replace-a-github-sender-on-an-existing-core) to keep its delivery evidence.

The Trigger can retry when Core explicitly refuses a send because it is temporarily
unavailable. The Trigger does not send a second comment if the first result is unknown. It
checks the original discussion for up to 24 hours. If it cannot confirm the
comment, Core reports `github_reconciliation_expired` and keeps the reply marked
`uncertain`. Check the original discussion before asking for a new reply.

Turning off `replyEnabled` stops new comments in that repository. The Trigger
can still check earlier attempts and report confirmed deliveries to Core. It
suppresses main discussion comments by its own account and notification-only
messages in enabled repositories and in discussions with confirmed or
possibly delivered replies. Rejected and rate-limited replies do not count as
delivery evidence. If the Trigger cannot confirm a main discussion comment's
author ID, it leaves the readback pending and retries. It does not publish a
notification-only message in its place. After the readback succeeds, changes
from other users enter Core.

The status command shows `outbox.confirmed`, `outbox.unknown`, and
`outbox.uncertain` counts for the active account from `github.sqlite`. These counts describe retained
evidence, not Core's Outbox backlog. To look up a confirmed comment, query the
same database. Bind `:account_id` as the decimal text from `accountId` in status.

```sql
SELECT outbox_id, comment_id, comment_url FROM github_outbox_evidence
WHERE account_id = :account_id AND phase = 'sent';
```

If Core rejects a submission with a non-retryable `conflict`,
`request_too_large` or `invalid_argument`, the Trigger logs `github_message_rejected` and continues
with the next message from that repository. To inspect retained rejections in
the GitHub state database, run:

```sql
SELECT repository, sequence, message_id, rejection_code FROM github_pending
WHERE account_id = :account_id AND rejection_code <> '' ORDER BY repository, sequence;
```

The row retains the original payload. The backlog counts messages still awaiting
delivery. Authentication failures and unknown outcomes retry the same payload.

### Filter GitHub delivery by label

`labelFilterEnabled` defaults to `false`. Set it at the top level of the
the GitHub configuration; it reuses
the existing `stateFile`. The value is a YAML boolean and is read at startup, so
restart the Trigger after changing it. No environment variable or CLI flag
overrides it.

With the default `false`, the Trigger does not read labels or treat `ignore` and
`follow-up` specially. Existing queues and snapshots are retained on upgrade.

With `labelFilterEnabled: true`, the Trigger only inspects two full GitHub label
names, compared case-insensitively:

| Label | Effect |
| --- | --- |
| `mass-agent/ignore` | Blocks delivery for an Issue or PR; takes priority over every other label. |
| `mass-agent/follow-up` | Admits an open Issue. An Issue without it is blocked. |

An unadmitted Issue is admitted only when it is open and carries
`mass-agent/follow-up`. A PR follows unless it carries `mass-agent/ignore`.
`mass-agent/needs-triage`, `mass-agent/needs-info`, and all other labels do not
change the decision, and the Trigger never modifies labels.

The Trigger checks labels after a notification identifies an object. Adding a
label by itself does not discover an Issue or schedule discussion reads. The
first admission for an Issue submits its current context once: title, body,
link, and a bounded summary of earlier discussion. Restarts and repeated
notifications share that admission and do not replay history. Upgrades retire
old repository and discussion schedules without deleting snapshots or queues.

Policy, label observations, snapshot cursors, and queue settlement are stored per
object in the existing `github_snapshots` table and `github_pending` queue. When
a label check confirms that an object is blocked, the Trigger settles that
object's unsent queued messages in one transaction, except queued Actions
completions when the PR only closed or merged. It keeps the object's snapshots,
cursors, and Outbox evidence for auditing; other objects continue normally. If
the label read fails, that object becomes `unverified` and its delivery is held
without assuming the labels are absent.

When a notification arrives for a previously followed object that is allowed
again, the Trigger establishes a silent baseline from the current body and
discussion, including PR reviews. Actions tracking establishes its own baseline
without waiting for discussion. Only changes after the respective baseline are delivered; the
baseline does not send a summary or replay earlier events. Pending items settled
while blocked or during recovery never become deliverable again, and a resubmit
with the same fixed message identity is the only retry of an unknown delivery
receipt.

Notification fallback is sent only for an object revision not already covered
by a delivered event or recovery baseline. A comment or other event that object
reconciliation already delivered is not repeated as a notification-only message,
and a label change alone does not create a fallback message.

Switching at startup follows these transitions:

- `false` to `true`: pending and tracked objects are rechecked before anything
  is sent. Blocked items are settled and provably allowed items keep their queue
  position. If a queued legacy Issue lacks a snapshot, its pending work can
  establish the silent baseline without a new notification or a recurring
  scan. A baseline sends no new messages; retry uses the original queued payload.
- `true` to `true`: persisted policy, cursors, and recovery state resume without
  admitting blocked objects again.
- `true` to `false`: the original flow resumes immediately. Items settled by a
  confirmed label check stay settled; items held only as `unverified` continue
  through the original queue without another label check.
- `false` to `true` again: labels are read fresh and previously followed objects
  go through the recovery baseline before new delivery.

While the filter is enabled, the GitHub status response reports per-object
`state` (`follow`, `blocked`, `recovering`, or `unverified`), the last
successful `checkedAt`, `reason`, `inFlight` result, and `lastError` under
`repositories.<owner/repo>.objects`. These are object checkpoints, not
scheduled discussion reads. Pending notification readbacks appear under
`repositories.<owner/repo>.streams`. The stored object policies stay dormant
and are omitted from the active status while the switch is off.

The GitHub Trigger uses the parent URL as the Thread ID for new messages.
Issue objects and comments use `https://github.com/{owner}/{repo}/issues/{number}`.
PR messages use `https://github.com/{owner}/{repo}/pull/{number}`.
Both URLs use lowercase owner and repository names, with no query, fragment,
or trailing slash. The Trigger does not migrate existing Issue Thread IDs or
their subscriptions.

In `pullRequests.add`, submit the canonical PR URL. A PR message
starts with a text block for the body and source facts. It then includes the PR
URL and any distinct observation URL, such as a comment permalink or Actions
run page, in that order as `resource_link` blocks with no `mimeType`.

A qualifying notification for
an open PR starts one Actions stream before discussion readback. A discussion
error does not delay Actions tracking.
The first Actions read establishes a baseline without a Message. Later polls
sample the current head and its matching test-merge commit. For each revision,
the Trigger keeps the latest run per workflow and trigger event, and the latest
attempt of that run. A new completion or changed conclusion can yield a Message
without ending tracking. A newer head does not invalidate an already queued
Message; the receiving agent determines whether it is still applicable.
Tracking stops when the PR merges, closes, or is blocked by policy. Merging or
closing does not cancel queued Actions completions or their retries;
`mass-agent/ignore` still blocks those messages when label filtering is enabled.
The PR needs another qualifying notification to resume tracking. See the
[PR routing contract](../api/core.md#pull-request-registration-and-subscriptions).

## Replace deployed Triggers

### Start Triggers on a new Core

For a new Core without existing Outbox or Trigger state, use unused paths for
both databases. Do not reuse a retired deployment's state as a new slot.
Each Trigger initializes its own database.
If the deployment replaces an old one, stop the old Triggers and retain their
state.

On restart, use the same paths, source, and account to recover queued
Messages, GitHub checkpoints, and DWS send evidence.

### Replace a GitHub sender on an existing Core

1. Stop the old sender.
2. Configure the replacement for the same Core, GitHub source, and GitHub
   account. Use the original GitHub state file to retain pending
   Messages, checkpoints, and delivery evidence.
3. Start the replacement. Check its local status for readiness and backlog.
   Read a delivered Message's receipt from Core by its original `sourceMessageId`.

If the original database is missing, keep outbound replies paused and
reconcile earlier attempts against GitHub. Do not start a replacement with
an empty database to take over an existing Outbox.

Run `mise run superagent:test` to exercise Core and the Triggers with local channel
fixtures. Use `bin/superagent triggers --help` to discover the command groups.
