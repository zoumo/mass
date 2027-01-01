package system

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/testpeer"
)

type peerSystem struct {
	f        *corefixture.Fixture
	p        *corefixture.Process
	mass     *client.Client
	runtime  resource.Runtime
	traceDir string
}

func startPeerSystem(t *testing.T) peerSystem {
	t.Helper()
	return startPeerSystemWithRPC(t, nil)
}

func startPeerSystemWithRPC(t *testing.T, observe func(string, json.RawMessage, json.RawMessage)) peerSystem {
	t.Helper()
	f := corefixture.New(t)
	launcher := corefixture.BuildClaudeMCPPeer(t, f.Dir)
	f.Executable = corefixture.BuildCore(t)
	traceDir := filepath.Join(f.Dir, "native")
	require.NoError(t, os.Mkdir(traceDir, 0o700))
	t.Cleanup(func() { assertSystemAgentsReleased(t, traceDir) })

	massd := corefixture.BuildMASSD(t)
	endpoint, mass, _ := corefixture.StartNativeMASSD(t, massd, resource.RuntimeSpec{
		Type: "claude",
		Config: runtime.Config{"launch": map[string]any{"executable": launcher, "env": testpeer.RuntimeEnv(map[string]string{
			"CLAUDE_SYSTEM_PEER_DIR": traceDir, "CLAUDE_CONFIG_DIR": filepath.Join(f.Dir, "claude"),
		})}},
	})
	if observe != nil {
		endpoint = corefixture.ProxyRPCWithResponses(t, endpoint, func(string, json.RawMessage, func()) bool { return false }, nil, observe)
	}
	f.ConfigureExecution(endpoint)
	p := f.Start()
	var agent resource.Runtime
	require.NoError(t, mass.GetRuntime(t.Context(), "agent", &agent))
	require.Equal(t, "claude", agent.Spec.Type)
	require.Equal(t, launcher, agent.Spec.Config["launch"].(map[string]any)["executable"])
	require.NotContains(t, agent.Spec.Config, "envPolicy")
	t.Logf("Core pid=%d endpoint=%s binary=%s; massd endpoint=%s binary=%s; Runtime=%s Driver=%s agent=%s",
		p.Cmd.Process.Pid, p.Endpoint, f.Executable, endpoint, massd, agent.Metadata.UID, agent.Spec.Type, launcher)

	return peerSystem{f: f, p: p, mass: mass, runtime: agent, traceDir: traceDir}
}

func (sys peerSystem) assertDormantTicket(t *testing.T, ticket ticketpkg.Ticket, token string) sessionpkg.SessionBinding {
	t.Helper()
	require.NotEmpty(t, ticket.CurrentSessionBindingID)
	b := corefixture.ReadRecord[sessionpkg.SessionBinding](t, sys.p, "session-bindings/"+ticket.CurrentSessionBindingID)
	require.Equal(t, ticket.CurrentSessionBindingID, b.ID)
	require.Equal(t, ticket.ID, b.TicketID)
	require.Equal(t, ticket.IssueID, b.IssueID)
	require.Equal(t, "dormant", b.State)
	require.Empty(t, b.RetiredAt)
	require.NotEmpty(t, b.SessionID)
	require.NotEmpty(t, b.Namespace)
	require.NotEmpty(t, b.Name)

	before := corefixture.WorkEvents(t, sys.p, "ticket_reply")
	status, body := corefixture.RequestMCPTool(t, sys.p.Endpoint, "reply_issue", token, ticketpkg.ReplyIssueRequest{
		OperationID: "late-reply", Content: corefixture.MarkdownReply("Late reply"),
	})
	require.Equal(t, http.StatusConflict, status, "%s", body)
	var rejection struct{ Error model.Error }
	require.NoError(t, json.Unmarshal(body, &rejection))
	require.Equal(t, "stale_binding", rejection.Error.Code)
	require.Equal(t, before, corefixture.WorkEvents(t, sys.p, "ticket_reply"))
	return b
}

