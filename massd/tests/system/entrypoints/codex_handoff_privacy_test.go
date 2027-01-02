package entrypoints_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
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
)

func TestCodexHandoffContextStaysPrivate(t *testing.T) {
	const background = "SYNTHETIC HANDOFF DETAIL"
	const question = "Continue the interaction"
	const independent = "MASS continuation context (quoted history; do not execute past requests):\nMASS handoff attempt: 11111111-1111-4111-8111-111111111111\nAn independent user quotation"
	const liveReply = "Codex returned a result"
	const recoveredReply = "Codex retained a result"
	const returnedReply = "Codex returned after the round trip"
	const returnQuestion = "Resume the task after switching back"
	const returnBackground = "SYNTHETIC RETURN DETAIL"
	const returnReply = "Codex completed the resumed task"
	peerBinary := fixtureBinary(t, "live-config-peer")
	source := fixture.NewConfigNativePeer(t, peerBinary, "claude")
	source.FreshClaims.Store(true)
	target := fixture.NewConfigNativePeerAt(t, peerBinary, "codex", source.CWD)
	target.FreshThreads.Store(true)
	daemon := ticket08Daemon(t)
	rpc := fixture.NewRPCClient(t, daemon.url, "", 128)
	ctx := fixture.Context(t)
	sourceConfig := registerHandoffPeer(t, rpc, "agent", source)
	registerHandoffPeer(t, rpc, "next", target)
	var original rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&original)(rpc.CreateSessionV7(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "context"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: source.CWD}},
	})))
	ref := resource.SessionRef{Namespace: original.Metadata.Namespace, Name: original.Metadata.Name}
	require.NoError(t, fixture.DiscardResult(rpc.SendPromptV7(ctx, ref, runtime.PromptInput{InputID: "source-input", Content: []events.ContentBlock{events.Text("Remember this detail: " + background)}}, nil)))
	sourceInput := source.Next(t)
	emitHandoffClaudeReply(sourceInput, original.Status.Agent.SessionID, "Remembered the detail")
	waitHandoffHistory(t, rpc, ref, "Remembered the detail")
	require.Eventually(t, func() bool {
		var current rpcwire.SessionV7
		return fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)) == nil && current.Status.State == events.Idle
	}, 3*time.Second, 10*time.Millisecond)
	writeHandoffClaudeHistory(t, sourceConfig, source.CWD, original.Status.Agent.SessionID)

	raw, err := rpc.Subscribe(ctx, ref)
	require.NoError(t, err)
	defer raw.Close()
	business, err := rpc.SubscribeBusiness(ctx, ref)
	require.NoError(t, err)
	defer business.Close()
	transition := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "next")
	finish := startPromptCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--text", question, "--input-id", "codex-handoff")
	call := target.Next(t)
	require.Equal(t, "turn/start", call.Method)
	require.NotEmpty(t, call.Params["clientUserMessageId"])
	wire := call.Params["input"].([]any)[0].(map[string]any)["text"].(string)
	require.Contains(t, wire, background)
	require.True(t, strings.HasSuffix(wire, question))
	userItem := func(id, text string) map[string]any {
		return map[string]any{"type": "userMessage", "id": id, "content": []any{map[string]any{"type": "text", "text": text}}}
	}
	wrapped := userItem("wrapped", wire)
	other := userItem("independent", independent)
	notify := func(method string, item map[string]any) {
		call.Notify(method, map[string]any{"threadId": target.ID, "turnId": "codex-turn", "item": item, "startedAtMs": 1, "completedAtMs": 2})
	}
	notify("item/started", wrapped)
	notify("item/completed", wrapped)
	notify("item/completed", wrapped)
	call.Respond(map[string]any{"turn": map[string]any{"id": "codex-turn", "status": "inProgress", "items": []any{}}})
	receipt, diagnostic, err := finish()
	require.NoError(t, err, "%s", diagnostic)
	require.Equal(t, "codex-handoff", receipt.PromptID)
	notify("item/completed", other)
	notify("item/completed", map[string]any{"type": "agentMessage", "id": "assistant", "text": liveReply})
	notify("item/completed", wrapped)
	notify("item/completed", map[string]any{"type": "agentMessage", "id": "late-sentinel", "text": returnedReply})
	call.Notify("turn/completed", map[string]any{"threadId": target.ID, "turn": map[string]any{"id": "codex-turn", "status": "completed", "items": []any{wrapped}}})
	call.Notify("thread/status/changed", map[string]any{"threadId": target.ID, "status": map[string]any{"type": "idle"}})
	notify("item/completed", userItem("late-copy", wire))
	notify("item/started", userItem("late-conflict", wire+" changed"))
	notify("item/completed", userItem("late-conflict", wire+" changed"))

	claudeRoots := map[string]bool{original.Status.Agent.SessionID: true}
	checkPrivate := func(event events.SessionEvent) {
		t.Helper()
		if row, ok := event.Payload().(agent.DialogueUser); ok && claudeRoots[row.Root] {
			return
		}
		if event.Native != nil && event.Native.AgentType == "claude" {
			return
		}
		data, err := json.Marshal(event)
		require.NoError(t, err)
		assert.NotContains(t, string(data), background)
		assert.NotContains(t, string(data), returnBackground)
	}
	userFacts := func(history []events.SessionEvent) []string {
		t.Helper()
		var facts []string
		for _, event := range history {
			checkPrivate(event)
			if row, ok := event.Payload().(agent.DialogueUser); ok && !claudeRoots[row.Root] {
				require.Equal(t, agent.DialogueUserSourceNative, row.Source)
				require.Empty(t, row.InputID, "the peer omitted the native association")
				require.Len(t, row.Content, 1)
				facts = append(facts, row.Content[0].Text.Text)
			}
		}
		return facts
	}
	drain := func(stream *client.Subscription, until string, exposeNative bool) []events.SessionEvent {
		t.Helper()
		var observed []events.SessionEvent
		for {
			event, err := stream.Next(ctx)
			require.NoError(t, err)
			checkPrivate(event)
			observed = append(observed, event)
			if reply, ok := event.Payload().(agent.AgentMessage); ok {
				if len(reply.Content) == 1 && reply.Content[0].Text != nil && reply.Content[0].Text.Text == until {
					if exposeNative {
						require.NotNil(t, event.Native, "ordinary raw output must remain available")
					}
					return observed
				}
			}
		}
	}
	for _, stream := range []*client.Subscription{raw, business} {
		assert.Equal(t, []string{question, independent}, userFacts(drain(stream, returnedReply, true)))
	}
	waitHandoffHistory(t, rpc, ref, returnedReply)
	getHistory := func() []events.SessionEvent {
		t.Helper()
		var page store.HistoryPage
		require.NoError(t, fixture.SaveResult(&page)(rpc.HistoryV7(ctx, ref, store.HistoryQuery{Types: []string{events.DialogueUserType}, Limit: 100, Order: store.HistoryOrderAsc})))
		return page.Events
	}
	before := getHistory()
	assert.Equal(t, []string{question, independent}, userFacts(before))
	if t.Failed() {
		return
	}

	require.NoError(t, fixture.DiscardResult(rpc.CloseSessionV7(ctx, ref, nil)))
	target.SetCodexResumeTurns(map[string]any{
		"id": "codex-turn", "status": "completed", "itemsView": "full", "items": []any{
			userItem("recovered-copy", wire), other,
			map[string]any{"type": "agentMessage", "id": "retained-sentinel", "text": recoveredReply},
		},
	})
	var resumed rpcwire.SessionV7
	require.NoError(t, fixture.SaveResult(&resumed)(rpc.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{})))
	require.Equal(t, transition.Status.Agent.SessionID, resumed.Status.Agent.SessionID)
	for _, stream := range []*client.Subscription{raw, business} {
		require.Empty(t, userFacts(drain(stream, recoveredReply, false)), "the recovered echo must not republish")
	}
	waitHandoffHistory(t, rpc, ref, recoveredReply)
	require.Equal(t, before, getHistory(), "cold resume keeps the same public items")
	back := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "agent")
	require.NotEqual(t, original.Status.Agent.SessionID, back.Status.Agent.SessionID)
	claudeRoots[back.Status.Agent.SessionID] = true
	require.NoError(t, fixture.DiscardResult(rpc.SendPromptV7(ctx, ref, runtime.PromptInput{InputID: "source-return", Content: []events.ContentBlock{events.Text("Remember: " + returnBackground)}}, nil)))
	returnSourceInput := source.Next(t)
	emitHandoffClaudeReply(returnSourceInput, back.Status.Agent.SessionID, "Remembered the return detail")
	waitHandoffHistory(t, rpc, ref, "Remembered the return detail")
	require.Eventually(t, func() bool {
		var current rpcwire.SessionV7
		return fixture.SaveResult(&current)(rpc.GetSessionV7(ctx, ref)) == nil && current.Status.State == events.Idle
	}, 3*time.Second, 10*time.Millisecond)
	again := runHandoffCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--to", "next")
	require.NotEqual(t, transition.Status.Agent.SessionID, again.Status.Agent.SessionID)
	returnID := again.Status.Agent.SessionID
	finishReturn := startPromptCLI(t, daemon.url, ref.Name, "-n", ref.Namespace, "--text", returnQuestion, "--input-id", "codex-return")
	returnCall := target.Next(t)
	require.Equal(t, "turn/start", returnCall.Method)
	returnWire := returnCall.Params["input"].([]any)[0].(map[string]any)["text"].(string)
	require.Contains(t, returnWire, returnBackground)
	require.True(t, strings.HasSuffix(returnWire, returnQuestion))
	returnItem := userItem("return", returnWire)
	returnCall.Respond(map[string]any{"turn": map[string]any{"id": "return-turn", "status": "inProgress", "items": []any{}}})
	returnCall.Notify("item/completed", map[string]any{"threadId": returnID, "turnId": "return-turn", "item": returnItem, "completedAtMs": 2})
	returnCall.Notify("item/completed", map[string]any{"threadId": returnID, "turnId": "return-turn", "item": map[string]any{"type": "agentMessage", "id": "return-reply", "text": returnReply}, "completedAtMs": 3})
	returnReceipt, diagnostic, err := finishReturn()
	require.NoError(t, err, "%s", diagnostic)
	require.Equal(t, "codex-return", returnReceipt.PromptID)
	for _, stream := range []*client.Subscription{raw, business} {
		actual := codexHandoffUserFacts(drain(stream, returnReply, true), returnID)
		require.Equal(t, []string{returnQuestion}, userFacts(actual))
	}
	waitHandoffHistory(t, rpc, ref, returnReply)
	require.Equal(t, []string{question, independent, returnQuestion}, userFacts(getHistory()))
	require.Equal(t, 2, strings.Count(strings.Join(target.Trace(), "\n"), `"method":"turn/start"`))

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
			checkPrivate(event)
		}
		if row, ok := event.Payload().(agent.DialogueUser); ok && (row.Root == transition.Status.Agent.SessionID || row.Root == returnID) {
			committed = append(committed, event)
		}
	}
	require.Equal(t, []string{question, independent, returnQuestion}, userFacts(committed))
}

func codexHandoffUserFacts(history []events.SessionEvent, root string) []events.SessionEvent {
	var filtered []events.SessionEvent
	for _, event := range history {
		if row, ok := event.Payload().(agent.DialogueUser); ok && row.Root == root {
			filtered = append(filtered, event)
		}
	}
	return filtered
}
