# Smoke a massd release candidate

Run one provider at a time from the repository root. Use an absolute path to the massd binary you intend to release, an absolute path to an installed native CLI, and a model available to the selected account.

Supply authentication through the environment. For Codex, set `OPENAI_API_KEY` or `CODEX_ACCESS_TOKEN`. The runner passes the value to Codex login over stdin and configures the CLI to keep the resulting credentials in the private run directory. For Claude, set `ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, or `CLAUDE_CODE_OAUTH_TOKEN`. The runner passes one selected credential to the CLI. It uses a new HOME and provider config for each run.

```sh
mise run test:acceptance -- massd-smoke \
  --massd /absolute/path/to/bin/massd \
  --provider codex \
  --cli /absolute/path/to/codex \
  --model "$CODEX_SMOKE_MODEL" > /var/tmp/massd-codex-smoke.json

mise run test:acceptance -- massd-smoke \
  --massd /absolute/path/to/bin/massd \
  --provider claude \
  --cli /absolute/path/to/claude \
  --model "$CLAUDE_SMOKE_MODEL" > /var/tmp/massd-claude-smoke.json
```

The JSON on stdout identifies the candidate SHA-256, CLI version, platform, requested model, and each check. An observed model appears only when the public event stream supplies a model option. Codex confirms native acceptance in its input receipt. Claude can confirm the write while leaving native acceptance unknown. The assistant completion marker, session state, and history readback provide separate evidence for both providers.

The process exits with a nonzero status if any required phase fails or a prerequisite is missing. Use `--timeout` to change the startup and turn budget. The runner checks runtime stop, recorded Agent processes, the daemon group, and the loopback listener. It removes the private directories and retains structured results in the JSON report. Use [the recording guide](recording.md) to capture or replay native traffic.

To verify the runner itself against a controlled Codex peer, build massd with the release flags and set `MASS_SMOKE_TEST_CANDIDATE` to that absolute binary path. Run the command below. This check uses a local fixture, exercises the failure paths, and requires no model credentials.

```sh
mise exec -- go test -count=1 -v -run TestControlledCandidateSmoke ./massd/tests/componentintegration/smoke
```
