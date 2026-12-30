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
	target := fixture.NewConfigNativePeerWithID(t, peerBinary, "codex", source.CWD, "chat-target")
	daemon := ticket08Daemon(t)
	rpc := fixture.NewRPCClient(t, daemon.url, "", 128)
	ref := openConfigDaemonSession(t, rpc, source)
	registerHandoffPeer(t, rpc, "next", target)
	ctx := fixture.Context(t)
	chat, err := rpc.SubscribeChat(ctx, ref)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, chat.Close()) })

	start := func(peer *fixture.ConfigNativePeer, turnID string) fixture.ConfigNativeCall {
		t.Helper()
		sent := make(chan error, 1)
		go func() {
			sent <- rpc.SendPrompt(ctx, ref, runtime.Input{InputID: turnID, Content: []events.ContentBlock{events.Text(turnID)}}, nil)
		}()
		call := peer.Next(t)
		require.Equal(t, "turn/start", call.Method)
		require.Equal(t, peer.ID, call.Params["threadId"])
		turn := map[string]any{"id": turnID, "status": "inProgress", "items": []any{}}
		call.Respond(map[string]any{"turn": turn})
		require.NoError(t, <-sent)
		call.Notify("turn/started", map[string]any{"threadId": peer.ID, "turn": turn})
		call.Notify("thread/status/changed", map[string]any{"threadId": peer.ID, "status": map[string]any{"type": "active", "activeFlags": []string{}}})
		return call
	}
	request := func(call fixture.ConfigNativeCall, peer *fixture.ConfigNativePeer, turnID, requestID string) {
		call.Emit(map[string]any{
			"id": requestID, "method": "item/commandExecution/requestApproval",
			"params": map[string]any{"threadId": peer.ID, "turnId": turnID, "itemId": requestID, "startedAtMs": 3, "availableDecisions": []string{"accept", "decline"}},
		})
	}
	message := func(call fixture.ConfigNativeCall, peer *fixture.ConfigNativePeer, turnID, text string) {
		call.Notify("item/completed", map[string]any{
			"threadId": peer.ID, "turnId": turnID, "completedAtMs": 1,
			"item": map[string]any{"id": text, "type": "agentMessage", "text": text},
		})
	}
	readThrough := func(message string) (requests []events.InteractionRequested) {
		t.Helper()
		for {
			event, err := chat.Next(ctx)
			require.NoError(t, err, "receiving message %q", message)
			require.Equal(t, ref.SessionID, event.SessionID)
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
		call.Notify("turn/completed", map[string]any{"threadId": peer.ID, "turn": map[string]any{"id": turnID, "status": status, "items": []any{}}})
		call.Notify("thread/status/changed", map[string]any{"threadId": peer.ID, "status": map[string]any{"type": "idle"}})
	}
	checkApproval := func(peer *fixture.ConfigNativePeer, call fixture.ConfigNativeCall, turnID string) {
		t.Helper()
		requestID := turnID + "-approval"
		request(call, peer, turnID, requestID)
		message(call, peer, turnID, turnID)
		requests := readThrough(turnID)
		require.Len(t, requests, 1, "only the current Runtime's approval should arrive before its message")
		require.Equal(t, requestID, requests[0].Request.ToolCallID)
		var receipt runtime.InteractionReceipt
		require.NoError(t, rpc.Answer(ctx, ref, string(requests[0].Interaction), map[string]any{"outcome": "selected", "optionId": "allow-once"}, &receipt))
		require.Equal(t, runtime.Bool(true), receipt.Evidence.Sent)
		require.Eventually(t, func() bool {
			return slices.ContainsFunc(peer.Trace(), func(line string) bool {
				var response struct {
					ID     string
					Result struct{ Decision string }
				}
				return json.Unmarshal([]byte(line), &response) == nil && response.ID == requestID && response.Result.Decision == "accept"
			})
		}, time.Second, 10*time.Millisecond, "only the selected native peer receives the acceptance")
		call.Notify("serverRequest/resolved", map[string]any{"threadId": peer.ID, "requestId": requestID})
	}

	sourceCall := start(source, "source-turn")
	message(sourceCall, source, "source-turn", "before switching")
	require.Empty(t, readThrough("before switching"))
	finish := startHandoffInputCLI(t, daemon.url, "", ref.SessionID, "--to", "next", "--without-history")
	interrupt := source.Next(t)
	require.Equal(t, "turn/interrupt", interrupt.Method)
	var current resource.Session
	require.NoError(t, rpc.GetSession(ctx, ref, &current))
	require.Equal(t, "next", current.Spec.RuntimeRef)
	request(sourceCall, source, "source-turn", "late-source-approval")
	message(sourceCall, source, "source-turn", "late source output")
	require.Empty(t, readThrough("late source output"))
	interrupt.Respond(map[string]any{})
	complete(sourceCall, source, "source-turn", "interrupted")
	switched, diagnostic, err := finish()
	require.NoError(t, err, "%s", diagnostic)
	require.Equal(t, ref.SessionID, switched.Status.SessionID)

	targetCall := start(target, "target-turn")
	checkApproval(target, targetCall, "target-turn")
	complete(targetCall, target, "target-turn", "completed")
	require.Eventually(t, func() bool {
		return rpc.GetSession(ctx, ref, &current) == nil && current.Status.State == events.Idle
	}, 2*time.Second, 10*time.Millisecond)
	returned := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "agent", "--without-history")
	require.Equal(t, source.ID, returned.Status.NativeID)
	require.Equal(t, ref.SessionID, returned.Status.SessionID)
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
	require.NoError(t, rpc.GetSession(ctx, ref, &current))
	require.Equal(t, "agent", current.Spec.RuntimeRef)
}

