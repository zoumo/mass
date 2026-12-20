package core_test

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	issuemodel "github.com/zoumo/mass/superagent/core/pkg/issue"
	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestPullRequestRegistrationRollsBackAndStaysIssueLocal(t *testing.T) {
	t.Parallel()
	f := corefixture.New(t)
	f.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
	p := f.Start()
	issue, issueToken := workBoundaryIssue(t, f, p)
	create := corefixture.TicketInput(f.Dir, "ticket")
	create.Content = corefixture.WorkContent("Run the checks and record exact output.")
	work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "create_ticket", create)
	binding := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
	ticketToken := corefixture.RoleToken(t, f, binding)
	db, err := sql.Open("sqlite", filepath.Join(f.Data, "core.sqlite")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	execSQL := func(query string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), query, args...)
		require.NoError(t, err)
	}
	// Invalid JSON in the last unrelated Issue makes an accidental global
	// json_each scan fail, including on the empty and deduplicated paths.
	execSQL(`WITH RECURSIVE numbers(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM numbers WHERE n<20001)
 INSERT INTO issues(created_at,body,creation_key,creation_digest)
 SELECT '2000-01-01',json_object('pullRequests',json_array(json_object('canonicalUrl','https://other.example/'||n))), 'other-'||n, 'fixture'
 FROM numbers;
 UPDATE issues SET body='invalid JSON' WHERE creation_key='other-20001';
 CREATE TRIGGER fail_ticket_write BEFORE UPDATE OF body ON tickets
 BEGIN SELECT RAISE(ABORT,'test Ticket write failure'); END;`)
	for _, query := range []struct {
		sql    string
		args   []any
		lookup string
	}{
		{"SELECT body FROM issues WHERE id=?", []any{issue.OwnerID}, "(id=?)"},
		{"SELECT id FROM thread_subscriptions WHERE thread_id=? AND issue_id=?", []any{corefixture.FirstPR, issue.OwnerID}, "(thread_id=? AND issue_id=?)"},
	} {
		rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query.sql, query.args...)
		require.NoError(t, err)
		var first, parent, reserved int
		var detail string
		require.True(t, rows.Next())
		require.NoError(t, rows.Scan(&first, &parent, &reserved, &detail))
		require.Contains(t, detail, "USING INDEX sqlite_autoindex_")
		require.Contains(t, detail, query.lookup)
		t.Log(detail)
		require.NoError(t, rows.Close())
	}
	ticket := corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+work.Ticket.ID)
	oldIssue := corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+issue.OwnerID)
	execSQL("CREATE TRIGGER reject_registration BEFORE INSERT ON internal_events WHEN NEW.kind='pull_request_registered' BEGIN SELECT RAISE(ABORT,'registration'); END;")
	registration := corefixture.PRRegistration("retry", corefixture.FirstPR, corefixture.SecondPR)
	status, body := corefixture.RequestMCPTool(t, p.Endpoint, "register_pull_requests", ticketToken, registration)
	errorCode(t, status, body, http.StatusServiceUnavailable, "unavailable")
	require.Equal(t, oldIssue, corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+issue.OwnerID))
	require.Equal(t, ticket, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+ticket.ID))
	var threads int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM threads WHERE id IN (?,?)", corefixture.FirstPR, corefixture.SecondPR).Scan(&threads))
	require.Zero(t, threads)

	// A standalone registration succeeds even when all Ticket writes fail.
	execSQL("DROP TRIGGER reject_registration")
	standalone := corefixture.PRRegistration("standalone", corefixture.SecondPR)
	for range 2 {
		corefixture.RoleWork[json.RawMessage](t, p, ticketToken, "register_pull_requests", standalone)
		require.Equal(t, ticket, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+ticket.ID))
	}
	require.Equal(t, issue.OwnerID+"-pr1", corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+issue.OwnerID).PullRequests[0].ID)
	require.Len(t, readThread(t, p, corefixture.SecondPR).Subscriptions, 1)
	execSQL("DROP TRIGGER fail_ticket_write")

	p.Stop(t, false)
	p = f.Start()
	corefixture.WaitBinding(t, p, "ticket", binding.ID, "ready")
	corefixture.WaitBinding(t, p, "issue", issue.OwnerID, "ready")
	corefixture.RoleWork[json.RawMessage](t, p, ticketToken, "register_pull_requests", registration)
	require.Equal(t, ticket, corefixture.ReadRecord[ticketpkg.Ticket](t, p, "tickets/"+ticket.ID))
	updated := corefixture.RoleWork[issuepkg.Issue](t, p, issueToken, "get_issue", map[string][]string{"include": {"pullRequests"}})
	require.Len(t, updated.PullRequests, 2)
	require.Equal(t, []string{corefixture.SecondPR, corefixture.FirstPR}, []string{updated.PullRequests[0].CanonicalURL, updated.PullRequests[1].CanonicalURL})
	require.Equal(t, issue.OwnerID+"-pr2", updated.PullRequests[1].ID)
	require.Len(t, readThread(t, p, corefixture.FirstPR).Subscriptions, 1)
}

