package corefixture

import (
	"fmt"
	"testing"

	"github.com/zoumo/mass/superagent/pkg/core"
)

func ConversationInput(id, thread string) core.SubmitTriggerMessageRequest {
	msg := TriggerInput(id)
	SetTriggerConversation(&msg, thread)
	return msg
}

type conversationFixture struct {
	Process       *Process
	TicketToken   string
	TopicID       string
	OtherTopicID  string
	Ticket        core.Ticket
	Binding       core.SessionBinding
	RoutedEventID string
	Direct        core.Receipt
	Report        core.ReportRequest
}

func SeedTopicConversation(t *testing.T, extraMessages int) conversationFixture {
	t.Helper()
	boundary := NewRouteBoundary(t)
	f, _ := EventFixture(t, boundary.URL)
	p := f.Start()
	routerToken := RoleToken(t, f, WaitBinding(t, p, "router", "", "ready"))

	routed := SubmitTriggerInput(t, p, f, ConversationInput("conversation-routed", "conversation"))
	route := NewRoute("conversation-main", []string{routed.MessageID}, f.Dir)
	route.Targets[0].Create.Title = "Conversation pipeline"
	target := Decide(t, p, routerToken, route).Targets[0]
	topic := WaitBinding(t, p, "topic", target.TopicID, "ready")
	token := RoleToken(t, f, topic)
	create := TicketInput(f.Dir, "conversation-ticket")
	create.Title = "Verify conversation build"
	create.Start = true
	work := RoleWork[core.WorkReceipt](t, p, token, "create_ticket", create)
	ticket := WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")

	direct := SubmitTriggerInput(t, p, f, ConversationInput("conversation-direct", "conversation"))
	for i := range extraMessages {
		SubmitTriggerInput(t, p, f, ConversationInput(fmt.Sprintf("conversation-extra-%02d", i), "conversation"))
	}
	other := SubmitTriggerInput(t, p, f, ConversationInput("conversation-other", "conversation-other"))
	otherRoute := NewRoute("conversation-other", []string{other.MessageID}, f.Dir)
	otherRoute.Targets[0].Create.Title = "Other recent conversation"
	otherTopicID := Decide(t, p, routerToken, otherRoute).Targets[0].TopicID
	return conversationFixture{
		Process: p, TicketToken: RoleToken(t, f, ticket), TopicID: topic.OwnerID,
		OtherTopicID: otherTopicID, Ticket: work.Ticket, Binding: *work.SessionBinding,
		RoutedEventID: target.EventIDs[routed.MessageID], Direct: direct,
		Report: core.ReportRequest{
			OperationID: "conversation-report", Kind: "ready", Summary: "Conversation build verified",
			Details: "All conversation build checks passed.", Evidence: []string{"artifacts/conversation.log"},
			Questions: []string{"Ready to publish?"}, GoalRevision: work.SessionBinding.StartGoalRevision,
		},
	}
}
