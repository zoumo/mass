package core_test

import (
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestTicketMarkdownPromptThroughNativePeer(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	var holdCreate atomic.Bool
	proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
		return "unavailable", "", method == "session/create" && holdCreate.Load()
	}, nil)
	fixture, _ := corefixture.EventFixture(t, proxy)
	process := fixture.Start()
	router := corefixture.WaitBinding(t, process, "router", "", "ready")
	issueBinding, initial := nativeWorkIssue(t, fixture, process, peer, startRoleMCP(t, fixture, router), "ticket-prompt-media")
	submitMedia := func(suffix string, withText bool) model.Receipt {
		t.Helper()
		input := corefixture.TriggerInput(suffix)
		input.Message.ThreadID, input.ReplyTarget = corefixture.FixtureThreadID("ticket-prompt-media"), nil
		imageData := "aA=="
		if !withText {
			input.Message.Content = nil
			imageData = "aQ=="
		}
		input.Message.Content = append(input.Message.Content, events.ContentBlock{Image: &events.ContentBlockImage{Data: imageData, MIMEType: "image/png"}})
		receipt := corefixture.SubmitTriggerInput(t, process, fixture, input)
		call := peer.next(t, "turn/start")
		require.Equal(t, peer.nativeID(t, issueBinding.SessionID), call.session)
		decodeInternalBatch(t, call, receipt.EventID)
		call.answer <- nativeSubmitAnswer{complete: true}
		corefixture.WaitWorkEvent(t, process, receipt.EventID, "sent")
		return receipt
	}
	mixed, media := submitMedia("mixed", true), submitMedia("media-only", false)
	create := corefixture.TicketInput(fixture.Dir, "prompt")
	create.Content = corefixture.WorkContent("Run the checks and record exact output.")
	create.Refs = corefixture.MessageRefs(initial.MessageID, media.MessageID, mixed.MessageID)
	for i := range create.Refs {
		create.Refs[i].Inline = true
	}
	issue := startRoleMCP(t, fixture, issueBinding)
	holdCreate.Store(true)
	old := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create)
	corefixture.WaitBinding(t, process, "ticket", old.SessionBinding.ID, "pending")
	process.Stop(t, false)
	holdCreate.Store(false)
	process = fixture.Start()
	oldBinding := corefixture.WaitBinding(t, process, "ticket", old.SessionBinding.ID, "ready")
	initialCall := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, oldBinding.SessionID), initialCall.session)
	decodeInternalBatch(t, initialCall, old.SessionBinding.StartEventID)
	initialCall.accept()
	corefixture.WaitWorkEvent(t, process, old.SessionBinding.StartEventID, "sent")
	prompt, found := peer.initialPrompts.Load(peer.nativeID(t, oldBinding.SessionID))
	require.True(t, found)
	var closed rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&closed)(massd.CloseSessionV7(t.Context(), resource.SessionRef{Namespace: oldBinding.Namespace, Name: oldBinding.Name}, nil)))
	require.Equal(t, "offline", string(closed.Status.State))
	process.Stop(t, false)
	process = fixture.Start()
	var restarted sessionpkg.SessionBinding
	require.Eventually(t, func() bool {
		restarted = corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+oldBinding.ID)
		return restarted.State == "pending" && restarted.LastError == "session_offline"
	}, 8*time.Second, 25*time.Millisecond)
	readyIssue := corefixture.WaitBinding(t, process, "issue", issueBinding.OwnerID, "ready")
	require.Equal(t, issueBinding.ID, readyIssue.ID)
	require.Equal(t, issueBinding.Generation, readyIssue.Generation)
	restarted = corefixture.ReadRecord[sessionpkg.SessionBinding](t, process, "session-bindings/"+oldBinding.ID)
	require.Equal(t, "pending", restarted.State)
	require.Equal(t, "session_offline", restarted.LastError)
	require.Equal(t, oldBinding.Namespace+"/"+oldBinding.Name, restarted.Namespace+"/"+restarted.Name)
	_, alreadyResumed := peer.resumePrompts.Load(peer.nativeID(t, oldBinding.SessionID))
	require.False(t, alreadyResumed)
	issue = startRoleMCP(t, fixture, issueBinding)
	resume := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", ticketpkg.TicketRequest{
		OperationID: "markdown-resume", TicketID: old.Ticket.ID, ExpectedRevision: old.Ticket.Revision, Content: corefixture.WorkContent("Resume"), Refs: create.Refs,
	})
	resumed := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, oldBinding.SessionID), resumed.session)
	decodeInternalBatch(t, resumed, resume.NotificationEventID)
	require.Equal(t, initialCall.blocks[1:], resumed.blocks[1:])
	resumedPrompt, found := peer.resumePrompts.Load(peer.nativeID(t, oldBinding.SessionID))
	require.True(t, found)
	require.Equal(t, prompt, resumedPrompt)
	resumed.accept()
	corefixture.WaitWorkEvent(t, process, resume.NotificationEventID, "sent")
	restarted = corefixture.WaitBinding(t, process, "ticket", oldBinding.ID, "ready")
	require.Equal(t, oldBinding.Namespace+"/"+oldBinding.Name, restarted.Namespace+"/"+restarted.Name)
	require.Equal(t, oldBinding.Generation, restarted.Generation)

	create.OperationID = "markdown-prompt"
	current := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", create)
	binding := corefixture.WaitBinding(t, process, "ticket", current.SessionBinding.ID, "ready")
	call := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, binding.SessionID), call.session)
	require.True(t, strings.HasPrefix(call.text, "# Ticket Session 输入"))
	event := decodeInternalBatch(t, call, current.SessionBinding.StartEventID)[0]
	require.Empty(t, event.Ticket)
	require.Empty(t, event.MessageContent)
	require.NotNil(t, readTicketBatchSnapshot(t, call.text))
	require.Contains(t, internalBatchJSON(t, call.text), `"inlineRefs":[1,3]`)
	require.Contains(t, internalBatchJSON(t, call.text), `"attachments":[{"inputIndex":1,"type":"image","refIndex":2},{"inputIndex":2,"type":"image","refIndex":3}]`)
	require.Len(t, call.blocks, 3)
	require.Equal(t, initialCall.blocks[1], call.blocks[1])
	require.Equal(t, initialCall.blocks[2], call.blocks[2])
	require.Equal(t, "image", call.blocks[1].Type)
	require.NotContains(t, call.text, "\n### 引用 2\n")
	prompt, found = peer.initialPrompts.Load(peer.nativeID(t, binding.SessionID))
	require.True(t, found)
	require.Contains(t, prompt, "Read each attachment at its inputIndex")
	require.Contains(t, prompt, "reply_issue")
	require.NotContains(t, prompt, "messageContent")
	call.accept()
	corefixture.WaitWorkEvent(t, process, event.ID, "sent")

	options := &model.StructuredContent{Type: "options", Data: json.RawMessage(`{"prompt":"Choose the evidence format","options":[{"id":"capture","label":"Capture"},{"id":"log","label":"Log"}]}`)}
	supplement := mcpWork[ticketpkg.WorkReceipt](t, issue, "supplement_ticket", ticketpkg.TicketRequest{
		OperationID: "native-supplement", TicketID: current.Ticket.ID, ExpectedRevision: current.Ticket.Revision,
		Content: options, Refs: []ticketpkg.EventReference{
			{Kind: "trigger_message", ID: mixed.MessageID, Inline: true},
			{Kind: "trigger_message", ID: media.MessageID, Inline: true},
		},
	})
	injected := peer.next(t, "thread/inject_items")
	require.Equal(t, peer.nativeID(t, binding.SessionID), injected.session)
	injectedEvent := decodeInternalBatch(t, injected, supplement.NotificationEventID)[0]
	require.Equal(t, options, injectedEvent.Content)
	require.Nil(t, readTicketBatchSnapshot(t, injected.text))
	require.Contains(t, internalBatchJSON(t, injected.text), `"inlineRefs":[1]`)
	require.Contains(t, internalBatchJSON(t, injected.text), `"attachments":[{"inputIndex":1,"type":"image","refIndex":1},{"inputIndex":2,"type":"image","refIndex":2}]`)
	require.Len(t, injected.blocks, 3)
	require.Equal(t, call.blocks[2].URL, injected.blocks[1].ImageURL)
	require.Equal(t, call.blocks[1].URL, injected.blocks[2].ImageURL)
	require.Equal(t, "input_image", injected.blocks[1].Type)
	require.NotContains(t, injected.text, "\n### 引用 2\n")
	injected.accept()
	corefixture.WaitWorkEvent(t, process, supplement.NotificationEventID, "sent")

	// The same two messages accompany both instructions. Only the first quotes the sender.
	plain := corefixture.TicketInput(fixture.Dir, "default-start")
	plain.Content = corefixture.WorkContent("Check this constraint: Original input mixed")
	plain.Refs = corefixture.MessageRefs(initial.MessageID, mixed.MessageID)
	assertRejectedRefsAliases(t, process, issue, "create_ticket", plain, mixed.MessageID, mixed.EventID)
	started := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", plain)
	worker := corefixture.WaitBinding(t, process, "ticket", started.SessionBinding.ID, "ready")
	checkPlain := func(method, session, id string, content *model.StructuredContent, refs []ticketpkg.EventReference, quotes int) {
		t.Helper()
		input := peer.next(t, method)
		require.Equal(t, peer.nativeID(t, session), input.session)
		event := decodeInternalBatch(t, input, id)[0]
		require.Equal(t, content, event.Content)
		assertPublicRefs(t, event, refs)
		require.Len(t, input.blocks, 1)
		require.NotContains(t, input.text, "## 消息")
		require.NotContains(t, input.text, `"inline`)
		require.NotContains(t, input.text, `"attachments"`)
		require.NotContains(t, input.text, "Original input ticket-prompt-media")
		require.Equal(t, quotes, strings.Count(input.text, "Original input mixed"))
		if method == "turn/start" && session == worker.SessionID {
			require.NotNil(t, readTicketBatchSnapshot(t, input.text))
			var body struct{ Text string }
			require.NoError(t, json.Unmarshal(content.Data, &body))
			t.Logf("%s instruction_chars=%d markdown_chars=%d native_input_bytes=%d attachments=%d", event.Kind, utf8.RuneCountInString(body.Text), utf8.RuneCountInString(input.text), input.inputBytes, len(input.blocks)-1)
		}
		input.accept()
		corefixture.WaitWorkEvent(t, process, id, "sent")
	}
	checkPlain("turn/start", worker.SessionID, started.NotificationEventID, plain.Content, plain.Refs, 1)
	update := corefixture.TicketLifecycle("Revise the plan.", started.Ticket)
	update.Refs = corefixture.MessageRefs(initial.MessageID, mixed.MessageID)
	update.Refs = append(update.Refs, ticketpkg.EventReference{Kind: "internal_event", ID: started.NotificationEventID})
	assertRejectedRefsAliases(t, process, issue, "send_to_ticket", update, mixed.MessageID, mixed.EventID)
	before := corefixture.WorkEvents(t, process, "ticket_session_update")
	for _, fields := range []string{`"inline":false,"Inline":true`, `"inline":null,"Inline":true`, `"Inline":true`} {
		t.Logf("rejecting ref with %s", fields)
		ref := json.RawMessage(`{"kind":"trigger_message","id":"` + mixed.MessageID + `",` + fields + `}`)
		mcpWorkError(t, issue, "send_to_ticket", "invalid_argument", map[string]any{
			"operationId": update.OperationID, "ticketId": update.TicketID,
			"expectedRevision": update.ExpectedRevision, "content": update.Content,
			"refs": []json.RawMessage{ref},
		})
	}
	require.Equal(t, before, corefixture.WorkEvents(t, process, "ticket_session_update"))
	require.Equal(t, started.Ticket, corefixture.ReadRecord[ticketpkg.Ticket](t, process, "tickets/"+update.TicketID))
	updated := mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", update)
	checkPlain("turn/start", worker.SessionID, updated.NotificationEventID, update.Content, update.Refs, 0)
	require.Equal(t, updated, mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", update))
	require.Equal(t, updated, mcpWork[ticketpkg.WorkReceipt](t, issue, "send_to_ticket", struct {
		ticketpkg.TicketRequest
		TriggerEventID string `json:"triggerEventId"`
	}{update, mixed.EventID}))
	update.Refs[1].Inline = true
	mcpWorkError(t, issue, "send_to_ticket", "conflict", update)
	background := corefixture.TicketLifecycle("Extra context", updated.Ticket)
	background.Refs = corefixture.MessageRefs(mixed.MessageID)
	assertRejectedRefsAliases(t, process, issue, "supplement_ticket", background, mixed.MessageID, mixed.EventID)
	extra := mcpWork[ticketpkg.WorkReceipt](t, issue, "supplement_ticket", background)
	checkPlain("thread/inject_items", worker.SessionID, extra.NotificationEventID, background.Content, background.Refs, 0)

	ticket := startRoleMCP(t, fixture, worker)
	msg := mcpWork[model.Message](t, ticket, "get_trigger_message", map[string]string{"messageId": mixed.MessageID})
	require.Len(t, msg.Content, 2)
	reply := ticketpkg.ReplyIssueRequest{OperationID: "default-reply", Content: corefixture.MarkdownReply("Verified."), Refs: corefixture.MessageRefs(initial.MessageID, mixed.MessageID)}
	assertRejectedRefsAliases(t, process, ticket, "reply_issue", reply, mixed.MessageID, started.NotificationEventID)
	replyReceipt := mcpWork[ticketpkg.ReplyReceipt](t, ticket, "reply_issue", reply)
	checkPlain("turn/start", issueBinding.SessionID, replyReceipt.EventID, &reply.Content, reply.Refs, 0)
	reply.Refs[1].Inline = true
	mcpWorkError(t, ticket, "reply_issue", "conflict", reply)
	reply.OperationID = "selected-reply"
	reply.Refs = append(reply.Refs, ticketpkg.EventReference{Kind: "trigger_message", ID: media.MessageID, Inline: true})
	mcpWorkError(t, ticket, "reply_issue", "not_found", reply)
	require.Len(t, corefixture.WorkEvents(t, process, "ticket_reply"), 1)
	reply.Refs = reply.Refs[:2]
	selectedReply := mcpWork[ticketpkg.ReplyReceipt](t, ticket, "reply_issue", reply)
	selected := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, issueBinding.SessionID), selected.session)
	assertPublicRefs(t, decodeInternalBatch(t, selected, selectedReply.EventID)[0], corefixture.MessageRefs(initial.MessageID, mixed.MessageID))
	require.Contains(t, selected.text, `"inlineRefs":[2]`)
	require.NotContains(t, selected.text, "Original input ticket-prompt-media")
	require.Contains(t, selected.text, "Original input mixed")
	require.Len(t, selected.blocks, 2)
	require.Equal(t, call.blocks[2], selected.blocks[1])
	selected.accept()
	corefixture.WaitWorkEvent(t, process, selectedReply.EventID, "sent")

	pending := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(fixture.Dir, "pending-reopen"))
	canceled := mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("defer", pending.Ticket))
	reopen := corefixture.TicketLifecycle("Recheck.", canceled.Ticket)
	reopen.Refs = corefixture.MessageRefs(mixed.MessageID)
	assertRejectedRefsAliases(t, process, issue, "reopen_ticket", reopen, mixed.MessageID, mixed.EventID)
	plainReopen := mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", reopen)
	plainBinding := corefixture.WaitBinding(t, process, "ticket", plainReopen.SessionBinding.ID, "ready")
	checkPlain("turn/start", plainBinding.SessionID, plainReopen.NotificationEventID, reopen.Content, reopen.Refs, 0)

	pending = mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", corefixture.TicketInput(fixture.Dir, "pending-selected"))
	canceled = mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("defer-selected", pending.Ticket))
	reopen = corefixture.TicketLifecycle("Recheck with evidence.", canceled.Ticket)
	reopen.Refs = corefixture.MessageRefs(media.MessageID, mixed.MessageID, mixed.MessageID)
	reopen.Refs[1].Inline = true
	reopen.Refs[2].Inline = true
	reopened := mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", reopen)
	reopenedInput := peer.next(t, "turn/start")
	expectedRefs := corefixture.MessageRefs(media.MessageID, mixed.MessageID, mixed.MessageID)
	assertPublicRefs(t, decodeInternalBatch(t, reopenedInput, reopened.NotificationEventID)[0], expectedRefs)
	require.Contains(t, reopenedInput.text, `"inlineRefs":[2]`)
	require.Contains(t, reopenedInput.text, `"attachments":[{"inputIndex":1,"type":"image","refIndex":2}]`)
	require.Len(t, reopenedInput.blocks, 2)
	require.Equal(t, call.blocks[2], reopenedInput.blocks[1])
	reopenedInput.accept()
	corefixture.WaitWorkEvent(t, process, reopened.NotificationEventID, "sent")
	history := mcpWork[corefixture.InternalEvent](t, issue, "get_internal_event", map[string]string{"event_id": reopened.NotificationEventID})
	assertPublicRefs(t, history, expectedRefs)
	activity, _ := issueEvents(t, process, "issueId="+issueBinding.OwnerID+"&filter=ticket")
	require.NotEmpty(t, activity)
	require.Equal(t, expectedRefs, activity[0].Refs)
	require.Equal(t, reopened, mcpWork[ticketpkg.WorkReceipt](t, issue, "reopen_ticket", reopen))
	reopen.Refs[1].Inline = false
	mcpWorkError(t, issue, "reopen_ticket", "conflict", reopen)
}

