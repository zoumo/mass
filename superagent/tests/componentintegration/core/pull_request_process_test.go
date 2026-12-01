package core_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestPullRequestRegistrationAndSourceRouting(t *testing.T) {
	t.Parallel()
	boundary := corefixture.NewRouteBoundary(t)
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
	r := corefixture.NewRoute("create-first-topic", []string{review.MessageID}, f.Dir)
	decision := mcpWork[core.RouteRequest](t, router, "route_messages", r)
	first := corefixture.WaitBinding(t, p, "topic", decision.Targets[0].TopicID, "ready")
	primary := startRoleMCP(t, f, first)
	require.Contains(t, string(primary.call("tools/list", struct{}{})["result"]), "update_topic")
	require.NotContains(t, string(router.call("tools/list", struct{}{})["result"]), "update_topic")
	register := corefixture.PRUpdate("first-register", 1, corefixture.FirstPR)
	status, data := corefixture.RequestMCPTool(t, p.Endpoint, "update_topic", corefixture.RoleToken(t, f, routerBinding), register)
	errorCode(t, status, data, http.StatusForbidden, "forbidden")
	before := readThread(t, p, corefixture.FirstPR)
	require.Len(t, before.Subscriptions, 1)
	registered := mcpWork[core.Topic](t, primary, "update_topic", register)
	require.Len(t, registered.PullRequests, 1)
	association := registered.PullRequests[0]
	require.Equal(t, corefixture.FirstPR, association.CanonicalURL)
	require.Equal(t, first.OwnerID, association.TopicID)
	require.Equal(t, first.OwnerID+"-pr1", association.ID)
	require.Equal(t, original.Thread, before.Thread)
	require.Equal(t, before, readThread(t, p, corefixture.FirstPR))
	require.Equal(t, before.Subscriptions[0].ID, association.SubscriptionID)
	mcpWorkError(t, primary, "update_topic", "conflict", corefixture.PRUpdate("first-register", 1, corefixture.FirstPRAlias))
	require.Equal(t, registered, mcpWork[core.Topic](t, primary, "update_topic", corefixture.PRUpdate("same-association", registered.Revision, corefixture.FirstPR)))
	require.Len(t, corefixture.Page(t, p, "threads").Items, 1)

	work := corefixture.IssueInput(f.Dir, "start-issue")
	work.Start = true
	current := mcpWork[core.WorkReceipt](t, primary, "create_issue", work)
	issueBinding := corefixture.WaitBinding(t, p, "issue", current.SessionBinding.ID, "ready")
	issue := startRoleMCP(t, f, issueBinding)
	require.Contains(t, string(issue.call("tools/list", struct{}{})["result"]), "update_issue")
	require.Equal(t, registered.PullRequests, corefixture.ReadRecord[core.Topic](t, p, "topics/"+first.OwnerID).PullRequests)
	require.NotContains(t, corefixture.ReadRecord[map[string]any](t, p, "issues/"+current.Issue.ID), "pullRequests")
	require.Len(t, corefixture.Page(t, p, "threads").Items, 1)
	issueRequest := corefixture.PRUpdate("issue-register", current.Issue.Revision, corefixture.SecondPR)
	forged := corefixture.PRUpdate("scope-override", current.Issue.Revision, corefixture.SecondPR)
	forged["issueId"] = current.Issue.ID
	mcpWorkError(t, issue, "update_issue", "invalid_argument", forged)
	forged = corefixture.PRUpdate("scope-override", registered.Revision, corefixture.SecondPR)
	forged["sessionBindingId"] = current.SessionBinding.ID
	mcpWorkError(t, primary, "update_topic", "invalid_argument", forged)
	linked := mcpWork[core.WorkReceipt](t, issue, "update_issue", issueRequest)
	require.Equal(t, current.Issue, linked.Issue)
	topicWork := mcpWork[core.Topic](t, primary, "get_topic", map[string][]string{"include": {"pullRequests"}})
	require.Len(t, topicWork.PullRequests, 2)
	issuePR := topicWork.PullRequests[1]
	require.Equal(t, first.OwnerID+"-pr2", issuePR.ID)
	require.Equal(t, corefixture.SecondPR, issuePR.CanonicalURL)
	require.Equal(t, first.OwnerID, issuePR.TopicID)
	require.Equal(t, registered.Revision+1, topicWork.Revision)
	require.Equal(t, topicWork, mcpWork[core.Topic](t, primary, "update_topic",
		corefixture.PRUpdate("same-topic-url", topicWork.Revision, corefixture.SecondPR)))
	require.Equal(t, linked, mcpWork[core.WorkReceipt](t, issue, "update_issue", issueRequest))
	require.NotContains(t, mcpWork[map[string]any](t, primary, "get_topic", struct{}{}), "pullRequests")
	for _, page := range []core.Page{
		corefixture.Page(t, p, "topics"),
		corefixture.Page(t, p, "topics?view=conversation"),
		mcpWork[core.Page](t, router, "list_topics", struct{}{}),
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
	require.Equal(t, issuePR.ThreadID, accepted.ThreadID)
	direct := corefixture.WaitRouteStatus(t, p, accepted.EventID, "sent")
	require.Equal(t, "core", direct.Sender.Kind)
	require.Equal(t, "routed_message", direct.Kind)
	require.Equal(t, first.OwnerID, direct.Recipient.TopicID)
	delivered := mcpWork[core.Message](t, primary, "get_message", map[string]string{"messageId": accepted.MessageID})
	require.Equal(t, merged.Message.Content, delivered.Content)
	require.Empty(t, delivered.TriggerMeta)
	sharedMessage := corefixture.AcceptPRMessage(t, p, f.Token, "antcode", merged)
	require.NotEqual(t, accepted.MessageID, sharedMessage.MessageID)
	require.Equal(t, issuePR.ThreadID, sharedMessage.ThreadID)
	require.Equal(t, first.OwnerID, corefixture.WaitRouteStatus(t, p, sharedMessage.EventID, "sent").Recipient.TopicID)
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
	require.Equal(t, current.Issue.Status, corefixture.ReadRecord[core.Issue](t, p, "issues/"+current.Issue.ID).Status)
	require.Equal(t, "active", corefixture.ReadRecord[core.Topic](t, p, "topics/"+first.OwnerID).Status)

	sameIssue := corefixture.PRUpdate("same-issue", linked.Issue.Revision, corefixture.SecondPR)
	sameIssue["issueId"] = current.Issue.ID
	require.Equal(t, linked, mcpWork[core.WorkReceipt](t, primary, "update_issue", sameIssue))
	require.Len(t, readThread(t, p, corefixture.SecondPR).Subscriptions, 1)
	mcpWorkError(t, primary, "get_issue", "invalid_argument", map[string]any{
		"issueId": current.Issue.ID, "include": []string{"pullRequests"},
	})
	assertNoIssuePullRequests := func(p *corefixture.Process) {
		t.Helper()
		require.NotContains(t, mcpWork[map[string]any](t, primary, "get_issue", map[string]string{"issueId": current.Issue.ID}), "pullRequests")
		require.NotContains(t, corefixture.ReadRecord[map[string]any](t, p, "issues/"+current.Issue.ID), "pullRequests")
	}
	assertNoIssuePullRequests(p)
	require.Equal(t, topicWork.PullRequests, corefixture.ReadRecord[core.Topic](t, p, "topics/"+first.OwnerID).PullRequests)

	report := core.ReportRequest{OperationID: "url-in-report", Kind: "ready", Summary: "See " + corefixture.InternalPR, Evidence: []string{corefixture.InternalPR}, GoalRevision: current.SessionBinding.StartGoalRevision}
	mcpWork[core.Report](t, issue, "submit_report", report)
	require.Len(t, corefixture.Page(t, p, "threads").Items, 2)
	assertNoIssuePullRequests(p)
	require.Equal(t, topicWork.PullRequests, corefixture.ReadRecord[core.Topic](t, p, "topics/"+first.OwnerID).PullRequests)
	for _, raw := range []string{
		"/change/42", "https://me:secret@internal.invalid/42", "http://:80/42",
		"https://short.example.invalid/x?change=%", corefixture.FirstPR + " ",
	} {
		mcpWorkError(t, primary, "update_topic", "invalid_argument", corefixture.PRUpdate("invalid", topicWork.Revision, raw))
	}
	withInternal := mcpWork[core.Topic](t, primary, "update_topic", corefixture.PRUpdate("internal-register", topicWork.Revision, corefixture.InternalPR))
	internal := withInternal.PullRequests[2]
	require.Equal(t, corefixture.InternalPR, internal.CanonicalURL)
	internalMessage := corefixture.AcceptPRMessage(t, p, f.Token, "github", corefixture.PRMessage("internal", corefixture.InternalPR, "Internal review"))
	require.Equal(t, internal.ThreadID, internalMessage.ThreadID)
	require.Equal(t, corefixture.InternalPR, readThread(t, p, internal.ThreadID).ID)
	saved := corefixture.ReadRecord[core.Topic](t, p, "topics/"+first.OwnerID)
	require.Equal(t, withInternal.PullRequests, saved.PullRequests)
	require.Equal(t, topicWork.PullRequests, saved.PullRequests[:2])

	alias := mcpWork[core.Topic](t, primary, "update_topic", corefixture.PRUpdate("exact-pr-key", withInternal.Revision, corefixture.FirstPRAlias)).PullRequests[3]
	require.Equal(t, corefixture.FirstPRAlias, alias.CanonicalURL)
	require.Equal(t, corefixture.FirstPRAlias, alias.ThreadID)
	literal := corefixture.AcceptPRMessage(t, p, f.Token, "github", corefixture.PRMessage("exact-key", corefixture.FirstPRAlias, "Fixture literal key"))
	require.Equal(t, corefixture.FirstPRAlias, literal.ThreadID)
	require.Equal(t, corefixture.FirstPRAlias, readThread(t, p, corefixture.FirstPRAlias).ID)
	require.Equal(t, first.OwnerID, corefixture.WaitRouteStatus(t, p, literal.EventID, "sent").Recipient.TopicID)

	seed := corefixture.SubmitTriggerInput(t, p, f, corefixture.TriggerInput("independent-topic"))
	d := mcpWork[core.RouteRequest](t, router, "route_messages", corefixture.NewRoute("create-second-topic", []string{seed.MessageID}, f.Dir))
	second := corefixture.WaitBinding(t, p, "topic", d.Targets[0].TopicID, "ready")
	foreign := startRoleMCP(t, f, second)
	foreignPR := corefixture.PRUpdate("foreign-issue", linked.Issue.Revision, corefixture.SecondPR)
	foreignPR["issueId"] = current.Issue.ID
	mcpWorkError(t, foreign, "update_issue", "not_found", foreignPR)
	mcpWorkError(t, foreign, "get_issue", "not_found", map[string]any{
		"issueId": current.Issue.ID,
	})
	shared := mcpWork[core.Topic](t, foreign, "update_topic", corefixture.PRUpdate("shared-pr", 1, corefixture.SecondPR)).PullRequests[0]
	require.Equal(t, second.OwnerID+"-pr1", shared.ID)
	require.Equal(t, issuePR.ThreadID, shared.ThreadID)
	require.NotEqual(t, issuePR.SubscriptionID, shared.SubscriptionID)
	require.Len(t, readThread(t, p, corefixture.SecondPR).Subscriptions, 2)

	multi := corefixture.AcceptPRMessage(t, p, f.Token, "github", corefixture.PRMessage("multi", corefixture.SecondPR, "Pull request closed"))
	event := corefixture.WaitRouteStatus(t, p, multi.EventID, "sent")
	require.Equal(t, "router", event.Recipient.Kind)
	require.Empty(t, event.Recipient.TopicID)
	submission := mcpWork[core.Page](t, foreign, "list_messages", map[string]any{"threadId": corefixture.SecondPR})
	require.Empty(t, submission.Items)
	mcpWork[core.RouteDecision](t, router, "route_messages", core.RouteRequest{
		OperationID: "route-pr-status",
		MessageIDs:  []string{multi.MessageID},
		Rounds:      map[string]int{multi.MessageID: 1},
		Kind:        "route",
		Reason:      "Both Topics need the PR status",
		Targets: []core.RouteTarget{
			{TopicID: first.OwnerID, MessageIDs: []string{multi.MessageID}},
			{TopicID: second.OwnerID, MessageIDs: []string{multi.MessageID}},
		},
	})
	corefixture.WaitDelivered(t, p, multi.MessageID, "topic", first.OwnerID)
	corefixture.WaitDelivered(t, p, multi.MessageID, "topic", second.OwnerID)
	require.Len(t, readThread(t, p, corefixture.SecondPR).Subscriptions, 2)
	require.Equal(t, current.Issue.Status, corefixture.ReadRecord[core.Issue](t, p, "issues/"+current.Issue.ID).Status)
	require.Equal(t, "active", corefixture.ReadRecord[core.Topic](t, p, "topics/"+first.OwnerID).Status)
	completion := mcpWork[core.WorkReceipt](t, primary, "issue_complete", core.CompleteIssueRequest{
		IssueID: current.Issue.ID, CompleteRequest: acceptance("accept-pr-issue", linked.Issue.Revision, multi.MessageID),
	})
	require.Equal(t, "completed", completion.Issue.Status)
	mcpWorkError(t, issue, "update_issue", "stale_binding", issueRequest)
	mcpWorkError(t, issue, "update_issue", "stale_binding", corefixture.PRUpdate("retired-write", linked.Issue.Revision, corefixture.InternalPR))
	report.OperationID = "historical"
	require.True(t, mcpWork[core.Report](t, issue, "submit_report", report).Historical)
	assertNoIssuePullRequests(p)
	require.Len(t, readThread(t, p, corefixture.SecondPR).Subscriptions, 2)
	p.Stop(t, false)
	p = f.Start()
	require.NotContains(t, corefixture.ReadRecord[map[string]any](t, p, "issues/"+current.Issue.ID), "pullRequests")
	mcpWorkError(t, primary, "update_topic", "conflict", register)
	t.Log("Public Message and HTTP MCP agreed on both arrival orders, scoped deduplication, issue authority and shared-Thread routing.")
}
