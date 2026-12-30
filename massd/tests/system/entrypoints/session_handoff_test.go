package entrypoints_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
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
	peerBinary := fixtureBinary(t, "live-config-peer")
	source := fixture.NewConfigNativePeer(t, peerBinary, "codex")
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
	registerHandoffPeer(t, rpc, "next", target)
	registerHandoffPeer(t, rpc, "rejected", failedTarget)
	var original resource.Session
	require.NoError(t, rpc.GetSession(ctx, ref, &original))

	taskFile := "handoff-" + uuid.NewString() + ".txt"
	instruction := "Two steps for " + taskFile + ": first save a new nonce as step1=<nonce>; next append step2=<same nonce>. Do only step 1 now."
	oldInput := runtime.Input{InputID: "handoff-step-one", Content: []events.ContentBlock{events.Text(instruction)}}
	sent := make(chan error, 1)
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
	switched := runHandoffCLI(t, daemon.url, "context", "-n", "one", "--to", "next")
	require.Equal(t, original.Status.SessionID, switched.Status.SessionID)
	require.Equal(t, "next", switched.Spec.RuntimeRef)
	require.NotEqual(t, original.Status.NativeID, switched.Status.NativeID)
	require.Equal(t, original.Metadata.Generation+1, switched.Metadata.Generation)
	require.Equal(t, "pending", switched.History)
	require.False(t, switched.Resumed)
	require.NotContains(t, strings.Join(target.Trace(), "\n"), `"type":"user"`)
	require.NotContains(t, strings.Join(source.Trace(), "\n"), `"method":"thread/unsubscribe"`)
	require.NotContains(t, strings.Join(source.Trace(), "\n"), `"method":"turn/interrupt"`)
	require.Error(t, rpc.HandoffSession(ctx, ref, resource.SessionHandoff{RuntimeRef: "next", Generation: original.Metadata.Generation}, nil))
	require.Error(t, rpc.SendPrompt(ctx, ref, oldInput, nil))
	require.Error(t, rpc.Answer(ctx, ref, approval, map[string]any{"decision": "deny"}, nil))

	first.Notify("serverRequest/resolved", map[string]any{"threadId": source.ID, "requestId": "approval-on-source"})
	handoffCodexMessage(first, source.ID, "late-result", "External writer remains connected after handoff")
	waitHandoffHistory(t, rpc, ref, "External writer remains connected after handoff")
	first.Notify("thread/status/changed", map[string]any{"threadId": source.ID, "status": map[string]any{"type": "idle"}})
	first.Notify("turn/completed", map[string]any{
		"threadId": source.ID, "turn": map[string]any{"id": "handoff-active", "status": "completed", "items": []any{}},
	})

	continuation := runtime.Input{InputID: "handoff-step-two", Content: []events.ContentBlock{events.Text("继续")}}
	go func() { sent <- rpc.SendPrompt(ctx, ref, continuation, nil) }()
	second := target.Next(t)
	require.Equal(t, "user", second.Method)
	nativeText, ok := second.Params["message"].(map[string]any)["content"].(string)
	require.True(t, ok, "%#v", second.Params["message"])
	require.True(t, strings.HasSuffix(nativeText, "Current user request:\n继续"), nativeText)
	require.NotContains(t, nativeText, "External writer remains connected after handoff")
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
	t.Logf("A outbound: %s; A still writable after switch; B outbound: %q; resulting file: %q", startText, nativeText, finished)
	var current resource.Session
	require.NoError(t, rpc.GetSession(ctx, ref, &current))
	require.Equal(t, switched.Status.NativeID, current.Status.NativeID)

	require.NoError(t, rpc.StopRuntime(ctx, "agent", nil))
	require.NoError(t, rpc.GetSession(ctx, ref, &current))
	require.Equal(t, switched.Status.NativeID, current.Status.NativeID)
	require.NotEqual(t, "offline", string(current.Status.State), "stopping old source cannot mark current target offline")
	back := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "agent")
	require.True(t, back.Resumed)
	require.Equal(t, original.Status.NativeID, back.Status.NativeID)
	require.Contains(t, strings.Join(source.Trace(), "\n"), `"method":"thread/resume"`)

	again := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "next", "--without-history")
	require.True(t, again.Resumed)
	require.Equal(t, switched.Status.NativeID, again.Status.NativeID)
	require.Equal(t, "skipped", again.History)
	noOp := runHandoffCLI(t, daemon.url, ref.SessionID, "--to", "next")
	require.Equal(t, again.Metadata.Generation, noOp.Metadata.Generation)
	require.Equal(t, "unchanged", noOp.History)
	require.Error(t, rpc.SendPrompt(ctx, ref, continuation, nil))
	require.Equal(t, 1, strings.Count(strings.Join(source.Trace(), "\n"), `"method":"turn/start"`))
	require.Equal(t, 1, strings.Count(strings.Join(target.Trace(), "\n"), `"type":"user"`))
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

func registerHandoffPeer(t *testing.T, rpc *client.Client, name string, peer *fixture.ConfigNativePeer) {
	t.Helper()
	value := resource.Runtime{
		Metadata: resource.Metadata{Name: name},
		Spec: resource.RuntimeSpec{Type: peer.Kind, Config: runtime.Config{"launch": map[string]any{
			"executable": peer.Executable,
			"env":        testpeer.RuntimeEnv(map[string]string{"CONFIG_PEER_ADDR": peer.Listener.Addr().String(), "CLAUDE_CONFIG_DIR": t.TempDir()}),
		}}},
	}
	require.NoError(t, rpc.CreateRuntime(fixture.Context(t), value, nil))
}

func runHandoffCLI(t *testing.T, url string, args ...string) resource.SessionHandedOff {
	t.Helper()
	command := exec.CommandContext(fixture.Context(t), ctl, append([]string{"--url", url, "-o", "json", "session", "handoff"}, args...)...)
	out, err := command.CombinedOutput()
	require.NoError(t, err, "%s", out)
	var result resource.SessionHandedOff
	require.NoError(t, json.Unmarshal(out, &result))
	return result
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
