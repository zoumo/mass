package entrypoints_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

func TestSessionHandoffContinuesTaskOnNativePeer(t *testing.T) {
	t.Run("source-stops", func(t *testing.T) { testSessionHandoffContinuation(t, true) })
	t.Run("source-does-not-answer-interrupt", func(t *testing.T) { testSessionHandoffContinuation(t, false) })
}

func TestSessionHandoffKeepsChatSubscriptionApprovalsOnCurrentRuntime(t *testing.T) {
	peerBinary := fixtureBinary(t, "live-config-peer")
	source := fixture.NewConfigNativePeer(t, peerBinary, "codex")
	source.HoldInterrupt.Store(true)
	source.ExtraThreads.Store(true)
	target := fixture.NewConfigNativePeerWithID(t, peerBinary, "codex", source.CWD, "chat-target")
	daemon := ticket08Daemon(t)
	rpc := fixture.NewRPCClient(t, daemon.url, "", 128)
	openConfigDaemonSession(t, rpc, source)
	ref := resource.SessionRef{Namespace: "one", Name: "context"}
	registerHandoffPeer(t, rpc, "next", target)
	ctx := fixture.Context(t)
	chat, err := rpc.SubscribeChat(ctx, ref)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, chat.Close()) })

	start := func(peer *fixture.ConfigNativePeer, turnID string) fixture.ConfigNativeCall {
		t.Helper()
		sent := make(chan error, 1)
		go func() {
			sent <- fixture.DiscardResult(rpc.SendPromptV7(ctx, ref, runtime.PromptInput{InputID: turnID, Content: []events.ContentBlock{events.Text(turnID)}}, nil))
		}()
		call := peer.Next(t)
		require.Equal(t, "turn/start", call.Method)
		var current rpcwire.SessionV7
		require.NoError(t, fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)))
		require.Equal(t, current.Status.Agent.SessionID, call.Params["threadId"])
		turn := map[string]any{"id": turnID, "status": "inProgress", "items": []any{}}
		call.Respond(map[string]any{"turn": turn})
		require.NoError(t, <-sent)
		call.Notify("turn/started", map[string]any{"threadId": call.Params["threadId"], "turn": turn})
		call.Notify("thread/status/changed", map[string]any{"threadId": call.Params["threadId"], "status": map[string]any{"type": "active", "activeFlags": []string{}}})
		return call
	}
	request := func(call fixture.ConfigNativeCall, peer *fixture.ConfigNativePeer, turnID, requestID string) {
		call.Emit(map[string]any{
			"id": requestID, "method": "item/commandExecution/requestApproval",
			"params": map[string]any{"threadId": call.Params["threadId"], "turnId": turnID, "itemId": requestID, "startedAtMs": 3, "availableDecisions": []string{"accept", "decline"}},
		})
	}
	message := func(call fixture.ConfigNativeCall, peer *fixture.ConfigNativePeer, turnID, text string) {
		call.Notify("item/completed", map[string]any{
			"threadId": call.Params["threadId"], "turnId": turnID, "completedAtMs": 1,
			"item": map[string]any{"id": text, "type": "agentMessage", "text": text},
		})
	}
	readThrough := func(message string) (requests []events.InteractionRequested) {
		t.Helper()
		for {
			event, err := chat.Next(ctx)
			require.NoError(t, err, "receiving message %q", message)
			require.Equal(t, ref.Namespace+"/"+ref.Name, event.SessionID)
			switch payload := event.Payload().(type) {
			case events.InteractionRequested:
				requests = append(requests, payload)
			case events.AgentMessage:
				if len(payload.Content) == 1 && payload.Content[0].Text != nil && payload.Content[0].Text.Text == message {
					return requests
				}
			}
		}
	}
	complete := func(call fixture.ConfigNativeCall, peer *fixture.ConfigNativePeer, turnID, status string) {
		t.Helper()
		call.Notify("turn/completed", map[string]any{"threadId": call.Params["threadId"], "turn": map[string]any{"id": turnID, "status": status, "items": []any{}}})
		call.Notify("thread/status/changed", map[string]any{"threadId": call.Params["threadId"], "status": map[string]any{"type": "idle"}})
	}
	checkApproval := func(peer *fixture.ConfigNativePeer, call fixture.ConfigNativeCall, turnID string) {
		t.Helper()
		requestID := turnID + "-approval"
		request(call, peer, turnID, requestID)
		message(call, peer, turnID, turnID)
		requests := readThrough(turnID)
		require.Len(t, requests, 1, "only the current Runtime's approval should arrive before its message")
		require.Equal(t, requestID, requests[0].Request.ToolCallID)
		var receipt rpcwire.AnswerReceipt
		require.NoError(t, rpc.AnswerV7(ctx, fixture.RefV7(ref), string(requests[0].Interaction), map[string]any{"outcome": "selected", "optionId": "allow-once"}, &receipt))
		require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
		require.Eventually(t, func() bool {
			return slices.ContainsFunc(peer.Trace(), func(line string) bool {
				var response struct {
					ID     string
					Result struct{ Decision string }
				}
				return json.Unmarshal([]byte(line), &response) == nil && response.ID == requestID && response.Result.Decision == "accept"
			})
		}, time.Second, 10*time.Millisecond, "only the selected native peer receives the acceptance")
		call.Notify("serverRequest/resolved", map[string]any{"threadId": call.Params["threadId"], "requestId": requestID})
	}

	sourceCall := start(source, "source-turn")
	message(sourceCall, source, "source-turn", "before switching")
	require.Empty(t, readThrough("before switching"))
	finish := startHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "next")
	interrupt := source.Next(t)
	require.Equal(t, "turn/interrupt", interrupt.Method)
	var current rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)))
	require.Equal(t, "next", current.Spec.RuntimeRef.Name)
	request(sourceCall, source, "source-turn", "late-source-approval")
	message(sourceCall, source, "source-turn", "late source output")
	require.Empty(t, readThrough("late source output"))
	interrupt.Respond(map[string]any{})
	complete(sourceCall, source, "source-turn", "interrupted")
	switched, diagnostic, err := finish()
	require.NoError(t, err, "%s", diagnostic)
	require.Equal(t, current.Status.Agent.SessionID, switched.Status.Agent.SessionID)

	targetCall := start(target, "target-turn")
	checkApproval(target, targetCall, "target-turn")
	complete(targetCall, target, "target-turn", "completed")
	require.Eventually(t, func() bool {
		return fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)) == nil && current.Status.State == events.Idle
	}, 2*time.Second, 10*time.Millisecond)
	returned := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "agent")
	require.NotEqual(t, source.ID, returned.Status.Agent.SessionID)
	require.Equal(t, switched.Metadata.CreatedAt, returned.Metadata.CreatedAt)
	returnCall := start(source, "return-turn")
	checkApproval(source, returnCall, "return-turn")
	complete(returnCall, source, "return-turn", "completed")
	require.NoError(t, chat.Unsubscribe(ctx))
	for {
		_, err := chat.Next(ctx)
		if err != nil {
			require.ErrorIs(t, err, io.EOF)
			break
		}
	}
	require.NoError(t, fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)))
	require.Equal(t, "agent", current.Spec.RuntimeRef.Name)
}

