# Measure massd component performance

Run commands from the repository root after completing tool and cache setup in the [development guide](../../docs/development.md). Build a candidate with
`mise run massd:build`, or use the absolute path to a retained release build.
The task requires Go build metadata for a `-trimpath` binary without race
instrumentation.

## Run a comparable baseline

```sh
mise run massd:test:perf -- --massd "$PWD/bin/massd" --mode steady \
  --sessions 3 --rate 10 --event-bytes 8192 --warmup 2s \
  --duration 6s --repeat 2 --sample-interval 1s > /tmp/massd-baseline.json
```

The rate applies to each Session. Each Session submits one work request per
phase. Its controlled Codex peer sends paced complete facts on the native
protocol stream. The Go client subscribes before work and samples
`session.get` during the phase. The daemon opens real event and metadata stores
in a private temporary directory. Use `--meta-store file` to select the file
metadata store. Use `--scratch` to keep the test data on a specific filesystem.

Increase `--duration` for a sustained run. Keep candidate comparisons on the
same machine and filesystem, with the same storage backend, settings, and
background load. The history verification runs after the measured phases.
Long or high-volume runs need disk space for the generated durable facts and
their query projection.

## Verify pressure and recovery

```sh
mise run massd:test:perf -- --massd "$PWD/bin/massd" --mode stress \
  --sessions 3 --rate 10 --step-rates 16,22 --event-bytes 16384 \
  --duration 4s --sample-interval 500ms > /tmp/massd-stress.json
```

Stress mode steps through the supplied rates and returns to the base rate.
By default it pauses reads on an extra WebSocket observation at the peak.
The regular observer on that Session and observers on other Sessions keep
reading. The paused observation must expose either `resource_exhausted` with
`slow_subscriber`, or abnormal WebSocket closure. Independent Sessions must
complete work during the pause. A later input must complete after downshift.
Every observed fact must appear once in public history with the same event ID.
Use `--slow-subscriber off` for a rate-only stress run.

## Read the report

The JSON output identifies the candidate digest and Go build, the environment,
and all configured workload settings. Each phase records the scheduled sends,
native writes, RPC admissions, observed facts, and verified historical facts.
Rates use the actual phase wall time. Latency percentiles have approximately
8% bucket resolution. Samples include cumulative daemon CPU time, RSS, file
descriptors, and event latency since the previous sample.

A short calibration drives the same paced encoder and a draining pipe at the
highest selected rate. Calibration overrun means the generator could not
sustain the schedule in that run. The loaded phases report their own schedule
lag and overruns. Interpret those values alongside actual throughput and
errors. Record the workload and separately agree on deployment-specific
thresholds before using these observations as capacity targets.

A missing required overload result, failed completion, history mismatch,
generator calibration failure, or failed cleanup makes the task exit nonzero.
When a run starts, the JSON report retains completed measurements even if a
later check fails. The default offline gates continue to run the deterministic
Service overload tests.
