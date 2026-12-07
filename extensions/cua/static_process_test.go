package cua_test

import (
	"context"
	"encoding/pem"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/extensions/cua"
)

func connectNativeProcessTools(t *testing.T, fixture *processRelayFixture) (*mcp.ClientSession, func() error) {
	t.Helper()
	dir := t.TempDir()
	adminFile := filepath.Join(dir, "admin.token")
	accessFile := filepath.Join(dir, "access.token")
	caFile := filepath.Join(dir, "ca.pem")
	require.NoError(t, os.WriteFile(adminFile, []byte(relayAdmin), 0o600))
	require.NoError(t, os.WriteFile(accessFile, []byte(relayAccess), 0o600))
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: fixture.server.Certificate().Raw})
	require.NoError(t, os.WriteFile(caFile, cert, 0o600))
	relay, err := cua.NewStaticRelay(cua.StaticRelayOptions{
		RelayURL: fixture.server.URL + "/cua-relay", AdminTokenFile: adminFile, AccessTokenFile: accessFile, CAFile: caFile,
	})
	require.NoError(t, err)
	t.Cleanup(relay.CloseIdleConnections)

	server := mcp.NewServer(&mcp.Implementation{Name: "static-cua"}, nil)
	state := relay.NewPTYState()
	relay.RegisterTools(server, func(ctx context.Context, _ *string, _ bool) (context.Context, *cua.PTYState, func(bool), error) {
		return ctx, state, func(bool) {}, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, PropagateRequestCancellation: true})
	endpoint := httptest.NewServer(handler)
	t.Cleanup(endpoint.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: endpoint.URL}, nil)
	if err != nil {
		require.NoError(t, errors.Join(err, state.Close(context.WithoutCancel(t.Context()))))
	}
	closed := false
	closeSession := func() error {
		if closed {
			return nil
		}
		closed = true
		return errors.Join(session.Close(), state.Close(context.WithoutCancel(t.Context())))
	}
	t.Cleanup(func() { require.NoError(t, closeSession()) })
	return session, closeSession
}

func TestStaticRelayShortCommand(t *testing.T) {
	relay := newProcessRelay(t)
	session, _ := connectNativeProcessTools(t, relay)
	ctx := t.Context()

	bash := func(args map[string]any) (map[string]any, string) {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "space_bash", Arguments: args})
		require.NoError(t, err)
		require.False(t, result.IsError, "%s", result.Content[0].(*mcp.TextContent).Text)
		text := result.Content[0].(*mcp.TextContent).Text
		return result.StructuredContent.(map[string]any), text
	}
	for _, args := range []map[string]any{
		{"command": "run", "url": "https://example.com"},
		{"command": "run", "timeout": -1},
		{"command": "run", "timeout": 1.5},
		{"command": "run", "timeout": nil},
		{"command": "run", "computer_id": nil},
		{"timeout": 1},
	} {
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "space_bash", Arguments: args})
		require.NoError(t, err)
		require.True(t, result.IsError, "%v", args)
	}
	ptyCallError(t, ctx, session, "space_bash", map[string]any{"command": "run"}, "no computers are online")
	relay.setOnline("first-mac")
	result, content := bash(map[string]any{"command": "printf 'a\nb'; exit 7"})
	assert.Equal(t, "first-mac output\n", result["stdout"])
	assert.Equal(t, "first-mac warning\n", result["stderr"])
	assert.EqualValues(t, 7, result["exit_code"])
	assert.Equal(t, false, result["timed_out"])
	assert.Equal(t, "first-mac output\n[stderr]\nfirst-mac warning\n[exit 7]", content)

	relay.setOnline("first-mac", "second-mac")
	ptyCallError(t, ctx, session, "space_bash", map[string]any{"command": "run"}, "computer_id is required")
	ptyCallError(t, ctx, session, "space_bash", map[string]any{"computer_id": "third-mac", "command": "run"}, "unknown or offline")
	result, content = bash(map[string]any{"computer_id": "second-mac", "command": "timeout", "timeout": 0})
	assert.Equal(t, "second-mac output\n", result["stdout"])
	assert.Equal(t, "second-mac warning\n", result["stderr"])
	assert.Nil(t, result["exit_code"])
	assert.Equal(t, "KILL", result["signal"])
	assert.Equal(t, true, result["timed_out"])
	assert.Contains(t, content, "[timed out]\n[signal KILL]")
	starts := relay.startRequests()
	require.Len(t, starts, 2)
	assert.Equal(t, []string{"-c", "printf 'a\nb'; exit 7"}, starts[0].GetConfig().GetArgs())
	assert.Equal(t, 60*time.Second, starts[0].GetConfig().GetTimeout().AsDuration())
	assert.Equal(t, time.Second, starts[1].GetConfig().GetTimeout().AsDuration())

	relay.setOnline("first-mac")
	ptyCallError(t, ctx, session, "space_bash", map[string]any{"computer_id": "second-mac", "command": "run"}, "unknown or offline")
	result, content = bash(map[string]any{"command": "large", "timeout": uint64(math.MaxUint64)})
	assert.Equal(t, 24*time.Hour, relay.startRequests()[2].GetConfig().GetTimeout().AsDuration())
	assert.Equal(t, true, result["stdout_truncated"])
	assert.Equal(t, 16_000, utf8.RuneCountInString(result["stdout"].(string)))
	assert.True(t, strings.HasSuffix(result["stdout"].(string), "tail\n"))
	assert.Equal(t, "error [redacted]\n", result["stderr"])
	assert.NotContains(t, content, relayAccess)
	result, content = bash(map[string]any{"command": "gap"})
	assert.Equal(t, true, result["output_incomplete"])
	assert.Contains(t, content, "[incomplete output from Cua]")

	ptyCallError(t, ctx, session, "space_bash", map[string]any{"command": "disconnect"}, "short command outcome unknown")
	ptyCallError(t, ctx, session, "space_bash", map[string]any{"command": "reject"}, "unauthenticated")
	require.Len(t, relay.startRequests(), 6)
	relay.redirect.Store(true)
	ptyCallError(t, ctx, session, "space_bash", map[string]any{"command": "run"}, "GetCapabilities failed")
	require.Len(t, relay.startRequests(), 6)
}

