// replaypeer connects a daemon's native Agent stdio to the Replay library.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/zoumo/agent-sdk-go/replay"
	"golang.org/x/sys/unix"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "MASS Replay peer:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errors.New("expected replay action and fixture directory")
	}
	fixture, err := replay.Open(args[1])
	if err != nil {
		return err
	}
	switch args[0] {
	case "record":
		if len(args) < 3 {
			return errors.New("expected native Agent executable")
		}
		result, err := fixture.RecordAgent(ctx, replay.RecordAgentOptions{
			Command: args[2], NativeArgs: args[3:],
		}, replay.Streams{In: os.Stdin, Out: os.Stdout, Err: os.Stderr})
		if err != nil {
			return err
		}
		if result.ConnectionStatus != replay.ConnectionStatusPassed ||
			result.ExecutionStatus != replay.ExecutionStatusPassed ||
			!result.ExecutionComplete || !result.PublicationCommitted {
			return fmt.Errorf("recording %s did not publish a complete capture", result.ExecutionID)
		}
		return nil
	case "mock":
		// The daemon's native startup arguments are for a real Agent. The
		// library checks the protocol frames sent to this peer.
		return mock(ctx, fixture)
	default:
		return fmt.Errorf("unknown replay action %q", args[0])
	}
}

func mock(ctx context.Context, fixture *replay.Fixture) error {
	input, err := pollablePipe(os.Stdin)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := pollablePipe(os.Stdout)
	if err != nil {
		return err
	}
	defer output.Close()
	// StartRuntime uses the native client's process transport. Its shutdown
	// closes stdin, so Replay receives the daemon's actual EOF.
	run, err := fixture.StartMockAgent(ctx, replay.MockAgentOptions{}, replay.StartMockAgentStreams{
		Reader: input, Writer: output, Stderr: os.Stderr,
	})
	if run == nil {
		return err
	}
	_, waitErr := run.Wait(ctx)
	return errors.Join(err, waitErr)
}

// Closing a pollable copy interrupts blocked I/O when Replay cancels.
func pollablePipe(file *os.File) (*os.File, error) {
	fd, err := unix.FcntlInt(file.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), file.Name()), nil
}
