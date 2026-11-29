# Verify Superagent external interfaces

## Watchdog with real Claude Code

Set `SUPERAGENT_WATCHDOG_REAL_CLAUDE` to the authorized Claude Code executable.
Supply the account's supported Claude authentication. Set `SUPERAGENT_CORE`
to reuse a Superagent binary. The test starts a local Core with temporary
state and seeds the target Watchdog event.

```sh
go test ./superagent/tests/systemintegration/watchdog -run '^TestWatchdogRealClaude$' -count=1
```

Verify the Watchdog result cites the seeded event and reports confirmed
release. Record the Agent version, model and account configuration, and
test result.

## Real Trigger

Choose the authorized Trigger, Core endpoint, source, account, and test
event. Use the Trigger's own CLI to check the configuration, start the
Trigger, and read readiness. Compare the Core receipt to the original
source message ID. If the scenario sends a reply, match the Outbox record
to the native send receipt and read the reply in the selected conversation.
[Trigger CLI procedures](../../triggers/README.md) and
[external interface checks](../../docs/acceptance.md#system-integration-testing).
