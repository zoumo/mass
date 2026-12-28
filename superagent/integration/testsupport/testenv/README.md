# Supervisor process test environment

Use `testenv.New(t)` before allocating test-owned dependencies. Start an
isolated MASS process, seed any offline Runtime declarations through its RPC
endpoint, and then start the prebuilt Supervisor. The dedicated MASS process
executes the actual MASS server library in a separate invocation of the suite
test binary. It does not run `cmd/massd` or exercise shared-daemon discovery.
Hook `testenv.MassChildArg` in the suite's `TestMain` to dispatch it.

Both process sessions are bound to the test host. The fixture registers cleanup
at acquisition, stops Supervisor before MASS, and checks that its listeners and
locks are available again. Use `testpeer.CodexSocket` for isolated, short Unix
peer paths; Slice 05's Supervisor still requires a TCP connection to MASS.

The component-integration inventory discovers `TestTestenvRuntimeSockets` and
`TestTestenvCleanup` automatically. The former is the focused first regression:
it needs a candidate `superagent` executable via `SUPERAGENT_CORE` or
`MASS_OFFLINE_FIXTURES`, and no separate MASS or protocol peer artifact. To
avoid building during an authorized probe, use a revision-matched prebuilt
Supervisor test executable:

```sh
GOMAXPROCS=2 GOFLAGS=-p=1 GOWORK=off GOPROXY=off GOSUMDB=off \
  SUPERAGENT_CORE=/absolute/path/superagent \
  /absolute/path/supervisor.test -test.v -test.count=1 -test.parallel=1 \
  -test.timeout=90s -test.run='^TestTestenvRuntimeSockets$'
```

`TestTestenvCleanup` uses a separate observation process to capture ownership
and release across normal, partial, canceled, Fatal, panic, SIGKILL and
overlapping fixture cases. A fallback signal is reported as a failure, not as
evidence that normal parent-loss handling worked.
