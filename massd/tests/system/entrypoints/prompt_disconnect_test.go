package entrypoints_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

// The public JSON-RPC method is session/prompt. The existing integration
// workflow refers to this ordinary input operation as session.input.
func TestPublicPromptAfterNativeDisconnect(t *testing.T) {
	t.Run("codex_reply_lost", func(t *testing.T) {
		c, peer, ref := promptDisconnectDaemon(t, "codex")
		healthy := openHealthyDaemonSession(t, c)
		input := runtime.PromptInput{Content: []events.ContentBlock{events.Text("uncertain input")}}
		response := sendDaemonPrompt(t, c, ref, input)
		call := peer.Next(t)
		require.NotNil(t, call.Disconnect)
		defer call.Disconnect()
		require.Equal(t, "turn/start", call.Method)
		var opened rpcwire.SessionV7
		require.NoError(t, fixture.SaveResult(&opened)(c.GetSessionV7(fixture.Context(t), ref)))
		require.Equal(t, opened.Status.Agent.SessionID, call.Params["threadId"])
		require.Equal(t, []any{map[string]any{"type": "text", "text": "uncertain input"}}, call.Params["input"])

		// The peer has the whole input frame and withholds the native reply.
		// A second caller cannot enter while the first dispatch still owns it.
		err := fixture.DiscardResult(c.SendPromptV7(fixture.Context(t), ref, input.WithID(), nil))
		var problem *runtime.OperationError
		require.ErrorAs(t, err, &problem)
		require.Equal(t, "conflict", problem.Code)
		require.Equal(t, "input_in_flight", problem.Reason)
		call.Disconnect()
		r := awaitDaemonPrompt(t, response)
		require.ErrorAs(t, r.err, &problem)
		require.Equal(t, "outcome_unknown", problem.Code)
		require.Equal(t, "start_or_steer_outcome_unknown", problem.Reason)
		require.Equal(t, rpcwire.EvidenceYes, r.receipt.Evidence.Sent)
		require.Equal(t, rpcwire.EvidenceUnknown, r.receipt.Evidence.Accepted)
		t.Logf("PASS Codex public prompt returned %s/%s with write evidence only", problem.Code, problem.Reason)

		assertPromptDisconnected(t, c, ref, input, "stopped")
		assertHealthyDaemonPrompt(t, c, healthy)
	})

	t.Run("claude_write_only", func(t *testing.T) {
		c, peer, ref := promptDisconnectDaemon(t, "claude")
		healthy := openHealthyDaemonSession(t, c)
		input := runtime.PromptInput{Content: []events.ContentBlock{events.Text("write-only input")}}
		response := sendDaemonPrompt(t, c, ref, input)
		call := peer.Next(t)
		require.NotNil(t, call.Disconnect)
		defer call.Disconnect()
		require.Equal(t, "user", call.Method)
		sessionID, ok := call.Params["session_id"].(string)
		require.True(t, ok, "the user frame must include a string session_id")
		require.Empty(t, sessionID, "the native process already owns the Session")
		require.Equal(t, map[string]any{"role": "user", "content": "write-only input"}, call.Params["message"])

		// Claude reports a successful write without a request-specific native
		// acknowledgement. No native result or completion has been sent.
		r := awaitDaemonPrompt(t, response)
		require.NoError(t, r.err)
		require.NotEmpty(t, r.receipt.Submission)
		require.Equal(t, rpcwire.EvidenceYes, r.receipt.Evidence.Sent)
		require.Equal(t, rpcwire.EvidenceUnknown, r.receipt.Evidence.Accepted)
		t.Log("PASS Claude public prompt returned write evidence only")
		call.Disconnect()

		assertPromptDisconnected(t, c, ref, input, "running")
		var stopped resource.Runtime
		require.NoError(t, c.StopRuntime(fixture.Context(t), "agent", &stopped))
		require.Equal(t, "stopped", stopped.Status.State)
		assertHealthyDaemonPrompt(t, c, healthy)
	})
}

type daemonPromptResult struct {
	receipt rpcwire.PromptReceipt
	err     error
}

func sendDaemonPrompt(t *testing.T, c *client.Client, ref resource.SessionRef, input runtime.PromptInput) <-chan daemonPromptResult {
	t.Helper()
	request := fixture.Context(t)
	done := make(chan daemonPromptResult, 1)
	go func() {
		receipt, err := c.SendPromptV7(request, ref, input.WithID(), nil)
		done <- daemonPromptResult{receipt: receipt, err: err}
	}()
	return done
}

func awaitDaemonPrompt(t *testing.T, done <-chan daemonPromptResult) daemonPromptResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-fixture.Context(t).Done():
		t.Fatal("public prompt did not settle")
		return daemonPromptResult{}
	}
}

