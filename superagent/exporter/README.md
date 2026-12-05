# Superagent Exporter

The exporter mirrors selected Superagent Issues as Multica parent cards and
their Tickets as child cards. Each Report becomes a top-level note on its Ticket
card. The exporter updates card titles, descriptions, status, and parent
relationships. Multica retains human comments, labels, assignees, and
subscriptions.

## Configure and run

Copy [config.example.json](config.example.json). Set `coreEndpoint` and point
`operatorTokenFile` to the Core instance's private `credentials/admin.token`
file. Set a stable `coreId` unique to the Core deployment. Card markers include
this ID. Use a Core release that supports Issue/Ticket change lists.

Set `multica.serverUrl`, `multica.workspace`, and `multica.project` for the
destination. The project accepts a UUID or a unique title in the workspace.
An empty `multica.profile` selects the CLI's base profile. To use a named
profile, set its exact name. Authenticate the profile with the Multica CLI.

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
The process locks this file and binds it to the Core endpoint and ID, the
resolved Multica target, and the Issue scope. Keep the database across
restarts. Coordinate changes to the destination with the Core metadata
before moving a source to another project.

## Enable Report notes

Set `multica.noteSupportVerified` only after confirming that the configured
server handles `/note` before it dispatches mentions or assignee work. The
exporter also checks the CLI build for the verified stdin behavior. If
either check is missing, it leaves Reports pending and continues to
reconcile other cards.

The exporter publishes Reports in Core order. `meta.multica.issueId` stores the
card ID on each Core Issue or Ticket. A Ticket can also have
`meta.multica.lastPublishedReportId`. A replacement child card starts its
Report history from the beginning. The exporter checks exact markers to
recover card or note writes with an uncertain result.

## Recover a pending write

Keep the SQLite database when troubleshooting. Candidate logs identify the
Core source ID, operation stage, and error category. An unknown result remains
pending if the exporter cannot find an exact marker. Check the configured
project, the card or note, and the writer's access. Restoring access lets the
exporter resume recovery on its next retry.

See the [upgrade guide](../../docs/upgrading.md#upgrade-the-superagent-exporter)
to move from the old Topic/Issue exporter without changing its files or cards.