func TestSessionHandoffCLIDiagnosticAfterSecondSwitch(t *testing.T) {
	peerBinary := fixtureBinary(t, "live-config-peer")
	source := fixture.NewConfigNativePeer(t, peerBinary, "codex")
	firstTarget := fixture.NewConfigNativePeerWithID(t, peerBinary, "codex", source.CWD, "first-target")
	lastTarget := fixture.NewConfigNativePeerAt(t, peerBinary, "claude", source.CWD)
	daemon := ticket08Daemon(t)
	rpc := fixture.NewRPCClient(t, daemon.url, "", 64)
	ref := openConfigDaemonSession(t, rpc, source)
	registerHandoffPeer(t, rpc, "first", firstTarget)
	registerHandoffPeer(t, rpc, "last", lastTarget)

	finish := startHandoffInputCLI(t, daemon.url, "", ref.SessionID, "--to", "first", "--text", "Only for first", "--input-id", "first-only")
	pending := firstTarget.Next(t)
	require.Equal(t, "turn/start", pending.Method)
	require.Equal(t, firstTarget.ID, pending.Params["threadId"])
	second := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "last")
	require.Equal(t, "last", second.Spec.RuntimeRef)
	pending.Reject()
	first, diagnostic, err := finish()
	require.Error(t, err)
	require.Equal(t, "first", first.Spec.RuntimeRef)
	require.Less(t, first.Metadata.Generation, second.Metadata.Generation)
	require.NotNil(t, first.PromptError)
	var current resource.Session
	require.NoError(t, rpc.GetSession(fixture.Context(t), ref, &current))
	require.Equal(t, "last", current.Spec.RuntimeRef)
	require.Equal(t, 1, strings.Count(strings.Join(firstTarget.Trace(), "\n"), `"method":"turn/start"`))
	require.NotContains(t, strings.Join(lastTarget.Trace(), "\n"), `"type":"user"`)
	t.Logf("first response runtime=%s generation=%d; current runtime=%s generation=%d; stderr=%q", first.Spec.RuntimeRef, first.Metadata.Generation, current.Spec.RuntimeRef, current.Metadata.Generation, diagnostic)
	require.NotContains(t, diagnostic, "The target Session is current")
	require.Contains(t, diagnostic, "Check the current route and input evidence")
}