func promptDisconnectDaemon(t *testing.T, kind string) (*client.Client, *fixture.ConfigNativePeer, resource.SessionRef) {
	t.Helper()
	var peer *fixture.ConfigNativePeer
	// Read the native trace after the daemon and peer listener are closed so
	// the count includes every frame, even if an unintended retry opens anew.
	t.Cleanup(func() {
		if peer == nil || t.Failed() {
			return
		}
		count := 0
		for _, raw := range peer.Trace() {
			var frame struct {
				Method string `json:"method"`
				Type   string `json:"type"`
			}
			if json.Unmarshal([]byte(raw), &frame) == nil && (frame.Method == "turn/start" || frame.Method == "turn/steer" || frame.Type == "user") {
				count++
			}
		}
		require.Equal(t, 1, count, "the faulted peer received the original input only once")
		t.Logf("PASS faulted %s peer received %d input; peer listener released", kind, count)
	})
	peer = fixture.NewConfigNativePeer(t, fixtureBinary(t, "live-config-peer"), kind)
	daemon := ticket08Daemon(t)
	c := fixture.NewRPCClient(t, daemon.url, "")
	return c, peer, openConfigDaemonSession(t, c, peer)
}

func assertPromptDisconnected(t *testing.T, c *client.Client, ref resource.SessionRef, input runtime.PromptInput, runtimeState string) {
	t.Helper()
	request := fixture.Context(t)
	require.Eventually(t, func() bool {
		var session rpcwire.SessionV7
		if fixture.SaveResult(&session)(c.GetSessionV7(request, ref)) != nil || session.Status.State != "offline" || session.Status.Reason != resource.SessionReasonOwnerReleased {
			return false
		}
		var instance resource.Runtime
		return c.GetRuntime(request, "agent", &instance) == nil && instance.Status.State == runtimeState
	}, 3*time.Second, 10*time.Millisecond)
	err := fixture.DiscardResult(c.SendPromptV7(request, ref, input.WithID(), nil))
	var problem *runtime.OperationError
	require.ErrorAs(t, err, &problem)
	require.Equal(t, "conflict", problem.Code)
	require.Equal(t, "session_resume_required", problem.Reason)
	var page store.HistoryPage
	require.NoError(t, fixture.SaveResult(&page)(c.HistoryV7(request, ref, store.HistoryQuery{Types: []string{"agent.message"}})))
	require.Empty(t, page.Events, "the disconnected peer never reported an answer")
	t.Logf("PASS original Session was released, the next prompt returned %s/%s, and no answer was recorded", problem.Code, problem.Reason)
}

const healthyRuntimeName = "healthy"

func openHealthyDaemonSession(t *testing.T, c *client.Client) resource.SessionRef {
	t.Helper()
	// A Codex process may serve multiple Sessions in one Runtime. The second
	// Runtime has its own peer and tests isolation across that fault boundary.
	path, work := fixture.NativeScenario(t, "codex", "close-resume")
	path = fixture.ExpectCodexUserAttempts(t, path, fixture.CodexMissingInitialPage, nil)
	r := resource.Runtime{Metadata: resource.Metadata{Name: healthyRuntimeName}, Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{
		"executable": mock, "scenario": path, "env": testpeer.RuntimeEnv(nil),
	}}}}
	request := fixture.Context(t)
	require.NoError(t, c.CreateRuntime(request, r, nil))
	var created rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&created)(c.CreateSessionV7(request, resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: healthyRuntimeName}, Spec: resource.SessionSpec{
		RuntimeRef: healthyRuntimeName, SessionSpec: runtime.SessionSpec{Cwd: work},
	}})))
	return resource.SessionRef{NativeID: created.Status.Agent.SessionID}
}

func assertHealthyDaemonPrompt(t *testing.T, c *client.Client, ref resource.SessionRef) {
	t.Helper()
	request := fixture.Context(t)
	watch, err := c.Subscribe(request, ref)
	require.NoError(t, err)
	defer func() { require.NoError(t, watch.Close()) }()
	var receipt rpcwire.PromptReceipt
	require.NoError(t, fixture.SaveResult(&receipt)(c.SendPromptV7(request, ref, (runtime.PromptInput{Content: []events.ContentBlock{events.Text("hello")}}).WithID(), nil)))
	require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Accepted)
	var answer events.SessionEvent
	for {
		event, err := watch.Next(request)
		require.NoError(t, err)
		switch payload := event.Payload().(type) {
		case events.AgentMessage:
			require.Empty(t, answer.EventID, "healthy answer is published once")
			require.Equal(t, ref.NativeID, event.Agent.SessionID)
			require.Equal(t, []events.ContentBlock{events.Text("complete answer")}, payload.Content)
			answer = event
		case events.StateUpdate:
			if answer.EventID != "" && payload.State == events.Idle {
				page := fixture.AwaitHistory(t, answer.EventID, func(page *store.HistoryPage) error {
					return fixture.SaveResult(page)(c.HistoryV7(request, ref, store.HistoryQuery{Types: []string{"agent.message"}}))
				})
				require.NotNil(t, answer.Native)
				require.Equal(t, []events.SessionEvent{answer.WithoutNative()}, page.Events)
				require.NoError(t, fixture.DiscardResult(c.CloseSessionV7(request, ref, nil)))
				require.NoError(t, c.StopRuntime(request, healthyRuntimeName, nil))
				t.Log("PASS healthy Session completed and its answer matched public history")
				return
			}
		}
	}
}