func assertPublicRefs(t *testing.T, event corefixture.InternalEvent, refs []ticketpkg.EventReference) {
	t.Helper()
	want, err := json.Marshal(refs)
	require.NoError(t, err)
	got, err := json.Marshal(event.Refs)
	require.NoError(t, err)
	require.JSONEq(t, string(want), string(got))
}

// Keep the keys in wire order. Trace extraction may reorder them before business decoding.
func assertRejectedRefsAliases(t *testing.T, process *corefixture.Process, caller *roleMCPClient, tool string, request any, messageID, triggerID string) {
	t.Helper()
	raw, err := json.Marshal(request)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &fields))
	delete(fields, "refs")
	raw, err = json.Marshal(fields)
	require.NoError(t, err)
	prefix := strings.TrimSuffix(string(raw), "}")
	plain := `,"refs":[{"kind":"trigger_message","id":"` + messageID + `","inline":false}]`
	alias := `,"rEfs":[{"kind":"trigger_message","id":"` + messageID + `","inline":true}]`
	before := corefixture.ReadRecord[model.Page](t, process, "internal-events?limit=200")
	for _, trace := range []string{"", `,"triggerEventId":"` + triggerID + `"`} {
		for _, refs := range []string{plain + alias, alias + plain, alias} {
			args := json.RawMessage(prefix + refs + trace + "}")
			mcpWorkError(t, caller, tool, "invalid_argument", args)
		}
	}
	after := corefixture.ReadRecord[model.Page](t, process, "internal-events?limit=200")
	require.Len(t, after.Items, len(before.Items))
}