func TestSessionHandoffCLIDiagnosticAfterSecondSwitch(t *testing.T) {
	peerBinary := fixtureBinary(t, "live-config-peer")
	source := fixture.NewConfigNativePeer(t, peerBinary, "codex")
	firstTarget := fixture.NewConfigNativePeerWithID(t, peerBinary, "codex", source.CWD, "first-target")
	lastTarget := fixture.NewConfigNativePeerAt(t, peerBinary, "claude", source.CWD)
	daemon := ticket08Daemon(t)
	rpc := fixture.NewRPCClient(t, daemon.url, "", 64)
	openConfigDaemonSession(t, rpc, source)
	ref := resource.SessionRef{Namespace: "one", Name: "context"}
	registerHandoffPeer(t, rpc, "first", firstTarget)
	registerHandoffPeer(t, rpc, "last", lastTarget)

	first := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "first")
	finish := startPromptCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--text", "Only for first", "--input-id", "first-only")
	pending := firstTarget.Next(t)
	require.Equal(t, "turn/start", pending.Method)
	require.Equal(t, first.Status.Agent.SessionID, pending.Params["threadId"])
	second := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "last")
	require.Equal(t, "last", second.Spec.RuntimeRef.Name)
	pending.Reject()
	receipt, diagnostic, err := finish()
	require.Error(t, err)
	require.Equal(t, "first-only", receipt.PromptID)
	require.Less(t, first.Metadata.Generation, second.Metadata.Generation)
	var current rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&current)(rpc.GetSessionV7(fixture.Context(t), ref)))
	require.Equal(t, second.Status.Agent, current.Status.Agent)
	require.Equal(t, 1, strings.Count(strings.Join(firstTarget.Trace(), "\n"), `"method":"turn/start"`))
	require.NotContains(t, strings.Join(lastTarget.Trace(), "\n"), `"type":"user"`)
	require.NotContains(t, diagnostic, "The target Session is current")
	require.Contains(t, diagnostic, "first-only")
}

