package core_test

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

type replayEventAttempt struct {
	BindingID  string `json:"bindingId"`
	SessionID  string `json:"sessionId"`
	SessionUID string `json:"sessionUid"`
}

type replayEventParties struct {
	SenderKind   string
	SenderID     string
	ReceiverKind string
	ReceiverID   string
}

func replayAttempts(t *testing.T, f *corefixture.Fixture, eventID string) []replayEventAttempt {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?mode=ro&_pragma=busy_timeout(1000)")
	require.NoError(t, err)
	defer db.Close()
	var raw string
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT attempts FROM internal_events WHERE event_id=?", eventID).Scan(&raw))
	var attempts []replayEventAttempt
	require.NoError(t, json.Unmarshal([]byte(raw), &attempts))
	return attempts
}

func replayParties(t *testing.T, f *corefixture.Fixture, eventID string) replayEventParties {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?mode=ro&_pragma=busy_timeout(1000)")
	require.NoError(t, err)
	defer db.Close()
	var parties replayEventParties
	require.NoError(t, db.QueryRowContext(t.Context(),
		"SELECT sender_kind,sender_id,receiver_kind,receiver_id FROM internal_events WHERE event_id=?", eventID).
		Scan(&parties.SenderKind, &parties.SenderID, &parties.ReceiverKind, &parties.ReceiverID))
	return parties
}

func replaySessionInputs(boundary *corefixture.RouteBoundary, sessionID string) []runtime.Input {
	boundary.Driver.Mu.Lock()
	defer boundary.Driver.Mu.Unlock()
	return append([]runtime.Input(nil), boundary.Driver.Inputs[sessionID]...)
}

func replayInputTexts(inputs []runtime.Input) []string {
	texts := make([]string, 0, len(inputs))
	for _, input := range inputs {
		if len(input.Content) == 0 {
			continue
		}
		texts = append(texts, input.Content[0].Text.Text)
	}
	return texts
}

func replayMCPMessage(t *testing.T, client *roleMCPClient, messageID string) model.Message {
	t.Helper()
	response := client.call("tools/call", map[string]any{
		"name":      "get_trigger_message",
		"arguments": map[string]string{"messageId": messageID},
	})
	var result struct {
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	require.NoError(t, json.Unmarshal(response["result"], &result))
	require.False(t, result.IsError, string(result.StructuredContent))
	var message model.Message
	require.NoError(t, json.Unmarshal(result.StructuredContent, &message))
	return message
}

func replayMCPStale(t *testing.T, client *roleMCPClient, method, failure string) {
	t.Helper()
	response := client.call(method, map[string]any{})
	raw, ok := response["error"]
	require.True(t, ok, failure)
	var reply struct {
		Data model.Error `json:"data"`
	}
	require.NoError(t, json.Unmarshal(raw, &reply), failure)
	require.Equal(t, "stale_binding", reply.Data.Code, failure)
}

func TestMCPRoleProcessReplay(t *testing.T) {
	boundary := corefixture.NewRouteBoundary(t)
	f, _ := corefixture.EventFixture(t, boundary.URL)
	p := f.Start()
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	threadID := corefixture.FixtureThreadID("role-replay-thread")
	input := corefixture.TriggerInput("role-replay")
	input.Message.ThreadID = threadID
	input.ReplyTarget = nil
	source := corefixture.SubmitTriggerInput(t, p, f, input)
	corefixture.WaitDelivered(t, p, source.MessageID, "router", "")
	decision := corefixture.Decide(t, p, router.token, corefixture.NewRoute("role-replay", f.Dir, source))
	issueBinding := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	corefixture.WaitDelivered(t, p, source.MessageID, "issue", issueBinding.OwnerID)
	issue := startRoleMCP(t, f, issueBinding)

	request := corefixture.TicketInput(f.Dir, "role-replay-ticket")
	request.Content = corefixture.WorkContent("Verify role MCP identity.")
	request.Refs = corefixture.MessageRefs(source.MessageID)
	work := mcpWork[ticketpkg.WorkReceipt](t, issue, "create_ticket", request)
	require.NotNil(t, work.SessionBinding)
	old := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	oldMCP := startRoleMCP(t, f, old)
	corefixture.WaitWorkEvent(t, p, work.SessionBinding.StartEventID, "sent")

	require.Equal(t, threadID, sourceMessageThread(t, issue, source.MessageID).ThreadID, "Issue work inherited the wrong threadId")
	require.Equal(t, threadID, replayMCPMessage(t, oldMCP, source.MessageID).ThreadID, "Ticket binding and threadId diverged")
	ticket := corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+work.Ticket.ID)
	require.Equal(t, old.ID, ticket.CurrentSessionBindingID, "Ticket work owner and binding ID diverged")
	require.Equal(t, issueBinding.OwnerID, ticket.IssueID, "Ticket work owner escaped its Issue")
	require.Equal(t, old.OwnerID, ticket.ID, "Ticket binding ownerId does not match the work item")

	parties := replayParties(t, f, work.SessionBinding.StartEventID)
	require.Equal(t, "issue", parties.SenderKind, "work request sender is not the bound Issue")
	require.Equal(t, issueBinding.OwnerID, parties.SenderID, "work request sender ID diverged")
	require.Equal(t, "ticket", parties.ReceiverKind, "work request receiver is not the bound Ticket")
	require.Equal(t, ticket.ID, parties.ReceiverID, "work request owner diverged from the Ticket")
	attempts := replayAttempts(t, f, work.SessionBinding.StartEventID)
	require.NotEmpty(t, attempts)
	for _, attempt := range attempts {
		require.Equal(t, old.ID, attempt.BindingID, "dispatch binding ID diverged from the session binding")
		require.Equal(t, old.SessionID, attempt.SessionID, "dispatch Session ID diverged from the session binding")
		require.Equal(t, old.Namespace+"/"+old.Name, attempt.SessionUID, "dispatch Session name diverged from the binding")
	}
	oldInputs := replaySessionInputs(boundary, boundary.NativeID(t, old.SessionID))
	require.Len(t, oldInputs, 1, "initial Ticket work was not delivered to its bound Session")
	require.Contains(t, replayInputTexts(oldInputs)[0], work.SessionBinding.StartEventID, "initial Ticket work omitted its dispatch event")
	require.Contains(t, replayInputTexts(oldInputs)[0], source.MessageID, "initial Ticket work did not preserve the granted thread source")

	canceled := mcpWork[ticketpkg.WorkReceipt](t, issue, "cancel_ticket", corefixture.TicketLifecycle("role-replay-cancel", ticket))
	require.Equal(t, "canceled", canceled.Ticket.Status, "Ticket cancellation did not retire the current binding")
	corefixture.WaitObservedStop(t, p, "session-bindings", old.ID)
	replayMCPStale(t, oldMCP, "server/discover", "retired binding late discovery accepted")
	mcpWorkError(t, oldMCP, "get_ticket", "stale_binding", struct{}{})
	mcpWorkError(t, oldMCP, "reply_issue", "stale_binding", ticketpkg.ReplyIssueRequest{Content: corefixture.MarkdownReply("late")})
}

func sourceMessageThread(t *testing.T, client *roleMCPClient, messageID string) model.Message {
	t.Helper()
	return replayMCPMessage(t, client, messageID)
}
