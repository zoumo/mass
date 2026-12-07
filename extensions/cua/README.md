# CUA tools

Superagent Core exposes these tools through its `cua-mcp` HTTP MCP in managed
Issue and Ticket Sessions.
[Configure CUA and migrate an existing deployment](../../superagent/README.md#enable-a-remote-computer)

## Select a computer

Call `list_computers` to get the online computer IDs. Pass `computer_id` for
new operations when more than one computer is online. With one online
computer, Core can select it for you.

## Run a short command

Call `space_bash` with `command` and optional `timeout` in seconds. The tool
returns stdout, stderr, and the exit status. When the Relay disconnects
during execution, the tool can report an unknown outcome.

## Desktop tools

Use `list_windows`, `get_window_state`, `click`, `type_text`, and `press_key`
on targets with DriverService enabled. Pass the same `computer_id` when you
read a window and when you use an element token from that read.

Request a screenshot through `get_window_state` with
`include_screenshot: true`. Omit `screenshot_out_file` to receive the PNG as
an MCP image content block.

## Run an interactive command

1. Call `pty_start` with an `operation_id`, the command as `argv`, and an optional working directory as `cwd`. Pass `computer_id` if multiple computers are online. If the start outcome is uncertain, retry with the same ID and arguments.
2. Call `pty_read` with the returned `handle` and `cursor`. Keep reading from `next_cursor` until the program asks for input. Read `data_base64` when you need the original bytes. A `lost` range reports bytes the target can no longer return.
3. Call `pty_write` separately with the same handle and `sequence: 1`. Use `text` or `data_base64`. Include a newline when the program expects a line. If the result is uncertain, retry with the same sequence and bytes. Increase the sequence after a confirmed write.
4. Call `pty_read` again with the last confirmed cursor. Read the output through `output_end_cursor` and check the exit code once the process reports `exited`. To terminate a running process, call `pty_stop` and read back its exit status.

After a Relay interruption, retry the read with the original handle and the
last confirmed cursor once the target reconnects. Use the same binding even
if the HTTP connection changes. Handles expire when Core restarts or reclaims
idle PTY state. Reusing an `operation_id` after that point can start a new
process. After `pty_stop`, you can still read retained output and exit status
until the state or the target's retained output expires.