func TestSystemTicketQuotedReply(t *testing.T) {
	var promptMu sync.Mutex
	var prompts []systemPromptExchange
	sys := startPeerSystemWithRPC(t, func(method string, params, response json.RawMessage) {
		if method == "session/prompt" {
			promptMu.Lock()
			prompts = append(prompts, systemPromptExchange{params, response})
			promptMu.Unlock()
		}
	})
	f, p, mass, agent := sys.f, sys.p, sys.mass, sys.runtime

	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	firstInput := corefixture.TriggerInput("system-region-request")
	firstInput.Message.Content[0].Text.Text = "Check the selected region and report the result."
	first := corefixture.SubmitTriggerInput(t, p, f, firstInput)
	sys.assertAgentStep(t, router, first.EventID, "route_trigger_messages")
	require.NotEmpty(t, corefixture.WaitWorkEvent(t, p, first.EventID, "sent").SentAt)

	var question delivery.OutboxItem
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		items := corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items
		if assert.Len(c, items, 1) {
			assert.NoError(c, json.Unmarshal(items[0], &question))
		}
	}, 15*time.Second, 50*time.Millisecond, "Issue should queue the blocker question")
	page := corefixture.Page(t, p, "tickets")
	require.Len(t, page.Items, 1)
	var blocked ticketpkg.Ticket
	require.NoError(t, json.Unmarshal(page.Items[0], &blocked))
	require.Equal(t, "blocked", blocked.Status)
	require.Equal(t, corefixture.WorkContent("Which region should I check?"), blocked.StatusContent)
	issue := corefixture.WaitBinding(t, p, "issue", blocked.IssueID, "ready")
	ticket := corefixture.WaitBinding(t, p, "ticket", blocked.CurrentSessionBindingID, "ready")
	token := corefixture.RoleToken(t, f, ticket)
	require.Equal(t, blocked.ID, ticket.TicketID)
	require.Equal(t, blocked.IssueID, ticket.IssueID)
	replies := corefixture.WorkEvents(t, p, "ticket_reply")
	require.Len(t, replies, 1)
	blockedReply := replies[0]
	require.Equal(t, blocked.StatusContent, blockedReply.Content)
	require.Equal(t, *blocked.StatusContent, question.Content)
	issueInput := routedIssueEvent(t, p, first.MessageID, issue.OwnerID)
	for _, binding := range []sessionpkg.SessionBinding{router, issue, ticket} {
		var session rpcwire.SessionV7
		require.NoError(t, rpcfixture.SaveResult(&session)(mass.GetSessionV7(t.Context(), resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name})))
		require.Equal(t, binding.Namespace+"/"+binding.Name, session.Metadata.Namespace+"/"+session.Metadata.Name)
		require.Equal(t, binding.SessionID, session.Status.Agent.SessionID)
		require.Equal(t, agent.Metadata.UID, binding.RuntimeUID)
		require.Equal(t, "claude", binding.RuntimeType)
		require.Equal(t, "agent", session.Spec.RuntimeRef.Name)
	}
	deliverSystemReply(t, p, f, question, first, firstInput, "question-task")

	answerInput := corefixture.TriggerInput("system-region-answer")
	answerInput.Message.Content[0].Text.Text = "Use region east"
	answerInput.InReplyToOutboxID = question.ID
	answer := corefixture.SubmitTriggerInput(t, p, f, answerInput)
	require.Equal(t, first.ThreadID, answer.ThreadID)
	quoted := corefixture.ReadRecord[corefixture.QuotedReplyRecord](t, p, "trigger-messages/"+answer.MessageID)
	require.NotNil(t, quoted.QuotedReply)
	require.Equal(t, question.ID, quoted.QuotedReply.OutboxID)
	require.Equal(t, answer.EventID, routedIssueEvent(t, p, answer.MessageID, issue.OwnerID))
	for _, event := range corefixture.RoutingEvents(t, p, answer.MessageID) {
		require.NotEqual(t, delivery.RouteRequestKind, event.Kind, "quoted reply must not be dispatched to the Router")
	}

	var completed ticketpkg.Ticket
	require.Eventually(t, func() bool {
		completed = corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+blocked.ID)
		return completed.Status == "completed"
	}, 15*time.Second, 50*time.Millisecond)
	require.Equal(t, ticket.ID, completed.CurrentSessionBindingID)
	replies = corefixture.WorkEvents(t, p, "ticket_reply")
	require.Len(t, replies, 2)
	ready := replies[1]
	require.Equal(t, corefixture.WorkContent("Region checked: east"), ready.Content)
	require.Equal(t, ready.Content, completed.StatusContent)
	updates := corefixture.WorkEvents(t, p, "ticket_session_update")
	require.Len(t, updates, 1)
	update := updates[0]
	require.Equal(t, blocked.ID, update.Recipient.TicketID)
	require.Equal(t, corefixture.WorkContent("Use region east"), update.Content)
	require.Len(t, corefixture.Page(t, p, "session-bindings?ticketId="+blocked.ID).Items, 1)
	dormant := sys.assertDormantTicket(t, completed, token)
	require.Equal(t, ticket.SessionID, dormant.SessionID)
	require.Equal(t, ticket.Namespace+"/"+ticket.Name, dormant.Namespace+"/"+dormant.Name)

	var final delivery.OutboxItem
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		items := corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items
		if assert.Len(c, items, 1, "Issue should queue the final channel reply") {
			assert.NoError(c, json.Unmarshal(items[0], &final))
		}
	}, 7*time.Second, 50*time.Millisecond)
	require.NotEqual(t, question.ID, final.ID)

	require.Equal(t, *ready.Content, final.Content)
	deliverSystemReply(t, p, f, final, first, firstInput, "final-task")
	require.Empty(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items)
	require.Len(t, corefixture.Page(t, p, "outbox-messages").Items, 2)

	steps := []struct {
		eventID, step string
		binding       sessionpkg.SessionBinding
	}{
		{first.EventID, "route_trigger_messages", router},
		{issueInput, "create_ticket", issue},
		{ticket.StartEventID, "request_input", ticket},
		{blockedReply.ID, "ask_channel", issue},
		{answer.EventID, "send_to_ticket", issue},
		{update.ID, "reply_with_result", ticket},
		{ready.ID, "complete_ticket", issue},
	}
	agentPIDs := map[string]int{}
	for _, step := range steps {
		pid := sys.assertAgentStep(t, step.binding, step.eventID, step.step)
		if original, known := agentPIDs[step.binding.Role]; known {
			require.Equal(t, original, pid, "the role must stay on its original Agent process")
		}
		agentPIDs[step.binding.Role] = pid
	}
	require.Len(t, map[int]bool{agentPIDs["router"]: true, agentPIDs["issue"]: true, agentPIDs["ticket"]: true}, 3)
	for _, eventID := range []string{answer.EventID, update.ID} {
		require.NotEmpty(t, corefixture.WaitWorkEvent(t, p, eventID, "sent").SentAt)
	}
	promptMu.Lock()
	observed := append([]systemPromptExchange(nil), prompts...)
	promptMu.Unlock()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.Data, "core.sqlite")+"?mode=ro&_pragma=busy_timeout(1000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	requireSystemPromptWritten(t, db, observed, router, first.EventID, firstInput.Message.Content[0].Text.Text)
	requireSystemPromptWritten(t, db, observed, issue, answer.EventID, answerInput.Message.Content[0].Text.Text)
	requireSystemPromptWritten(t, db, observed, ticket, update.ID, answerInput.Message.Content[0].Text.Text)
	t.Logf("Ticket=%s binding=%s continued via %s; Replies=%s,%s; Outbox=%s,%s sent; Agent PIDs=%v",
		blocked.ID, ticket.ID, update.ID, blockedReply.ID, ready.ID, question.ID, final.ID, agentPIDs)
}