func TestPullRequestTicketSourcesAndSubscriptionReplay(t *testing.T) {
	t.Parallel()
	f := corefixture.New(t)
	f.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
	p := f.Start()
	issue, issueToken := workBoundaryIssue(t, f, p)
	register := func(token, operation string) map[string]string {
		t.Helper()
		request := corefixture.PRRegistration(operation, corefixture.FirstPRAlias, corefixture.FirstPR, corefixture.SecondPR)
		return corefixture.RoleWork[map[string]string](t, p, token, "register_pull_requests", request)
	}
	var ticketToken, ticketBindingID string
	var receipt map[string]string
	for _, name := range []string{"implementation", "acceptance"} {
		create := corefixture.TicketInput(f.Dir, name)
		create.Content = corefixture.WorkContent("Check the PR")
		work := corefixture.RoleWork[ticketpkg.WorkReceipt](t, p, issueToken, "create_ticket", create)
		binding := corefixture.WaitBinding(t, p, "ticket", work.SessionBinding.ID, "ready")
		corefixture.WaitWorkEvent(t, p, binding.StartEventID, "sent")
		ticketBindingID = binding.ID
		ticketToken = corefixture.RoleToken(t, f, binding)
		before := corefixture.WorkEvents(t, p, "ticket_reply")
		receipt = register(ticketToken, "follow")
		require.Equal(t, before, corefixture.WorkEvents(t, p, "ticket_reply"))
		event := corefixture.RoleWork[map[string]any](t, p, issueToken, "get_internal_event", receipt)
		require.Equal(t, "pull_request_registered", event["kind"])
		require.Equal(t, "ticket", event["sender_kind"])
		require.Equal(t, work.Ticket.ID, event["sender_id"])
		require.Equal(t, issue.OwnerID, event["receiver_id"])
		require.Equal(t, false, event["requires_delivery"])
		require.Equal(t, []any{
			map[string]any{"kind": "pull_request", "id": issue.OwnerID + "-pr1"},
			map[string]any{"kind": "pull_request", "id": issue.OwnerID + "-pr2"},
		}, event["refs"])
	}
	links := func() []issuemodel.PullRequest {
		return corefixture.ReadRecord[issuepkg.Issue](t, p, "issues/"+issue.OwnerID).PullRequests
	}
	before := links()
	require.Len(t, before, 2)
	require.Len(t, readThread(t, p, corefixture.FirstPR).Subscriptions, 1)
	leave := map[string]string{"operationId": "leave", "threadId": corefixture.FirstPR}
	corefixture.RoleWork[json.RawMessage](t, p, issueToken, "unsubscribe_thread", leave)
	p.Stop(t, true)
	p = f.Start()
	corefixture.WaitBinding(t, p, "ticket", ticketBindingID, "ready")
	corefixture.WaitBinding(t, p, "issue", issue.OwnerID, "ready")
	require.Equal(t, receipt, register(ticketToken, "follow"))
	require.Empty(t, readThread(t, p, corefixture.FirstPR).Subscriptions)
	require.Len(t, readThread(t, p, corefixture.SecondPR).Subscriptions, 1)
	renewed := register(issueToken, "renew")
	event := corefixture.RoleWork[map[string]any](t, p, issueToken, "get_internal_event", renewed)
	require.Equal(t, issue.OwnerID, event["sender_id"])
	require.Equal(t, "core", event["receiver_kind"])
	subs := readThread(t, p, corefixture.FirstPR).Subscriptions
	require.Len(t, subs, 1)
	require.NotEqual(t, before[0].SubscriptionID, subs[0].ID)
	before[0].SubscriptionID = subs[0].ID
	require.Equal(t, before, links())
	first := corefixture.AcceptPRMessage(t, p, f.Token, "github", corefixture.PRMessage("first", corefixture.FirstPR, "Review"))
	require.Equal(t, issue.OwnerID, corefixture.WaitRouteStatus(t, p, first.EventID, "sent").Recipient.IssueID)

	leave["operationId"] = "leave-again"
	corefixture.RoleWork[json.RawMessage](t, p, issueToken, "unsubscribe_thread", leave)
	detached := links()
	next := corefixture.AcceptPRMessage(t, p, f.Token, "github", corefixture.PRMessage("next", corefixture.FirstPR, "Another review"))
	require.Equal(t, "router", corefixture.WaitRouteStatus(t, p, next.EventID, "sent").Recipient.Kind)
	router := corefixture.RoleToken(t, f, corefixture.WaitBinding(t, p, "router", "", "ready"))
	route := corefixture.NewRoute("restore-by-routing", f.Dir, next)
	route.Targets[0].Create = nil
	route.Targets[0].IssueID = issue.OwnerID
	decision := corefixture.Decide(t, p, router, route)
	subs = readThread(t, p, corefixture.FirstPR).Subscriptions
	require.Len(t, subs, 1)
	require.NotEqual(t, before[0].SubscriptionID, subs[0].ID)
	before[0].SubscriptionID = subs[0].ID
	require.Equal(t, before, links())
	require.Empty(t, detached[0].SubscriptionID)
	p.Stop(t, false)
	p = f.Start()
	corefixture.WaitBinding(t, p, "router", "", "ready")
	corefixture.WaitBinding(t, p, "issue", issue.OwnerID, "ready")
	require.Equal(t, decision, corefixture.Decide(t, p, router, route))
	corefixture.RoleWork[json.RawMessage](t, p, issueToken, "unsubscribe_thread", leave)
	require.Equal(t, subs, readThread(t, p, corefixture.FirstPR).Subscriptions)
	require.Equal(t, before, links())
	current := corefixture.RoleWork[issuepkg.Issue](t, p, issueToken, "get_issue", map[string][]string{"include": {"pullRequests"}})
	require.Equal(t, before, current.PullRequests)
	rename := map[string]any{"operationId": "rename-restored", "expectedRevision": current.Revision, "title": "Restored review"}
	renamed := corefixture.RoleWork[issuepkg.Issue](t, p, issueToken, "retitle_issue", rename)
	require.Equal(t, before, renamed.PullRequests)
	leave["operationId"] = "leave-after-rename"
	corefixture.RoleWork[json.RawMessage](t, p, issueToken, "unsubscribe_thread", leave)
	require.Empty(t, links()[0].SubscriptionID)
	require.Equal(t, renamed, corefixture.RoleWork[issuepkg.Issue](t, p, issueToken, "retitle_issue", rename))
}
