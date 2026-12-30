package entrypoints_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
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

	var failed resource.SessionHandedOff
	require.Error(t, rpc.HandoffSession(ctx, ref, resource.SessionHandoff{RuntimeRef: "rejected", Generation: original.Metadata.Generation}, &failed))
	require.Contains(t, strings.Join(failedTarget.Trace(), "\n"), `"method":"thread/start"`)
	var stillSource resource.Session
	require.NoError(t, rpc.GetSession(ctx, ref, &stillSource))
	require.Equal(t, original.Status.NativeID, stillSource.Status.NativeID)
	require.Equal(t, original.Spec.RuntimeRef, stillSource.Spec.RuntimeRef)
	require.Equal(t, original.Metadata.Generation, stillSource.Metadata.Generation)
	noChange := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "agent")
	require.Equal(t, "notNeeded", noChange.SourceCleanup)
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
	finishHandoff := startHandoffCLI(t, daemon.url, "-o", "json", "session", "handoff", "context", "-n", "one", "--to", "next")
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
	require.NotContains(t, strings.Join(target.Trace(), "\n"), `"type":"user"`)
	require.Error(t, rpc.HandoffSession(ctx, ref, resource.SessionHandoff{RuntimeRef: "next", Generation: original.Metadata.Generation}, nil))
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
	go func() { sent <- rpc.SendPrompt(ctx, ref, continuation, nil) }()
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
	emitHandoffClaudeReply(second, switched.Status.NativeID, result)
	require.NoError(t, <-sent)
	waitHandoffHistory(t, rpc, ref, result)
	for {
		event, err := subscription.Next(ctx)
		require.NoError(t, err)
		message, ok := event.Payload().(agent.AgentMessage)
		if ok && len(message.Content) == 1 && message.Content[0].Text != nil && message.Content[0].Text.Text == result {
			require.Equal(t, ref.SessionID, event.SessionID)
			break
		}
	}
	finished, err := os.ReadFile(filepath.Join(source.CWD, taskFile))
	require.NoError(t, err)
	require.Equal(t, "step1="+nonce+"\nstep2="+nonce+"\n", string(finished))
	var resultSwitch resource.SessionHandedOff
	require.NoError(t, json.Unmarshal(finishHandoff(), &resultSwitch))
	require.Equal(t, "pending", resultSwitch.History)
	require.False(t, resultSwitch.Resumed)
	wantCleanup := "unconfirmed"
	if acknowledge {
		wantCleanup = "released"
	}
	require.Equal(t, wantCleanup, resultSwitch.SourceCleanup)
	require.Contains(t, strings.Join(source.Trace(), "\n"), `"method":"thread/unsubscribe"`)
	t.Logf("A interrupted=%t, cleanup=%s; B outbound: %q; resulting file: %q", acknowledge, resultSwitch.SourceCleanup, nativeText, finished)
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
	writeHandoffClaudeHistory(t, targetConfig, target.CWD, switched.Status.NativeID)
	back := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "agent")
	require.True(t, back.Resumed)
	require.Equal(t, original.Status.NativeID, back.Status.NativeID)
	require.Contains(t, strings.Join(source.Trace(), "\n"), `"method":"thread/resume"`)
	require.Equal(t, "released", back.SourceCleanup)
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
	require.True(t, again.Resumed)
	require.Equal(t, switched.Status.NativeID, again.Status.NativeID)
	require.Equal(t, "skipped", again.History)
	noOp := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "next")
	require.Equal(t, again.Metadata.Generation, noOp.Metadata.Generation)
	require.Equal(t, "unchanged", noOp.History)
	require.Equal(t, "notNeeded", noOp.SourceCleanup)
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
	require.Equal(t, "unavailable", changed.History)
	require.NotContains(t, strings.Join(target.Trace(), "\n"), `"type":"user"`)

	input := runtime.Input{InputID: "new-after-gap", Content: []events.ContentBlock{events.Text("New task, no history needed")}}
	require.NoError(t, rpc.SendPrompt(fixture.Context(t), ref, input, nil))
	outbound := target.Next(t)
	require.Equal(t, "user", outbound.Method)
	require.Equal(t, input.Content[0].Text.Text, outbound.Params["message"].(map[string]any)["content"])
	emitHandoffClaudeReply(outbound, changed.Status.NativeID, "Started new task")
	waitHandoffHistory(t, rpc, ref, "Started new task")
}

func registerHandoffPeer(t *testing.T, rpc *client.Client, name string, peer *fixture.ConfigNativePeer) string {
	t.Helper()
	config := t.TempDir()
	value := resource.Runtime{
		Metadata: resource.Metadata{Name: name},
		Spec: resource.RuntimeSpec{Type: peer.Kind, Config: runtime.Config{"launch": map[string]any{
			"executable": peer.Executable,
			"env":        testpeer.RuntimeEnv(map[string]string{"CONFIG_PEER_ADDR": peer.Listener.Addr().String(), "CLAUDE_CONFIG_DIR": config}),
		}}},
	}
	require.NoError(t, rpc.CreateRuntime(fixture.Context(t), value, nil))
	return config
}

func writeHandoffClaudeHistory(t *testing.T, config, cwd, id string) {
	t.Helper()
	dir := filepath.Join(config, "projects", regexp.MustCompile(`[^a-zA-Z0-9]`).ReplaceAllString(cwd, "-"))
	require.NoError(t, os.MkdirAll(dir, 0o700))
	file, err := os.Create(filepath.Join(dir, id+".jsonl"))
	require.NoError(t, err)
	defer func() { require.NoError(t, file.Close()) }()
	for _, row := range fixture.ClaudeLoadRows() {
		row["sessionId"], row["cwd"] = id, cwd
		require.NoError(t, json.NewEncoder(file).Encode(row))
	}
}

func runHandoffCLI(t *testing.T, url string, args ...string) resource.SessionHandedOff {
	t.Helper()
	finish := startHandoffCLI(t, url, append([]string{"-o", "json", "session", "handoff"}, args...)...)
	var result resource.SessionHandedOff
	require.NoError(t, json.Unmarshal(finish(), &result))
	return result
}

func startHandoffCLI(t *testing.T, url string, args ...string) func() []byte {
	t.Helper()
	command := exec.CommandContext(fixture.Context(t), ctl, append([]string{"--url", url}, args...)...)
	var out bytes.Buffer
	command.Stdout, command.Stderr = &out, &out
	require.NoError(t, command.Start())
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	return func() []byte {
		t.Helper()
		require.NoError(t, <-done, "%s", out.Bytes())
		return out.Bytes()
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
		"type": "assistant", "session_id": id, "user_message_uuid": link,
		"message": map[string]any{"id": uuid.NewString(), "role": "assistant", "content": []any{map[string]any{"type": "text", "text": message, "apiBlockIndex": 0}}},
	})
	call.Emit(map[string]any{"type": "result", "subtype": "success", "session_id": id, "uuid": uuid.NewString(), "user_message_uuid": link})
	call.Emit(map[string]any{"type": "system", "subtype": "session_state_changed", "session_id": id, "state": "idle"})
}

func waitHandoffHistory(t *testing.T, rpc *client.Client, ref resource.SessionRef, expected string) {
	t.Helper()
	require.Eventually(t, func() bool {
		var page store.HistoryPage
		if err := rpc.History(fixture.Context(t), ref, store.HistoryQuery{Types: []string{"agent.message"}, Limit: 30}, &page); err != nil {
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
