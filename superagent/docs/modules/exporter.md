# Superagent Exporter

The exporter mirrors selected Superagent Issues as Multica parent cards and
their Tickets as child cards. Each `ticket_reply` event becomes a top-level note on its Ticket
card. The exporter updates card titles, descriptions, status, and parent
relationships. Multica retains human comments, labels, assignees, and
subscriptions.

## Configure and run

For continuous sync with the Core in the same stack, see
[Export from Compose](../../README.md#export-from-compose). Compose defaults to
`<rootDir>/exporter-state/state.sqlite`. To keep an existing Compose queue,
follow the
[Compose upgrade steps](../../../docs/upgrading.md#preserve-compose-state-when-upgrading).
The standalone exporter still uses the path in its JSON configuration.

### Run standalone

Copy [exporter-config.example.json](exporter-config.example.json). Set `coreEndpoint` and point
`operatorTokenFile` to that Core's private `credentials/admin.token` file.
Use a Core release that supports Issue/Ticket change lists.

Set `multica.workspace` to a workspace UUID or slug. Sign in to the
intended server with the Multica CLI as the operating system user who runs
the exporter. Use `multica config show` and `multica auth status` to check
the CLI's saved server and session.

Omit `multica.profile` to use the CLI's default profile selection. To select a
named profile, set its exact name and use `multica --profile NAME` for the
checks above. The exporter does not supply a server flag or inherit
`MULTICA_*` environment overrides and agent context. It does not log in for
you.

`issueCreatedAtFrom` selects Issues created at or after the given RFC 3339
timestamp. Tickets inherit their Issue's scope. Omit the field to include
all Issues.

```sh
go build -o bin/superagent-exporter ./cmd/superagent-exporter
bin/superagent-exporter run --config /path/to/config.json --once
bin/superagent-exporter run --config /path/to/config.json
```

The continuous command polls every `interval` and retries failed candidates
with per-object backoff. Stop it with `SIGINT` or `SIGTERM`. The `--once` command
returns a nonzero status if a scan fails or candidates remain pending.

Use one exporter instance and one SQLite `stateFile` per Core deployment.
The process locks the database itself, so an alias cannot open a queue that
another exporter is using. Keep the database and its journal together on a
local filesystem. Do not hard-link the database or move or replace it while
an exporter is running. Reuse state version 4 across restarts. When upgrading
from earlier versions, stop the old exporter, preserve its files and choose
a fresh state path for the new deployment.

The database is bound to the Core endpoint, the resolved Multica server and
workspace, and the Issue scope. Stop the exporter before changing the
CLI profile or server. To change the source or destination, review the
existing Core metadata and pending writes before using another state file.

### Choose an initial project

Set `multica.project` to a project UUID or a unique title to place new cards
in that project. If you omit it, the exporter does not pass `--project`.
Multica creates a parent card without a project. A child inherits its
parent's project if the parent has one.

The exporter updates existing cards and adds reply notes anywhere in the
configured workspace that the CLI account can access. Moving a card to
another project in that workspace keeps its binding and notes. Changing
`multica.project` does not move cards or require a new state file.
The exporter resolves the project only when it needs to create a card.

## Enable reply notes

Set `multica.noteSupportVerified` only after confirming that the CLI profile's
server handles `/note` before it dispatches mentions or assignee work. The
exporter also checks the CLI build for the verified stdin behavior. If
either check is missing, it leaves replies pending and continues to
reconcile other cards.

The exporter publishes replies in Core order. `meta.multica.issueId` stores the
card ID on each Core Issue or Ticket. A Ticket can also have
`meta.multica.lastPublishedReplyId`. To recover an uncertain card create, the
exporter searches the workspace for the exact marker for that persisted
attempt. A source ID alone cannot identify a card when multiple Core
deployments export to the same workspace. Note recovery checks the exact
reply marker on the bound Ticket card.

## Recover a pending write

Keep the SQLite database when troubleshooting. Candidate logs identify the
Core source ID, operation stage, and error category. If the exporter confirms
that the write command did not start, it retries the write after backoff, even
after a graceful shutdown. If the result is unknown, the exporter looks for the
exact marker instead of sending the write again. The candidate remains pending
if the marker is missing. Check the configured workspace, the card or note, and
the writer's access. Restoring access lets the exporter resume recovery on its
next retry.

Multica CLI 0.9.0 returns the same issue 404 for a deleted card and for a
card the account cannot see. The exporter logs `multica_card_unavailable`,
keeps the binding and reply progress, and retries the same card ID. It
does not create a replacement. Other objects that do not depend on the
unavailable card continue to sync. Restore access or restore the original
card to resume sync.

See the [upgrade guide](../../../docs/upgrading.md#upgrade-the-superagent-exporter)
for fresh state and restart requirements.
