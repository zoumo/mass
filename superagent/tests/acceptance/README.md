# Verify a Superagent release candidate

## Candidate smoke

Select the release binaries, the actual Agent CLI, the model, and an isolated
Core configuration. Set `sessions.router.runtimeRef` and
`sessions.router.model` in the Core configuration. Provide the authorized
Agent credentials to MASS. Submit one test message. Verify
the Core receipt, completed Session turn, and reply.
[Agent smoke procedure](../../docs/acceptance.md#agent-smoke-with-controlled-ingress).

## Target deployment

Choose the authorized target deployment, release binaries, Trigger, and
channel. Verify readiness before sending a test message. Read back the Core
receipt, Session execution, business result, and channel delivery. Record
candidate identities and cleanup evidence with the result.
[Target deployment procedure](../../docs/acceptance.md#final-end-to-end-test-with-dws)
and [cleanup checks](../../docs/acceptance.md#record-the-result-and-verify-cleanup).