func TestSessionHandoffConfigAndInputOnNativePeer(t *testing.T) {
	peerBinary := fixtureBinary(t, "live-config-peer")
	source := fixture.NewConfigNativePeer(t, peerBinary, "codex")
	source.ModelCatalog.Store(true)
	source.ExtraThreads.Store(true)
	target := fixture.NewConfigNativePeerAt(t, peerBinary, "claude", source.CWD)
	target.ModelCatalog.Store(true)
	target.FreshClaims.Store(true)
	unknownCatalog := fixture.NewConfigNativePeerWithID(t, peerBinary, "codex", source.CWD, "manual-thread")
	unknownCatalog.HoldModelList.Store(true)
	daemon := ticket08Daemon(t)
	rpc := fixture.NewRPCClient(t, daemon.url, "", 64)
	ctx := fixture.Context(t)
	openConfigDaemonSession(t, rpc, source)
	ref := resource.SessionRef{Namespace: "one", Name: "context"}
	registerHandoffPeer(t, rpc, "next", target)
	registerHandoffPeer(t, rpc, "manual", unknownCatalog)
	var original rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&original)(rpc.GetSessionV7(ctx, ref)))

	for _, example := range []struct {
		flags []string
		error string
	}{
		{[]string{"--model", "missing"}, "handoff_model_unlisted"},
		{[]string{"--model", "claude-no-effort", "--effort", "high"}, "handoff_effort_unsupported"},
		{[]string{"--model", "claude-choice", "--effort", "medium"}, "handoff_effort_unsupported"},
		{[]string{"--effort", "high"}, "handoff_effort_unsupported"},
		{[]string{"--text", "must not send", "--input-id", "invalid id"}, "invalid_arguments"},
		{[]string{"--input-id", "without-input"}, "invalid_arguments"},
	} {
		finish := startHandoffCLI(t, daemon.url, append([]string{ref.Name, "-n", ref.Namespace, "--to", "next"}, example.flags...)...)
		result, diagnostic, err := finish()
		require.Error(t, err)
		require.Contains(t, diagnostic, example.error)
		require.Empty(t, result.Status.Agent.SessionID)
		trace := strings.Join(target.Trace(), "\n")
		require.NotContains(t, trace, "--await-claim", "%v", example.flags)
		require.NotContains(t, trace, `"type":"user"`, "%v", example.flags)
	}
	for _, invalid := range []string{
		`"target":{"runtimeRef":{"name":"next"},"model":null}`,
		`"target":{"runtimeRef":{"name":"next"},"effort":42}`,
		`"target":{"runtimeRef":{"name":"next"},"Model":"wrong-case"}`,
		`"target":{"runtimeRef":{"name":"next"},"model":"\ud800"}`,
		`"target":{"runtimeRef":{"name":"next"},"generation":1}`,
		`"target":{"runtimeRef":{"name":"next"}},"generation":1`,
		`"target":{"runtimeRef":{"name":"next"}},"prompt":null`,
		`"target":{"runtimeRef":{"name":"next"}},"prompt":{"content":[]}`,
		`"target":{"runtimeRef":{"name":"next"}},"withoutHistory":null`,
		`"input":{"runtimeRef":{"name":"next"},"generation":1,"initialInput":{"content":[{"type":"text","text":"legacy"}]}}`,
	} {
		wire := fmt.Sprintf(`{"sessionRef":{"namespace":"one","name":"context"},%s}`, invalid)
		response := fixture.CallRawRPC(t, fixture.RPCEndpoint(daemon.url), "", "session/handoff", json.RawMessage(wire))
		require.NotNil(t, response.Error, "%s", wire)
		require.EqualValues(t, -32602, response.Error.Code, "%s", wire)
	}
	var unchanged rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&unchanged)(rpc.GetSessionV7(ctx, ref)))
	require.Equal(t, original.Metadata.Generation, unchanged.Metadata.Generation)
	require.Equal(t, original.Status.Agent.SessionID, unchanged.Status.Agent.SessionID)
	require.Equal(t, original.Spec.RuntimeRef.Name, unchanged.Spec.RuntimeRef.Name)
	require.NotContains(t, strings.Join(source.Trace(), "\n"), `"method":"thread/unsubscribe"`)
	require.Contains(t, strings.Join(target.Trace(), "\n"), `"subtype":"list_models"`)
	require.NotContains(t, strings.Join(target.Trace(), "\n"), "--await-claim")
	require.NotContains(t, strings.Join(target.Trace(), "\n"), `"type":"user"`)

	first := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "next", "--model", "claude-choice", "--effort", "high")
	require.Equal(t, "claude-choice", first.Spec.Config.Model)
	require.Equal(t, "high", first.Spec.Config.Effort)
	require.Equal(t, original.Metadata.CreatedAt, first.Metadata.CreatedAt)
	assertHandoffClaudeLaunch(t, target, "--await-claim", "claude-choice", "high")
	require.Contains(t, strings.Join(target.Trace(), "\n"), `"subtype":"claim_session"`)
	prompt := []string{ref.Name, "-n", ref.Namespace, "--text", "Continue on Claude", "--input-id", "claude-first"}
	finish := startPromptCLI(t, daemon.url, prompt...)
	claudePrompt := target.Next(t)
	require.Equal(t, "user", claudePrompt.Method)
	require.Equal(t, "Continue on Claude", claudePrompt.Params["message"].(map[string]any)["content"])
	receipt, diagnostic, err := finish()
	require.NoError(t, err, "%s", diagnostic)
	require.Equal(t, "claude-first", receipt.PromptID)
	emitHandoffClaudeReply(claudePrompt, first.Status.Agent.SessionID, "First prompt completed")
	waitHandoffHistory(t, rpc, ref, "First prompt completed")
	known, diagnostic, err := startPromptCLI(t, daemon.url, prompt...)()
	require.NoError(t, err, "%s", diagnostic)
	require.Equal(t, receipt, known)
	require.Equal(t, 1, strings.Count(strings.Join(target.Trace(), "\n"), `"type":"user"`))

	back := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "agent", "--model", "codex-choice", "--effort", "high")
	require.NotEqual(t, original.Status.Agent.SessionID, back.Status.Agent.SessionID)
	require.Equal(t, "codex-choice", back.Spec.Config.Model)
	require.Equal(t, "high", back.Spec.Config.Effort)
	assertHandoffCodexLaunch(t, source, "thread/start", "codex-choice", "high")
	require.NotContains(t, strings.Join(source.Trace(), "\n"), `"method":"turn/start"`)
	rejectFlags := []string{ref.Name, "-n", ref.Namespace, "--text", "Reject this target prompt", "--input-id", "codex-rejected"}
	rejectInput := startPromptCLI(t, daemon.url, rejectFlags...)
	codexPrompt := source.Next(t)
	require.Equal(t, "turn/start", codexPrompt.Method)
	require.Equal(t, back.Status.Agent.SessionID, codexPrompt.Params["threadId"])
	pending, diagnostic, err := startPromptCLI(t, daemon.url, rejectFlags...)()
	require.Error(t, err)
	require.Contains(t, diagnostic, "input_unverified")
	require.Equal(t, "codex-rejected", pending.PromptID)
	codexPrompt.Reject()
	rejected, diagnostic, err := rejectInput()
	require.Error(t, err, "%s", diagnostic)
	stillRejected, diagnostic, err := startPromptCLI(t, daemon.url, rejectFlags...)()
	require.Error(t, err, "%s", diagnostic)
	require.Equal(t, rejected, stillRejected)
	require.Equal(t, 1, strings.Count(strings.Join(source.Trace(), "\n"), `"method":"turn/start"`))

	manual := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "manual", "--model", "literal-manual", "--effort", "high")
	require.Equal(t, "manual", manual.Spec.RuntimeRef.Name)
	assertHandoffCodexLaunch(t, unknownCatalog, "thread/start", "literal-manual", "high")
	require.Contains(t, strings.Join(unknownCatalog.Trace(), "\n"), `"method":"model/list"`)
	require.NotContains(t, strings.Join(unknownCatalog.Trace(), "\n"), `"method":"turn/start"`)
	literal := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "next", "--model", "claude-unlisted-efforts", "--effort", "high")
	require.NotEqual(t, first.Status.Agent.SessionID, literal.Status.Agent.SessionID)
	assertHandoffClaudeLaunch(t, target, "--await-claim", "claude-unlisted-efforts", "high")
	_, diagnostic, err = startPromptCLI(t, daemon.url, rejectFlags...)()
	require.Error(t, err)
	require.Contains(t, diagnostic, "input_identity_conflict")
	require.Equal(t, 1, strings.Count(strings.Join(target.Trace(), "\n"), `"type":"user"`))
}

func assertHandoffClaudeLaunch(t *testing.T, peer *fixture.ConfigNativePeer, identity, model, effort string) {
	t.Helper()
	for _, raw := range peer.Trace() {
		var record struct {
			Args []string
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &record))
		if slices.Contains(record.Args, identity) && slices.Contains(record.Args, "--model="+model) && slices.Contains(record.Args, "--effort="+effort) {
			return
		}
	}
	t.Fatalf("configured Claude launch missing for %s with %s/%s", identity, model, effort)
}

func assertHandoffCodexLaunch(t *testing.T, peer *fixture.ConfigNativePeer, method, model, effort string) {
	t.Helper()
	for _, raw := range peer.Trace() {
		var call fixture.ConfigNativeCall
		require.NoError(t, json.Unmarshal([]byte(raw), &call))
		if call.Method == method && call.Params["model"] == model {
			if config, ok := call.Params["config"].(map[string]any); ok && config["model_reasoning_effort"] == effort {
				return
			}
		}
	}
	t.Fatalf("configured Codex %s missing for %s/%s", method, model, effort)
}

