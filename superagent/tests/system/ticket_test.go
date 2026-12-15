package system

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/testpeer"
	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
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

func TestSystemTicketQuotedReply(t *testing.T) {
	sys := startPeerSystem(t)
	f, p, mass, agent, traceDir := sys.f, sys.p, sys.mass, sys.runtime, sys.traceDir

	router := corefixture.WaitBinding(t, p, "router", "", "ready")
	firstInput := corefixture.TriggerInput("system-region-request")
	firstInput.Message.Content[0].Text.Text = "Check the selected region and report the result."
	first := corefixture.SubmitTriggerInput(t, p, f, firstInput)
	corefixture.WaitRouteStatus(t, p, first.EventID, "sent")

	var question core.OutboxItem
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		items := corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items
		if assert.Len(c, items, 1) {
			assert.NoError(c, json.Unmarshal(items[0], &question))
		}
	}, 15*time.Second, 50*time.Millisecond, "Issue should queue the blocker question")
	require.NotNil(t, question.BlockerRef)
	ref := *question.BlockerRef
	blocked := corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+ref.TicketID)
	require.Equal(t, "blocked", blocked.Status)
	require.Equal(t, firstInput.Message.Content[0].Text.Text, blocked.Requirements)
	require.Len(t, blocked.Blockers, 1)
	require.Equal(t, ref.BlockerID, blocked.Blockers[0].ID)
	require.Equal(t, "human", blocked.Blockers[0].Kind)
	require.Equal(t, "Which region should I check?", blocked.Blockers[0].Reason)
	issue := corefixture.WaitBinding(t, p, "issue", blocked.IssueID, "ready")
	ticket := corefixture.WaitBinding(t, p, "ticket", blocked.CurrentSessionBindingID, "ready")
	require.Equal(t, blocked.ID, ticket.TicketID)
	require.Equal(t, blocked.IssueID, ticket.IssueID)
	require.Len(t, blocked.Reports, 1)
	blockedReport := blocked.Reports[0]
	require.Equal(t, "blocked", blockedReport.Kind)
	require.Equal(t, ticket.ID, blockedReport.SessionBindingID)
	require.Equal(t, []string{blocked.Blockers[0].Reason}, blockedReport.Questions)
	require.Equal(t, corefixture.MarkdownReply(blocked.Blockers[0].Reason), question.Content)
	issueInput := corefixture.WaitDelivered(t, p, first.MessageID, "issue", issue.OwnerID)
	corefixture.WaitWorkEvent(t, p, ticket.StartEventID, "sent")
	corefixture.WaitWorkEvent(t, p, blockedReport.EventID, "sent")
	for _, binding := range []core.SessionBinding{router, issue, ticket} {
		var session resource.Session
		require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: binding.SessionID}, &session))
		require.Equal(t, binding.SessionUID, session.Metadata.UID)
		require.Equal(t, binding.SessionID, session.Status.SessionID)
		require.Equal(t, agent.Metadata.UID, binding.RuntimeUID)
		require.Equal(t, "claude", binding.RuntimeType)
		require.Equal(t, "agent", session.Spec.RuntimeRef)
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
	require.Equal(t, ref, quoted.QuotedReply.BlockerRef)
	corefixture.WaitDelivered(t, p, answer.MessageID, "issue", issue.OwnerID)

	var completed core.Ticket
	require.Eventually(t, func() bool {
		completed = corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+blocked.ID)
		return completed.Status == "completed"
	}, 15*time.Second, 50*time.Millisecond)
	corefixture.AssertResolvedQuote(t, completed, ref, answer.MessageID)
	require.Empty(t, completed.CurrentSessionBindingID)
	require.Len(t, completed.Reports, 2)
	ready := completed.Reports[1]
	require.Equal(t, "ready", ready.Kind)
	require.Equal(t, "Region checked: east", ready.Summary)
	require.Equal(t, []string{answer.MessageID}, ready.Evidence)
	require.Equal(t, ticket.ID, ready.SessionBindingID)
	require.Equal(t, ticket.StartGoalRevision, ready.Revision)
	require.False(t, ready.Historical)
	require.Equal(t, ready, corefixture.ReadRecord[core.Report](t, p, "tickets/"+ready.TicketID+"/reports/"+ready.ID))
	require.NotNil(t, completed.Completion)
	require.Equal(t, issue.ID, completed.Completion.SessionBindingID)
	require.Equal(t, []string{ready.ID}, completed.Completion.Evidence)
	updates := corefixture.WorkEvents(t, p, "ticket_session_update")
	require.Len(t, updates, 1)
	update := corefixture.WaitWorkEvent(t, p, updates[0].ID, "sent")
	require.Equal(t, ticket.TicketID, update.Recipient.TicketID)
	corefixture.WaitWorkEvent(t, p, ready.EventID, "sent")
	require.Len(t, corefixture.Page(t, p, "session-bindings?ticketId="+blocked.ID).Items, 1)
	corefixture.WaitBinding(t, p, "ticket", ticket.ID, "revoked")

	var final core.OutboxItem
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		items := corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items
		if assert.Len(c, items, 1, "Issue should queue the final channel reply") {
			assert.NoError(c, json.Unmarshal(items[0], &final))
		}
	}, 7*time.Second, 50*time.Millisecond)
	require.NotEqual(t, question.ID, final.ID)
	require.Nil(t, final.BlockerRef)
	require.Equal(t, corefixture.MarkdownReply(ready.Summary), final.Content)
	deliverSystemReply(t, p, f, final, first, firstInput, "final-task")
	require.Empty(t, corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items)
	require.Len(t, corefixture.Page(t, p, "outbox-messages").Items, 2)

	steps := []struct {
		eventID, step string
		binding       core.SessionBinding
	}{
		{first.EventID, "route_trigger_messages", router},
		{issueInput, "create_ticket", issue},
		{ticket.StartEventID, "submit_blocked_report", ticket},
		{blockedReport.EventID, "ask_channel", issue},
		{answer.EventID, "resolve_blocker", issue},
		{update.ID, "submit_ready_report", ticket},
		{ready.EventID, "complete_ticket", issue},
	}
	agentPIDs := map[string]int{}
	for _, step := range steps {
		pid := assertSystemAgentStep(t, traceDir, p.Endpoint, step.binding, step.eventID, step.step)
		if original, known := agentPIDs[step.binding.Role]; known {
			require.Equal(t, original, pid, "the role must stay on its original Agent process")
		}
		agentPIDs[step.binding.Role] = pid
	}
	require.Len(t, map[int]bool{agentPIDs["router"]: true, agentPIDs["issue"]: true, agentPIDs["ticket"]: true}, 3)
	t.Logf("Ticket=%s binding=%s continued via %s; Reports=%s,%s; Outbox=%s,%s sent; Agent PIDs=%v",
		blocked.ID, ticket.ID, update.ID, blockedReport.ID, ready.ID, question.ID, final.ID, agentPIDs)
}

