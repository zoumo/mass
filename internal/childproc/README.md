# Single-generation child processes

`Start` starts a command with exactly the supplied environment and a new Unix
session. It owns the direct child's sole `exec.Cmd.Wait`. `Stop` requests
termination once; cancellation abandons only the caller's wait. All completed
waits return the same result. Check `CanReplace` before starting another
generation of the same slot. A nonzero exit and a cleanup failure are distinct.
The start context rejects an already canceled launch; it does not own the
child's lifetime after launch.

On macOS and Linux the unreaped session leader pins the numeric group identity
throughout cleanup, even if it exits before its helpers. The session leader
cannot move to a different group. Before TERM or KILL, the supervisor checks
the leader's parent, start identity, and group. It does not reap the leader
until it has finished sending signals. After reaping it only probes for group
absence, never sends another signal to that identifier. Missing ownership
evidence, a failed reap, or a group that cannot be confirmed gone yields
`cleanup_unknown`. A bounded settlement does not imply recovery of a child
stuck in the kernel, zombies that an outer reaper will not reap, descendants
that leave the group, or processes remaining after the supervisor dies.

When enabled, the first stdout frame must be newline-terminated and at most
4096 bytes including the newline. Stdout and stderr are drained independently
of startup consumption and sink writes. Each retains the last 32 KiB; an
optional live sink has a queue of at most 64 KiB and may drop bytes under
backpressure. Both drop and tail-truncation counts are recorded. The sink must
be an exclusively owned nonblocking `*os.File` with write-deadline support
(for example, the writer returned by `os.Pipe`); ownership transfers even when
startup fails. Do not change its blocking mode or deadlines while it is owned
by the child. Log shutdown uses a shared drain deadline and reports errors.

Supervisor forwards serving diagnostics live through a bounded log pipe and an
isolated relay, without letting blocked stderr delay child cleanup. Retained
tails and counters remain available for error reporting. Preflight consumes
the captured stderr diagnostic and never starts the serving generation when
preflight cleanup is unknown.

Managed components receive the expected direct parent PID explicitly. They
check it before initialization, after locking their slot, before writing
startup output, and while the process runs. Parent loss cancels the component.
The child keeps the slot lock during bounded shutdown and signals only its
own session's original group if helpers remain. Deadline escalation kills the
group including the child; verification after escalation requires an outside
observer. Normal lock release closes the generation's descriptor, never
unlinks the shared lock file. Standalone components do not use this binding.