func testSessionHandoffContinuation(t *testing.T, acknowledge bool) {
	t.Helper()
	peerBinary := fixtureBinary(t, "live-config-peer")
	source := fixture.NewConfigNativePeer(t, peerBinary, "codex")
	source.HoldInterrupt.Store(true)
	source.ExtraThreads.Store(true)
	target := fixture.NewConfigNativePeerAt(t, peerBinary, "claude", source.CWD)
	target.FreshClaims.Store(true)
	failedTarget := fixture.NewConfigNativePeerAt(t, peerBinary, "codex", source.CWD)
	failedTarget.RejectOpen.Store(true)
	daemon := ticket08Daemon(t)
	rpc := fixture.NewRPCClient(t, daemon.url, "", 64)
	ctx := fixture.Context(t)
	openConfigDaemonSession(t, rpc, source)
	ref := resource.SessionRef{Namespace: "one", Name: "context"}
	subscription, err := rpc.SubscribeBusiness(ctx, ref)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, subscription.Close()) })
	targetConfig := registerHandoffPeer(t, rpc, "next", target)
	registerHandoffPeer(t, rpc, "rejected", failedTarget)
	var original rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&original)(rpc.GetSessionV7(ctx, ref)))
	var sibling rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&sibling)(rpc.CreateSessionV7(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "sibling"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: source.CWD}},
	})))
	sourcePID := handoffPeerPID(t, source)

	taskFile := "handoff-" + uuid.NewString() + ".txt"
	instruction := "Two steps for " + taskFile + ": first save a new nonce as step1=<nonce>; next append step2=<same nonce>. Do only step 1 now."
	oldInput := runtime.PromptInput{InputID: "handoff-step-one", Content: []events.ContentBlock{events.Text(instruction)}}
	sent := make(chan error, 1)
	journalMarker, journalNoShare := "SYNTHETIC_JOURNAL_JSON", "SYNTHETIC_JOURNAL_NO_SHARE"
	for _, text := range []string{handoffSyntheticCredential(journalMarker), "请不要外传：" + journalNoShare} {
		input := runtime.PromptInput{InputID: "handoff-private-" + uuid.NewString(), Content: []events.ContentBlock{events.Text(text)}}
		go func() { sent <- fixture.DiscardResult(rpc.SendPromptV7(ctx, ref, input, nil)) }()
		privatePrompt := source.Next(t)
		require.Equal(t, "turn/start", privatePrompt.Method)
		privateTurn := map[string]any{"id": input.InputID, "status": "inProgress", "items": []any{}}
		privatePrompt.Respond(map[string]any{"turn": privateTurn})
		require.NoError(t, <-sent)
		privatePrompt.Notify("turn/started", map[string]any{"threadId": source.ID, "turn": privateTurn})
		privatePrompt.Notify("thread/status/changed", map[string]any{"threadId": source.ID, "status": map[string]any{"type": "active", "activeFlags": []string{}}})
		require.Eventually(t, func() bool {
			var current rpcwire.SessionV7
			return fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)) == nil && current.Status.State == events.Running
		}, 3*time.Second, 10*time.Millisecond)
		privatePrompt.Notify("turn/completed", map[string]any{
			"threadId": source.ID, "turn": map[string]any{"id": input.InputID, "status": "completed", "items": []any{}},
		})
		privatePrompt.Notify("thread/status/changed", map[string]any{"threadId": source.ID, "status": map[string]any{"type": "idle"}})
		require.Eventually(t, func() bool {
			var current rpcwire.SessionV7
			return fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)) == nil && current.Status.State == events.Idle
		}, 3*time.Second, 10*time.Millisecond)
	}

	go func() { sent <- fixture.DiscardResult(rpc.SendPromptV7(ctx, ref, oldInput, nil)) }()
	first := source.Next(t)
	require.Equal(t, "turn/start", first.Method)
	require.Equal(t, original.Status.Agent.SessionID, first.Params["threadId"])
	startText := first.Params["input"].([]any)[0].(map[string]any)["text"].(string)
	taskMatch := regexp.MustCompile(`Two steps for (handoff-[a-f0-9-]+\.txt): first save a new nonce`).FindStringSubmatch(startText)
	require.Len(t, taskMatch, 2)
	nonce := uuid.NewString()
	require.NoError(t, os.WriteFile(filepath.Join(source.CWD, taskMatch[1]), []byte("step1="+nonce+"\n"), 0o600))
	turn := map[string]any{"id": "handoff-active", "status": "inProgress", "items": []any{}}
	first.Respond(map[string]any{"turn": turn})
	require.NoError(t, <-sent)
	first.Notify("thread/status/changed", map[string]any{
		"threadId": source.ID, "status": map[string]any{"type": "active", "activeFlags": []string{}},
	})
	first.Notify("turn/started", map[string]any{"threadId": source.ID, "turn": turn})
	progress := "Step 1 finished with nonce " + nonce + ". Next append step2=" + nonce + " without replacing step1."
	handoffCodexMessage(first, source.ID, "first-result", progress)
	waitHandoffHistory(t, rpc, ref, progress)
	privateMarker := "SYNTHETIC_ASSISTANT_JSON"
	private := "SYNTHETIC_PRIVATE_BEGIN " + strings.Repeat("context ", 160) + handoffSyntheticCredential(privateMarker)
	handoffCodexMessage(first, source.ID, "private-token", private)
	waitHandoffHistory(t, rpc, ref, private)
	handoffCodexMessage(first, source.ID, "private-note", "禁止外传：SYNTHETIC_PRIVATE_NOTE")
	waitHandoffHistory(t, rpc, ref, "禁止外传：SYNTHETIC_PRIVATE_NOTE")
	require.Eventually(t, func() bool {
		var current rpcwire.SessionV7
		return fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)) == nil && current.Status.State == events.Running
	}, 3*time.Second, 10*time.Millisecond)

	require.Error(t, fixture.DiscardResult(rpc.HandoffSessionV7(ctx, ref, resource.SessionHandoffTarget{RuntimeRef: "rejected"})))
	require.Contains(t, strings.Join(failedTarget.Trace(), "\n"), `"method":"thread/start"`)
	require.NotContains(t, strings.Join(failedTarget.Trace(), "\n"), `"method":"turn/start"`)
	var stillSource rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&stillSource)(rpc.GetSessionV7(ctx, ref)))
	require.Equal(t, original.Status.Agent.SessionID, stillSource.Status.Agent.SessionID)
	require.Equal(t, original.Spec.RuntimeRef.Name, stillSource.Spec.RuntimeRef.Name)
	require.Equal(t, original.Metadata.Generation, stillSource.Metadata.Generation)
	require.NotContains(t, strings.Join(source.Trace(), "\n"), `"method":"thread/unsubscribe"`)
	require.NotContains(t, strings.Join(source.Trace(), "\n"), `"method":"turn/interrupt"`)

	first.Notify("thread/status/changed", map[string]any{
		"threadId": source.ID, "status": map[string]any{"type": "active", "activeFlags": []string{"waitingOnApproval"}},
	})
	first.Emit(map[string]any{
		"id": "approval-on-source", "method": "item/commandExecution/requestApproval",
		"params": map[string]any{"threadId": source.ID, "turnId": "handoff-active", "itemId": "unexecuted-tool", "startedAtMs": 3},
	})
	var approval string
	for approval == "" {
		event, err := subscription.Next(ctx)
		require.NoError(t, err)
		if request, ok := event.Payload().(events.InteractionRequested); ok {
			approval = string(request.Interaction)
		}
	}
	require.Eventually(t, func() bool {
		var current rpcwire.SessionV7
		return fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)) == nil && current.Status.State == events.RequiresAction
	}, 3*time.Second, 10*time.Millisecond)
	handoffArgs := []string{"context", "-n", "one", "--to", "next"}
	finishHandoff := startHandoffCLI(t, daemon.url, handoffArgs...)
	interrupt := source.Next(t)
	require.Equal(t, "turn/interrupt", interrupt.Method)
	require.Equal(t, original.Status.Agent.SessionID, interrupt.Params["threadId"])
	require.Equal(t, "handoff-active", interrupt.Params["turnId"])
	var switched rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&switched)(rpc.GetSessionV7(ctx, ref)))
	require.Equal(t, original.Metadata.CreatedAt, switched.Metadata.CreatedAt)
	require.Equal(t, "next", switched.Spec.RuntimeRef.Name)
	require.NotEqual(t, original.Status.Agent.SessionID, switched.Status.Agent.SessionID)
	require.Equal(t, original.Metadata.Generation+1, switched.Metadata.Generation)
	require.NotContains(t, strings.Join(target.Trace(), "\n"), `"type":"user"`)
	require.Error(t, fixture.DiscardResult(rpc.SendPromptV7(ctx, ref, oldInput, nil)))
	require.Error(t, rpc.AnswerV7(ctx, fixture.RefV7(ref), approval, map[string]any{"decision": "deny"}, nil))

	first.Notify("serverRequest/resolved", map[string]any{"threadId": source.ID, "requestId": "approval-on-source"})
	handoffCodexMessage(first, source.ID, "late-result", "Late source message during cleanup")
	waitHandoffHistory(t, rpc, ref, "Late source message during cleanup")
	first.Notify("thread/status/changed", map[string]any{"threadId": source.ID, "status": map[string]any{"type": "idle"}})
	if acknowledge {
		interrupt.Respond(map[string]any{})
		first.Notify("turn/completed", map[string]any{
			"threadId": source.ID, "turn": map[string]any{"id": "handoff-active", "status": "interrupted", "items": []any{}},
		})
	}

	continuation := runtime.PromptInput{InputID: "handoff-step-two", Content: []events.ContentBlock{events.Text("继续")}}
	go func() { sent <- fixture.DiscardResult(rpc.SendPromptV7(ctx, ref, continuation, nil)) }()
	second := target.Next(t)
	require.Equal(t, "user", second.Method)
	nativeText, ok := second.Params["message"].(map[string]any)["content"].(string)
	require.True(t, ok, "%#v", second.Params["message"])
	require.True(t, strings.HasSuffix(nativeText, "Current user request:\n继续"), nativeText)
	for _, omitted := range []string{"Late source message during cleanup", "SYNTHETIC_PRIVATE_BEGIN", privateMarker, "SYNTHETIC_PRIVATE_NOTE", journalMarker, journalNoShare} {
		assertHandoffOmission(t, nativeText, omitted)
	}
	targetTask := regexp.MustCompile(`Two steps for (handoff-[a-f0-9-]+\.txt):.*next append step2=`).FindStringSubmatch(nativeText)
	targetProgress := regexp.MustCompile(`Step 1 finished with nonce ([a-f0-9-]+)\. Next append step2=([a-f0-9-]+)`).FindStringSubmatch(nativeText)
	require.Len(t, targetTask, 2, nativeText)
	require.Len(t, targetProgress, 3, nativeText)
	require.Equal(t, targetProgress[1], targetProgress[2])
	targetPath := filepath.Join(target.CWD, targetTask[1])
	previous, err := os.ReadFile(targetPath)
	require.NoError(t, err)
	require.Equal(t, "step1="+targetProgress[1]+"\n", string(previous))
	require.NoError(t, os.WriteFile(targetPath, append(previous, []byte("step2="+targetProgress[2]+"\n")...), 0o600))
	result := "Appended step2=" + targetProgress[2] + " to " + targetTask[1]
	rawSubscription, err := rpc.Subscribe(ctx, ref)
	require.NoError(t, err)
	defer rawSubscription.Close()
	second.Emit(map[string]any{
		"type": "user", "session_id": switched.Status.Agent.SessionID, "uuid": uuid.NewString(), "isReplay": true, "isSynthetic": true, "message": second.Params["message"],
	})
	emitHandoffClaudeReply(second, switched.Status.Agent.SessionID, result)
	require.NoError(t, <-sent)
	waitHandoffHistory(t, rpc, ref, result)
	continuationEvents := 0
	var continuationEventID string
	for {
		event, err := subscription.Next(ctx)
		require.NoError(t, err)
		if user, ok := event.Payload().(agent.DialogueUser); ok && user.InputID == continuation.InputID {
			continuationEvents++
			continuationEventID = event.EventID
			require.Equal(t, ref.Namespace+"/"+ref.Name, event.SessionID)
			require.Equal(t, switched.Status.Agent.SessionID, user.Root)
			require.Equal(t, agent.DialogueUserSourceNative, user.Source)
			require.Equal(t, continuation.Content, user.Content, "handoff background must not be displayed as user input")
		}
		message, ok := event.Payload().(agent.AgentMessage)
		if ok && len(message.Content) == 1 && message.Content[0].Text != nil && message.Content[0].Text.Text == result {
			require.Equal(t, ref.Namespace+"/"+ref.Name, event.SessionID)
			break
		}
	}
	require.Equal(t, 1, continuationEvents, "the native echo must appear once, before the target reply")
	rawContinuationEvents := 0
	for {
		event, err := rawSubscription.Next(ctx)
		require.NoError(t, err)
		raw, err := json.Marshal(event)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "MASS continuation context", "raw subscriptions must not expose the handoff envelope")
		if user, ok := event.Payload().(agent.DialogueUser); ok && user.InputID == continuation.InputID {
			rawContinuationEvents++
		}
		if message, ok := event.Payload().(agent.AgentMessage); ok && len(message.Content) == 1 &&
			message.Content[0].Text != nil && message.Content[0].Text.Text == result {
			require.NotNil(t, event.Native, "ordinary assistant raw data remains available")
			break
		}
	}
	require.Equal(t, 1, rawContinuationEvents)
	require.NoError(t, rawSubscription.Close())
	finished, err := os.ReadFile(filepath.Join(source.CWD, taskFile))
	require.NoError(t, err)
	require.Equal(t, "step1="+nonce+"\nstep2="+nonce+"\n", string(finished))
	resultSwitch, diagnostic, err := finishHandoff()
	require.NoError(t, err, "%s", diagnostic)
	if acknowledge {
		require.Empty(t, resultSwitch.Warnings)
	} else {
		require.Len(t, resultSwitch.Warnings, 1)
		require.Equal(t, resource.SessionWarningSourceCleanupUnconfirmed, resultSwitch.Warnings[0].Code)
		require.NotEmpty(t, resultSwitch.Warnings[0].Message)
		require.Contains(t, diagnostic, "source_cleanup_unconfirmed")
	}
	require.Contains(t, strings.Join(source.Trace(), "\n"), `"method":"thread/unsubscribe"`)
	t.Logf("A interrupted=%t, warnings=%v; B outbound: %q; resulting file: %q", acknowledge, resultSwitch.Warnings, nativeText, finished)
	var current rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)))
	require.Equal(t, switched.Status.Agent.SessionID, current.Status.Agent.SessionID)

	projectedMarker, projectedNoShare := "SYNTHETIC_PROJECTED_JSON", "SYNTHETIC_PROJECTED_NO_SHARE"
	for _, example := range []struct{ text, reply string }{
		{handoffSyntheticCredential(projectedMarker), "Noted confidential value"},
		{"请不要外传：" + projectedNoShare, "Noted sharing restriction"},
	} {
		input := runtime.PromptInput{InputID: "projected-" + uuid.NewString(), Content: []events.ContentBlock{events.Text(example.text)}}
		require.NoError(t, fixture.DiscardResult(rpc.SendPromptV7(ctx, ref, input, nil)))
		outbound := target.Next(t)
		require.Equal(t, "user", outbound.Method)
		require.Equal(t, example.text, outbound.Params["message"].(map[string]any)["content"])
		emitHandoffClaudeReply(outbound, switched.Status.Agent.SessionID, example.reply)
		require.Eventually(t, func() bool {
			var page store.HistoryPage
			if fixture.SaveResult(&page)(rpc.HistoryV7(ctx, ref, store.HistoryQuery{Types: []string{events.DialogueUserType}, Limit: 30})) != nil {
				return false
			}
			for _, event := range page.Events {
				if user, ok := event.Payload().(agent.DialogueUser); ok && user.InputID == input.InputID &&
					user.CountsAsMainlineHuman() && user.Root == switched.Status.Agent.SessionID &&
					len(user.Content) == 1 && user.Content[0].Text != nil && user.Content[0].Text.Text == example.text {
					return true
				}
			}
			return false
		}, 5*time.Second, 10*time.Millisecond)
	}
	require.Eventually(t, func() bool {
		var current rpcwire.SessionV7
		return fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)) == nil && current.Status.State == events.Idle
	}, 3*time.Second, 10*time.Millisecond)

	targetPID := handoffPeerPID(t, target)
	back := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "agent")
	require.NotEqual(t, original.Status.Agent.SessionID, back.Status.Agent.SessionID)
	require.Contains(t, strings.Join(source.Trace(), "\n"), `"method":"thread/start"`)
	require.ErrorIs(t, syscall.Kill(targetPID, 0), syscall.ESRCH, "old dedicated Claude process must have exited and been reaped")
	require.NoError(t, syscall.Kill(sourcePID, 0), "the shared Codex Core must remain alive")
	go func() {
		sent <- fixture.DiscardResult(rpc.SendPromptV7(ctx, ref, runtime.PromptInput{InputID: "handoff-return-context", Content: []events.ContentBlock{events.Text("继续")}}, nil))
	}()
	returnPrompt := source.Next(t)
	require.Equal(t, "turn/start", returnPrompt.Method)
	returnText := returnPrompt.Params["input"].([]any)[0].(map[string]any)["text"].(string)
	require.Contains(t, returnText, result)
	assertHandoffOmission(t, returnText, projectedMarker)
	assertHandoffOmission(t, returnText, projectedNoShare)
	t.Logf("A return outbound: %q", returnText)
	returnPrompt.Respond(map[string]any{"turn": map[string]any{"id": "handoff-return", "status": "inProgress", "items": []any{}}})
	require.NoError(t, <-sent)
	returnPrompt.Notify("turn/completed", map[string]any{
		"threadId": back.Status.Agent.SessionID, "turn": map[string]any{"id": "handoff-return", "status": "completed", "items": []any{}},
	})
	returnPrompt.Notify("thread/status/changed", map[string]any{"threadId": back.Status.Agent.SessionID, "status": map[string]any{"type": "idle"}})

	again := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "next")
	require.NotEqual(t, switched.Status.Agent.SessionID, again.Status.Agent.SessionID)
	require.Empty(t, again.Warnings)
	require.NoError(t, fixture.DiscardResult(rpc.CloseSessionV7(ctx, ref, nil)))
	writeHandoffClaudeHistory(t, targetConfig, target.CWD, again.Status.Agent.SessionID)
	var reopened rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&reopened)(rpc.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{})))
	require.Equal(t, again.Status.Agent.SessionID, reopened.Status.Agent.SessionID)
	checkNoWrapper := func(event events.SessionEvent) {
		t.Helper()
		raw, err := json.Marshal(event)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "MASS continuation context", "recovered handoff background is private")
	}
	checkOriginalQuestion := func(history []events.SessionEvent) {
		t.Helper()
		var matched []string
		for _, event := range history {
			checkNoWrapper(event)
			if user, ok := event.Payload().(agent.DialogueUser); ok && user.InputID == continuation.InputID {
				require.Equal(t, continuation.Content, user.Content)
				matched = append(matched, event.EventID)
			}
		}
		require.Equal(t, []string{continuationEventID}, matched)
	}
	var history store.HistoryPage
	require.NoError(t, fixture.SaveResult(&history)(rpc.HistoryV7(ctx, ref, store.HistoryQuery{Types: []string{events.DialogueUserType}, Limit: 100})))
	checkOriginalQuestion(history.Events)
	require.Error(t, fixture.DiscardResult(rpc.SendPromptV7(ctx, ref, continuation, nil)))
	require.Equal(t, 4, strings.Count(strings.Join(source.Trace(), "\n"), `"method":"turn/start"`))
	require.Equal(t, 3, strings.Count(strings.Join(target.Trace(), "\n"), `"type":"user"`))
	go func() {
		sent <- fixture.DiscardResult(rpc.SendPromptV7(ctx, resource.SessionRef{NativeID: sibling.Status.Agent.SessionID}, runtime.PromptInput{Content: []events.ContentBlock{events.Text("Sibling still works")}}.WithID(), nil))
	}()
	siblingPrompt := source.Next(t)
	require.Equal(t, "turn/start", siblingPrompt.Method)
	require.Equal(t, sibling.Status.Agent.SessionID, siblingPrompt.Params["threadId"])
	siblingPrompt.Respond(map[string]any{"turn": map[string]any{"id": "sibling-turn", "status": "inProgress", "items": []any{}}})
	require.NoError(t, <-sent)
	require.True(t, daemon.daemon.stop(t, ""))
	wal, err := eventfile.Open(daemon.data, false)
	require.NoError(t, err)
	defer func() { require.NoError(t, wal.Close()) }()
	uid := daemon.sessionUID(ref)
	_, tail, err := wal.CommittedBounds(uid, "")
	require.NoError(t, err)
	var committed []events.SessionEvent
	for position := uint64(1); position <= tail; position++ {
		event, err := wal.ReadCommitted(uid, position)
		require.NoError(t, err)
		if !event.Private() {
			committed = append(committed, event)
		}
	}
	checkOriginalQuestion(committed)
}