func TestSessionHandoffConfigAndInputOnNativePeer(t *testing.T) {
	peerBinary := fixtureBinary(t, "live-config-peer")
	source := fixture.NewConfigNativePeer(t, peerBinary, "codex")
	source.ModelCatalog.Store(true)
	target := fixture.NewConfigNativePeerAt(t, peerBinary, "claude", source.CWD)
	target.ModelCatalog.Store(true)
	unknownCatalog := fixture.NewConfigNativePeerWithID(t, peerBinary, "codex", source.CWD, "manual-thread")
	unknownCatalog.HoldModelList.Store(true)
	daemon := ticket08Daemon(t)
	rpc := fixture.NewRPCClient(t, daemon.url, "", 64)
	ctx := fixture.Context(t)
	ref := openConfigDaemonSession(t, rpc, source)
	targetConfig := registerHandoffPeer(t, rpc, "next", target)
	registerHandoffPeer(t, rpc, "manual", unknownCatalog)
	var original resource.Session
	require.NoError(t, rpc.GetSession(ctx, ref, &original))

	for _, example := range []struct {
		flags []string
		error string
	}{
		{[]string{"--model", "missing", "--text", "must not send"}, "handoff_model_unlisted"},
		{[]string{"--model", "claude-no-effort", "--effort", "high", "--text", "must not send"}, "handoff_effort_unsupported"},
		{[]string{"--model", "claude-choice", "--effort", "medium", "--text", "must not send"}, "handoff_effort_unsupported"},
		{[]string{"--effort", "high", "--text", "must not send"}, "handoff_effort_unsupported"},
		{[]string{"--text", "must not send", "--input-id", "invalid id"}, "Invalid SessionInput"},
		{[]string{"--input-id", "without-input"}, "--input-id requires input"},
	} {
		finish := startHandoffInputCLI(t, daemon.url, "", append([]string{ref.SessionID, "--to", "next"}, example.flags...)...)
		result, diagnostic, err := finish()
		require.Error(t, err)
		require.Contains(t, diagnostic, example.error)
		require.Empty(t, result.Status.SessionID)
		trace := strings.Join(target.Trace(), "\n")
		require.NotContains(t, trace, "--await-claim", "%v", example.flags)
		require.NotContains(t, trace, `"type":"user"`, "%v", example.flags)
	}
	for _, invalid := range []string{
		`"target":{"runtimeRef":"next","model":null}`,
		`"target":{"runtimeRef":"next","effort":42}`,
		`"target":{"runtimeRef":"next","Model":"wrong-case"}`,
		`"target":{"runtimeRef":"next","model":"\ud800"}`,
		`"target":{"runtimeRef":"next","generation":1}`,
		`"target":{"runtimeRef":"next"},"generation":1`,
		`"target":{"runtimeRef":"next"},"prompt":null`,
		`"target":{"runtimeRef":"next"},"prompt":{"content":[]}`,
		`"target":{"runtimeRef":"next"},"withoutHistory":null`,
		`"input":{"runtimeRef":"next","generation":1,"initialInput":{"content":[{"type":"text","text":"legacy"}]}}`,
	} {
		wire := fmt.Sprintf(`{"session":{"sessionId":%q},%s}`, ref.SessionID, invalid)
		response := fixture.CallRawRPC(t, fixture.RPCEndpoint(daemon.url), "", "session/handoff", json.RawMessage(wire))
		require.NotNil(t, response.Error, "%s", wire)
		require.EqualValues(t, -32602, response.Error.Code, "%s", wire)
	}
	multiBlock := startHandoffInputCLI(t, daemon.url, `{"content":[{"type":"text","text":"One"},{"type":"text","text":"Two"}]}`,
		ref.SessionID, "--to", "next", "--input-file", "-")
	_, diagnostic, err := multiBlock()
	require.Error(t, err)
	require.Contains(t, diagnostic, "multiple_content_blocks_unsupported")
	var unchanged resource.Session
	require.NoError(t, rpc.GetSession(ctx, ref, &unchanged))
	require.Equal(t, original.Metadata.Generation, unchanged.Metadata.Generation)
	require.Equal(t, original.Status.NativeID, unchanged.Status.NativeID)
	require.Equal(t, original.Spec.RuntimeRef, unchanged.Spec.RuntimeRef)
	require.NotContains(t, strings.Join(source.Trace(), "\n"), `"method":"thread/unsubscribe"`)
	require.Contains(t, strings.Join(target.Trace(), "\n"), `"subtype":"list_models"`)
	require.NotContains(t, strings.Join(target.Trace(), "\n"), "--await-claim")
	require.NotContains(t, strings.Join(target.Trace(), "\n"), `"type":"user"`)

	combined := []string{ref.SessionID, "--to", "next", "--model", "claude-choice", "--effort", "high", "--text", "Continue on Claude", "--input-id", "claude-first"}
	finish := startHandoffInputCLI(t, daemon.url, "", combined...)
	claudePrompt := target.Next(t)
	require.Equal(t, "user", claudePrompt.Method)
	require.Equal(t, "Continue on Claude", claudePrompt.Params["message"].(map[string]any)["content"])
	first, diagnostic, err := finish()
	require.NoError(t, err, "%s", diagnostic)
	require.Nil(t, first.PromptError)
	require.Equal(t, "claude-first", first.PromptReceipt.InputID)
	require.Equal(t, "claude-choice", first.Spec.Config.Model)
	require.Equal(t, "high", first.Spec.Config.Effort)
	require.Equal(t, ref.SessionID, first.Status.SessionID)
	assertHandoffClaudeLaunch(t, target, "--await-claim", "claude-choice", "high")
	require.Contains(t, strings.Join(target.Trace(), "\n"), `"subtype":"claim_session"`)
	emitHandoffClaudeReply(claudePrompt, first.Status.NativeID, "First prompt completed")
	waitHandoffHistory(t, rpc, ref, "First prompt completed")
	writeHandoffClaudeHistory(t, targetConfig, target.CWD, first.Status.NativeID)

	retry := startHandoffInputCLI(t, daemon.url, "", combined...)
	known, retryDiagnostic, err := retry()
	require.NoError(t, err, "%s", retryDiagnostic)
	require.Empty(t, known.Warnings)
	require.Equal(t, first.Metadata.Generation, known.Metadata.Generation)
	require.Equal(t, first.PromptReceipt, known.PromptReceipt)
	require.Equal(t, 1, strings.Count(strings.Join(target.Trace(), "\n"), `"type":"user"`))

	configOnly := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "agent", "--model", "codex-choice", "--effort", "high")
	require.Equal(t, original.Status.NativeID, configOnly.Status.NativeID)
	require.Equal(t, "codex-choice", configOnly.Spec.Config.Model)
	require.Equal(t, "high", configOnly.Spec.Config.Effort)
	require.Nil(t, configOnly.PromptReceipt)
	assertHandoffCodexLaunch(t, source, "thread/resume", "codex-choice", "high")
	require.NotContains(t, strings.Join(source.Trace(), "\n"), `"method":"turn/start"`)

	promptOnly := startHandoffInputCLI(t, daemon.url, `{"content":[{"type":"text","text":"Continue from stdin"}],"inputId":"claude-return"}`,
		ref.SessionID, "--to", "next", "--input-file", "-", "--without-history")
	returnPrompt := target.Next(t)
	require.Equal(t, "user", returnPrompt.Method)
	require.Equal(t, "Continue from stdin", returnPrompt.Params["message"].(map[string]any)["content"])
	returned, diagnostic, err := promptOnly()
	require.NoError(t, err, "%s", diagnostic)
	require.Equal(t, first.Status.NativeID, returned.Status.NativeID)
	require.Equal(t, first.Spec.Config, returned.Spec.Config)
	require.Equal(t, "claude-return", returned.PromptReceipt.InputID)
	assertHandoffClaudeLaunch(t, target, "--resume="+first.Status.NativeID, "claude-choice", "high")
	emitHandoffClaudeReply(returnPrompt, returned.Status.NativeID, "Return completed")
	waitHandoffHistory(t, rpc, ref, "Return completed")

	rejectFlags := []string{ref.SessionID, "--to", "agent", "--effort", "medium", "--text", "Reject this target prompt", "--input-id", "codex-rejected"}
	rejectInput := startHandoffInputCLI(t, daemon.url, "", rejectFlags...)
	codexPrompt := source.Next(t)
	require.Equal(t, "turn/start", codexPrompt.Method)
	require.Equal(t, original.Status.NativeID, codexPrompt.Params["threadId"])
	assertHandoffCodexLaunch(t, source, "thread/resume", "codex-choice", "medium")
	pendingRetry := startHandoffInputCLI(t, daemon.url, "", rejectFlags...)
	pending, diagnostic, err := pendingRetry()
	require.Error(t, err)
	require.Contains(t, diagnostic, "Check the current route and input evidence")
	require.NotNil(t, pending.PromptError)
	require.Equal(t, "input_unverified", pending.PromptError.Reason)
	require.Equal(t, "codex-rejected", pending.PromptReceipt.InputID)
	codexPrompt.Reject()
	rejected, diagnostic, err := rejectInput()
	require.Error(t, err)
	require.Contains(t, diagnostic, "Check the current route and input evidence")
	require.NotNil(t, rejected.PromptError)
	require.Equal(t, "agent", rejected.Spec.RuntimeRef)
	require.Equal(t, "medium", rejected.Spec.Config.Effort)
	var current resource.Session
	require.NoError(t, rpc.GetSession(ctx, ref, &current))
	require.Equal(t, rejected.Metadata.Generation, current.Metadata.Generation)
	retryRejected := startHandoffInputCLI(t, daemon.url, "", rejectFlags...)
	stillRejected, diagnostic, err := retryRejected()
	require.Error(t, err)
	require.Contains(t, diagnostic, "Check the current route and input evidence")
	require.Equal(t, rejected.PromptError.Code, stillRejected.PromptError.Code)
	require.Equal(t, 1, strings.Count(strings.Join(source.Trace(), "\n"), `"method":"turn/start"`))
	require.Equal(t, 2, strings.Count(strings.Join(target.Trace(), "\n"), `"type":"user"`))
	wrongTargetRetry := startHandoffInputCLI(t, daemon.url, "", ref.SessionID, "--to", "next", "--text", "Reject this target prompt", "--input-id", "codex-rejected")
	_, diagnostic, err = wrongTargetRetry()
	require.Error(t, err)
	require.Contains(t, diagnostic, "input_identity_conflict")
	require.NoError(t, rpc.GetSession(ctx, ref, &current))
	require.Equal(t, "agent", current.Spec.RuntimeRef)
	require.Equal(t, 2, strings.Count(strings.Join(target.Trace(), "\n"), `"type":"user"`))

	manual := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "manual", "--model", "literal-manual", "--effort", "high")
	require.Nil(t, manual.PromptReceipt)
	assertHandoffCodexLaunch(t, unknownCatalog, "thread/start", "literal-manual", "high")
	require.Contains(t, strings.Join(unknownCatalog.Trace(), "\n"), `"method":"model/list"`)
	require.NotContains(t, strings.Join(unknownCatalog.Trace(), "\n"), `"method":"turn/start"`)
	unlisted := startHandoffInputCLI(t, daemon.url, "", ref.SessionID, "--to", "next", "--model", "claude-unlisted-efforts", "--effort", "high", "--text", "Continue with literal effort", "--input-id", "literal-effort")
	literal, diagnostic, err := unlisted()
	require.NoError(t, err, "%s", diagnostic)
	require.Equal(t, "literal-effort", literal.PromptReceipt.InputID)
	assertHandoffClaudeLaunch(t, target, "--resume="+returned.Status.NativeID, "claude-unlisted-efforts", "high")
	require.Equal(t, 3, strings.Count(strings.Join(target.Trace(), "\n"), `"type":"user"`))
	t.Log("Claude: supportsEffort=false and known-list mismatch produced zero target opens/prompts; supportsEffort=true without levels launched with literal high and sent once")
	t.Logf("Claude initial/resume launch: claude-choice/high; first and retry native user counts: 1 and 2 total after return; Codex thread/resume: codex-choice/high then codex-choice/medium; rejection=%s and retry stays at 1 turn/start; silent catalog: native thread/start literal-manual/high", rejected.PromptError.Code)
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
	failedTarget := fixture.NewConfigNativePeerAt(t, peerBinary, "codex", source.CWD)
	failedTarget.RejectOpen.Store(true)
	daemon := ticket08Daemon(t)
	rpc := fixture.NewRPCClient(t, daemon.url, "", 64)
	ctx := fixture.Context(t)
	ref := openConfigDaemonSession(t, rpc, source)
	subscription, err := rpc.SubscribeBusiness(ctx, ref)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, subscription.Close()) })
	targetConfig := registerHandoffPeer(t, rpc, "next", target)
	registerHandoffPeer(t, rpc, "rejected", failedTarget)
	var original resource.Session
	require.NoError(t, rpc.GetSession(ctx, ref, &original))
	var sibling resource.Session
	require.NoError(t, rpc.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "sibling"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: source.CWD}},
	}, &sibling))
	sourcePID := handoffPeerPID(t, source)

	taskFile := "handoff-" + uuid.NewString() + ".txt"
	instruction := "Two steps for " + taskFile + ": first save a new nonce as step1=<nonce>; next append step2=<same nonce>. Do only step 1 now."
	oldInput := runtime.Input{InputID: "handoff-step-one", Content: []events.ContentBlock{events.Text(instruction)}}
	sent := make(chan error, 1)
	journalMarker, journalNoShare := "SYNTHETIC_JOURNAL_JSON", "SYNTHETIC_JOURNAL_NO_SHARE"
	for _, text := range []string{handoffSyntheticCredential(journalMarker), "请不要外传：" + journalNoShare} {
		input := runtime.Input{InputID: "handoff-private-" + uuid.NewString(), Content: []events.ContentBlock{events.Text(text)}}
		go func() { sent <- rpc.SendPrompt(ctx, ref, input, nil) }()
		privatePrompt := source.Next(t)
		require.Equal(t, "turn/start", privatePrompt.Method)
		privateTurn := map[string]any{"id": input.InputID, "status": "inProgress", "items": []any{}}
		privatePrompt.Respond(map[string]any{"turn": privateTurn})
		require.NoError(t, <-sent)
		privatePrompt.Notify("turn/started", map[string]any{"threadId": source.ID, "turn": privateTurn})
		privatePrompt.Notify("thread/status/changed", map[string]any{"threadId": source.ID, "status": map[string]any{"type": "active", "activeFlags": []string{}}})
		require.Eventually(t, func() bool {
			var current resource.Session
			return rpc.GetSession(ctx, ref, &current) == nil && current.Status.State == events.Running
		}, 3*time.Second, 10*time.Millisecond)
		privatePrompt.Notify("turn/completed", map[string]any{
			"threadId": source.ID, "turn": map[string]any{"id": input.InputID, "status": "completed", "items": []any{}},
		})
		privatePrompt.Notify("thread/status/changed", map[string]any{"threadId": source.ID, "status": map[string]any{"type": "idle"}})
		require.Eventually(t, func() bool {
			var current resource.Session
			return rpc.GetSession(ctx, ref, &current) == nil && current.Status.State == events.Idle
		}, 3*time.Second, 10*time.Millisecond)
	}

	go func() { sent <- rpc.SendPrompt(ctx, ref, oldInput, nil) }()
	first := source.Next(t)
	require.Equal(t, "turn/start", first.Method)
	require.Equal(t, original.Status.NativeID, first.Params["threadId"])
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
		var current resource.Session
		return rpc.GetSession(ctx, ref, &current) == nil && current.Status.State == events.Running
	}, 3*time.Second, 10*time.Millisecond)

	var failed resource.SessionTransition
	failedInput := runtime.Input{InputID: "failed-handoff-open", Content: []events.ContentBlock{events.Text("must not send")}}
	require.Error(t, rpc.HandoffSession(ctx, ref, resource.SessionHandoff{
		Target: resource.SessionHandoffTarget{RuntimeRef: "rejected"}, Prompt: &failedInput,
	}, &failed))
	require.Contains(t, strings.Join(failedTarget.Trace(), "\n"), `"method":"thread/start"`)
	require.NotContains(t, strings.Join(failedTarget.Trace(), "\n"), `"method":"turn/start"`)
	var stillSource resource.Session
	require.NoError(t, rpc.GetSession(ctx, ref, &stillSource))
	require.Equal(t, original.Status.NativeID, stillSource.Status.NativeID)
	require.Equal(t, original.Spec.RuntimeRef, stillSource.Spec.RuntimeRef)
	require.Equal(t, original.Metadata.Generation, stillSource.Metadata.Generation)
	noChange := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "agent")
	require.Empty(t, noChange.Warnings)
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
		var current resource.Session
		return rpc.GetSession(ctx, ref, &current) == nil && current.Status.State == events.RequiresAction
	}, 3*time.Second, 10*time.Millisecond)
	handoffArgs := []string{"context", "-n", "one", "--to", "next"}
	if !acknowledge {
		handoffArgs = append(handoffArgs, "--text", "继续", "--input-id", "handoff-step-two")
	}
	finishHandoff := startHandoffInputCLI(t, daemon.url, "", handoffArgs...)
	interrupt := source.Next(t)
	require.Equal(t, "turn/interrupt", interrupt.Method)
	require.Equal(t, original.Status.NativeID, interrupt.Params["threadId"])
	require.Equal(t, "handoff-active", interrupt.Params["turnId"])
	var switched resource.Session
	require.NoError(t, rpc.GetSession(ctx, ref, &switched))
	require.Equal(t, original.Status.SessionID, switched.Status.SessionID)
	require.Equal(t, "next", switched.Spec.RuntimeRef)
	require.NotEqual(t, original.Status.NativeID, switched.Status.NativeID)
	require.Equal(t, original.Metadata.Generation+1, switched.Metadata.Generation)
	if acknowledge {
		require.NotContains(t, strings.Join(target.Trace(), "\n"), `"type":"user"`)
	}
	require.Error(t, rpc.SendPrompt(ctx, ref, oldInput, nil))
	require.Error(t, rpc.Answer(ctx, ref, approval, map[string]any{"decision": "deny"}, nil))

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

	continuation := runtime.Input{InputID: "handoff-step-two", Content: []events.ContentBlock{events.Text("继续")}}
	if acknowledge {
		go func() { sent <- rpc.SendPrompt(ctx, ref, continuation, nil) }()
	}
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
		"type": "user", "session_id": switched.Status.NativeID, "uuid": uuid.NewString(), "isReplay": true, "isSynthetic": true, "message": second.Params["message"],
	})
	emitHandoffClaudeReply(second, switched.Status.NativeID, result)
	if acknowledge {
		require.NoError(t, <-sent)
	}
	waitHandoffHistory(t, rpc, ref, result)
	continuationEvents := 0
	var continuationEventID string
	for {
		event, err := subscription.Next(ctx)
		require.NoError(t, err)
		if user, ok := event.Payload().(agent.DialogueUser); ok && user.InputID == continuation.InputID {
			continuationEvents++
			continuationEventID = event.EventID
			require.Equal(t, ref.SessionID, event.SessionID)
			require.Equal(t, switched.Status.NativeID, user.Root)
			require.Equal(t, agent.DialogueUserSourceNative, user.Source)
			require.Equal(t, continuation.Content, user.Content, "handoff background must not be displayed as user input")
		}
		message, ok := event.Payload().(agent.AgentMessage)
		if ok && len(message.Content) == 1 && message.Content[0].Text != nil && message.Content[0].Text.Text == result {
			require.Equal(t, ref.SessionID, event.SessionID)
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
	if !acknowledge {
		require.Nil(t, resultSwitch.PromptError)
		require.NotNil(t, resultSwitch.PromptReceipt)
		require.Equal(t, continuation.InputID, resultSwitch.PromptReceipt.InputID)
	}
	if acknowledge {
		require.Empty(t, resultSwitch.Warnings)
		require.Nil(t, resultSwitch.PromptReceipt)
	} else {
		require.Len(t, resultSwitch.Warnings, 1)
		require.Equal(t, resource.SessionWarningSourceCleanupUnconfirmed, resultSwitch.Warnings[0].Code)
		require.NotEmpty(t, resultSwitch.Warnings[0].Message)
		require.Contains(t, diagnostic, "source_cleanup_unconfirmed")
	}
	require.Contains(t, strings.Join(source.Trace(), "\n"), `"method":"thread/unsubscribe"`)
	t.Logf("A interrupted=%t, warnings=%v; B outbound: %q; resulting file: %q", acknowledge, resultSwitch.Warnings, nativeText, finished)
	var current resource.Session
	require.NoError(t, rpc.GetSession(ctx, ref, &current))
	require.Equal(t, switched.Status.NativeID, current.Status.NativeID)

	projectedMarker, projectedNoShare := "SYNTHETIC_PROJECTED_JSON", "SYNTHETIC_PROJECTED_NO_SHARE"
	for _, example := range []struct{ text, reply string }{
		{handoffSyntheticCredential(projectedMarker), "Noted confidential value"},
		{"请不要外传：" + projectedNoShare, "Noted sharing restriction"},
	} {
		input := runtime.Input{InputID: "projected-" + uuid.NewString(), Content: []events.ContentBlock{events.Text(example.text)}}
		require.NoError(t, rpc.SendPrompt(ctx, ref, input, nil))
		outbound := target.Next(t)
		require.Equal(t, "user", outbound.Method)
		require.Equal(t, example.text, outbound.Params["message"].(map[string]any)["content"])
		emitHandoffClaudeReply(outbound, switched.Status.NativeID, example.reply)
		require.Eventually(t, func() bool {
			var page store.HistoryPage
			if rpc.History(ctx, ref, store.HistoryQuery{Types: []string{events.DialogueUserType}, Limit: 30}, &page) != nil {
				return false
			}
			for _, event := range page.Events {
				if user, ok := event.Payload().(agent.DialogueUser); ok && user.InputID == input.InputID &&
					user.CountsAsMainlineHuman() && user.Root == switched.Status.NativeID &&
					len(user.Content) == 1 && user.Content[0].Text != nil && user.Content[0].Text.Text == example.text {
					return true
				}
			}
			return false
		}, 5*time.Second, 10*time.Millisecond)
	}
	require.Eventually(t, func() bool {
		var current resource.Session
		return rpc.GetSession(ctx, ref, &current) == nil && current.Status.State == events.Idle
	}, 3*time.Second, 10*time.Millisecond)

	targetPID := handoffPeerPID(t, target)
	savedLink := second.Params["uuid"]
	if !acknowledge {
		savedLink = uuid.NewString()
	}
	const recoveredReply = "recovered after the wrapped request"
	const recoveredMessageID = "recovered-claude-reply"
	writeHandoffClaudeHistory(t, targetConfig, target.CWD, switched.Status.NativeID,
		map[string]any{
			"type": "user", "uuid": second.Params["uuid"], "parentUuid": "last", "user_message_uuid": savedLink,
			"message": map[string]any{"role": "user", "content": nativeText},
		},
		map[string]any{
			"type": "assistant", "uuid": recoveredMessageID, "parentUuid": second.Params["uuid"],
			"message": map[string]any{
				"id": recoveredMessageID, "role": "assistant",
				"content": []any{map[string]any{"type": "text", "text": recoveredReply, "apiBlockIndex": 0}},
			},
		},
	)
	back := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "agent")
	require.Equal(t, original.Status.NativeID, back.Status.NativeID)
	require.Contains(t, strings.Join(source.Trace(), "\n"), `"method":"thread/resume"`)
	require.ErrorIs(t, syscall.Kill(targetPID, 0), syscall.ESRCH, "old dedicated Claude process must have exited and been reaped")
	require.NoError(t, syscall.Kill(sourcePID, 0), "the shared Codex Core must remain alive")
	go func() {
		sent <- rpc.SendPrompt(ctx, ref, runtime.Input{InputID: "handoff-return-context", Content: []events.ContentBlock{events.Text("继续")}}, nil)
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
		"threadId": source.ID, "turn": map[string]any{"id": "handoff-return", "status": "completed", "items": []any{}},
	})
	returnPrompt.Notify("thread/status/changed", map[string]any{"threadId": source.ID, "status": map[string]any{"type": "idle"}})

	again := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "next", "--without-history")
	require.Equal(t, switched.Status.NativeID, again.Status.NativeID)
	require.Empty(t, again.Warnings)
	require.NoError(t, rpc.CloseSession(ctx, ref, nil))
	recoveryRaw, err := rpc.Subscribe(ctx, ref)
	require.NoError(t, err)
	defer recoveryRaw.Close()
	var reopened resource.Session
	require.NoError(t, rpc.ResumeSession(ctx, ref, &reopened))
	require.Equal(t, switched.Status.NativeID, reopened.Status.NativeID)
	checkNoWrapper := func(event events.SessionEvent) {
		t.Helper()
		raw, err := json.Marshal(event)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "MASS continuation context", "recovered handoff background is private")
	}
	for _, stream := range []*client.Subscription{subscription, recoveryRaw} {
		for {
			event, err := stream.Next(ctx)
			require.NoError(t, err)
			checkNoWrapper(event)
			if user, ok := event.Payload().(agent.DialogueUser); ok {
				require.NotEqual(t, continuation.InputID, user.InputID, "recovery must not republish the original question")
			}
			if message, ok := event.Payload().(agent.AgentMessage); ok &&
				len(message.Content) == 1 && message.Content[0].Text != nil && message.Content[0].Text.Text == recoveredReply {
				break
			}
		}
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
	require.NoError(t, rpc.History(ctx, ref, store.HistoryQuery{Types: []string{events.DialogueUserType}, Limit: 100}, &history))
	checkOriginalQuestion(history.Events)
	noOp := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "next")
	require.Equal(t, reopened.Metadata.Generation, noOp.Metadata.Generation)
	require.Empty(t, noOp.Warnings)
	require.Error(t, rpc.SendPrompt(ctx, ref, continuation, nil))
	require.Equal(t, 4, strings.Count(strings.Join(source.Trace(), "\n"), `"method":"turn/start"`))
	require.Equal(t, 3, strings.Count(strings.Join(target.Trace(), "\n"), `"type":"user"`))
	go func() {
		sent <- rpc.SendPrompt(ctx, resource.SessionRef{SessionID: sibling.Status.SessionID}, runtime.Input{Content: []events.ContentBlock{events.Text("Sibling still works")}}.WithID(), nil)
	}()
	siblingPrompt := source.Next(t)
	require.Equal(t, "turn/start", siblingPrompt.Method)
	require.Equal(t, sibling.Status.NativeID, siblingPrompt.Params["threadId"])
	siblingPrompt.Respond(map[string]any{"turn": map[string]any{"id": "sibling-turn", "status": "inProgress", "items": []any{}}})
	require.NoError(t, <-sent)
	require.True(t, daemon.daemon.stop(t, ""))
	wal, err := eventfile.Open(daemon.data, false)
	require.NoError(t, err)
	defer func() { require.NoError(t, wal.Close()) }()
	_, tail, err := wal.CommittedBounds(ref.SessionID, "")
	require.NoError(t, err)
	var committed []events.SessionEvent
	for position := uint64(1); position <= tail; position++ {
		event, err := wal.ReadCommitted(ref.SessionID, position)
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

func TestSessionHandoffWithoutHistoryStillSendsNewInput(t *testing.T) {
	peerBinary := fixtureBinary(t, "live-config-peer")
	source := fixture.NewConfigNativePeer(t, peerBinary, "codex")
	target := fixture.NewConfigNativePeerAt(t, peerBinary, "claude", source.CWD)
	daemon := ticket08Daemon(t)
	rpc := fixture.NewRPCClient(t, daemon.url, "")
	ref := openConfigDaemonSession(t, rpc, source)
	registerHandoffPeer(t, rpc, "next", target)
	changed := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "next")
	require.Len(t, changed.Warnings, 1)
	require.Equal(t, resource.SessionWarningHistoryUnavailable, changed.Warnings[0].Code)
	require.NotEmpty(t, changed.Warnings[0].Message)
	require.Nil(t, changed.PromptReceipt)
	require.NotContains(t, strings.Join(target.Trace(), "\n"), `"type":"user"`)

	input := runtime.Input{InputID: "new-after-gap", Content: []events.ContentBlock{events.Text("New task, no history needed")}}
	require.NoError(t, rpc.SendPrompt(fixture.Context(t), ref, input, nil))
	outbound := target.Next(t)
	require.Equal(t, "user", outbound.Method)
	require.Equal(t, input.Content[0].Text.Text, outbound.Params["message"].(map[string]any)["content"])
	emitHandoffClaudeReply(outbound, changed.Status.NativeID, "Started new task")
	waitHandoffHistory(t, rpc, ref, "Started new task")
}

