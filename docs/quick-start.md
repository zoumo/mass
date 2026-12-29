# MASS quick start

Run the commands from the repository root. Prepare the pinned tools and Go cache using the [development guide](development.md).

## Run the offline demonstration

```sh
mise run massd:test:entrypoints
```

The demo starts temporary `massd` and `massctl` processes with synthetic Codex
and Claude protocol peers. A passing run verifies Session creation, input,
interactions, live events, saved history, cancellation, close, and resume. It
requires neither an agent account nor a model call.

## Start a local daemon

1. Build the daemon and CLI.

   ```sh
   mise run massd:build
   ```

2. Start `massd` with a fresh data directory and a free loopback port. Pass an
   empty YAML file to use a separate configuration for this run.

   ```sh
   run_dir=$(mktemp -d)
   printf '{}\n' > "$run_dir/config.yaml"
   bin/massd --config "$run_dir/config.yaml" --data "$run_dir/data" --listen 127.0.0.1:0
   ```

   Wait for `massd` to print a JSON object with a `url` such as
   `ws://127.0.0.1:49152/jsonrpc`.

3. In another terminal, replace `PORT` with the port in the printed URL.

   ```sh
   bin/massctl --url ws://127.0.0.1:PORT/jsonrpc runtime list
   ```

   The daemon [adds missing `claude` and `codex` entries](../massd/README.md#configure-runtime-and-session-defaults)
   only for CLIs it can discover on its own PATH. Each new entry is stopped
   and sets `fullAccess` as the default permission preset for its Sessions.

4. Press Ctrl+C in the daemon terminal to stop the service.

The Runtime list may be empty before you install the native CLIs. To create a
Session and send input, install and sign in to the corresponding agent CLI in
the daemon environment. Put that CLI on the daemon's `PATH` or configure its
absolute executable path. Follow the [massd guide](../massd/README.md#configure-a-standalone-instance)
for local defaults, authentication, and creating or observing a Session.