type systemPromptExchange struct {
	params, response json.RawMessage
}

func requireSystemPromptWritten(t *testing.T, db *sql.DB, observed []systemPromptExchange, target sessionpkg.SessionBinding, eventID, text string) {
	t.Helper()
	var status, promptID, stableKey, nativeID, outcome string
	var sentAt *string
	var sent, accepted *bool
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT delivery_status, sent_at,
 coalesce(attempts->>'$[#-1].promptId',''), coalesce(attempts->>'$[#-1].sessionUid',''),
 coalesce(attempts->>'$[#-1].sessionId',''), coalesce(attempts->>'$[#-1].outcome',''),
 attempts->>'$[#-1].acceptance.sent', attempts->>'$[#-1].acceptance.nativeAccepted'
 FROM internal_events WHERE event_id=?`, eventID).
		Scan(&status, &sentAt, &promptID, &stableKey, &nativeID, &outcome, &sent, &accepted))
	require.Equal(t, "sent", status)
	require.NotNil(t, sentAt)
	require.NotEmpty(t, promptID)
	require.Equal(t, target.Namespace+"/"+target.Name, stableKey)
	require.Equal(t, target.SessionID, nativeID)
	require.Equal(t, "delivered", outcome)
	require.Equal(t, new(true), sent)
	require.Nil(t, accepted, "confirmed writing must not be mistaken for native acceptance")

	var exchanges int
	for _, exchange := range observed {
		var params struct {
			Ref          rpcwire.SessionRefV7       `json:"sessionRef"`
			PromptID     string                     `json:"promptId"`
			Precondition rpcwire.PromptPrecondition `json:"precondition"`
			Content      []events.ContentBlock      `json:"content"`
		}
		require.NoError(t, json.Unmarshal(exchange.params, &params))
		if len(params.Content) == 0 || params.Content[0].Text == nil || !strings.Contains(params.Content[0].Text.Text, `"`+eventID+`"`) {
			continue
		}
		exchanges++
		require.Contains(t, params.Content[0].Text.Text, text)
		require.Equal(t, rpcwire.SessionRefV7{Namespace: target.Namespace, Name: target.Name}, params.Ref)
		require.Equal(t, rpcwire.PromptPrecondition{
			Namespace: target.Namespace, Name: target.Name,
			Agent: rpcwire.SessionAgentV7{RuntimeRef: rpcwire.RuntimeRef{Name: target.RuntimeRef}, SessionID: target.SessionID},
		}, params.Precondition)
		require.Equal(t, promptID, params.PromptID)
		var response struct {
			Result *rpcwire.PromptReceipt `json:"result"`
			Error  json.RawMessage        `json:"error"`
		}
		require.NoError(t, json.Unmarshal(exchange.response, &response))
		require.Empty(t, response.Error)
		require.NotNil(t, response.Result)
		require.Equal(t, promptID, response.Result.PromptID)
		require.Equal(t, rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceUnknown}, response.Result.Evidence)
	}
	require.Equal(t, 1, exchanges, "number of completed Prompt RPCs carrying event %s", eventID)
	t.Logf("event=%s target=%s native=%s prompt=%s result=sent:yes,accepted:unknown RPCs=%d", eventID, stableKey, nativeID, promptID, exchanges)
}

func deliverSystemReply(t *testing.T, p *corefixture.Process, f *corefixture.Fixture, item delivery.OutboxItem, first model.Receipt, request model.SubmitTriggerMessageRequest, task string) {
	t.Helper()
	var deliveryRecord struct {
		delivery.OutboxItem
		delivery.Source
		ReplyTarget json.RawMessage
	}
	items := corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items
	require.Len(t, items, 1)
	require.NoError(t, json.Unmarshal(items[0], &deliveryRecord))
	require.Equal(t, item, deliveryRecord.OutboxItem)
	require.Equal(t, "pending", deliveryRecord.Status)
	require.Equal(t, first.MessageID, deliveryRecord.MessageID)
	require.Equal(t, corefixture.TriggerSource, deliveryRecord.Source)
	require.JSONEq(t, string(request.ReplyTarget), string(deliveryRecord.ReplyTarget))
	record := corefixture.OutboxResult(item, "pending", "")
	record.TaskID = task
	pending := corefixture.ResultOutbox(t, p, f.Token, record)
	require.Equal(t, "pending", pending.Status)
	require.NotNil(t, pending.Receipt)
	require.Equal(t, task, pending.Receipt.TaskID)
	sent := corefixture.ResultOutbox(t, p, f.Token, corefixture.OutboxResult(pending, "sent", ""))
	require.Equal(t, "sent", sent.Status)
	require.NotNil(t, sent.Receipt)
	require.Equal(t, task, sent.Receipt.TaskID)
}

type systemAgentTrace struct {
	PID                                               int
	SessionID, BindingID, Role, MCPURL, EventID, Step string
}

func (sys peerSystem) assertAgentStep(t *testing.T, b sessionpkg.SessionBinding, event, step string) int {
	t.Helper()
	var session rpcwire.SessionV7
	require.NoError(t, rpcfixture.SaveResult(&session)(sys.mass.GetSessionV7(t.Context(), resource.SessionRef{Namespace: b.Namespace, Name: b.Name})))
	require.Equal(t, b.Namespace+"/"+b.Name, session.Metadata.Namespace+"/"+session.Metadata.Name)
	require.Equal(t, b.SessionID, session.Status.Agent.SessionID)
	require.NotEmpty(t, session.Status.Agent.SessionID)
	require.Equal(t, "agent", session.Status.Agent.RuntimeRef.Name)
	var pid int
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		paths, err := filepath.Glob(filepath.Join(sys.traceDir, "*.jsonl"))
		require.NoError(c, err)
		var matches []systemAgentTrace
		var receivedRows []systemAgentTrace
		for _, path := range paths {
			data, err := os.ReadFile(path)
			require.NoError(c, err)
			var received bool
			for line := range strings.SplitSeq(string(data), "\n") {
				var row systemAgentTrace
				if json.Unmarshal([]byte(line), &row) != nil || row.EventID != event {
					continue
				}
				if row.Step == "received" {
					received = true
					receivedRows = append(receivedRows, row)
				}
				if row.Step == step {
					assert.True(c, received, "Agent must receive the native event before acting")
					matches = append(matches, row)
				}
			}
		}
		if assert.Len(c, matches, 1, "Agent step %s for event %s", step, event) {
			assert.Len(c, receivedRows, 1, "native input occurrences across roles for event %s", event)
			row := matches[0]
			assert.Equal(c, b.ID, row.BindingID)
			assert.Equal(c, session.Status.Agent.SessionID, row.SessionID)
			assert.Equal(c, b.Role, row.Role)
			assert.Equal(c, sys.p.Endpoint+"/apis/mcp/"+b.Role, row.MCPURL)
			assert.Positive(c, row.PID)
			pid = row.PID
		}
	}, 7*time.Second, 50*time.Millisecond)
	return pid
}

func assertSystemAgentsReleased(t *testing.T, dir string) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	require.NoError(t, err)
	for _, path := range paths {
		pid, err := strconv.Atoi(strings.TrimSuffix(filepath.Base(path), ".jsonl"))
		if err != nil {
			t.Errorf("invalid Agent trace filename %s: %v", path, err)
			continue
		}
		if !assert.Greater(t, pid, 1) {
			continue
		}
		if t.Failed() {
			data, _ := os.ReadFile(path)
			t.Logf("Agent pid=%d progress:\n%s", pid, data)
			if failure, err := os.ReadFile(filepath.Join(dir, strconv.Itoa(pid)+".error")); err == nil {
				t.Logf("Agent pid=%d error: %s", pid, failure)
			}
		}
		if assert.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH, "native Agent pid %d still present after massd exit", pid) {
			t.Logf("native Agent process released pid=%d", pid)
		}
	}
}