func handoffSyntheticCredential(marker string) string {
	return `{"password":"` + marker + `"}`
}

func assertHandoffOmission(t *testing.T, outbound, marker string) {
	t.Helper()
	if strings.Contains(outbound, marker) {
		t.Errorf("disallowed synthetic history marker reached the native outbound input: %s", marker)
	}
}

func TestSessionHandoffEmptyHistoryThenIndependentPrompt(t *testing.T) {
	peerBinary := fixtureBinary(t, "live-config-peer")
	source := fixture.NewConfigNativePeer(t, peerBinary, "codex")
	target := fixture.NewConfigNativePeerAt(t, peerBinary, "claude", source.CWD)
	daemon := ticket08Daemon(t)
	rpc := fixture.NewRPCClient(t, daemon.url, "")
	openConfigDaemonSession(t, rpc, source)
	ref := resource.SessionRef{Namespace: "one", Name: "context"}
	registerHandoffPeer(t, rpc, "next", target)
	changed := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "next")
	require.Empty(t, changed.Warnings)
	require.NotContains(t, strings.Join(target.Trace(), "\n"), `"type":"user"`)

	input := runtime.PromptInput{InputID: "new-after-gap", Content: []events.ContentBlock{events.Text("New task, no history needed")}}
	require.NoError(t, fixture.DiscardResult(rpc.SendPromptV7(fixture.Context(t), ref, input, nil)))
	outbound := target.Next(t)
	require.Equal(t, "user", outbound.Method)
	require.Equal(t, input.Content[0].Text.Text, outbound.Params["message"].(map[string]any)["content"])
	emitHandoffClaudeReply(outbound, changed.Status.Agent.SessionID, "Started new task")
	waitHandoffHistory(t, rpc, ref, "Started new task")
}

