# Measure Trigger admission and dispatch

Run commands from the repository root after completing setup in the
[development guide](../../../docs/development.md). Build a candidate with
`mise run superagent:build`, or pass the absolute path to an existing
`-trimpath` build without the race detector. The fixture builder always enables
the race detector, so its binaries are excluded from performance runs.

```sh
mise run superagent:test:perf -- -core "$PWD/bin/superagent" \
  -warmup 1s -duration 5s -interval 100ms -concurrency 1 \
  -event-bytes 4096 -report /tmp/superagent-trigger-dispatch.json
```

The test starts the candidate Core with a private SQLite data directory and
a loopback HTTP listener. It uses a controlled MASS peer with a real WebSocket
transport, Service, and temporary stores. The Trigger fixture submits a unique
Message per request through the public API. The event size is the UTF-8 byte
count of its text block. Core may deliver a reference when the text exceeds
the dispatch budget.

Warmup and steady phases offer one burst per interval at the base concurrency.
Each burst finishes before the next starts. The pressure phases double and
quadruple the base concurrency while the MASS peer rejects Router input with
`resource_exhausted` and `session_delivery_overloaded`. Core must keep the
accepted Messages and their unsettled Internal Events visible. A probe to an
independent Issue must reach `sent` during pressure. At downshift, the peer
accepts Router input again and the load returns to the base concurrency. The
test verifies every accepted Message by its source identity, every settled
event by its original ID, and each accepted delivery against the peer's record.
The test checks Core exit, loopback listener closure, and temporary data cleanup.

The JSON report records the binary SHA-256 and Go build settings, the host
platform, workload, accepted Messages and their throughput, and the count and
rate of Internal Events settled within each offering window. Settlement
percentiles measure from the start of a Trigger request to its Core
`sentAt` timestamp and include events that finish after the offering window.
Admission percentiles measure from request start to receipt read. The report
also records Core RSS before and after each offering window, delayed bursts,
the cumulative backlog after each pressure phase, and rejected peer batches.
A delayed burst started at least
one interval later than scheduled. Use the actual offering window and delayed
burst counts when comparing runs.

| Test | ISTQB level | Non-functional goal and execution |
| --- | --- | --- |
| `TestTriggerDispatchPressure` | Component Integration Testing | Reliability under a bounded rejection. The regular offline race suite checks concurrent admission, Issue isolation, backlog settlement, and recovery. |
| `superagent:test:perf` | Component Integration Testing | Performance efficiency and reliability under a repeatable workload. Run separately from the PR correctness suite. |
| EventStore scale acceptance and `massd:test:perf` | Component Testing and System Testing, respectively | EventStore scale and recovery, plus massd throughput, latency, pressure, and recovery with a controlled native peer. See the [massd performance guide](../../../massd/docs/performance.md). |

Compare candidates on the same host and filesystem with the same workload.
Derive capacity and latency thresholds separately using repeated runs at the
intended workload. The scenario measures Core delivery through MASS input
acceptance. Agent execution, live channels, and deployment capacity require
separate measurements.