func TestStaticRelayPTYPinsTargetAndResumes(t *testing.T) {
	relay := newProcessRelay(t)
	session, _ := connectNativeProcessTools(t, relay)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	relay.setOnline("first-mac", "second-mac")
	start := map[string]any{"operation_id": "start", "argv": []string{"cat", "READY first"}}
	ptyCallError(t, ctx, session, "pty_start", start, "computer_id is required")
	relay.setOnline("first-mac")
	relay.failStart.Store(true)
	ptyCallError(t, ctx, session, "pty_start", start, "start outcome unknown")
	relay.setOnline("second-mac")
	start["computer_id"] = "second-mac"
	ptyCallError(t, ctx, session, "pty_start", start, "different computer")
	delete(start, "computer_id")
	first := ptyCall(t, ctx, session, "pty_start", start)
	assert.Equal(t, first, ptyCall(t, ctx, session, "pty_start", start))
	starts := relay.startRequests()
	require.Len(t, starts, 2)
	tag := starts[0].GetTag()
	assert.Equal(t, tag, starts[1].GetTag())
	assert.Equal(t, starts[0].GetRequestId(), starts[1].GetRequestId())
	relay.mu.Lock()
	assert.Equal(t, "first-mac", relay.processes[tag].target)
	relay.mu.Unlock()

	read := map[string]any{"handle": first["handle"], "cursor": 0, "wait_ms": 0, "max_bytes": 5}
	result := ptyCall(t, ctx, session, "pty_read", read)
	assert.Equal(t, "READY", result["output"])
	read["cursor"] = result["next_cursor"]
	relay.offline.Store(true)
	ptyCallError(t, ctx, session, "pty_read", read, "relay or transport")
	relay.offline.Store(false)
	result = ptyCall(t, ctx, session, "pty_read", read)
	assert.Equal(t, " firs", result["output"])
	assert.EqualValues(t, 10, result["next_cursor"])
	assert.Equal(t, attachRecord{tag, 0}, <-relay.attachments)
	assert.Equal(t, attachRecord{tag, 5}, <-relay.attachments)

	write := map[string]any{"handle": first["handle"], "sequence": 1, "text": "input\n"}
	relay.failWrite.Store(true)
	ptyCallError(t, ctx, session, "pty_write", write, "input outcome unknown")
	result = ptyCall(t, ctx, session, "pty_write", write)
	assert.Equal(t, true, result["duplicate"])
	assert.EqualValues(t, 1, result["applied_sequence"])
	assert.Equal(t, result, ptyCall(t, ctx, session, "pty_write", write))
	writes := relay.writeRequests()
	require.Len(t, writes, 2)
	assert.Equal(t, tag, writes[0].GetProcess().GetTag())
	assert.Equal(t, writes[0].GetWriterId(), writes[1].GetWriterId())
	assert.Equal(t, writes[0].GetProcess().GetTag(), writes[1].GetProcess().GetTag())

	result = ptyCall(t, ctx, session, "pty_stop", map[string]any{"handle": first["handle"]})
	assert.Equal(t, true, result["signal_sent"])
	result = ptyCall(t, ctx, session, "pty_read", read)
	assert.Equal(t, "exited", result["state"])
	assert.Equal(t, "TERM", result["signal"])
}
