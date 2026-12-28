package childproc

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestChildProcLeaderExitsWithInheritingHelper(t *testing.T) {
	for _, operation := range []string{"natural", "stop"} {
		t.Run(operation, func(t *testing.T) {
			sentinel := startTestChild(t, Spec{
				Program: "/bin/sh", Args: []string{"-c", "printf 'sentinel\n'; exec /bin/sleep 60"}, StartupFrame: true,
			})
			if line, err := sentinel.Startup(t.Context()); err != nil || line != "sentinel\n" {
				t.Fatalf("sentinel startup: %q, %v", line, err)
			}

			release := filepath.Join(t.TempDir(), "release")
			script := `
trap 'exit 0' TERM
/bin/sh -c 'trap "" TERM; printf "%s\n" "$$"; exec /bin/sleep 60' &
while [ ! -e "$1" ]; do /bin/sleep 0.02; done
exit 42
`
			handle := startTestChild(t, Spec{
				Program: "/bin/sh", Args: []string{"-c", script, "fixture", release},
				StartupFrame: true, TermGrace: 250 * time.Millisecond,
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			line, err := handle.Startup(ctx)
			if err != nil {
				t.Fatal(err)
			}
			helperPID, err := strconv.Atoi(strings.TrimSpace(line))
			if err != nil {
				t.Fatal(err)
			}
			helper, err := readProcess(helperPID)
			if err != nil || helper.group != handle.Identity().PGID || helper.parent != handle.Identity().PID {
				t.Fatalf("helper ownership: %+v, %v", helper, err)
			}
			t.Cleanup(func() {
				if current, err := readProcess(helperPID); err == nil && current.start == helper.start && !current.exited {
					_ = unix.Kill(helperPID, unix.SIGKILL)
					t.Errorf("observer had to kill helper %d", helperPID)
				}
			})

			var result Result
			if operation == "natural" {
				if err := os.WriteFile(release, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				select {
				case <-handle.Inactive():
				case <-ctx.Done():
					t.Fatal("leader exit was not observed")
				}
				leader, observeErr := readProcess(handle.Identity().PID)
				if observeErr != nil || !leader.exited || leader.start != handle.Identity().ProcessStart || leader.group != helper.group {
					t.Fatalf("unreaped leader did not pin group identity: %+v, %v", leader, observeErr)
				}
				result, err = handle.Wait(ctx)
				if result.ExitCode != 42 || result.WaitErr == nil || result.ExpectedStop {
					t.Fatalf("natural exit facts: %+v", result)
				}
				if result.ExitedAt.IsZero() || result.FinishedAt.Sub(result.ExitedAt) < 225*time.Millisecond {
					t.Fatalf("helper did not outlive the leader's exit: %+v", result)
				}
			} else {
				result, err = handle.Stop(ctx)
				if !result.ExpectedStop {
					t.Fatalf("expected requested stop: %+v", result)
				}
			}
			if err != nil || result.CleanupErr != nil || !result.Escalated || !result.CanReplace() || result.LogErr != nil {
				t.Fatalf("cleanup terminal: %+v, %v", result, err)
			}
			assertGone(t, handle.Identity().PID, helperPID, -handle.Identity().PGID)
			alive, err := readProcess(sentinel.Identity().PID)
			if err != nil || alive.exited || alive.start != sentinel.Identity().ProcessStart {
				t.Fatalf("unrelated sentinel was affected: %+v, %v", alive, err)
			}
		})
	}
}

func TestChildProcConcurrentStopSharesResult(t *testing.T) {
	handle := startTestChild(t, Spec{
		Program: "/bin/sh", Args: []string{"-c", "trap '' TERM; printf 'ready\n'; exec /bin/sleep 60"},
		StartupFrame: true, TermGrace: 100 * time.Millisecond,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := handle.Startup(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := handle.Wait(ctxWithCanceledParent(ctx)); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-stop wait: %v", err)
	}
	if _, err := handle.Stop(ctxWithCanceledParent(ctx)); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancellation: %v", err)
	}
	results := make([]Result, 12)
	var waits sync.WaitGroup
	for index := range results {
		waits.Go(func() {
			result, err := handle.Stop(ctx)
			if err != nil {
				t.Error(err)
			}
			results[index] = result
		})
	}
	waits.Wait()
	result, err := handle.Wait(ctx)
	if err != nil || result.Signal != syscall.SIGKILL || !result.ExpectedStop || !result.Escalated || !result.CanReplace() {
		t.Fatalf("terminal: %+v, %v", result, err)
	}
	for _, other := range results {
		if !reflect.DeepEqual(result, other) {
			t.Fatalf("different terminal results: %+v / %+v", result, other)
		}
	}
	assertGone(t, handle.Identity().PID, -handle.Identity().PGID)
}

func TestChildProcSlowLogSinkDoesNotDelayStartupOrWait(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	handle := startTestChild(t, Spec{
		Program:      "/bin/sh",
		Args:         []string{"-c", "/bin/dd if=/dev/zero bs=4096 count=256 >&2 2>/dev/null; printf 'ready\n'; exit 0"},
		StartupFrame: true, LogSink: writer, LogGrace: 75 * time.Millisecond,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if line, err := handle.Startup(ctx); err != nil || line != "ready\n" {
		t.Fatalf("startup behind slow logs: %q, %v", line, err)
	}
	result, err := handle.Wait(ctx)
	if err != nil || result.WaitErr != nil || !result.CanReplace() || !result.LogWriteFailed || !errors.Is(result.LogErr, os.ErrDeadlineExceeded) {
		t.Fatalf("terminal: %+v, %v", result, err)
	}
	const written = 4096 * 256
	if result.DroppedLogBytes == 0 || len(result.StderrTail) != tailLimit || result.TruncatedTailBytes != written-tailLimit {
		t.Fatalf("log accounting: dropped=%d tail=%d truncated=%d", result.DroppedLogBytes, len(result.StderrTail), result.TruncatedTailBytes)
	}
	delivered, err := io.Copy(io.Discard, reader)
	if err != nil || uint64(delivered)+result.DroppedLogBytes != written {
		t.Fatalf("sink closure/accounting: delivered=%d dropped=%d err=%v", delivered, result.DroppedLogBytes, err)
	}
}

func TestChildProcBadStartupAndFailedExec(t *testing.T) {
	for _, test := range []struct {
		script string
		err    error
	}{
		{"/bin/dd if=/dev/zero bs=4096 count=3 2>/dev/null; printf '\nmore\n' ", ErrStartupFrameTooLong},
		{"printf incomplete", ErrStartupFrameIncomplete},
	} {
		handle := startTestChild(t, Spec{Program: "/bin/sh", Args: []string{"-c", test.script}, StartupFrame: true})
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		if _, err := handle.Startup(ctx); !errors.Is(err, test.err) {
			t.Errorf("%s: %v", test.script, err)
		}
		result, err := handle.Wait(ctx)
		cancel()
		if err != nil || !result.CanReplace() || result.WaitErr != nil {
			t.Fatalf("terminal: %+v, %v", result, err)
		}
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	handle, err := Start(t.Context(), Spec{Program: filepath.Join(t.TempDir(), "missing"), LogSink: writer})
	var startErr *StartError
	if handle != nil || !errors.As(err, &startErr) || startErr.Stage != "exec" || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed launch: %v, %v", handle, err)
	}
	if _, err := writer.WriteString("closed"); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("launch leak: %v", err)
	}
}

func TestChildProcLostIdentityDoesNotSignalGroup(t *testing.T) {
	handle := startTestChild(t, Spec{
		Program: "/bin/sh", Args: []string{"-c", "printf 'ready\n'; exec /bin/sleep 60"}, StartupFrame: true,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := handle.Startup(ctx); err != nil {
		t.Fatal(err)
	}
	foreign := &Handle{identity: handle.Identity()}
	foreign.identity.ProcessStart += "-stale"
	escalated, err := foreign.cleanGroup(time.Millisecond, time.Millisecond)
	terminal := Result{Reaped: true, CleanupErr: unknownCleanup(err)}
	if err == nil || escalated || terminal.CanReplace() || !errors.Is(terminal.CleanupErr, ErrCleanupUnknown) {
		t.Fatalf("refused cleanup: %+v, %v", terminal, err)
	}
	if owner, err := handle.owner(); err != nil || owner.exited {
		t.Fatalf("stale handle affected live sentinel: %+v, %v", owner, err)
	}
}

func startTestChild(t *testing.T, spec Spec) *Handle {
	t.Helper()
	handle, err := Start(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		result, err := handle.Stop(ctx)
		if err != nil || !result.CanReplace() {
			t.Errorf("child cleanup: %+v, %v", result, err)
			if owner, ownerErr := handle.owner(); ownerErr == nil && !owner.exited {
				_ = unix.Kill(handle.Identity().PID, unix.SIGKILL)
			}
		}
	})
	return handle
}

func assertGone(t *testing.T, identities ...int) {
	t.Helper()
	for _, identity := range identities {
		if err := unix.Kill(identity, 0); !errors.Is(err, unix.ESRCH) {
			t.Errorf("observer still sees PID/PGID %d: %v", identity, err)
		}
	}
}

func ctxWithCanceledParent(parent context.Context) context.Context {
	ctx, cancel := context.WithCancel(parent)
	cancel()
	return ctx
}
