// replaypeer connects a daemon's native Agent stdio to the Replay library.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/zoumo/agent-sdk-go/replay"
	"golang.org/x/sys/unix"

	"github.com/zoumo/mass/superagent/integration/testsupport/recordingtest/mcpfixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer/rawjson"
)

func main() {
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "record-claude", "record-claude-effort":
			signals = signals[:1] // The Claude recorder handles TERM after client EOF.
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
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
	if args[0] == "launch-native" {
		return launchNative(args[1:])
	}
	if args[0] == "mcp-fixture" {
		if len(args) != 3 {
			return errors.New("expected MCP marker and evidence file")
		}
		return mcpfixture.New(args[1], args[2], "stdio").Run(ctx, &mcp.StdioTransport{})
	}
	fixture, err := replay.Open(args[1])
	if err != nil {
		return err
	}
	switch args[0] {
	case "record", "record-claude", "record-claude-effort":
		if len(args) < 3 {
			return errors.New("expected native Agent executable")
		}
		options := replay.RecordAgentOptions{
			Command: args[2], NativeArgs: args[3:],
		}
		if args[0] != "record" {
			return recordClaude(ctx, fixture, options, args[0] == "record-claude-effort")
		}
		return record(ctx, fixture, options, replay.Streams{In: os.Stdin, Out: os.Stdout, Err: os.Stderr})
	case "mock":
		// The daemon's native startup arguments are for a real Agent. The
		// library checks the protocol frames sent to this peer.
		return mock(ctx, fixture, true, "")
	case "strict-mock":
		return mock(ctx, fixture, false, "")
	case "strict-permission-mock":
		if len(args) < 3 || args[2] == "" {
			return errors.New("expected permission receipt path")
		}
		return mock(ctx, fixture, false, args[2])
	default:
		return fmt.Errorf("unknown replay action %q", args[0])
	}
}

func record(ctx context.Context, fixture *replay.Fixture, options replay.RecordAgentOptions, streams replay.Streams) error {
	result, err := fixture.RecordAgent(ctx, options, streams)
	if err != nil {
		return err
	}
	if result.ConnectionStatus != replay.ConnectionStatusPassed ||
		result.ExecutionStatus != replay.ExecutionStatusPassed ||
		!result.ExecutionComplete || !result.PublicationCommitted {
		return fmt.Errorf("recording %s did not publish a complete capture", result.ExecutionID)
	}
	return nil
}

func mock(ctx context.Context, fixture *replay.Fixture, legacyConfigRead bool, permissionReceipt string) error {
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
	if !legacyConfigRead {
		var writer io.WriteCloser = output
		if permissionReceipt != "" {
			writer = newPermissionResolutionWriter(ctx, output, permissionReceipt)
			defer writer.Close()
		}
		run, err := fixture.StartMockAgent(ctx, replay.MockAgentOptions{}, replay.StartMockAgentStreams{
			Reader: input, Writer: writer, Stderr: os.Stderr,
		})
		if run == nil {
			return err
		}
		_, waitErr := run.Wait(ctx)
		return errors.Join(err, waitErr)
	}
	streams := newConfigReadRelay(input, output)
	defer streams.Close()
	// StartRuntime uses the native client's process transport. Its shutdown
	// closes stdin, so Replay receives the daemon's actual EOF.
	run, err := fixture.StartMockAgent(ctx, replay.MockAgentOptions{}, replay.StartMockAgentStreams{
		Reader: relayReader{streams}, Writer: relayWriter{streams}, Stderr: os.Stderr,
	})
	if run == nil {
		return err
	}
	_, waitErr := run.Wait(ctx)
	return errors.Join(err, waitErr, streams.Err())
}

// configReadRelay answers the SDK's read-only Codex config/read probe before
// forwarding the remaining native traffic to the recorded replay. Fixtures
// recorded before the SDK added that probe did not capture it, and those
// sessions ran with multi_agent_v2 not defaulted.
type configReadRelay struct {
	source *os.File
	target *os.File
	reader *io.PipeReader
	writer *io.PipeWriter

	writeMu sync.Mutex
	errMu   sync.Mutex
	err     error
}

func newConfigReadRelay(source, target *os.File) *configReadRelay {
	reader, writer := io.Pipe()
	relay := &configReadRelay{source: source, target: target, reader: reader, writer: writer}
	go relay.forward()
	return relay
}

func (r *configReadRelay) Read(p []byte) (int, error) { return r.reader.Read(p) }

func (r *configReadRelay) Write(p []byte) (int, error) {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	return r.target.Write(p)
}

func (r *configReadRelay) Close() error {
	_ = r.reader.Close()
	return r.writer.Close()
}

type relayReader struct{ *configReadRelay }

func (r relayReader) Read(p []byte) (int, error) { return r.configReadRelay.Read(p) }
func (r relayReader) Close() error               { return r.configReadRelay.Close() }

type relayWriter struct{ *configReadRelay }

func (r relayWriter) Write(p []byte) (int, error) { return r.configReadRelay.Write(p) }
func (r relayWriter) Close() error                { return r.configReadRelay.Close() }

func (r *configReadRelay) Err() error {
	r.errMu.Lock()
	defer r.errMu.Unlock()
	return r.err
}

func (r *configReadRelay) setErr(err error) {
	if err == nil {
		return
	}
	r.errMu.Lock()
	if r.err == nil {
		r.err = err
	}
	r.errMu.Unlock()
	_ = r.writer.CloseWithError(err)
}

func (r *configReadRelay) forward() {
	buffer := make([]byte, 64<<10)
	var pending []byte
	for {
		count, err := r.source.Read(buffer)
		pending = append(pending, buffer[:count]...)
		for {
			index := bytes.IndexByte(pending, '\n')
			if index < 0 {
				break
			}
			line := pending[:index+1]
			pending = pending[index+1:]
			if reply, probe := configReadResponse(line); probe {
				if _, writeErr := r.Write(reply); writeErr != nil {
					r.setErr(writeErr)
					return
				}
			} else if _, writeErr := r.writer.Write(line); writeErr != nil {
				r.setErr(writeErr)
				return
			}
		}
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EINTR) {
				time.Sleep(2 * time.Millisecond)
				continue
			}
			if errors.Is(err, io.EOF) {
				if len(pending) != 0 {
					_, _ = r.writer.Write(pending)
				}
				_ = r.writer.Close()
				return
			}
			r.setErr(err)
			return
		}
	}
}

func configReadResponse(line []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(line)
	frame, err := rawjson.Parse(trimmed)
	if err != nil || frame.Kind() != rawjson.Object {
		return nil, false
	}
	method, _ := frame.Member("method")
	name, _ := method.String()
	id, hasID := frame.Member("id")
	if name != "config/read" || !hasID {
		return nil, false
	}
	return []byte(`{"id":` + string(id.Raw()) + `,"result":{"config":{"features":{"multi_agent_v2":false}}}}` + "\n"), true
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