func TestSessionHandoffNamedRPCThenExplicitPromptID(t *testing.T) {
	peerBinary := fixtureBinary(t, "live-config-peer")
	source := fixture.NewConfigNativePeer(t, peerBinary, "codex")
	target := fixture.NewConfigNativePeerAt(t, peerBinary, "claude", source.CWD)
	daemon := ticket08Daemon(t)
	endpoint := fixture.RPCEndpoint(daemon.url)
	rpc := fixture.NewRPCClient(t, endpoint, "")
	openConfigDaemonSession(t, rpc, source)
	ref := resource.SessionRef{Namespace: "one", Name: "context"}
	registerHandoffPeer(t, rpc, "next", target)

	request := `{"sessionRef":{"namespace":"one","name":"context"},"target":{"runtimeRef":{"name":"next"}}}`
	response := fixture.CallRawRPC(t, endpoint, "", "session/handoff", json.RawMessage(request))
	require.Nil(t, response.Error)
	var result rpcwire.SessionHandoffV7
	require.NoError(t, json.Unmarshal(response.Result, &result))
	require.Equal(t, ref.Name, result.Session.Metadata.Name)
	require.Equal(t, "next", result.Session.Spec.RuntimeRef.Name)
	require.NotContains(t, string(response.Result), "promptReceipt")
	require.NotContains(t, strings.Join(target.Trace(), "\n"), `"type":"user"`)
	input := runtime.PromptInput{InputID: "new-task", Content: []events.ContentBlock{events.Text("New task via named handoff")}}
	receipt, err := rpc.SendPromptV7(fixture.Context(t), ref, input, nil)
	require.NoError(t, err)
	require.Equal(t, input.InputID, receipt.PromptID)
	outbound := target.Next(t)
	require.Equal(t, "user", outbound.Method)
	require.Equal(t, input.Content[0].Text.Text, outbound.Params["message"].(map[string]any)["content"])
	emitHandoffClaudeReply(outbound, result.Session.Status.Agent.SessionID, "Named handoff finished")
	waitHandoffHistory(t, rpc, ref, "Named handoff finished")
	known, err := rpc.SendPromptV7(fixture.Context(t), ref, input, nil)
	require.NoError(t, err)
	require.Equal(t, receipt, known)
	require.Equal(t, 1, strings.Count(strings.Join(target.Trace(), "\n"), `"type":"user"`))
}

