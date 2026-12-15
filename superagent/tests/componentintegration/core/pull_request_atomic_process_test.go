package core_test

import (
	"database/sql"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/internal/corefixture"
	"github.com/zoumo/mass/superagent/pkg/core"
)

func TestPullRequestRegistrationRollsBackAndStaysIssueLocal(t *testing.T) {
	t.Parallel()
	f := corefixture.New(t)
	f.ConfigureExecution(corefixture.NewRouteBoundary(t).URL)
	p := f.Start()
	issue, issueToken := workBoundaryIssue(t, f, p)
	create := corefixture.TicketInput(f.Dir, "ticket")
	create.Start = true
	work := corefixture.RoleWork[core.WorkReceipt](t, p, issueToken, "create_ticket", create)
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
	ticket := corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+work.Ticket.ID)
	oldIssue := corefixture.ReadRecord[core.Issue](t, p, "issues/"+issue.OwnerID)
	mixed := corefixture.PRUpdate("mixed", ticket.Revision, corefixture.FirstPR)
	mixed["title"] = "With registered PR"
	status, body := corefixture.RequestMCPTool(t, p.Endpoint, "update_ticket", ticketToken, mixed)
	errorCode(t, status, body, http.StatusServiceUnavailable, "unavailable")
	require.Equal(t, oldIssue, corefixture.ReadRecord[core.Issue](t, p, "issues/"+issue.OwnerID))
	require.Equal(t, ticket, corefixture.ReadRecord[core.Ticket](t, p, "tickets/"+ticket.ID))
	var threads int
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT count(*) FROM threads WHERE id=?", corefixture.FirstPR).Scan(&threads))
	require.Zero(t, threads)

	// A standalone registration succeeds even when all Ticket writes fail.
	standalone := corefixture.PRUpdate("standalone", ticket.Revision, corefixture.SecondPR)
	for range 2 {
		require.Equal(t, ticket.Revision, corefixture.RoleWork[core.WorkReceipt](t, p, ticketToken, "update_ticket", standalone).Ticket.Revision)
	}
	require.Equal(t, issue.OwnerID+"-pr1", corefixture.ReadRecord[core.Issue](t, p, "issues/"+issue.OwnerID).PullRequests[0].ID)
	require.Len(t, readThread(t, p, corefixture.SecondPR).Subscriptions, 1)
	execSQL("DROP TRIGGER fail_ticket_write")

	p.Stop(t, false)
	p = f.Start()
	retry := corefixture.RoleWork[core.WorkReceipt](t, p, ticketToken, "update_ticket", mixed).Ticket
	require.Equal(t, ticket.Revision+1, retry.Revision)
	require.Equal(t, mixed["title"], retry.Title)
	updated := corefixture.RoleWork[core.Issue](t, p, issueToken, "get_issue", map[string][]string{"include": {"pullRequests"}})
	require.Len(t, updated.PullRequests, 2)
	require.Equal(t, []string{corefixture.SecondPR, corefixture.FirstPR}, []string{updated.PullRequests[0].CanonicalURL, updated.PullRequests[1].CanonicalURL})
	require.Equal(t, issue.OwnerID+"-pr2", updated.PullRequests[1].ID)
	require.Len(t, readThread(t, p, corefixture.FirstPR).Subscriptions, 1)
}
