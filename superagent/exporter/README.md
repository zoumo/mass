# Superagent Exporter

`superagent-exporter` mirrors selected Superagent Topics and their Issues into a
Multica project. Core remains authoritative; the exporter only reads Core over
HTTP and writes the managed fields of the mirror cards through the `multica` CLI.

## Configure

Start from `config.example.json`. The state file is bound to `coreId`, the
Multica workspace/project, `topicCreatedAtFrom`, and `includeSummaries`.
Changing one of those bindings requires a new state file.

`topicCreatedAtFrom` limits the parent Topics by creation time. Issues inherit
that range: an Issue whose parent Topic is older is skipped even when the Issue
itself is new. `includeSummaries` is off by default. When enabled, Core returns
bounded Issue goals, current blocker summaries, and the current Report summary
in the same `view=sync` read. Report history, messages, Sessions, tool logs,
attachments, credentials, and local paths are never exported.

## Run

Use an explicit Multica profile and verify the configured workspace and project
before the first run.

```sh
go run ./cmd/superagent-exporter run --config /path/to/config.json --once
go run ./cmd/superagent-exporter run --config /path/to/config.json --interval 1m
```

The continuous runner retains process state and backs off after errors. A
single successful round leaves both Topic and Issue cursors durable. Stop it
with `SIGINT` or `SIGTERM`.

## Recover

The fixed-size state file contains only the configuration binding, Topic and
Issue cursor/high-water pairs, and at most one pending write. On restart the
exporter first resolves that pending write:

- a pending Topic or Issue is looked up by exporter metadata and its description
  marker;
- a pending Issue also requires its already-confirmed parent card;
- if the result cannot be confirmed, the pending write and the affected page
  cursor remain unchanged and the run stops instead of creating another card.

After recovery, pages are replayed from the last durable cursor. Card writes are
idempotent by source key, so replay updates the same cards without duplicating
them. Multica comments, labels, assignees, subscribers, and other user-managed
fields are left untouched. New cards do not start an Agent, and updates use
`--no-start`.
