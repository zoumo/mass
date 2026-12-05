# Superagent Exporter

The exporter mirrors selected Superagent Issues as Multica parent cards and
their Tickets as child cards. Each Report becomes a top-level note on its Ticket
card. The exporter updates card titles, descriptions, status, and parent
relationships. Multica retains human comments, labels, assignees, and
subscriptions.

## Configure and run

For continuous sync with the Core in the same stack, see
[Export from Compose](../README.md#export-from-compose).

### Run standalone

Copy [config.example.json](config.example.json). Set `coreEndpoint` and point
`operatorTokenFile` to that Core's private `credentials/admin.token` file.
Use a Core release that supports Issue/Ticket change lists.

Set `multica.workspace` to a workspace UUID or slug. Set `multica.project`
to a project UUID or a unique title in that workspace. Sign in to the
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
an exporter is running. Keep the database across restarts and stop any
older exporter before upgrading.

The database is bound to the Core endpoint, the resolved Multica server,
workspace, project, and Issue scope. Stop the exporter before changing the
CLI profile or server. To change the source or destination, review the
existing Core metadata and pending writes before using another state file.

### Moving mirrored cards between projects

The exporter checks a bound card's project before updating it. Multica CLI
0.9.0 cannot make a card update or a Report note conditional on the card's
current project. If the card moves during a sync, the exporter can write to it
in the new project. Keep project moves separate from exporter runs.
The CLI's `issue update --project` flag moves the card.

## Enable Report notes

Set `multica.noteSupportVerified` only after confirming that the CLI profile's
server handles `/note` before it dispatches mentions or assignee work. The
exporter also checks the CLI build for the verified stdin behavior. If
either check is missing, it leaves Reports pending and continues to
reconcile other cards.

The exporter publishes Reports in Core order. `meta.multica.issueId` stores the
card ID on each Core Issue or Ticket. A Ticket can also have
`meta.multica.lastPublishedReportId`. A replacement child card starts its
Report history from the beginning. The exporter recovers an uncertain card
create only by the marker for that specific persisted attempt. A source ID alone cannot identify a card
when multiple Core deployments export to the same project. Note recovery
checks the exact Report marker on the bound Ticket card.

## Recover a pending write

Keep the SQLite database when troubleshooting. Candidate logs identify the
Core source ID, operation stage, and error category. If the exporter confirms
that the write command did not start, it retries the write after backoff, even
after a graceful shutdown. If the result is unknown, the exporter looks for the
exact marker instead of sending the write again. The candidate remains pending
if the marker is missing. Check the configured project, the card or note, and
the writer's access. Restoring access lets the exporter resume recovery on its
next retry.

See the [upgrade guide](../../docs/upgrading.md#upgrade-the-superagent-exporter)
for both the existing Issue/Ticket exporter and the older Topic/Issue exporter.
