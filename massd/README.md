# Run the MASS daemon

`massd` serves Runtime and Session operations over WebSocket JSON-RPC. Run it as a standalone daemon or embed it with [`massd.Start`](pkg/massd/instance.go). See the [Quick start](../docs/quick-start.md) for a local demonstration and [Connect Core to MASS](../superagent/README.md#connect-core-to-mass) for Superagent deployment with a shared or external daemon.

## Configure a standalone instance

Run `mise run massd:build` from the repository root. Run `bin/massd --help` for flags and defaults.

`massd` listens on `ws://127.0.0.1:24368/jsonrpc`, stores state under `~/.mass`, and reads `~/.mass/config.yaml` when present. Use `--config` to select another YAML file. Flags take precedence over file values. The daemon resolves relative `dataDir` paths from the configuration file's directory. Pass an absolute path to `--data`. To restart the current release, use its current absolute data directory.

Set `sessionIdleTimeout` in YAML or pass `--session-idle-timeout` to control idle Session close. The default is `10m`. Use `0` to disable automatic close. See the [idle eligibility and retry rules](../harness/modules/service/session.md#session-空闲自动-close).

When `tokenFile` is unset, loopback RPC connections require no authentication. For an authenticated loopback instance, put these settings in a YAML file and pass that file to `bin/massd --config` (or pass `--token-file`).

```yaml
dataDir: /absolute/owned/data
listen: 127.0.0.1:24368
tokenFile: /absolute/private/massd.token
```

Use the WebSocket URL in the startup JSON as `MASS_URL`. For authenticated connections, supply the token through `MASS_TOKEN`. Direct non-loopback listeners require TLS and a token file. A token grants instance-wide access. Read the [WebSocket deployment contract](../harness/bindings/websocket.md#认证与部署) before configuring a proxy or browser Origin.

Check HTTP `GET /readyz`, then run `bin/massctl runtime list` against the reported WebSocket URL. A ready response confirms that `massd` accepts RPCs. A successful native operation requires a usable Agent CLI and credentials in the daemon environment.

### Listen on a local Unix socket

On macOS and Linux, set `socket` instead of `listen` in YAML, or pass `--socket /absolute/private/run/massd.sock`. Create the socket's parent directory with mode `0700` first. Use an absolute path without symlinks; macOS has a shorter socket path limit than Linux. The daemon requires `tokenFile`, creates a mode `0600` socket, and never replaces an existing path. Use a private token file with a high-entropy token.

The startup JSON lists both the logical WebSocket `url` and the physical `socket`. Supply both to `massctl --url <url> --socket <socket> runtime list` and set `MASS_TOKEN` as for TCP. For the readiness probe use `curl --unix-socket <socket> http://localhost/readyz` (or configure TLS verification and use HTTPS for a TLS listener). A socket failure does not trigger discovery, daemon startup, or TCP fallback.

### Use the per-user shared instance

On macOS and Linux, [Supervisor discovers or starts the companion `massd`](../superagent/README.md#connect-core-to-mass)
when no explicit MASS connection is configured. Standalone Core opts in with
`--shared-massd`. The shared daemon uses
`~/.massd/run/massd.sock`, `~/.massd/run/token`, and `~/.massd/data`. It
does not read the standalone `~/.mass/config.yaml` or adopt embedded
data. The daemon stays up after Superagent and its launching terminal exit.

To inspect its Runtimes, use:

```sh
MASS_TOKEN="$(cat "$HOME/.massd/run/token")" \
  massctl --url ws://localhost/jsonrpc --socket "$HOME/.massd/run/massd.sock" runtime list
```

Its log is `~/.massd/run/massd.log`. Run `massd shared stop` with the
matching binary only when you intend to stop this instance for **all**
local clients. Stop the consumers first to prevent another launch.
Discovery does not replace a live or unverifiable owner, an incompatible
instance, or an unrecognized data directory. For updates, follow the
[shared-instance upgrade steps](../docs/upgrading.md#upgrade-the-per-user-shared-instance).

### Preserve the data directory

For a fresh rollout with independent state, set `dataDir` to a separate, empty directory and keep the previous directory. For a restart, stop the current owner and start MASS with the same directory and `metaStore.backend`. After `/readyz` succeeds, use `massctl runtime list` to verify the saved Runtimes.

To initialize SQLite authority for a new instance, use an empty directory. If the directory contains a legacy `metadata.sqlite` projection, arrange a separate migration before reusing it.

For a consistent backup, stop the writer and copy the directory with its layout and recovery files. In the default SQLite MetaStore, preserve `metadata-authority.sqlite` and `.metadata-sqlite.json` together. For the file MetaStore, preserve the resource files and metadata recovery records. In either case, EventStore's event files and recovery materials are authoritative. `history.sqlite` is a rebuildable query database. Back up the native Agent store separately if you need to resume Sessions.

Changing `metaStore.backend` requires a separately verified migration or a fresh data directory. A missing authority database with its marker still present requires restoration from verified backup. See the [storage contract](../harness/bindings/storage.md) for ownership and recovery rules and the [SQLite layout decision](docs/adr/0001-distinguish-sqlite-authority-from-legacy-projection.md) for the reason behind the separate formats.

For the v4-to-v6 release, follow the [fresh-directory cutover](../docs/upgrading.md#cut-over-from-mass-json-rpc-v4-to-v6).

For the current RuntimeCore, `launch`/`connect` configuration, `envPolicy` removal, and WAL schema upgrade, follow [Cut over to RuntimeCore, launch and connect config, and current WAL](../docs/upgrading.md#cut-over-to-runtimecore-launch-and-connect-config-and-current-wal).
See [Cut over to structured capabilities and tools](../docs/upgrading.md#cut-over-to-structured-capabilities-and-tools) and [earlier `massd` upgrades](../docs/upgrading.md#massd-upgrades) for the `archived` Session check, the SQLite format upgrade, and the WebSocket route change.

## Operate a Session

Use `bin/massctl runtime --help` and `bin/massctl session --help` to discover operations. Use `bin/massctl session get review -n demo` to read a Session by name, or `bin/massctl session get "$SESSION_ID"` to read it by its MASS ID (`status.sessionId`), not its native ID.

Install and sign in to the native Agent CLI in the daemon environment. Use an absolute `--cwd` on the Agent host. To observe a newly created Session, start `massctl session watch` and wait for `subscription.ready` on stderr before sending input. Use `session history` to read committed events and `--after` to continue with the returned cursor. Closing a watch or ending an RPC wait leaves admitted work running.

Use `massctl session archive "$SESSION_ID"` to close and hide an inactive Session. Add `--force` to attempt an interrupt and close even with work pending. A failed close leaves the archive flag intact. Use `session list --archive only` or `--archive all` to find archived Sessions. You can still read committed history by ID. Use `session unarchive` to restore visibility or `session resume` to reconnect and restore visibility. Codex also supports native archive and unarchive by ID. See the [archive contract](../harness/modules/service/session.md#session-归档).

`session close` releases the Session connection and preserves its identity and history. Use `session resume` to reopen that Session. MASS supplies the saved ID, working directory, permissions and current options to the SDK. A successful result must match the saved ID. A failed resume never creates a replacement. After changing a Runtime, make sure the selected Agent can still access the original Session. If resume reports `session_recovery_missing`, restore the original recovery material in the selected Runtime's native store before retrying. Query `session get` for the saved reason if the response is lost. Use `runtime stop` to stop the Runtime and its remaining Sessions.

Use the [Go client](pkg/client/README.md) to answer a current interaction. The [JSON-RPC contract](../harness/bindings/jsonrpc.md) defines transport, methods, and errors.

### Configure Runtime and Session defaults

Standalone and ordinary shared `massd` check for missing `codex` and `claude` Runtimes before serving, then five minutes after each scan finishes. A missing name is added as an editable, stopped Runtime with `fullAccess` only if the daemon discovers a trusted CLI with a supported version. The check runs the CLI's version command, not a Session, and does not save the resolved path or version. Existing names are left alone, including after uninstalling a CLI. Deleting a default Runtime while the CLI is still discoverable lets a later scan recreate it with a new UID and default permissions. Use `massctl runtime list` to check which names are available.

An empty `RuntimeConfig` launches the selected CLI on the daemon host. Codex defaults to `app-server` over stdio. Both Codex and Claude accept a `launch` object with an absolute `executable`, optional absolute `dir`, `args`, `env` and `envFrom`. Without `executable`, each cold start rechecks the first matching entry on the daemon's `PATH` for trust, without an extra discovery version probe. If a GUI or service did not inherit a new PATH directory, restart the daemon with the updated environment or configure a trusted absolute executable yourself. `--executable` selects launch mode and preserves other launch fields.

MASS requests Claude's native user-message replay on new attachments. A confirmed replay of a MASS input displays the original question, not any handoff background. A successful send without a matching observation does not establish a native user message. To opt out, set `launch.args` to include `--replay-user-messages=false` and start a new Runtime run. Opting out can leave inputs absent from ordinary chat history when the SDK cannot verify that the CLI operates without echoes.

Codex can also launch a listener or connect to an existing server. Use one mode per configuration. A listener accepts an absolute Unix socket URL or a loopback IP with a port and no path. Set `listen` directly and omit transport flags from `args`. Connections accept Unix sockets, loopback WS and verified WSS. Omit user information, queries and fragments. Stopping a connected Runtime closes its connection and leaves the external server running. Session paths refer to the Agent host.

```sh
massctl runtime create local --type codex --config-json '{"launch":{"listen":"unix:///tmp/mass-local.sock"}}'
massctl runtime create shared --type codex --config-json '{"connect":{"url":"ws://127.0.0.1:8765"}}'
massctl runtime update shared --type claude --config-json '{}'
```

`--config-file` and `--config-json` replace the complete configuration. Changes to type, mode or address take effect on the next start. The current run keeps its original snapshot. Coordinate concurrent edits to the same Runtime.

Set `env` to an array of entries. Each entry has a `name` and exactly one of `value` or `valueFrom`. Use `value` for ordinary settings, including empty strings. Use `valueFrom.fileKeyRef` for a credential or `envFrom` to import an entire file.

```json
{
  "launch": {
    "env": [
      {"name": "OPENAI_BASE_URL", "value": "https://models.example.com/v1"},
      {"name": "OPENAI_API_KEY", "valueFrom": {"fileKeyRef": {"path": "/run/secrets/agent.env", "key": "API_KEY"}}}
    ],
    "envFrom": [
      {"fileRef": {"path": "/etc/mass/agent.env"}}
    ]
  }
}
```

File references use absolute paths on the daemon host. Write `NAME='literal value'` assignments. The SDK starts with the daemon environment, then applies `launch.envFrom` imports in order. Explicit `launch.env` entries override imported values, including when the explicit value is empty. The SDK resolves files once per Runtime start. Runtime configuration stores references and explicit `value` entries. Keep credentials in the referenced files. `envPolicy` is no longer supported or stripped automatically; if your configuration still uses `envPolicy` or the object form of `env`, see [remove `envPolicy`](../docs/upgrading.md#remove-envpolicy-from-runtime-config-files) or [convert `env` to an array](../docs/upgrading.md#convert-runtime-env-object-to-array-format).

See [Session defaults](../harness/modules/runtime/session-defaults.md) for how the daemon applies `tools`, `mcpServers`, and permission presets. See the [main Session configuration contract](../harness/modules/runtime/session-config.md) for initial `--model` and `--effort` and for transient `session set-config` calls. Wait for each configuration call before sending the next change or input when order matters.

MCP file references use paths on the daemon host. The native SDK reads them when it opens or restores a Session. Give only trusted callers permission to submit Runtime and Session configuration. Literal HTTP header values are stored in the spec and readable by authorized clients. Review the [MCP header decision](../harness/adr/0002-mcp-http-header-values.md) when choosing how to supply credentials.

### Retained history load

Start the Runtime and choose a new MASS Session name. Supply the original native Session ID and its absolute working directory. For Claude, the effective `CLAUDE_CONFIG_DIR` selects the native store. If it is empty or unset, Claude uses `.claude` under the Runtime's effective `HOME`. For Codex, configure `CODEX_HOME` on the Runtime if the app-server needs a nondefault native store. See [Runtime source selection](../harness/modules/runtime/design.md#配置与恢复).

```sh
bin/massctl -o json session load imported -n demo --runtime agent \
  --cwd /absolute/owned/project --session-id ORIGINAL_NATIVE_ID
bin/massctl -o json session get imported -n demo
```

Poll `session get` for `historyLoad`. Wait for `historyLoad.completed=true` and `historyLoad.deliveryCompleted=true` before sending input. Read the imported events with `session history`. Successful load retains the original restored connection. Use `session cancel-load --load-id` with the original receipt's ID to cancel an unfinished load. See the [load contract](../harness/modules/service/load.md) for the meaning of native completion, delivery, and cleanup evidence.

## Export telemetry

Standalone `massd` uses the shared OTLP environment variables documented in [Enable Core telemetry](../superagent/docs/operations/telemetry.md#enable-core-telemetry) (see the [local telemetry guide](../superagent/docs/operations/telemetry.md) for Collector setup and query examples). Configure the native Agent CLI's environment separately if it exports its own telemetry.

In proxy deployments, preserve the `Mass-Trace-Context` Upgrade response header so the Go client can forward request trace context. In the trace backend, filter on `service.name=massd` and the RPC span name; for `session/load`, inspect the child `mass.session.load` span for background settlement.

## Verify the implementation

Use the [acceptance guide](docs/acceptance.md) to select an offline test or a real Agent check. Use the [recording guide](docs/recording.md) to capture consumer material or diagnose recording failures.

### Go JSON-RPC transport notes

The Go transport implements the [Go JSON-RPC binding](../harness/bindings/go-jsonrpc.md) on top of [`sourcegraph/jsonrpc2`](https://github.com/sourcegraph/jsonrpc2) `Conn` via a WebSocket `ObjectStream` adapter (without maintaining a library fork):

- **Pre-decode frame checks**: The stream adapter validates text frame types, duplicate keys, JSON-RPC version, envelope fields, missing vs. explicit `null` IDs, open JSON number precision, and batch rejection before messages enter `Conn`.
- **Ordered dispatch and bounded buffering**: Initialization, in-flight ID checks, and subscription slot reservations run synchronously before `AsyncHandler` dispatches slow handlers. Pre-validation errors, replies, and notifications share one write-deadlined serialized output path so independent goroutines cannot reorder ready/close notifications, broadcast callbacks do not block on network writes, and Go subscriptions buffer through a single bounded channel with coordinated send/close.
- **Explicit error mapping**: `OperationError` and internal errors are mapped explicitly rather than using default `HandlerWithError`, preventing unsanitized `err.Error()` strings from leaking to clients.

## Architecture decisions

- [ADR 0001: Give SQLite metadata authority its own layout](docs/adr/0001-distinguish-sqlite-authority-from-legacy-projection.md) — Why SQLite MetaStore authority uses `metadata-authority.sqlite` and `.metadata-sqlite.json` separately from legacy `metadata.sqlite` projections.
