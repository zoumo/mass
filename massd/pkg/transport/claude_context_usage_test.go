package transport_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestClaudeContextUsageThroughSessionRPC(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	bin := testpeer.SharedBinary("mass-integration/fixtures/live-config-peer")
	if bin == "" {
		bin = filepath.Join(t.TempDir(), "live-config-peer")
		output, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "github.com/zoumo/mass/massd/tests/testdata/integration/live-config-peer").CombinedOutput()
		require.NoError(t, err, "%s", output)
	}
	peer := fixture.NewContextUsageNativePeer(t, bin)
	stores, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stores.Close()) })
	svc := service.NewWithOptions(stores.Meta, stores.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{
		"claude": claude.Factory{},
	}), service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})
	t.Cleanup(func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(shutdown))
	})
	_, err = svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec: resource.RuntimeSpec{Type: "claude", Config: runtime.Config{"launch": map[string]any{
			"executable": peer.Executable,
			"args":       []any{"--replay-user-messages=false"},
			"env": testpeer.RuntimeEnv(map[string]string{
				"CONFIG_PEER_ADDR": peer.Listener.Addr().String(), "CLAUDE_CONFIG_DIR": t.TempDir(),
			}),
		}}},
	})
	require.NoError(t, err)
	endpoint, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
	require.NoError(t, err)
	t.Cleanup(endpoint.Shutdown)
	server := httptest.NewServer(endpoint)
	t.Cleanup(server.Close)
	conn := dialRPC(t, server, rpcHeaders(""))
	sendText(t, conn, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, conn).Error)

	sendCall(t, conn, "create", "session/create", fmt.Sprintf(`{
		"metadata":{"namespace":"demo","name":"claude"},"spec":{"runtimeRef":{"name":"agent"},"cwd":%q}
	}`, peer.CWD))
	created := readRPC(t, conn)
	require.Nil(t, created.Error)
	var session rpcwire.SessionV7
	require.NoError(t, json.Unmarshal(created.Result, &session))
	nativeID := session.Status.Agent.SessionID
	require.NotEmpty(t, nativeID)
	require.NotContains(t, string(created.Result), `"nativeId"`)
	subscribeRPC(t, conn, "subscribe", nativeID)
	getter := dialRPC(t, server, rpcHeaders(""))
	sendText(t, getter, initializeMessage(`"init"`, rpcwire.Version))
	require.Nil(t, readRPC(t, getter).Error)
	statusRequests := 0
	readStatus := func() rpcwire.SessionStatusV7 {
		statusRequests++
		requestID := fmt.Sprintf("get-%d", statusRequests)
		sendCall(t, getter, requestID, "session/get", fmt.Sprintf(`{"sessionRef":{"sessionId":%q}}`, nativeID))
		frame := readRPC(t, getter)
		require.Equal(t, fmt.Sprintf("%q", requestID), string(frame.ID))
		require.Nil(t, frame.Error)
		var current rpcwire.SessionV7
		require.NoError(t, json.Unmarshal(frame.Result, &current))
		return current.Status
	}
	readSnapshot := func() *resource.ContextUsage { return readStatus().ContextUsage }
	require.Nil(t, readStatus().TokenUsage)

	sample := peer.Next(t)
	require.Equal(t, "get_context_usage", sample.Method)
	require.Equal(t, map[string]any{"subtype": "get_context_usage", "detail": "summary"}, sample.Params)
	require.Nil(t, readSnapshot(), "pending native sample must not appear as zero")
	sample.Respond(map[string]any{"totalTokens": 120, "maxTokens": 1000, "percentage": 12, "model": "synthetic"})
	usage := readClaudeUsage(t, conn)
	require.NotNil(t, usage.Context)
	require.Equal(t, new(int64(120)), usage.Context.UsedTokens)
	require.Eventually(t, func() bool {
		current, err := svc.GetSession(resource.SessionRef{NativeID: nativeID})
		return err == nil && current.Status.ContextUsage != nil
	}, 3*time.Second, 10*time.Millisecond)
	snapshot := readSnapshot()
	require.NotNil(t, snapshot)
	require.Equal(t, resource.ContextUsageFresh, snapshot.Freshness)
	require.Equal(t, usage.Context.ObservedAt, snapshot.ObservedAt)

	sendCall(t, getter, "prompt", "session/prompt", fmt.Sprintf(`{
		"sessionRef":{"sessionId":%q},"content":[{"type":"text","text":"count"}]
	}`, nativeID))
	prompt := peer.Next(t)
	require.Equal(t, "user", prompt.Method)
	prompt.Emit(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": nativeID, "state": "running"})
	prompt.Emit(map[string]any{
		"type": "assistant", "session_id": nativeID, "uuid": "reply",
		"message": map[string]any{
			"id": "reply", "role": "assistant",
			"content": []any{map[string]any{"type": "text", "text": "counted", "apiBlockIndex": 0}},
		},
	})
	prompt.Emit(map[string]any{
		"type": "result", "subtype": "success", "session_id": nativeID, "result_index": 0,
		"usage": map[string]any{"input_tokens": 7, "output_tokens": 2, "cache_read_input_tokens": 1, "cache_creation_input_tokens": 0},
	})
	prompt.Emit(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": nativeID, "state": "idle"})
	response := readRPC(t, getter)
	require.Nil(t, response.Error)
	turn := readClaudeUsage(t, conn)
	require.NotNil(t, turn.Turn)
	require.EqualValues(t, 10, turn.Turn.TotalTokens)
	require.Nil(t, turn.Totals)
	require.Nil(t, turn.Context)
	require.Eventually(t, func() bool {
		current, err := svc.GetSession(resource.SessionRef{NativeID: nativeID})
		return err == nil && current.Status.TokenUsage != nil && current.Status.TokenUsage.TotalTokens == 10
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, int64(10), readStatus().TokenUsage.TotalTokens)
	refresh := peer.Next(t)
	require.Equal(t, "get_context_usage", refresh.Method)
	refresh.Reject()
	require.Equal(t, snapshot, readSnapshot())

	prompt.Emit(map[string]any{
		"type": "result", "subtype": "success", "session_id": nativeID, "result_index": 1,
		"total_cost_usd": 0.25,
		"modelUsage":     map[string]any{"synthetic": map[string]any{"inputTokens": 10, "outputTokens": 2, "cacheReadInputTokens": 1, "cacheCreationInputTokens": 0}},
	})
	totals := readClaudeUsage(t, conn)
	require.NotNil(t, totals.Totals)
	require.Equal(t, new(int64(13)), totals.Totals.TotalTokens)
	require.Nil(t, totals.Context)
	require.Nil(t, totals.Turn)
	require.Eventually(t, func() bool {
		current, err := svc.GetSession(resource.SessionRef{NativeID: nativeID})
		return err == nil && current.Status.TokenUsage != nil && current.Status.TokenUsage.TotalTokens == 13
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, &resource.TokenUsage{TotalTokens: 13, CacheReadTokens: new(int64(1)), CacheWriteTokens: new(int64(0))}, readStatus().TokenUsage)
	beforeGet := peer.Trace()
	require.Equal(t, snapshot, readSnapshot())
	require.Equal(t, beforeGet, peer.Trace(), "session/get must not query Claude")

	require.Eventually(t, func() bool {
		page, err := svc.ListHistoryEvents(resource.SessionRef{NativeID: nativeID}, store.HistoryQuery{})
		return err == nil && len(page.Events) != 0
	}, 3*time.Second, 10*time.Millisecond)
	sendCall(t, getter, "history", "session/history", fmt.Sprintf(`{"sessionRef":{"sessionId":%q}}`, nativeID))
	history := readRPC(t, getter)
	require.Nil(t, history.Error)
	var page struct{ Events []rpcwire.ObservedEvent }
	require.NoError(t, json.Unmarshal(history.Result, &page))
	require.Len(t, page.Events, 2)
	question, ok := page.Events[0].Payload().(agent.DialogueUser)
	require.True(t, ok)
	require.Equal(t, agent.DialogueUserSourceLocal, question.Source)
	require.Equal(t, []events.ContentBlock{events.Text("count")}, question.Content)
	message, ok := page.Events[1].Payload().(events.AgentMessage)
	require.True(t, ok)
	require.Equal(t, []events.ContentBlock{events.Text("counted")}, message.Content)
	require.NotContains(t, string(history.Result), "session.usage_update")
	require.Equal(t, beforeGet, peer.Trace(), "session/history must not query Claude")
}

func readClaudeUsage(t *testing.T, conn *websocket.Conn) events.UsageUpdate {
	t.Helper()
	for {
		_, event := readSessionEventFrame(t, readSubscriptionFrame(t, conn))
		if usage, ok := event.Payload().(events.UsageUpdate); ok {
			return usage
		}
	}
}