func deliverSystemReply(t *testing.T, p *corefixture.Process, f *corefixture.Fixture, item core.OutboxItem, first core.Receipt, request core.SubmitTriggerMessageRequest, task string) {
	t.Helper()
	var delivery struct {
		core.OutboxItem
		core.Source
		ReplyTarget json.RawMessage
	}
	items := corefixture.ListOutbox(t, p.Endpoint, f.Token, "").Items
	require.Len(t, items, 1)
	require.NoError(t, json.Unmarshal(items[0], &delivery))
	require.Equal(t, item, delivery.OutboxItem)
	require.Equal(t, "pending", delivery.Status)
	require.Equal(t, first.MessageID, delivery.MessageID)
	require.Equal(t, corefixture.TriggerSource, delivery.Source)
	require.JSONEq(t, string(request.ReplyTarget), string(delivery.ReplyTarget))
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

func assertSystemAgentStep(t *testing.T, dir, endpoint string, b core.SessionBinding, event, step string) int {
	t.Helper()
	var pid int
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		paths, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
		require.NoError(c, err)
		var matches []systemAgentTrace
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
				}
				if row.Step == step {
					assert.True(c, received, "Agent must receive the native event before acting")
					matches = append(matches, row)
				}
			}
		}
		if assert.Len(c, matches, 1, "Agent step %s for event %s", step, event) {
			row := matches[0]
			assert.Equal(c, b.ID, row.BindingID)
			assert.Equal(c, b.SessionID, row.SessionID)
			assert.Equal(c, b.Role, row.Role)
			assert.Equal(c, endpoint+"/apis/mcp/core_tools", row.MCPURL)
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