func TestSessionHandoffNamedRPCGeneratesPromptID(t *testing.T) {
	peerBinary := fixtureBinary(t, "live-config-peer")
	source := fixture.NewConfigNativePeer(t, peerBinary, "codex")
	target := fixture.NewConfigNativePeerAt(t, peerBinary, "claude", source.CWD)
	daemon := ticket08Daemon(t)
	endpoint := fixture.RPCEndpoint(daemon.url)
	rpc := fixture.NewRPCClient(t, endpoint, "")
	ref := openConfigDaemonSession(t, rpc, source)
	registerHandoffPeer(t, rpc, "next", target)

	const content = `[{"type":"text","text":"New task via named handoff"}]`
	request := `{"session":{"namespace":"one","name":"context"},"target":{"runtimeRef":"next"},"prompt":{"content":` + content + `}}`
	response := fixture.CallRawRPC(t, endpoint, "", "session/handoff", json.RawMessage(request))
	require.Nil(t, response.Error)
	var result resource.SessionTransition
	require.NoError(t, json.Unmarshal(response.Result, &result))
	require.Equal(t, ref.SessionID, result.Status.SessionID)
	require.Equal(t, "next", result.Spec.RuntimeRef)
	require.Nil(t, result.PromptError)
	require.NotNil(t, result.PromptReceipt)
	require.True(t, runtime.ValidInputID(result.PromptReceipt.InputID))
	require.Len(t, result.Warnings, 1)
	require.Equal(t, resource.SessionWarningHistoryUnavailable, result.Warnings[0].Code)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(response.Result, &fields))
	require.Len(t, fields, 3)
	require.Contains(t, fields, "session")
	require.Contains(t, fields, "promptReceipt")
	require.Contains(t, fields, "warnings")
	t.Logf("handoff params: %s; result: %s", request, response.Result)

	outbound := target.Next(t)
	require.Equal(t, "user", outbound.Method)
	require.Equal(t, "New task via named handoff", outbound.Params["message"].(map[string]any)["content"])
	emitHandoffClaudeReply(outbound, result.Status.NativeID, "Named handoff finished")
	waitHandoffHistory(t, rpc, ref, "Named handoff finished")

	retry := fmt.Sprintf(`{"session":{"sessionId":%q},"target":{"runtimeRef":"next"},"prompt":{"inputId":%q,"content":%s}}`, ref.SessionID, result.PromptReceipt.InputID, content)
	readback := fixture.CallRawRPC(t, endpoint, "", "session/handoff", json.RawMessage(retry))
	require.Nil(t, readback.Error)
	var known resource.SessionTransition
	require.NoError(t, json.Unmarshal(readback.Result, &known))
	require.Equal(t, result.PromptReceipt, known.PromptReceipt)
	require.Equal(t, result.Metadata.Generation, known.Metadata.Generation)
	require.Empty(t, known.Warnings)
	require.Equal(t, 1, strings.Count(strings.Join(target.Trace(), "\n"), `"type":"user"`))
}

