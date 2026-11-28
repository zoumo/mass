package core_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/testpeer"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/pkg/core"
)

// TestSystemIssueQuotedReply owns the offline Superagent system scenario.
// Its controller acts only as the Trigger and a public observer.
func TestSystemIssueQuotedReply(t *testing.T) {
	f := fixtureAt(t)
	launcher := buildClaudeMCPPeer(t, f.dir)
	f.executable = os.Getenv("SUPERAGENT_CORE")
	if f.executable == "" {
		f.executable = filepath.Join(f.dir, "superagent")
		cmd := exec.CommandContext(t.Context(), "go", "build", "-race", "-o", f.executable, "../../../cmd/superagent")
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOSUMDB=off")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
	}
	traceDir := filepath.Join(f.dir, "native")
	require.NoError(t, os.Mkdir(traceDir, 0o700))
	t.Cleanup(func() { assertSystemAgentsReleased(t, traceDir) })

	massd, _ := dispatchBinaries(t)
	endpoint, mass, _ := startNativeMassd(t, massd, resource.RuntimeSpec{
		Type: "claude",
		Config: runtime.Config{"executable": launcher, "envPolicy": "replace", "env": testpeer.RuntimeEnv(map[string]string{
			"CLAUDE_SYSTEM_PEER_DIR": traceDir, "CLAUDE_CONFIG_DIR": filepath.Join(f.dir, "claude"),
		})},
	})
	f.execution(&routeBoundary{url: endpoint})
	p := f.start()
	var agent resource.Runtime
	require.NoError(t, mass.GetRuntime(t.Context(), "agent", &agent))
	require.Equal(t, "claude", agent.Spec.Type)
	require.Equal(t, launcher, agent.Spec.Config["executable"])
	require.Equal(t, "replace", agent.Spec.Config["envPolicy"])
	t.Logf("Core pid=%d endpoint=%s binary=%s; massd endpoint=%s binary=%s; Runtime=%s Driver=%s agent=%s",
		p.cmd.Process.Pid, p.endpoint, f.executable, endpoint, massd, agent.Metadata.UID, agent.Spec.Type, launcher)

	router := waitBinding(t, p, "router", "", "ready")
	firstInput := input("system-region-request")
	firstInput.Message.Content[0].Text.Text = "Check the selected region and report the result."
	first := submit(t, p, f, firstInput)
	waitRouteStatus(t, p, first.EventID, "sent")

	var question core.OutboxItem
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		items := listOutbox(t, p.endpoint, f.token, "").Items
		if assert.Len(c, items, 1) {
			assert.NoError(c, json.Unmarshal(items[0], &question))
		}
	}, 15*time.Second, 50*time.Millisecond, "Topic should queue the blocker question")
	require.NotNil(t, question.BlockerRef)
	ref := *question.BlockerRef
	blocked := readRecord[core.Issue](t, p, "issues/"+ref.IssueID)
	require.Equal(t, "blocked", blocked.Status)
	require.Equal(t, firstInput.Message.Content[0].Text.Text, blocked.Requirements)
	require.Len(t, blocked.Blockers, 1)
	require.Equal(t, ref.BlockerID, blocked.Blockers[0].ID)
	require.Equal(t, "human", blocked.Blockers[0].Kind)
	require.Equal(t, "Which region should I check?", blocked.Blockers[0].Reason)
	topic := waitBinding(t, p, "topic", blocked.TopicID, "ready")
	issue := waitBinding(t, p, "issue", blocked.CurrentSessionBindingID, "ready")
	require.Equal(t, blocked.ID, issue.IssueID)
	require.Equal(t, blocked.TopicID, issue.TopicID)
	require.Len(t, blocked.Reports, 1)
	blockedReport := blocked.Reports[0]
	require.Equal(t, "blocked", blockedReport.Kind)
	require.Equal(t, issue.ID, blockedReport.SessionBindingID)
	require.Equal(t, []string{blocked.Blockers[0].Reason}, blockedReport.Questions)
	require.Equal(t, markdownReply(blocked.Blockers[0].Reason), question.Content)
	topicInput := waitDelivered(t, p, first.MessageID, "topic", topic.OwnerID)
	waitWorkEvent(t, p, issue.StartEventID, "sent")
	waitWorkEvent(t, p, blockedReport.EventID, "sent")
	for _, binding := range []core.SessionBinding{router, topic, issue} {
		var session resource.Session
		require.NoError(t, mass.GetSession(t.Context(), resource.SessionRef{SessionID: binding.SessionID}, &session))
		require.Equal(t, binding.SessionUID, session.Metadata.UID)
		require.Equal(t, binding.SessionID, session.Status.SessionID)
		require.Equal(t, agent.Metadata.UID, binding.RuntimeUID)
		require.Equal(t, "claude", binding.RuntimeType)
		require.Equal(t, "agent", session.Spec.RuntimeRef)
	}
	deliverSystemReply(t, p, f, question, first, firstInput, "question-task")

	answerInput := input("system-region-answer")
	answerInput.Message.Content[0].Text.Text = "Use region east"
	answerInput.InReplyToOutboxID = question.ID
	answer := submit(t, p, f, answerInput)
	require.Equal(t, first.ThreadID, answer.ThreadID)
	quoted := readRecord[quotedReplyRecord](t, p, "trigger-messages/"+answer.MessageID)
	require.NotNil(t, quoted.QuotedReply)
	require.Equal(t, question.ID, quoted.QuotedReply.OutboxID)
	require.Equal(t, ref, quoted.QuotedReply.BlockerRef)
	waitDelivered(t, p, answer.MessageID, "topic", topic.OwnerID)

	var completed core.Issue
	require.Eventually(t, func() bool {
		completed = readRecord[core.Issue](t, p, "issues/"+blocked.ID)
		return completed.Status == "completed"
	}, 15*time.Second, 50*time.Millisecond)
	assertResolvedQuote(t, completed, ref, answer.MessageID)
	require.Empty(t, completed.CurrentSessionBindingID)
	require.Len(t, completed.Reports, 2)
	ready := completed.Reports[1]
	require.Equal(t, "ready", ready.Kind)
	require.Equal(t, "Region checked: east", ready.Summary)
	require.Equal(t, []string{answer.MessageID}, ready.Evidence)
	require.Equal(t, issue.ID, ready.SessionBindingID)
	require.Equal(t, issue.StartGoalRevision, ready.Revision)
	require.False(t, ready.Historical)
	require.Equal(t, ready, readRecord[core.Report](t, p, "reports/"+ready.ID))
	require.NotNil(t, completed.Completion)
	require.Equal(t, topic.ID, completed.Completion.SessionBindingID)
	require.Equal(t, []string{ready.ID}, completed.Completion.Evidence)
	updates := workEvents(t, p, "issue_session_update")
	require.Len(t, updates, 1)
	update := waitWorkEvent(t, p, updates[0].ID, "sent")
	require.Equal(t, issue.ID, update.Recipient.SessionBindingID)
	waitWorkEvent(t, p, ready.EventID, "sent")
	require.Len(t, page(t, p, "session-bindings?issueId="+blocked.ID).Items, 1)
	waitBinding(t, p, "issue", issue.ID, "revoked")

	var final core.OutboxItem
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		items := listOutbox(t, p.endpoint, f.token, "").Items
		if assert.Len(c, items, 1, "Topic should queue the final channel reply") {
			assert.NoError(c, json.Unmarshal(items[0], &final))
		}
	}, 7*time.Second, 50*time.Millisecond)
	require.NotEqual(t, question.ID, final.ID)
	require.Nil(t, final.BlockerRef)
	require.Equal(t, markdownReply(ready.Summary), final.Content)
	deliverSystemReply(t, p, f, final, first, firstInput, "final-task")
	require.Empty(t, listOutbox(t, p.endpoint, f.token, "").Items)
	require.Len(t, page(t, p, "outbox-messages").Items, 2)

	steps := []struct {
		eventID, step string
		binding       core.SessionBinding
	}{
		{first.EventID, "route_messages", router},
		{topicInput, "create_issue", topic},
		{issue.StartEventID, "submit_blocked_report", issue},
		{blockedReport.EventID, "ask_channel", topic},
		{answer.EventID, "resolve_blocker", topic},
		{update.ID, "submit_ready_report", issue},
		{ready.EventID, "complete_issue", topic},
	}
	agentPIDs := map[string]int{}
	for _, step := range steps {
		pid := assertSystemAgentStep(t, traceDir, p.endpoint, step.binding, step.eventID, step.step)
		if original, known := agentPIDs[step.binding.Role]; known {
			require.Equal(t, original, pid, "the role must stay on its original Agent process")
		}
		agentPIDs[step.binding.Role] = pid
	}
	require.Len(t, map[int]bool{agentPIDs["router"]: true, agentPIDs["topic"]: true, agentPIDs["issue"]: true}, 3)
	t.Logf("Issue=%s binding=%s continued via %s; Reports=%s,%s; Outbox=%s,%s sent; Agent PIDs=%v",
		blocked.ID, issue.ID, update.ID, blockedReport.ID, ready.ID, question.ID, final.ID, agentPIDs)
}

