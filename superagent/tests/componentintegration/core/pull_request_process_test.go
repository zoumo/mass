package core_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/core/pkg/delivery"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/routing"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestPullRequestRegistrationAndSourceRouting(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundary(t)
	boundary.Driver.Mu.Lock()
	boundary.Driver.InjectReceipt = runtime.InjectReceipt{Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)}}
	boundary.Driver.Mu.Unlock()
	f := corefixture.New(t)
	f.ConfigureExecution(boundary.URL)
	p := f.Start()
	routerBinding := corefixture.WaitBinding(t, p, "router", "", "ready")
	router := startRoleMCP(t, f, routerBinding)
	review := corefixture.AcceptPRMessage(t, p, f.Token, "github", corefixture.PRMessage("review-first", corefixture.FirstPR, "Review requested"))
	require.Equal(t, corefixture.FirstPR, review.ThreadID)
	require.Equal(t, "router", corefixture.ReadRecord[corefixture.ObservedRoutingEvent](t, p, "internal-events/"+review.EventID).Recipient.Kind)
	original := readThread(t, p, review.ThreadID)
	require.Equal(t, corefixture.FirstPR, original.ID)
	r := corefixture.NewRoute("create-first-issue", f.Dir, review)
	decision := mcpWork[routing.RouteDecision](t, router, "route_trigger_messages", r)
	first := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	primary := startRoleMCP(t, f, first)
	work := corefixture.TicketInput(f.Dir, "start-ticket")
	work.Content = corefixture.WorkContent("Check the PR")
	current := mcpWork[ticketpkg.WorkReceipt](t, primary, "create_ticket", work)
	ticketBinding := corefixture.WaitBinding(t, p, "ticket", current.SessionBinding.ID, "ready")
	ticket := startRoleMCP(t, f, ticketBinding)
	require.Contains(t, string(ticket.call("tools/list", struct{}{})["result"]), "register_pull_requests")

	registerPR := func(request map[string]any) issuepkg.Issue {
		t.Helper()
		mcpWork[json.RawMessage](t, primary, "register_pull_requests", request)
		return mcpWork[issuepkg.Issue](t, primary, "get_issue", map[string][]string{"include": {"pullRequests"}})
	}
	mcpWorkError(t, primary, "get_topic", "forbidden", struct{}{})
	oldStatus, _ := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/topics/"+first.OwnerID, "", nil)
	require.Equal(t, http.StatusNotFound, oldStatus)
	register := corefixture.PRRegistration("first-register", corefixture.FirstPR)
	status, data := corefixture.RequestMCPTool(t, p.Endpoint, "register_pull_requests", corefixture.RoleToken(t, f, routerBinding), register)
	errorCode(t, status, data, http.StatusForbidden, "forbidden")
	before := readThread(t, p, corefixture.FirstPR)
	require.Len(t, before.Subscriptions, 1)
	registered := registerPR(register)
	require.Len(t, registered.PullRequests, 1)
	association := registered.PullRequests[0]
	require.Equal(t, corefixture.FirstPR, association.CanonicalURL)
	require.Equal(t, first.OwnerID, association.IssueID)
	require.Equal(t, first.OwnerID+"-pr1", association.ID)
	require.Equal(t, original.Thread, before.Thread)
	require.Equal(t, before, readThread(t, p, corefixture.FirstPR))
	require.Equal(t, before.Subscriptions[0].ID, association.SubscriptionID)
	require.Equal(t, registered, registerPR(register))
	require.Equal(t, registered, registerPR(corefixture.PRRegistration("same-association", corefixture.FirstPR)))
	require.Len(t, corefixture.Page(t, p, "threads").Items, 1)

	require.Equal(t, registered.PullRequests, corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+first.OwnerID).PullRequests)
	require.NotContains(t, corefixture.ReadRecord[map[string]any](t, p, "tickets/"+current.Ticket.ID), "pullRequests")
	require.Len(t, corefixture.Page(t, p, "threads").Items, 1)
	ticketRequest := corefixture.PRRegistration("ticket-register", corefixture.SecondPR)
	forged := corefixture.PRRegistration("scope-override", corefixture.SecondPR)
	forged["ticketId"] = current.Ticket.ID
	mcpWorkError(t, ticket, "register_pull_requests", "invalid_argument", forged)
	forged = corefixture.PRRegistration("scope-override", corefixture.SecondPR)
	forged["sessionBindingId"] = current.SessionBinding.ID
	mcpWorkError(t, primary, "register_pull_requests", "invalid_argument", forged)
	linked := mcpWork[json.RawMessage](t, ticket, "register_pull_requests", ticketRequest)
	require.Equal(t, current.Ticket, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+current.Ticket.ID))
	issueWork := mcpWork[issuepkg.Issue](t, primary, "get_issue", map[string][]string{"include": {"pullRequests"}})
	require.Len(t, issueWork.PullRequests, 2)
	ticketPR := issueWork.PullRequests[1]
	require.Equal(t, first.OwnerID+"-pr2", ticketPR.ID)
	require.Equal(t, corefixture.SecondPR, ticketPR.CanonicalURL)
	require.Equal(t, first.OwnerID, ticketPR.IssueID)
	require.Equal(t, registered.Revision+1, issueWork.Revision)
	require.Equal(t, issueWork, registerPR(
		corefixture.PRRegistration("same-issue-url", corefixture.SecondPR),
	))
	require.Equal(t, linked, mcpWork[json.RawMessage](t, ticket, "register_pull_requests", ticketRequest))
	require.NotContains(t, mcpWork[map[string]any](t, primary, "get_issue", struct{}{}), "pullRequests")
	for _, page := range []model.Page{
		corefixture.Page(t, p, "issues"),
		corefixture.Page(t, p, "issues?view=conversation"),
		mcpWork[model.Page](t, router, "list_issues", struct{}{}),
	} {
		require.NotEmpty(t, page.Items)
		for _, item := range page.Items {
			var row map[string]any
			require.NoError(t, json.Unmarshal(item, &row))
			require.NotContains(t, row, "pullRequests")
		}
	}

	empty := readThread(t, p, corefixture.SecondPR)
	require.Empty(t, empty.LastMessageAt)
	require.Equal(t, "router", empty.RoutingPolicy)
	require.Empty(t, corefixture.Page(t, p, "trigger-messages?threadId="+url.QueryEscape(corefixture.SecondPR)).Items)
	merged := corefixture.PRMessage("merged", corefixture.SecondPR, "Pull request merged\n"+corefixture.SecondPR+"#pullrequestreview-987")
	merged.Message.Meta = json.RawMessage(`{"state":"merged","changes":["merged"],"draft":false,"observationVersion":5}`)
	accepted := corefixture.AcceptPRMessage(t, p, f.Token, "github", merged)
	require.Equal(t, ticketPR.ThreadID, accepted.ThreadID)
	direct := corefixture.WaitRouteStatus(t, p, accepted.EventID, "sent")
	require.Equal(t, "core", direct.Sender.Kind)
	require.Equal(t, "routed_message", direct.Kind)
	require.Equal(t, first.OwnerID, direct.Recipient.IssueID)
	delivered := mcpWork[model.Message](t, primary, "get_trigger_message", map[string]string{"messageId": accepted.MessageID})
	require.Equal(t, merged.Message.Content, delivered.Content)
	require.Empty(t, delivered.TriggerMeta)
	sharedMessage := corefixture.AcceptPRMessage(t, p, f.Token, "antcode", merged)
	require.NotEqual(t, accepted.MessageID, sharedMessage.MessageID)
	require.Equal(t, ticketPR.ThreadID, sharedMessage.ThreadID)
	require.Equal(t, first.OwnerID, corefixture.WaitRouteStatus(t, p, sharedMessage.EventID, "sent").Recipient.IssueID)
	after := readThread(t, p, corefixture.SecondPR)
	require.Equal(t, empty.CreatedAt, after.CreatedAt)
	require.Equal(t, "direct", after.RoutingPolicy)
	require.Equal(t, "github", after.Source)
	require.Equal(t, sharedMessage.AcceptedAt, after.LastMessageAt)
	replay := accepted
	replay.Duplicate = true
	require.Equal(t, replay, corefixture.AcceptPRMessage(t, p, f.Token, "github", merged))
	merged.OperationID = "native-duplicate"
	duplicate := corefixture.AcceptPRMessage(t, p, f.Token, "github", merged)
	require.True(t, duplicate.Duplicate)
	require.Equal(t, accepted.MessageID, duplicate.MessageID)
	merged.Message.ThreadID = corefixture.FirstPR
	status, data = corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, merged, delivery.Source{Source: "github", AccountID: "github-account"})
	errorCode(t, status, data, http.StatusConflict, "conflict")
	require.Equal(t, current.Ticket.Status, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+current.Ticket.ID).Status)
	require.Equal(t, "active", corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+first.OwnerID).Status)

	registerPR(corefixture.PRRegistration("repeat-registration", corefixture.SecondPR))
	require.Len(t, readThread(t, p, corefixture.SecondPR).Subscriptions, 1)
	mcpWorkError(t, primary, "get_ticket", "invalid_argument", map[string]any{
		"ticketId": current.Ticket.ID, "include": []string{"pullRequests"},
	})
	assertNoTicketPullRequests := func(p *corefixture.Process) {
		t.Helper()
		require.NotContains(t, mcpWork[map[string]any](t, primary, "get_ticket", map[string]string{"ticketId": current.Ticket.ID}), "pullRequests")
		require.NotContains(t, corefixture.ReadRecord[map[string]any](t, p, "tickets/"+current.Ticket.ID), "pullRequests")
	}
	assertNoTicketPullRequests(p)
	require.Equal(t, issueWork.PullRequests, corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+first.OwnerID).PullRequests)

	reply := mcpWork[ticketpkg.ReplyReceipt](t, ticket, "reply_issue", ticketpkg.ReplyIssueRequest{OperationID: "reply-pr", Content: corefixture.MarkdownReply("See " + corefixture.InternalPR)})
	require.Len(t, corefixture.Page(t, p, "threads").Items, 2)
	assertNoTicketPullRequests(p)
	require.Equal(t, issueWork.PullRequests, corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+first.OwnerID).PullRequests)
	for _, raw := range []string{
		"/change/42", "https://me:secret@internal.invalid/42", "http://:80/42",
		"https://short.example.invalid/x?change=%", corefixture.FirstPR + " ",
	} {
		mcpWorkError(t, primary, "register_pull_requests", "invalid_argument", corefixture.PRRegistration("invalid", raw))
	}
	withInternal := registerPR(corefixture.PRRegistration("internal-register", corefixture.InternalPR))
	internal := withInternal.PullRequests[2]
	require.Equal(t, corefixture.InternalPR, internal.CanonicalURL)
	internalMessage := corefixture.AcceptPRMessage(t, p, f.Token, "github", corefixture.PRMessage("internal", corefixture.InternalPR, "Internal review"))
	require.Equal(t, internal.ThreadID, internalMessage.ThreadID)
	require.Equal(t, corefixture.InternalPR, readThread(t, p, internal.ThreadID).ID)
	saved := corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+first.OwnerID)
	require.Equal(t, withInternal.PullRequests, saved.PullRequests)
	require.Equal(t, issueWork.PullRequests, saved.PullRequests[:2])

	alias := registerPR(corefixture.PRRegistration("alias-pr-key", corefixture.FirstPRAlias))
	require.Equal(t, saved.PullRequests, alias.PullRequests)
	seed := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("independent-issue"))
	d := mcpWork[routing.RouteDecision](t, router, "route_trigger_messages", corefixture.NewRoute("create-second-issue", f.Dir, seed))
	second := corefixture.WaitBinding(t, p, "issue", d.Targets[0].IssueID, "ready")
	foreign := startRoleMCP(t, f, second)
	mcpWorkError(t, foreign, "get_ticket", "not_found", map[string]any{
		"ticketId": current.Ticket.ID,
	})
	beforeShare := readThread(t, p, ticketPR.ThreadID).Subscriptions
	require.Len(t, beforeShare, 1)
	require.Equal(t, first.OwnerID, beforeShare[0].IssueID)
	leave := map[string]string{"threadId": ticketPR.ThreadID}
	mcpWorkError(t, foreign, "unsubscribe_thread", "invalid_argument", map[string]string{
		"threadId": ticketPR.ThreadID, "issueId": first.OwnerID,
	})
	unsubscribed := mcpWork[map[string]any](t, foreign, "unsubscribe_thread", leave)
	require.Equal(t, map[string]any{"threadId": ticketPR.ThreadID, "subscribed": false}, unsubscribed)
	require.Equal(t, beforeShare, readThread(t, p, ticketPR.ThreadID).Subscriptions)
	mcpWork[json.RawMessage](t, foreign, "register_pull_requests", corefixture.PRRegistration("shared-pr", corefixture.SecondPR))
	shared := mcpWork[issuepkg.Issue](t, foreign, "get_issue", map[string][]string{"include": {"pullRequests"}}).PullRequests[0]
	require.Equal(t, second.OwnerID+"-pr1", shared.ID)
	require.Equal(t, ticketPR.ThreadID, shared.ThreadID)
	require.NotEqual(t, ticketPR.SubscriptionID, shared.SubscriptionID)
	require.Len(t, readThread(t, p, corefixture.SecondPR).Subscriptions, 2)

	multi := corefixture.AcceptPRMessage(t, p, f.Token, "github", corefixture.PRMessage("multi", corefixture.SecondPR, "Pull request closed"))
	corefixture.WaitDelivered(t, p, multi.MessageID, "issue", first.OwnerID)
	corefixture.WaitDelivered(t, p, multi.MessageID, "issue", second.OwnerID)
	require.Len(t, readThread(t, p, corefixture.SecondPR).Subscriptions, 2)
	require.Equal(t, current.Ticket.Status, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+current.Ticket.ID).Status)
	require.Equal(t, "active", corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+first.OwnerID).Status)
	mcpWork[json.RawMessage](t, foreign, "unsubscribe_thread", leave)
	remaining := readThread(t, p, shared.ThreadID).Subscriptions
	require.Len(t, remaining, 1)
	require.Equal(t, first.OwnerID, remaining[0].IssueID)
	mcpWork[json.RawMessage](t, foreign, "register_pull_requests", corefixture.PRRegistration("shared-pr", corefixture.SecondPR))
	require.Equal(t, remaining, readThread(t, p, shared.ThreadID).Subscriptions)
	mcpWork[json.RawMessage](t, foreign, "register_pull_requests", corefixture.PRRegistration("follow-again", corefixture.SecondPR))
	require.Len(t, readThread(t, p, shared.ThreadID).Subscriptions, 2)
	// The AntCode Trigger strips the query and fragment from its native PR web_url.
	const antcodePR = "https://antcode.example/tools/fixture/pull_requests/1"
	registerPR(corefixture.PRRegistration("antcode-link", antcodePR+"?view=all#files"))
	antcode := corefixture.AcceptPRMessage(t, p, f.Token, "antcode", corefixture.PRMessage("check-transition", antcodePR, "CI check passed"))
	require.Equal(t, antcodePR, antcode.ThreadID)
	recipient := corefixture.WaitRouteStatus(t, p, antcode.EventID, "sent").Recipient
	require.Equal(t, "issue", recipient.Kind)
	require.Equal(t, first.OwnerID, recipient.IssueID)
	subscriptions := readThread(t, p, antcodePR).Subscriptions
	require.Len(t, subscriptions, 1)
	require.Equal(t, first.OwnerID, subscriptions[0].IssueID)
	t.Logf("AntCode threadId=%s recipient=%s subscription=%s", antcode.ThreadID, recipient.IssueID, subscriptions[0].ID)
	completion := mcpWork[ticketpkg.WorkReceipt](t, primary, "complete_ticket", acceptance("accept-pr-ticket", current.Ticket, reply.EventID))
	require.Equal(t, "completed", completion.Ticket.Status)
	mcpWorkError(t, ticket, "register_pull_requests", "stale_binding", ticketRequest)
	mcpWorkError(t, ticket, "reply_issue", "stale_binding", ticketpkg.ReplyIssueRequest{Content: corefixture.MarkdownReply("late")})
	assertNoTicketPullRequests(p)
	require.Len(t, readThread(t, p, corefixture.SecondPR).Subscriptions, 2)
	p.Stop(t, false)
	p = f.Start()
	corefixture.WaitBinding(t, p, "issue", first.OwnerID, "ready")
	require.NotContains(t, corefixture.ReadRecord[map[string]any](t, p, "tickets/"+current.Ticket.ID), "pullRequests")
	mcpWorkError(t, primary, "register_pull_requests", "conflict", corefixture.PRRegistration("first-register", corefixture.SecondPR))
	savedLink := readThread(t, p, antcodePR)
	require.Equal(t, subscriptions, savedLink.Subscriptions)
	require.Equal(t, recipient, corefixture.ReadRecord[corefixture.ObservedRoutingEvent](t, p, "internal-events/"+antcode.EventID).Recipient)
	t.Log("Public Message and HTTP MCP agreed on both arrival orders, scoped deduplication, ticket authority and shared-Thread routing.")
}
