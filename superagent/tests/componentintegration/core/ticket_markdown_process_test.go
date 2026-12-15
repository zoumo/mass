package core_test

import (
	"encoding/json"

	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestTicketMarkdownPromptThroughNativePeer(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	var holdCreate atomic.Bool
	proxy := corefixture.ControlRPC(t, endpoint, func(method string) (string, string, bool) {
		return "unavailable", "", method == "session.create" && holdCreate.Load()
	}, nil)
	fixture, _ := corefixture.EventFixture(t, proxy)
	process := fixture.Start()
	router := corefixture.WaitBinding(t, process, "router", "", "ready")
	issueBinding, initial := nativeWorkIssue(t, fixture, process, peer, startRoleMCP(t, fixture, router), "ticket-prompt-media")
	submitMedia := func(suffix string, withText bool) core.Receipt {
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
		require.Equal(t, issueBinding.SessionID, call.session)
		decodeInternalBatch(t, call, receipt.EventID)
		call.answer <- nativeSubmitAnswer{complete: true}
		corefixture.WaitWorkEvent(t, process, receipt.EventID, "sent")
		return receipt
	}
	mixed, media := submitMedia("mixed", true), submitMedia("media-only", false)
	create := corefixture.TicketInput(fixture.Dir, "prompt")
	create.Start = true
	create.Materials = []core.Material{{MessageID: initial.MessageID}, {MessageID: media.MessageID}, {MessageID: mixed.MessageID}}
	issue := startRoleMCP(t, fixture, issueBinding)
	holdCreate.Store(true)
	old := mcpWork[core.WorkReceipt](t, issue, "create_ticket", create)
	corefixture.WaitBinding(t, process, "ticket", old.SessionBinding.ID, "pending")
	process.Stop(t, false)
	holdCreate.Store(false)
	process = fixture.Start()
	oldBinding := corefixture.WaitBinding(t, process, "ticket", old.SessionBinding.ID, "ready")
	initialCall := peer.next(t, "turn/start")
	require.Equal(t, oldBinding.SessionID, initialCall.session)
	decodeInternalBatch(t, initialCall, old.SessionBinding.StartEventID)
	initialCall.accept()
	corefixture.WaitWorkEvent(t, process, old.SessionBinding.StartEventID, "sent")
	prompt, found := peer.initialPrompts.Load(oldBinding.SessionID)
	require.True(t, found)
	var closed resource.Session
	require.NoError(t, massd.CloseSession(t.Context(), resource.SessionRef{SessionID: oldBinding.SessionID}, &closed))
	process.Stop(t, false)
	process = fixture.Start()
	restarted := corefixture.WaitBinding(t, process, "ticket", oldBinding.ID, "ready")
	require.Equal(t, oldBinding.SessionUID, restarted.SessionUID)
	issue = startRoleMCP(t, fixture, issueBinding)
	resume := mcpWork[core.WorkReceipt](t, issue, "ticket_session_input", core.TicketSessionInputRequest{
		OperationID: "markdown-resume", TicketID: old.Ticket.ID, ExpectedRevision: old.Ticket.Revision, Mode: "continue",
	})
	resumed := peer.next(t, "turn/start")
	require.Equal(t, oldBinding.SessionID, resumed.session)
	decodeInternalBatch(t, resumed, resume.NotificationEventID)
	require.Equal(t, initialCall.blocks[1:], resumed.blocks[1:])
	resumedPrompt, found := peer.resumePrompts.Load(oldBinding.SessionID)
	require.True(t, found)
	require.Equal(t, prompt, resumedPrompt)
	resumed.accept()
	corefixture.WaitWorkEvent(t, process, resume.NotificationEventID, "sent")

	create.OperationID = "markdown-prompt"
	current := mcpWork[core.WorkReceipt](t, issue, "create_ticket", create)
	binding := corefixture.WaitBinding(t, process, "ticket", current.SessionBinding.ID, "ready")
	call := peer.next(t, "turn/start")
	require.Equal(t, binding.SessionID, call.session)
	require.True(t, strings.HasPrefix(call.text, "# Ticket Session 输入"))
	event := decodeInternalBatch(t, call, current.SessionBinding.StartEventID)[0]
	require.Empty(t, event.Ticket)
	require.Empty(t, event.MessageContent)
	require.NotNil(t, readTicketBatchSnapshot(t, call.text))
	require.Contains(t, internalBatchJSON(t, call.text), `"inlineMaterials":[1,3]`)
	require.Contains(t, internalBatchJSON(t, call.text), `"attachments":[{"inputIndex":1,"type":"image","materialIndex":2},{"inputIndex":2,"type":"image","materialIndex":3}]`)
	require.Len(t, call.blocks, 3)
	require.Equal(t, initialCall.blocks[1], call.blocks[1])
	require.Equal(t, initialCall.blocks[2], call.blocks[2])
	require.Equal(t, "image", call.blocks[1].Type)
	require.NotContains(t, call.text, "\n### 材料 2\n")
	prompt, found = peer.initialPrompts.Load(binding.SessionID)
	require.True(t, found)
	require.Contains(t, prompt, "Read each attachment at its inputIndex")
	require.Contains(t, prompt, "header's ticket.materials")
	require.NotContains(t, prompt, "messageContent")
	call.accept()
	corefixture.WaitWorkEvent(t, process, event.ID, "sent")

	options := &core.StructuredContent{Type: "options", Data: json.RawMessage(`{"prompt":"Choose the evidence format","options":[{"id":"capture","label":"Capture"},{"id":"log","label":"Log"}]}`)}
	supplement := mcpWork[core.WorkReceipt](t, issue, "ticket_session_input", core.TicketSessionInputRequest{
		OperationID: "native-supplement", TicketID: current.Ticket.ID, ExpectedRevision: current.Ticket.Revision, Mode: "context_supplement",
		Content: options, Materials: []core.Material{{MessageID: mixed.MessageID}, {MessageID: media.MessageID}},
	})
	injected := peer.next(t, "thread/inject_items")
	require.Equal(t, binding.SessionID, injected.session)
	injectedEvent := decodeInternalBatch(t, injected, supplement.NotificationEventID)[0]
	require.Equal(t, options, injectedEvent.Content)
	require.Nil(t, readTicketBatchSnapshot(t, injected.text))
	require.Contains(t, internalBatchJSON(t, injected.text), `"inlineMaterials":[1]`)
	require.Contains(t, internalBatchJSON(t, injected.text), `"attachments":[{"inputIndex":1,"type":"image","materialIndex":1},{"inputIndex":2,"type":"image","materialIndex":2}]`)
	require.Len(t, injected.blocks, 3)
	require.Equal(t, call.blocks[2].URL, injected.blocks[1].ImageURL)
	require.Equal(t, call.blocks[1].URL, injected.blocks[2].ImageURL)
	require.Equal(t, "input_image", injected.blocks[1].Type)
	require.NotContains(t, injected.text, "\n### 材料 2\n")
	injected.accept()
	corefixture.WaitWorkEvent(t, process, supplement.NotificationEventID, "sent")
}