func assertResolvedQuote(t *testing.T, issue core.Issue, ref core.BlockerRef, answerID string) {
	t.Helper()
	require.Empty(t, issue.Blockers)
	require.Len(t, issue.ResolvedBlockers, 1)
	resolved := issue.ResolvedBlockers[0]
	require.Equal(t, ref.IssueID, issue.ID)
	require.Equal(t, ref.BlockerID, resolved.ID)
	require.NotNil(t, resolved.Resolution)
	require.Equal(t, answerID, resolved.Resolution.MessageID)
}

func deliverSystemReply(t *testing.T, p *process, f *fixture, item core.OutboxItem, first core.Receipt, request core.SubmitTriggerMessageRequest, task string) {
	t.Helper()
	var delivery struct {
		core.OutboxItem
		core.Source
		ReplyTarget json.RawMessage
	}
	items := listOutbox(t, p.endpoint, f.token, "").Items
	require.Len(t, items, 1)
	require.NoError(t, json.Unmarshal(items[0], &delivery))
	require.Equal(t, item, delivery.OutboxItem)
	require.Equal(t, "pending", delivery.Status)
	require.Equal(t, first.MessageID, delivery.MessageID)
	require.Equal(t, fixtureTriggerSource, delivery.Source)
	require.JSONEq(t, string(request.ReplyTarget), string(delivery.ReplyTarget))
	record := outboxResult(item, "pending", "")
	record.TaskID = task
	pending := resultOutbox(t, p, f.token, record)
	require.Equal(t, "pending", pending.Status)
	require.NotNil(t, pending.Receipt)
	require.Equal(t, task, pending.Receipt.TaskID)
	sent := resultOutbox(t, p, f.token, outboxResult(pending, "sent", ""))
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
