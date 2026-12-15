package system

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

const note = "Release candidate 42 is ready"

type publishedNote struct {
	issue   core.Issue
	binding core.SessionBinding
	event   string
	reply   core.OutboxItem
}

func (sys peerSystem) publish(t *testing.T, request string) publishedNote {
	t.Helper()
	router := corefixture.WaitBinding(t, sys.p, "router", "", "ready")
	input := corefixture.TriggerInput("publish-note")
	input.Message.Content[0].Text.Text = request + note
	first := corefixture.SubmitTriggerInput(t, sys.p, sys.f, input)
	assertSystemAgentStep(t, sys.traceDir, sys.p.Endpoint, router, first.EventID, "route_trigger_messages")

	page := corefixture.Page(t, sys.p, "issues")
	require.Len(t, page.Items, 1)
	var issue core.Issue
	require.NoError(t, json.Unmarshal(page.Items[0], &issue))
	binding := corefixture.WaitBinding(t, sys.p, "issue", issue.ID, "ready")
	event := corefixture.WaitDelivered(t, sys.p, first.MessageID, "issue", issue.ID)
	require.Eventually(t, func() bool {
		issue = corefixture.ReadRecord[core.Issue](t, sys.p, "issues/"+issue.ID)
		return issue.Status == "completed"
	}, 20*time.Second, 50*time.Millisecond)
	require.Equal(t, input.Message.Content[0].Text.Text, issue.Goal)
	require.NotNil(t, issue.Completion)
	require.Equal(t, binding.ID, issue.Completion.SessionBindingID)
	require.Equal(t, issue.Workspace, binding.Workspace)
	data, err := os.ReadFile(filepath.Join(binding.Workspace, "release-note.txt"))
	require.NoError(t, err)
	require.Equal(t, note, string(data))

	items := corefixture.ListOutbox(t, sys.p.Endpoint, sys.f.Token, "").Items
	require.Len(t, items, 1)
	var reply core.OutboxItem
	require.NoError(t, json.Unmarshal(items[0], &reply))
	require.Equal(t, first.MessageID, reply.MessageID)
	linked := corefixture.Page(t, sys.p, "outbox-messages?issueId="+issue.ID)
	require.Len(t, linked.Items, 1)
	var observed core.OutboxItem
	require.NoError(t, json.Unmarshal(linked.Items[0], &observed))
	require.Equal(t, reply.ID, observed.ID)
	deliverSystemReply(t, sys.p, sys.f, reply, first, input, "publish-note")
	t.Logf("Issue=%s Session=%s file=release-note.txt content=%q completion=%v source=%s outbox=%s", issue.ID, binding.SessionID, data, issue.Completion.Evidence, first.MessageID, reply.ID)
	return publishedNote{issue, binding, event, reply}
}

func TestSystemIssueDirectCompletion(t *testing.T) {
	sys := startPeerSystem(t)
	result := sys.publish(t, "Publish note: ")
	require.Equal(t, []string{"release-note.txt"}, result.issue.Completion.Evidence)
	require.Equal(t, "Published "+note, result.issue.Completion.Reason)
	require.Equal(t, corefixture.MarkdownReply(note), result.reply.Content)
	require.Empty(t, corefixture.Page(t, sys.p, "tickets").Items)
	require.Len(t, corefixture.Bindings(t, sys.p), 2)
	require.Empty(t, corefixture.WorkEvents(t, sys.p, "report_submitted"))
	assertSystemAgentStep(t, sys.traceDir, sys.p.Endpoint, result.binding, result.event, "publish_and_complete")
}

func TestSystemIssueMixedDelegation(t *testing.T) {
	sys := startPeerSystem(t)
	result := sys.publish(t, "Publish and audit note: ")
	page := corefixture.Page(t, sys.p, "tickets?issueId="+result.issue.ID)
	require.Len(t, page.Items, 1)
	var ticket core.Ticket
	require.NoError(t, json.Unmarshal(page.Items[0], &ticket))
	ticket = corefixture.ReadRecord[core.Ticket](t, sys.p, "tickets/"+ticket.ID)
	require.Equal(t, result.issue.ID, ticket.IssueID)
	require.Equal(t, "completed", ticket.Status)
	require.Equal(t, result.issue.Workspace, ticket.Workspace)
	require.Len(t, ticket.Reports, 2)
	first, final := ticket.Reports[0], ticket.Reports[1]
	require.Less(t, first.Revision, final.Revision)
	require.Equal(t, ticket.RequirementsRevision, final.Revision)
	require.Equal(t, fmt.Sprintf("%d bytes", len(note)), first.Summary)
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(note)))
	require.Equal(t, digest, final.Summary)
	require.Equal(t, ticket.ID, final.TicketID)
	require.Equal(t, result.issue.ID, final.IssueID)
	require.Equal(t, final, corefixture.ReadRecord[core.Report](t, sys.p, "tickets/"+ticket.ID+"/reports/"+final.ID))
	require.Equal(t, []string{"release-note.txt"}, final.Evidence)
	require.NotNil(t, ticket.Completion)
	require.Equal(t, result.binding.ID, ticket.Completion.SessionBindingID)
	require.Equal(t, []string{final.ID}, ticket.Completion.Evidence)
	require.Equal(t, []string{"release-note.txt", final.ID}, result.issue.Completion.Evidence)
	reason := fmt.Sprintf("Published %s (%s)", note, digest)
	require.Equal(t, reason, result.issue.Completion.Reason)
	require.Equal(t, corefixture.MarkdownReply(reason), result.reply.Content)
	binding := corefixture.WaitBinding(t, sys.p, "ticket", final.SessionBindingID, "revoked")
	require.Equal(t, binding.ID, first.SessionBindingID)
	require.NotEqual(t, result.binding.SessionID, binding.SessionID)
	require.Len(t, corefixture.Bindings(t, sys.p), 3)
	issuePID := assertSystemAgentStep(t, sys.traceDir, sys.p.Endpoint, result.binding, result.event, "publish_and_delegate")
	ticketPID := assertSystemAgentStep(t, sys.traceDir, sys.p.Endpoint, binding, binding.StartEventID, "report_note")
	require.NotEqual(t, issuePID, ticketPID)
	require.Equal(t, issuePID, assertSystemAgentStep(t, sys.traceDir, sys.p.Endpoint, result.binding, first.EventID, "reject_superseded_report"))
	require.Equal(t, issuePID, assertSystemAgentStep(t, sys.traceDir, sys.p.Endpoint, result.binding, final.EventID, "accept_and_complete"))
	t.Logf("Ticket=%s Session=%s superseded Report=%s (goal %d) accepted Report=%s (goal %d) digest=%s", ticket.ID, binding.SessionID, first.ID, first.Revision, final.ID, final.Revision, digest)
}