func TestSessionHandoffRPCRejectsExplicitInvalidPromptID(t *testing.T) {
	for _, example := range []struct {
		name string
		id   string
	}{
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
			ref := openConfigDaemonSession(t, rpc, source)
			registerHandoffPeer(t, rpc, "next", target)
			var before, after resource.Session
			require.NoError(t, rpc.GetSession(fixture.Context(t), ref, &before))
			sourceTrace := source.Trace()
			require.Empty(t, target.Trace())

			params := fmt.Sprintf(`{"session":{"namespace":"one","name":"context"},"target":{"runtimeRef":"next"},"prompt":{"content":[{"type":"text","text":"must not send"}],"inputId":%s}}`, example.id)
			response := fixture.CallRawRPC(t, endpoint, "", "session/handoff", json.RawMessage(params))
			require.NoError(t, rpc.GetSession(fixture.Context(t), ref, &after))
			afterSourceTrace, targetTrace := source.Trace(), target.Trace()
			encodedError, err := json.Marshal(response.Error)
			require.NoError(t, err)
			t.Logf("handoff params=%s error=%s result=%s sourceCalls=%d targetCalls=%d targetSends=%d route=%s->%s resourceVersionUnchanged=%t", params, encodedError, response.Result, len(afterSourceTrace)-len(sourceTrace), len(targetTrace), strings.Count(strings.Join(targetTrace, "\n"), `"type":"user"`), before.Spec.RuntimeRef, after.Spec.RuntimeRef, before.Metadata.ResourceVersion == after.Metadata.ResourceVersion)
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

func runHandoffCLI(t *testing.T, url string, args ...string) resource.SessionTransition {
	t.Helper()
	result, stderr, err := startHandoffInputCLI(t, url, "", args...)()
	require.NoError(t, err, "%s", stderr)
	return result
}

func startHandoffInputCLI(t *testing.T, url, stdin string, args ...string) func() (resource.SessionTransition, string, error) {
	t.Helper()
	command := exec.CommandContext(fixture.Context(t), ctl, append([]string{"--url", url, "-o", "json", "session", "handoff"}, args...)...)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr, command.Stdin = &stdout, &stderr, strings.NewReader(stdin)
	require.NoError(t, command.Start())
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	return func() (resource.SessionTransition, string, error) {
		t.Helper()
		var result resource.SessionTransition
		err := <-done
		if stdout.Len() != 0 {
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &result), "%s", stdout.Bytes())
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
		if err := rpc.History(ctx, ref, store.HistoryQuery{Types: []string{"agent.message"}, Limit: 30}, &page); err != nil {
			return false
		}
		for _, event := range page.Events {
			if message, ok := event.Payload().(agent.AgentMessage); ok {
				for _, block := range message.Content {
					if block.Text != nil && block.Text.Text == expected {
						return event.SessionID == ref.SessionID
					}
				}
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "missing committed message: %s", expected)
}