func TestSessionHandoffRPCRejectsRetiredEmbeddedPrompt(t *testing.T) {
	for _, example := range []struct {
		name string
		id   string
	}{
		{"valid-id", `"valid"`},
		{"null", "null"},
		{"empty", `""`},
		{"number", "42"},
		{"invalid-character", `"bad id"`},
		{"too-long", fmt.Sprintf("%q", strings.Repeat("a", 129))},
	} {
		t.Run(example.name, func(t *testing.T) {
			peerBinary := fixtureBinary(t, "live-config-peer")
			source := fixture.NewConfigNativePeer(t, peerBinary, "codex")
			target := fixture.NewConfigNativePeerAt(t, peerBinary, "claude", source.CWD)
			daemon := ticket08Daemon(t)
			endpoint := fixture.RPCEndpoint(daemon.url)
			rpc := fixture.NewRPCClient(t, endpoint, "")
			openConfigDaemonSession(t, rpc, source)
			ref := resource.SessionRef{Namespace: "one", Name: "context"}
			registerHandoffPeer(t, rpc, "next", target)
			var before, after rpcwire.SessionV7
			require.NoError(t, fixture.SaveResult(&before)(rpc.GetSessionV7(fixture.Context(t), ref)))
			sourceTrace := source.Trace()
			require.Empty(t, target.Trace())

			params := fmt.Sprintf(`{"sessionRef":{"namespace":"one","name":"context"},"target":{"runtimeRef":{"name":"next"}},"prompt":{"content":[{"type":"text","text":"must not send"}],"inputId":%s}}`, example.id)
			response := fixture.CallRawRPC(t, endpoint, "", "session/handoff", json.RawMessage(params))
			require.NoError(t, fixture.SaveResult(&after)(rpc.GetSessionV7(fixture.Context(t), ref)))
			afterSourceTrace, targetTrace := source.Trace(), target.Trace()
			encodedError, err := json.Marshal(response.Error)
			require.NoError(t, err)
			t.Logf("handoff params=%s error=%s result=%s sourceCalls=%d targetCalls=%d targetSends=%d route=%s->%s resourceVersionUnchanged=%t", params, encodedError, response.Result, len(afterSourceTrace)-len(sourceTrace), len(targetTrace), strings.Count(strings.Join(targetTrace, "\n"), `"type":"user"`), before.Spec.RuntimeRef.Name, after.Spec.RuntimeRef.Name, before.Metadata.ResourceVersion == after.Metadata.ResourceVersion)
			require.NotNil(t, response.Error)
			require.EqualValues(t, -32602, response.Error.Code)
			require.Contains(t, []string{"", "null"}, string(response.Result))
			require.Equal(t, before, after)
			require.Equal(t, sourceTrace, afterSourceTrace)
			require.Empty(t, targetTrace)
		})
	}
}

