package cua_test

import (
	"bytes"
	"context"
	"encoding/pem"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/zoumo/mass/extensions/cua/internal/processpb"
)

func TestPTYStdio(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "cua-mcp")
	build := exec.CommandContext(t.Context(), "go", "build", "-mod=readonly", "-o", bin, "../../cmd/cua-mcp")
	output, err := build.CombinedOutput()
	require.NoError(t, err, "%s", output)

	t.Run("resume reads and writes on the same detached process", func(t *testing.T) {
		relay := newProcessRelay(t, false)
		ctx, session, _ := startPTYBridge(t, bin, relay, "first-mac", "second-mac")

		tools, err := session.ListTools(ctx, nil)
		require.NoError(t, err)
		var names []string
		for _, tool := range tools.Tools {
			names = append(names, tool.Name)
		}
		assert.Subset(t, names, []string{"pty_start", "pty_read", "pty_write", "pty_stop"})

		args := map[string]any{"operation_id": "same-op", "argv": []string{"/usr/bin/printf", "READY first"}, "cwd": "/the/guest"}
		ptyCallError(t, ctx, session, "pty_start", args, "computer_id is required")
		args["computer_id"] = "first-mac"
		relay.failStart.Store(true)
		ptyCallError(t, ctx, session, "pty_start", args, "start outcome unknown")
		changed := map[string]any{"operation_id": "same-op", "computer_id": "first-mac", "argv": []string{"other"}}
		ptyCallError(t, ctx, session, "pty_start", changed, "different argv or cwd")

		first := ptyCall(t, ctx, session, "pty_start", args)
		assert.Equal(t, "running", first["state"])
		assert.EqualValues(t, 0, first["cursor"])
		assert.Equal(t, first, ptyCall(t, ctx, session, "pty_start", args))
		starts := relay.startRequests()
		require.Len(t, starts, 2)
		assert.Equal(t, starts[0].GetRequestId(), starts[1].GetRequestId())
		assert.Equal(t, starts[0].GetTag(), starts[1].GetTag())
		assert.Equal(t, "/usr/bin/printf", starts[1].GetConfig().GetCommand())
		assert.Equal(t, []string{"READY first"}, starts[1].GetConfig().GetArgs())
		assert.Equal(t, "/the/guest", starts[1].GetConfig().GetCwd())
		firstTag := starts[0].GetTag()

		args["computer_id"] = "second-mac"
		args["argv"] = []string{"/bin/echo", "READY second"}
		second := ptyCall(t, ctx, session, "pty_start", args)
		starts = relay.startRequests()
		secondTag := starts[2].GetTag()
		cleanup := ptyCall(t, ctx, session, "pty_start", map[string]any{
			"computer_id": "first-mac", "operation_id": "cleanup", "argv": []string{"cat", "READY cleanup"},
		})
		starts = relay.startRequests()
		cleanupTag := starts[3].GetTag()
		assert.NotEqual(t, first["handle"], second["handle"])
		assert.NotEqual(t, first["handle"], cleanup["handle"])
		assert.NotEqual(t, firstTag, secondTag)
		assert.NotEqual(t, firstTag, first["handle"])

		ptyCallError(t, ctx, session, "pty_read", map[string]any{"handle": first["handle"]}, "cursor")
		ptyCallError(t, ctx, session, "pty_read", map[string]any{"handle": first["handle"], "cursor": 0, "computer_id": "second-mac"}, "computer_id")
		read := func(cursor, maxBytes int) map[string]any {
			return ptyCall(t, ctx, session, "pty_read", map[string]any{
				"handle": first["handle"], "cursor": cursor, "wait_ms": 0, "max_bytes": maxBytes,
			})
		}
		part := read(0, 5)
		assert.Equal(t, "READY", part["output"])
		assert.EqualValues(t, 5, part["next_cursor"])
		assert.EqualValues(t, 13, part["output_end_cursor"])
		assert.Equal(t, "UkVBRFk=", part["data_base64"])

		relay.offline.Store(true)
		ptyCallError(t, ctx, session, "pty_read", map[string]any{"handle": first["handle"], "cursor": 5, "wait_ms": 0}, "relay or transport")
		relay.offline.Store(false)
		part = read(5, 64)
		assert.Equal(t, "IGZpcnN0/wA=", part["data_base64"])
		assert.NotContains(t, part, "output")
		assert.EqualValues(t, 13, part["next_cursor"])
		assert.Equal(t, attachRecord{firstTag, 0}, <-relay.attachments)
		assert.Equal(t, attachRecord{firstTag, 5}, <-relay.attachments)

		empty := ptyCall(t, ctx, session, "pty_read", map[string]any{"handle": first["handle"], "cursor": 13, "wait_ms": 30})
		assert.Empty(t, empty["data_base64"])
		assert.EqualValues(t, 13, empty["next_cursor"])
		assert.Equal(t, attachRecord{firstTag, 13}, <-relay.attachments)

		canceled, cancel := context.WithCancel(ctx)
		readDone := make(chan error, 1)
		go func() {
			_, err := session.CallTool(canceled, &mcp.CallToolParams{Name: "pty_read", Arguments: map[string]any{
				"handle": first["handle"], "cursor": 13, "wait_ms": 30_000,
			}})
			readDone <- err
		}()
		select {
		case attached := <-relay.attachments:
			assert.Equal(t, attachRecord{firstTag, 13}, attached)
		case <-ctx.Done():
			t.Fatal("cancellable read did not reach the relay")
		}
		cancel()
		require.ErrorIs(t, <-readDone, context.Canceled)
		for range 2 {
			select {
			case <-relay.detached:
			case <-ctx.Done():
				t.Fatal("PTY read did not detach at the relay")
			}
		}

		type liveRead struct {
			result *mcp.CallToolResult
			err    error
		}
		liveReadResult := make(chan liveRead, 1)
		go func() {
			result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "pty_read", Arguments: map[string]any{
				"handle": first["handle"], "cursor": 13, "wait_ms": 5000,
			}})
			liveReadResult <- liveRead{result, err}
		}()
		select {
		case attachment := <-relay.attachments:
			assert.Equal(t, attachRecord{firstTag, 13}, attachment)
		case <-ctx.Done():
			t.Fatal("waiting read did not reach the relay")
		}
		write := map[string]any{"handle": first["handle"], "sequence": 1, "data_base64": "/wo="}
		relay.failWrite.Store(true)
		ptyCallError(t, ctx, session, "pty_write", write, "input outcome unknown")
		ready := <-liveReadResult
		require.NoError(t, ready.err)
		require.False(t, ready.result.IsError)
		live := ready.result.StructuredContent.(map[string]any)
		assert.Equal(t, "one\r\n", live["output"])
		assert.EqualValues(t, 18, live["next_cursor"])
		ptyCallError(t, ctx, session, "pty_write", map[string]any{"handle": first["handle"], "sequence": 1, "text": "changed"}, "different PTY input")
		ptyCallError(t, ctx, session, "pty_write", map[string]any{"handle": first["handle"], "sequence": 2, "text": "early"}, "expected sequence 1")
		retried := ptyCall(t, ctx, session, "pty_write", write)
		assert.Equal(t, true, retried["duplicate"])
		assert.EqualValues(t, 1, retried["applied_sequence"])
		assert.Equal(t, retried, ptyCall(t, ctx, session, "pty_write", write))
		writes := relay.writeRequests()
		require.Len(t, writes, 2)
		assert.Equal(t, writes[0].GetWriterId(), writes[1].GetWriterId())
		assert.Equal(t, []byte{0xff, '\n'}, writes[1].GetInput().GetPty())
		assert.Equal(t, firstTag, writes[1].GetProcess().GetTag())
		assert.Equal(t, uint64(1), writes[1].GetSequence())

		other := ptyCall(t, ctx, session, "pty_write", map[string]any{"handle": second["handle"], "sequence": 1, "text": "another\n"})
		assert.Equal(t, false, other["duplicate"])
		writes = relay.writeRequests()
		assert.Equal(t, secondTag, writes[2].GetProcess().GetTag())
		assert.NotEqual(t, writes[1].GetWriterId(), writes[2].GetWriterId())
		res := ptyCall(t, ctx, session, "pty_write", map[string]any{"handle": first["handle"], "sequence": 2, "text": "done\n"})
		assert.EqualValues(t, 2, res["applied_sequence"])
		assert.Equal(t, []byte("done\n"), relay.writeRequests()[3].GetInput().GetPty())
		exited := read(18, 64)
		assert.Equal(t, "done\r\n", exited["output"])
		assert.Equal(t, "exited", exited["state"])
		assert.EqualValues(t, 37, exited["exit_code"])

		relay.mu.Lock()
		relay.processes[firstTag].base = 10
		relay.mu.Unlock()
		overwritten := read(2, 3)
		assert.Equal(t, map[string]any{"from": float64(2), "to": float64(10)}, overwritten["lost"])
		assert.EqualValues(t, 13, overwritten["next_cursor"])
		assert.Equal(t, "dP8A", overwritten["data_base64"])

		deliveryError := map[string]any{"handle": second["handle"], "sequence": 2, "text": "delivery-error"}
		for range 2 {
			ptyCallError(t, ctx, session, "pty_write", deliveryError, "outcome unknown after Cua rejected delivery")
		}
		require.Len(t, relay.writeRequests(), 5)

		stopped := ptyCall(t, ctx, session, "pty_stop", map[string]any{"handle": second["handle"]})
		assert.Equal(t, true, stopped["signal_sent"])
		termination := ptyCall(t, ctx, session, "pty_read", map[string]any{"handle": second["handle"], "cursor": 0})
		assert.Equal(t, "exited", termination["state"])
		assert.Equal(t, "TERM", termination["signal"])
		assert.NotContains(t, termination, "exit_code")

		// Evict the first process from the attachable registry, as spacesd does.
		// Its ledger still proves it exited.
		relay.mu.Lock()
		delete(relay.processes, firstTag)
		relay.mu.Unlock()
		ptyCallError(t, ctx, session, "pty_read", map[string]any{"handle": first["handle"], "cursor": 13}, "process has been lost")
		args["computer_id"] = "first-mac"
		args["argv"] = []string{"/usr/bin/printf", "READY first"}
		ptyCallError(t, ctx, session, "pty_start", args, "process has been lost")
		require.Len(t, relay.startRequests(), 4)

		require.NoError(t, session.Close())
		relay.mu.Lock()
		require.Len(t, relay.signals, 2)
		assert.Equal(t, secondTag, relay.signals[0].GetProcess().GetTag())
		assert.Equal(t, pb.Signal_SIGNAL_TERM, relay.signals[0].GetSignal())
		assert.Equal(t, cleanupTag, relay.signals[1].GetProcess().GetTag())
		assert.Equal(t, pb.Signal_SIGNAL_KILL, relay.signals[1].GetSignal())
		assert.NotNil(t, relay.processes[cleanupTag].info.GetEnd())
		assert.Positive(t, relay.processes[cleanupTag].exitReadbacks)
		relay.mu.Unlock()

		freshCtx, fresh, _ := startPTYBridge(t, bin, relay, "first-mac", "second-mac")
		ptyCallError(t, freshCtx, fresh, "pty_stop", map[string]any{"handle": cleanup["handle"]}, "unknown PTY handle")
	})

	t.Run("shutdown reconciles an unacknowledged start", func(t *testing.T) {
		relay := newProcessRelay(t, false)
		ctx, session, _ := startPTYBridge(t, bin, relay, "first-mac")
		relay.failStart.Store(true)
		ptyCallError(t, ctx, session, "pty_start", map[string]any{
			"operation_id": "uncertain", "argv": []string{"cat", "WAIT"},
		}, "start outcome unknown")
		require.NoError(t, session.Close())
		relay.mu.Lock()
		defer relay.mu.Unlock()
		require.Len(t, relay.starts, 1)
		tag := relay.starts[0].GetTag()
		require.Len(t, relay.signals, 1)
		assert.Equal(t, tag, relay.signals[0].GetProcess().GetTag())
		assert.Equal(t, pb.Signal_SIGNAL_KILL, relay.signals[0].GetSignal())
		assert.Positive(t, relay.processes[tag].exitReadbacks)
	})

	t.Run("shutdown reports unreachable cleanup", func(t *testing.T) {
		relay := newProcessRelay(t, false)
		ctx, session, stderr := startPTYBridge(t, bin, relay, "first-mac")
		ptyCall(t, ctx, session, "pty_start", map[string]any{
			"operation_id": "offline", "argv": []string{"cat", "WAIT"},
		})
		relay.offline.Store(true)
		_ = session.Close()
		assert.Contains(t, stderr.String(), "PTY cleanup on first-mac")
		assert.NotContains(t, stderr.String(), fixtureTokenPrefix)
	})
}

func startPTYBridge(t *testing.T, bin string, relay *processRelayFixture, ids ...string) (context.Context, *mcp.ClientSession, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.pem")
	der := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: relay.server.Certificate().Raw})
	require.NoError(t, os.WriteFile(caFile, der, 0o600))
	var cfg strings.Builder
	fmt.Fprintf(&cfg, "cuaCLI: /unused-in-pty-test\nrelayURL: %q\ncaFile: ca.pem\ncomputers:\n", relay.server.URL+"/cua-relay")
	for _, id := range ids {
		tokenFile := id + ".token"
		require.NoError(t, os.WriteFile(filepath.Join(dir, tokenFile), []byte(fixtureTokenPrefix+id), 0o600))
		fmt.Fprintf(&cfg, "  - id: %q\n    tokenFile: %q\n", id, tokenFile)
	}
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(cfg.String()), 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	stderr := new(bytes.Buffer)
	cmd := exec.CommandContext(ctx, bin, "--config", path)
	cmd.Stderr = stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "pty-test"}, nil)
	session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	require.NoError(t, err, "%s", stderr)
	t.Cleanup(func() { _ = session.Close() })
	return ctx, session, stderr
}
