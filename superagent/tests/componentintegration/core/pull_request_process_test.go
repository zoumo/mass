package core_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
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
	r := corefixture.NewRoute("create-first-issue", []string{review.MessageID}, f.Dir)
	decision := mcpWork[core.RouteRequest](t, router, "route_messages", r)
	first := corefixture.WaitBinding(t, p, "issue", decision.Targets[0].IssueID, "ready")
	primary := startRoleMCP(t, f, first)
	require.Contains(t, string(primary.call("tools/list", struct{}{})["result"]), "update_issue")
	require.NotContains(t, string(router.call("tools/list", struct{}{})["result"]), "update_issue")
	mcpWorkError(t, primary, "get_topic", "forbidden", struct{}{})
	oldStatus, _ := corefixture.Request(t, http.MethodGet, p.Endpoint, "/apis/core/v1/topics/"+first.OwnerID, "", nil)
	require.Equal(t, http.StatusNotFound, oldStatus)
	register := corefixture.PRUpdate("first-register", 1, corefixture.FirstPR)
	status, data := corefixture.RequestMCPTool(t, p.Endpoint, "update_issue", corefixture.RoleToken(t, f, routerBinding), register)
	errorCode(t, status, data, http.StatusForbidden, "forbidden")
	before := readThread(t, p, corefixture.FirstPR)
	require.Len(t, before.Subscriptions, 1)
	registered := mcpWork[core.Issue](t, primary, "update_issue", register)
	require.Len(t, registered.PullRequests, 1)
	association := registered.PullRequests[0]
	require.Equal(t, corefixture.FirstPR, association.CanonicalURL)
	require.Equal(t, first.OwnerID, association.IssueID)
	require.Equal(t, first.OwnerID+"-pr1", association.ID)
	require.Equal(t, original.Thread, before.Thread)
	require.Equal(t, before, readThread(t, p, corefixture.FirstPR))
	require.Equal(t, before.Subscriptions[0].ID, association.SubscriptionID)
	mcpWorkError(t, primary, "update_issue", "conflict", corefixture.PRUpdate("first-register", 1, corefixture.FirstPRAlias))
	require.Equal(t, registered, mcpWork[core.Issue](t, primary, "update_issue", corefixture.PRUpdate("same-association", registered.Revision, corefixture.FirstPR)))
	require.Len(t, corefixture.Page(t, p, "threads").Items, 1)

	work := corefixture.TicketInput(f.Dir, "start-ticket")
	work.Start = true
	current := mcpWork[core.WorkReceipt](t, primary, "create_ticket", work)
	ticketBinding := corefixture.WaitBinding(t, p, "ticket", current.SessionBinding.ID, "ready")
	ticket := startRoleMCP(t, f, ticketBinding)
	require.Contains(t, string(ticket.call("tools/list", struct{}{})["result"]), "update_ticket")
	require.Equal(t, registered.PullRequests, corefixture.ReadRecord[core.Issue](t, p, "issues/"+first.OwnerID).PullRequests)
	require.NotContains(t, corefixture.ReadRecord[map[string]any](t, p, "tickets/"+current.Ticket.ID), "pullRequests")
	require.Len(t, corefixture.Page(t, p, "threads").Items, 1)
	ticketRequest := corefixture.PRUpdate("ticket-register", current.Ticket.Revision, corefixture.SecondPR)
	forged := corefixture.PRUpdate("scope-override", current.Ticket.Revision, corefixture.SecondPR)
	forged["ticketId"] = current.Ticket.ID
	mcpWorkError(t, ticket, "update_ticket", "invalid_argument", forged)
	forged = corefixture.PRUpdate("scope-override", registered.Revision, corefixture.SecondPR)
	forged["sessionBindingId"] = current.SessionBinding.ID
	mcpWorkError(t, primary, "update_issue", "invalid_argument", forged)
	linked := mcpWork[core.WorkReceipt](t, ticket, "update_ticket", ticketRequest)
	require.Equal(t, current.Ticket, linked.Ticket)
	issueWork := mcpWork[core.Issue](t, primary, "get_issue", map[string][]string{"include": {"pullRequests"}})
	require.Len(t, issueWork.PullRequests, 2)
	ticketPR := issueWork.PullRequests[1]
	require.Equal(t, first.OwnerID+"-pr2", ticketPR.ID)
	require.Equal(t, corefixture.SecondPR, ticketPR.CanonicalURL)
	require.Equal(t, first.OwnerID, ticketPR.IssueID)
	require.Equal(t, registered.Revision+1, issueWork.Revision)
	require.Equal(t, issueWork, mcpWork[core.Issue](t, primary, "update_issue",
		corefixture.PRUpdate("same-issue-url", issueWork.Revision, corefixture.SecondPR)))
	require.Equal(t, linked, mcpWork[core.WorkReceipt](t, ticket, "update_ticket", ticketRequest))
	require.NotContains(t, mcpWork[map[string]any](t, primary, "get_issue", struct{}{}), "pullRequests")
	for _, page := range []core.Page{
		corefixture.Page(t, p, "issues"),
		corefixture.Page(t, p, "issues?view=conversation"),
		mcpWork[core.Page](t, router, "list_issues", struct{}{}),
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
	require.Empty(t, corefixture.Page(t, p, "trigger-messages?threadId="+url.QueryEscape(corefixture.SecondPR)).Items)
	merged := corefixture.PRMessage("merged", corefixture.SecondPR, "Pull request merged\n"+corefixture.SecondPR+"#pullrequestreview-987")
	merged.Message.Meta = json.RawMessage(`{"state":"merged","changes":["merged"],"draft":false,"observationVersion":5}`)
	accepted := corefixture.AcceptPRMessage(t, p, f.Token, "github", merged)
	require.Equal(t, ticketPR.ThreadID, accepted.ThreadID)
	direct := corefixture.WaitRouteStatus(t, p, accepted.EventID, "sent")
	require.Equal(t, "core", direct.Sender.Kind)
	require.Equal(t, "routed_message", direct.Kind)
	require.Equal(t, first.OwnerID, direct.Recipient.IssueID)
	delivered := mcpWork[core.Message](t, primary, "get_message", map[string]string{"messageId": accepted.MessageID})
	require.Equal(t, merged.Message.Content, delivered.Content)
	require.Empty(t, delivered.TriggerMeta)
	sharedMessage := corefixture.AcceptPRMessage(t, p, f.Token, "antcode", merged)
	require.NotEqual(t, accepted.MessageID, sharedMessage.MessageID)
	require.Equal(t, ticketPR.ThreadID, sharedMessage.ThreadID)
	require.Equal(t, first.OwnerID, corefixture.WaitRouteStatus(t, p, sharedMessage.EventID, "sent").Recipient.IssueID)
	after := readThread(t, p, corefixture.SecondPR)
	require.Equal(t, empty.CreatedAt, after.CreatedAt)
	require.Equal(t, sharedMessage.AcceptedAt, after.LastMessageAt)
	replay := accepted
	replay.Duplicate = true
	require.Equal(t, replay, corefixture.AcceptPRMessage(t, p, f.Token, "github", merged))
	merged.OperationID = "native-duplicate"
	duplicate := corefixture.AcceptPRMessage(t, p, f.Token, "github", merged)
	require.True(t, duplicate.Duplicate)
	require.Equal(t, accepted.MessageID, duplicate.MessageID)
	merged.Message.ThreadID = corefixture.FirstPR
	status, data = corefixture.Request(t, http.MethodPost, p.Endpoint, "/apis/core/v1/trigger-messages", f.Token, merged, core.Source{Source: "github", AccountID: "github-account"})
	errorCode(t, status, data, http.StatusConflict, "conflict")
	require.Equal(t, current.Ticket.Status, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+current.Ticket.ID).Status)
	require.Equal(t, "active", corefixture.ReadRecord[core.Issue](t, p, "issues/"+first.OwnerID).Status)

	sameTicket := corefixture.PRUpdate("same-ticket", linked.Ticket.Revision, corefixture.SecondPR)
	sameTicket["ticketId"] = current.Ticket.ID
	require.Equal(t, linked, mcpWork[core.WorkReceipt](t, primary, "update_ticket", sameTicket))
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
	require.Equal(t, issueWork.PullRequests, corefixture.ReadRecord[core.Issue](t, p, "issues/"+first.OwnerID).PullRequests)

	report := core.ReportRequest{OperationID: "url-in-report", Kind: "ready", Summary: "See " + corefixture.InternalPR, Evidence: []string{corefixture.InternalPR}, GoalRevision: current.SessionBinding.StartGoalRevision}
	mcpWork[core.Report](t, ticket, "submit_report", report)
	require.Len(t, corefixture.Page(t, p, "threads").Items, 2)
	assertNoTicketPullRequests(p)
	require.Equal(t, issueWork.PullRequests, corefixture.ReadRecord[core.Issue](t, p, "issues/"+first.OwnerID).PullRequests)
	for _, raw := range []string{
		"/change/42", "https://me:secret@internal.invalid/42", "http://:80/42",
		"https://short.example.invalid/x?change=%", corefixture.FirstPR + " ",
	} {
		mcpWorkError(t, primary, "update_issue", "invalid_argument", corefixture.PRUpdate("invalid", issueWork.Revision, raw))
	}
	withInternal := mcpWork[core.Issue](t, primary, "update_issue", corefixture.PRUpdate("internal-register", issueWork.Revision, corefixture.InternalPR))
	internal := withInternal.PullRequests[2]
	require.Equal(t, corefixture.InternalPR, internal.CanonicalURL)
	internalMessage := corefixture.AcceptPRMessage(t, p, f.Token, "github", corefixture.PRMessage("internal", corefixture.InternalPR, "Internal review"))
	require.Equal(t, internal.ThreadID, internalMessage.ThreadID)
	require.Equal(t, corefixture.InternalPR, readThread(t, p, internal.ThreadID).ID)
	saved := corefixture.ReadRecord[core.Issue](t, p, "issues/"+first.OwnerID)
	require.Equal(t, withInternal.PullRequests, saved.PullRequests)
	require.Equal(t, issueWork.PullRequests, saved.PullRequests[:2])

	alias := mcpWork[core.Issue](t, primary, "update_issue", corefixture.PRUpdate("exact-pr-key", withInternal.Revision, corefixture.FirstPRAlias)).PullRequests[3]
	require.Equal(t, corefixture.FirstPRAlias, alias.CanonicalURL)
	require.Equal(t, corefixture.FirstPRAlias, alias.ThreadID)
	literal := corefixture.AcceptPRMessage(t, p, f.Token, "github", corefixture.PRMessage("exact-key", corefixture.FirstPRAlias, "Fixture literal key"))
	require.Equal(t, corefixture.FirstPRAlias, literal.ThreadID)
	require.Equal(t, corefixture.FirstPRAlias, readThread(t, p, corefixture.FirstPRAlias).ID)
	require.Equal(t, first.OwnerID, corefixture.WaitRouteStatus(t, p, literal.EventID, "sent").Recipient.IssueID)

	seed := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("independent-issue"))
	d := mcpWork[core.RouteRequest](t, router, "route_messages", corefixture.NewRoute("create-second-issue", []string{seed.MessageID}, f.Dir))
	second := corefixture.WaitBinding(t, p, "issue", d.Targets[0].IssueID, "ready")
	foreign := startRoleMCP(t, f, second)
	foreignPR := corefixture.PRUpdate("foreign-ticket", linked.Ticket.Revision, corefixture.SecondPR)
	foreignPR["ticketId"] = current.Ticket.ID
	mcpWorkError(t, foreign, "update_ticket", "not_found", foreignPR)
	mcpWorkError(t, foreign, "get_ticket", "not_found", map[string]any{
		"ticketId": current.Ticket.ID,
	})
	shared := mcpWork[core.Issue](t, foreign, "update_issue", corefixture.PRUpdate("shared-pr", 1, corefixture.SecondPR)).PullRequests[0]
	require.Equal(t, second.OwnerID+"-pr1", shared.ID)
	require.Equal(t, ticketPR.ThreadID, shared.ThreadID)
	require.NotEqual(t, ticketPR.SubscriptionID, shared.SubscriptionID)
	require.Len(t, readThread(t, p, corefixture.SecondPR).Subscriptions, 2)

	multi := corefixture.AcceptPRMessage(t, p, f.Token, "github", corefixture.PRMessage("multi", corefixture.SecondPR, "Pull request closed"))
	event := corefixture.WaitRouteStatus(t, p, multi.EventID, "sent")
	require.Equal(t, "router", event.Recipient.Kind)
	require.Empty(t, event.Recipient.IssueID)
	submission := mcpWork[core.Page](t, foreign, "list_messages", map[string]any{"threadId": corefixture.SecondPR})
	require.Empty(t, submission.Items)
	mcpWork[core.RouteDecision](t, router, "route_messages", core.RouteRequest{
		OperationID: "route-pr-status",
		MessageIDs:  []string{multi.MessageID},
		Rounds:      map[string]int{multi.MessageID: 1},
		Kind:        "route",
		Reason:      "Both Issues need the PR status",
		Targets: []core.RouteTarget{
			{IssueID: first.OwnerID, MessageIDs: []string{multi.MessageID}},
			{IssueID: second.OwnerID, MessageIDs: []string{multi.MessageID}},
		},
	})
	corefixture.WaitDelivered(t, p, multi.MessageID, "issue", first.OwnerID)
	corefixture.WaitDelivered(t, p, multi.MessageID, "issue", second.OwnerID)
	require.Len(t, readThread(t, p, corefixture.SecondPR).Subscriptions, 2)
	require.Equal(t, current.Ticket.Status, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+current.Ticket.ID).Status)
	require.Equal(t, "active", corefixture.ReadRecord[core.Issue](t, p, "issues/"+first.OwnerID).Status)
	completion := mcpWork[core.WorkReceipt](t, primary, "ticket_complete", core.CompleteTicketRequest{
		TicketID: current.Ticket.ID, CompleteRequest: acceptance("accept-pr-ticket", linked.Ticket.Revision, multi.MessageID),
	})
	require.Equal(t, "completed", completion.Ticket.Status)
	mcpWorkError(t, ticket, "update_ticket", "stale_binding", ticketRequest)
	mcpWorkError(t, ticket, "update_ticket", "stale_binding", corefixture.PRUpdate("retired-write", linked.Ticket.Revision, corefixture.InternalPR))
	report.OperationID = "historical"
	historical := mcpWork[core.Report](t, ticket, "submit_report", report)
	require.True(t, historical.Historical)
	require.Equal(t, "context_supplement", corefixture.WaitRouteStatus(t, p, historical.EventID, "sent").Kind)
	assertNoTicketPullRequests(p)
	require.Len(t, readThread(t, p, corefixture.SecondPR).Subscriptions, 2)
	// The AntCode Trigger strips the query and fragment from its native PR web_url.
	const antcodePR = "https://antcode.example/tools/fixture/pull_requests/1"
	live := mcpWork[core.Issue](t, primary, "get_issue", struct{}{})
	mcpWork[core.Issue](t, primary, "update_issue", corefixture.PRUpdate("antcode-link", live.Revision, antcodePR))
	antcode := corefixture.AcceptPRMessage(t, p, f.Token, "antcode", corefixture.PRMessage("check-transition", antcodePR, "CI check passed"))
	require.Equal(t, antcodePR, antcode.ThreadID)
	recipient := corefixture.WaitRouteStatus(t, p, antcode.EventID, "sent").Recipient
	require.Equal(t, "issue", recipient.Kind)
	require.Equal(t, first.OwnerID, recipient.IssueID)
	subscriptions := readThread(t, p, antcodePR).Subscriptions
	require.Len(t, subscriptions, 1)
	require.Equal(t, first.OwnerID, subscriptions[0].IssueID)
	t.Logf("AntCode threadId=%s recipient=%s subscription=%s", antcode.ThreadID, recipient.IssueID, subscriptions[0].ID)
	p.Stop(t, false)
	p = f.Start()
	require.NotContains(t, corefixture.ReadRecord[map[string]any](t, p, "tickets/"+current.Ticket.ID), "pullRequests")
	mcpWorkError(t, primary, "update_issue", "conflict", register)
	savedLink := readThread(t, p, antcodePR)
	require.Equal(t, subscriptions, savedLink.Subscriptions)
	require.Equal(t, recipient, corefixture.ReadRecord[corefixture.ObservedRoutingEvent](t, p, "internal-events/"+antcode.EventID).Recipient)
	t.Log("Public Message and HTTP MCP agreed on both arrival orders, scoped deduplication, ticket authority and shared-Thread routing.")
}