func registerHandoffPeer(t *testing.T, rpc *client.Client, name string, peer *fixture.ConfigNativePeer) string {
	t.Helper()
	return registerHandoffPeerWithDir(t, rpc, name, peer, "")
}

func registerHandoffPeerWithDir(t *testing.T, rpc *client.Client, name string, peer *fixture.ConfigNativePeer, dir string) string {
	t.Helper()
	config := t.TempDir()
	launch := map[string]any{
		"executable": peer.Executable,
		"env":        testpeer.RuntimeEnv(map[string]string{"CONFIG_PEER_ADDR": peer.Listener.Addr().String(), "CLAUDE_CONFIG_DIR": config}),
	}
	if dir != "" {
		launch["dir"] = dir
	}
	value := resource.Runtime{
		Metadata: resource.Metadata{Name: name},
		Spec:     resource.RuntimeSpec{Type: peer.Kind, Config: runtime.Config{"launch": launch}},
	}
	require.NoError(t, rpc.CreateRuntime(fixture.Context(t), value, nil))
	return config
}

func writeHandoffClaudeHistory(t *testing.T, config, cwd, id string, extra ...map[string]any) {
	t.Helper()
	dir := filepath.Join(config, "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-"))
	require.NoError(t, os.MkdirAll(dir, 0o700))
	file, err := os.Create(filepath.Join(dir, id+".jsonl"))
	require.NoError(t, err)
	defer func() { require.NoError(t, file.Close()) }()
	for _, row := range append(fixture.ClaudeLoadRows(), extra...) {
		row["sessionId"], row["cwd"] = id, cwd
		require.NoError(t, json.NewEncoder(file).Encode(row))
	}
}

func runHandoffCLI(t *testing.T, url string, args ...string) handoffCLIResult {
	t.Helper()
	result, stderr, err := startHandoffCLI(t, url, args...)()
	require.NoError(t, err, "%s", stderr)
	return result
}

type handoffCLIResult struct {
	rpcwire.SessionV7 `json:"session"`
	Warnings          []resource.SessionWarning `json:"warnings,omitempty"`
}

func startHandoffCLI(t *testing.T, url string, args ...string) func() (handoffCLIResult, string, error) {
	return startSessionCLI[handoffCLIResult](t, url, "handoff", args...)
}

func startPromptCLI(t *testing.T, url string, args ...string) func() (rpcwire.PromptReceipt, string, error) {
	return startSessionCLI[rpcwire.PromptReceipt](t, url, "prompt", args...)
}

func startSessionCLI[Result any](t *testing.T, url, action string, args ...string) func() (Result, string, error) {
	t.Helper()
	command := exec.CommandContext(fixture.Context(t), ctl, append([]string{"--url", url, "-o", "json", "session", action}, args...)...)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	require.NoError(t, command.Start())
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	return func() (Result, string, error) {
		t.Helper()
		var result Result
		err := <-done
		if stdout.Len() != 0 {
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &result), "%s", stdout.Bytes())
		} else if action == "prompt" {
			for line := range strings.SplitSeq(stderr.String(), "\n") {
				if strings.HasPrefix(line, `{"promptId":`) {
					require.NoError(t, json.Unmarshal([]byte(line), &result))
				}
			}
		}
		return result, stderr.String(), err
	}
}

func handoffPeerPID(t *testing.T, peer *fixture.ConfigNativePeer) int {
	t.Helper()
	for _, raw := range peer.Trace() {
		var record struct {
			PeerOpen bool `json:"peerOpen"`
			PID      int  `json:"pid"`
		}
		if json.Unmarshal([]byte(raw), &record) == nil && record.PeerOpen {
			require.Positive(t, record.PID)
			return record.PID
		}
	}
	t.Fatal("missing native peer PID")
	return 0
}

func handoffCodexMessage(call fixture.ConfigNativeCall, id, key, message string) {
	call.Notify("item/completed", map[string]any{
		"threadId": id, "turnId": "handoff-active", "completedAtMs": 1,
		"item": map[string]any{"id": key, "type": "agentMessage", "text": message},
	})
}

func emitHandoffClaudeReply(call fixture.ConfigNativeCall, id, message string) {
	link := call.Params["uuid"]
	call.Emit(map[string]any{
		"type": "user", "session_id": id, "uuid": link, "isReplay": true, "message": call.Params["message"],
	})
	call.Emit(map[string]any{
		"type": "assistant", "session_id": id, "user_message_uuid": link,
		"message": map[string]any{"id": uuid.NewString(), "role": "assistant", "content": []any{map[string]any{"type": "text", "text": message, "apiBlockIndex": 0}}},
	})
	call.Emit(map[string]any{"type": "result", "subtype": "success", "session_id": id, "uuid": uuid.NewString(), "user_message_uuid": link})
	call.Emit(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": id, "state": "idle"})
}

func waitHandoffHistory(t *testing.T, rpc *client.Client, ref resource.SessionRef, expected string) {
	t.Helper()
	waitHandoffHistoryContext(fixture.Context(t), t, rpc, ref, expected)
}

func waitHandoffHistoryContext(ctx context.Context, t *testing.T, rpc *client.Client, ref resource.SessionRef, expected string) {
	t.Helper()
	require.Eventually(t, func() bool {
		var page store.HistoryPage
		if err := fixture.SaveResult(&page)(rpc.HistoryV7(ctx, ref, store.HistoryQuery{Types: []string{"agent.message"}, Limit: 30})); err != nil {
			return false
		}
		for _, event := range page.Events {
			if message, ok := event.Payload().(agent.AgentMessage); ok {
				for _, block := range message.Content {
					if block.Text != nil && block.Text.Text == expected {
						return (ref.Namespace == "" || event.Namespace == ref.Namespace) && (ref.Name == "" || event.SessionName == ref.Name)
					}
				}
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "missing committed message: %s", expected)
}
