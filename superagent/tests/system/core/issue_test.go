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

	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

const note = "Release candidate 42 is ready"

type publishedNote struct {
	issue   issuepkg.Issue
	binding sessionpkg.SessionBinding
	event   string
	reply   delivery.OutboxItem
}

func (sys peerSystem) publish(t *testing.T, request string) publishedNote {
	t.Helper()
	router := corefixture.WaitBinding(t, sys.p, "router", "", "ready")
	input := corefixture.TriggerInput("publish-note")
	input.Message.Content[0].Text.Text = request + note
	first := corefixture.SubmitTriggerInput(t, sys.p, sys.f, input)
	sys.assertAgentStep(t, router, first.EventID, "route_trigger_messages")

	page := corefixture.Page(t, sys.p, "issues")
	require.Len(t, page.Items, 1)
	var issue issuepkg.Issue
	require.NoError(t, json.Unmarshal(page.Items[0], &issue))
	binding := corefixture.WaitBinding(t, sys.p, "issue", issue.ID, "ready")
	event := routedIssueEvent(t, sys.p, first.MessageID, issue.ID)
	require.Eventually(t, func() bool {
		issue = corefixture.ReadRecord[issuepkg.Issue](t, sys.p, "issues/"+issue.ID)
		return issue.Status == "completed"
	}, 20*time.Second, 50*time.Millisecond)
	require.NotNil(t, issue.StatusContent)
	require.Equal(t, binding.ID, issue.SessionBindingID)
	require.Equal(t, issue.Workspace, binding.Workspace)
	data, err := os.ReadFile(filepath.Join(binding.Workspace, "release-note.txt"))
	require.NoError(t, err)
	require.Equal(t, note, string(data))

	items := corefixture.ListOutbox(t, sys.p.Endpoint, sys.f.Token, "").Items
	require.Len(t, items, 1)
	var reply delivery.OutboxItem
	require.NoError(t, json.Unmarshal(items[0], &reply))
	require.Equal(t, first.MessageID, reply.MessageID)
	linked := corefixture.Page(t, sys.p, "outbox-messages?issueId="+issue.ID)
	require.Len(t, linked.Items, 1)
	var observed delivery.OutboxItem
	require.NoError(t, json.Unmarshal(linked.Items[0], &observed))
	require.Equal(t, reply.ID, observed.ID)
	deliverSystemReply(t, sys.p, sys.f, reply, first, input, "publish-note")
	t.Logf("Issue=%s Session=%s file=release-note.txt content=%q completion=%v source=%s outbox=%s", issue.ID, binding.SessionID, data, issue.StatusContent, first.MessageID, reply.ID)
	return publishedNote{issue, binding, event, reply}
}

func routedIssueEvent(t *testing.T, p *corefixture.Process, messageID, issueID string) string {
	t.Helper()
	var id string
	require.Eventually(t, func() bool {
		for _, event := range corefixture.RoutingEvents(t, p, messageID) {
			if event.Recipient.Kind == "issue" && event.Recipient.IssueID == issueID && !event.Returned {
				id = event.ID
				return true
			}
		}
		return false
	}, 15*time.Second, 50*time.Millisecond)
	return id
}

func TestSystemIssueDirectCompletion(t *testing.T) {
	sys := startPeerSystem(t)
	result := sys.publish(t, "Publish note: ")
	require.Equal(t, corefixture.MarkdownReply("Published "+note), *result.issue.StatusContent)
	require.Equal(t, corefixture.MarkdownReply(note), result.reply.Content)
	require.Empty(t, corefixture.Page(t, sys.p, "tickets").Items)
	require.Len(t, corefixture.Bindings(t, sys.p), 2)
	require.Empty(t, corefixture.WorkEvents(t, sys.p, "ticket_reply"))
	sys.assertAgentStep(t, result.binding, result.event, "publish_and_complete")
}

func TestSystemIssueMixedDelegation(t *testing.T) {
	sys := startPeerSystem(t)
	result := sys.publish(t, "Publish and audit note: ")
	page := corefixture.Page(t, sys.p, "tickets?issueId="+result.issue.ID)
	require.Len(t, page.Items, 1)
	var ticket ticketpkg.Ticket
	require.NoError(t, json.Unmarshal(page.Items[0], &ticket))
	ticket = corefixture.ReadRecord[ticketpkg.Ticket](t, sys.p, "tickets/"+ticket.ID)
	require.Equal(t, result.issue.ID, ticket.IssueID)
	require.Equal(t, "completed", ticket.Status)
	require.Equal(t, result.issue.Workspace, ticket.Workspace)
	replies := corefixture.WorkEvents(t, sys.p, "ticket_reply")
	require.Len(t, replies, 2)
	first, final := replies[0], replies[1]
	require.Equal(t, corefixture.WorkContent(fmt.Sprintf("%d bytes", len(note))), first.Content)
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(note)))
	require.Equal(t, corefixture.WorkContent(digest), final.Content)
	require.Equal(t, final.Content, ticket.StatusContent)
	reason := fmt.Sprintf("Published %s (%s)", note, digest)
	require.Equal(t, corefixture.MarkdownReply(reason), *result.issue.StatusContent)
	require.Equal(t, corefixture.MarkdownReply(reason), result.reply.Content)
	binding := corefixture.WaitBinding(t, sys.p, "ticket", ticket.CurrentSessionBindingID, "dormant")
	sys.assertDormantTicket(t, ticket, corefixture.RoleToken(t, sys.f, binding))
	require.NotEqual(t, result.binding.SessionID, binding.SessionID)
	require.Len(t, corefixture.Bindings(t, sys.p), 3)
	issuePID := sys.assertAgentStep(t, result.binding, result.event, "publish_and_delegate")
	ticketPID := sys.assertAgentStep(t, binding, binding.StartEventID, "reply_note")
	require.NotEqual(t, issuePID, ticketPID)
	require.Equal(t, issuePID, sys.assertAgentStep(t, result.binding, first.ID, "request_digest"))
	require.Equal(t, issuePID, sys.assertAgentStep(t, result.binding, final.ID, "accept_and_complete"))
}
