package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	issuepkg "github.com/zoumo/mass/superagent/core/pkg/issue"
	"github.com/zoumo/mass/superagent/core/pkg/model"
	"github.com/zoumo/mass/superagent/core/pkg/storage"
)

func previewBoardIssue(t *testing.T, endpoint, target string) boardIssuePreview {
	t.Helper()
	status, _, body := resourceRequest(t, endpoint, http.MethodGet, APIPrefix+"/issues/mass-i1/status-preview?targetStatus="+target)
	require.Equal(t, http.StatusOK, status, "%s", body)
	var preview boardIssuePreview
	require.NoError(t, json.Unmarshal(body, &preview))
	return preview
}

func TestBoardIssueSnapshotIncludesEmptyAndBeyondFirstPage(t *testing.T) {
	server, endpoint := startCoreResourceFixture(t)
	store := server.store
	boardTestExec(t, store, storage.QueryIndexSchema)
	seedBoardStatusTest(t, store, "active", "completed")
	preview := previewBoardIssue(t, endpoint.URL, "canceled")
	require.NotNil(t, preview.Tickets)
	require.Empty(t, preview.Tickets)
	request := boardStatusRequest{TargetStatus: "canceled", ExpectedRevision: preview.Revision, OperationID: "cascade", Confirmation: preview.Confirmation}
	commit := func() error {
		_, err := store.commitBoardStatus(t.Context(), "issue", "mass-i1", request)
		return err
	}
	boardTestExec(t, store, `WITH RECURSIVE seq(number) AS (VALUES(2) UNION ALL SELECT number+1 FROM seq WHERE number<108)
 INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest)
 SELECT 'mass-i1',number,?1,json_object('id','mass-i1-t'||number,'issueId','mass-i1','status','pending','revision',1,'createdAt',?1),'new-'||number,'' FROM seq`, model.Now())
	require.ErrorContains(t, commit(), "preview and confirm again")
	refresh := func(count int) {
		t.Helper()
		preview = previewBoardIssue(t, endpoint.URL, "canceled")
		require.Len(t, preview.Tickets, count)
		request.Confirmation = preview.Confirmation
	}
	refresh(107)
	boardTestExec(t, store, `UPDATE tickets SET body=json_set(body,'$.revision',2) WHERE number=108`)
	require.ErrorContains(t, commit(), "preview and confirm again")
	refresh(107)
	boardTestExec(t, store, `UPDATE tickets SET body=json_set(body,'$.status','completed','$.revision',3) WHERE number=108`)
	require.ErrorContains(t, commit(), "preview and confirm again")
	refresh(106)
	boardTestExec(t, store, `UPDATE issues SET body=json_set(body,'$.revision',2)`)
	require.Equal(t, "conflict", errorCode(commit()))
	var total int
	require.NoError(t, store.database().QueryRowContext(t.Context(), "SELECT count(*) FROM internal_events").Scan(&total))
	require.Zero(t, total)

	preview = previewBoardIssue(t, endpoint.URL, "canceled")
	request.ExpectedRevision, request.Confirmation = preview.Revision, preview.Confirmation
	require.NoError(t, commit())
	require.NoError(t, store.database().QueryRowContext(t.Context(), `SELECT count(*) FROM internal_events
 WHERE NOT requires_delivery AND attempts='[]' AND (event_id=? OR
  (refs->>'$[0].id'=? AND internal_info->>'$.cause'='issue_cascade'))`,
		model.CreationKey("evt", "board-status", request.OperationID), model.CreationKey("evt", "board-status", request.OperationID)).Scan(&total))
	require.Equal(t, 107, total)
	var unchanged int
	require.NoError(t, store.database().QueryRowContext(t.Context(), `SELECT count(*) FROM tickets WHERE
 (number=1 AND body->>'$.status'='completed' AND body->>'$.revision'=1) OR
 (number=108 AND body->>'$.status'='completed' AND body->>'$.revision'=3)`).Scan(&unchanged))
	require.Equal(t, 2, unchanged)
	for path, expected := range map[string]int{"/issues/missing": 404, "/issues/mass-i1": 409} {
		status, _, body := resourceRequest(t, endpoint.URL, http.MethodGet, APIPrefix+path+"/status-preview?targetStatus=canceled")
		require.Equal(t, expected, status, "%s", body)
	}
}

func TestBoardIssueCascadeRollsBackAndSerializes(t *testing.T) {
	server, binding := readyReminderTicket(t)
	store := server.store
	boardTestExec(t, store, storage.QueryIndexSchema)
	ctx := t.Context()
	boardTestExec(t, store, `UPDATE issues SET body=json_set(body,'$.revision',1,'$.sessionBindingId','issue-binding');
 UPDATE tickets SET body=json_set(body,'$.revision',1);
 INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest) VALUES
 ('mass-i1',2,'now','{"id":"mass-i1-t2","issueId":"mass-i1","status":"blocked","revision":1}','second','');
 INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,spec,state,body)
 VALUES('issue-binding','issue','mass-i1',1,'now','issue-token','{}','ready',
 '{"id":"issue-binding","role":"issue","ownerId":"mass-i1","generation":1,"state":"ready","sessionId":"owner","sessionUid":"owner-uid"}');
 INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,delivery_status,created_at)
 VALUES('pre-board','routed_message','core','core','issue','mass-i1',1,'pending','now')`)
	tx, err := store.beginTx(ctx, nil)
	require.NoError(t, err)
	issue, err := issuepkg.Read(ctx, tx, "mass-i1")
	require.NoError(t, err)
	preview, err := readBoardIssuePreview(ctx, tx, issue, "completed")
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	request := boardStatusRequest{TargetStatus: "completed", ExpectedRevision: 1, OperationID: "cascade", Confirmation: preview.Confirmation}
	for _, recipient := range []string{"mass-i1", "mass-i1-t2"} {
		boardTestExec(t, store, `CREATE TRIGGER reject_cascade BEFORE INSERT ON internal_events
 WHEN NEW.receiver_id='`+recipient+`' BEGIN SELECT raise(ABORT, 'board event write failed'); END`)
		_, err := store.commitBoardStatus(ctx, "issue", issue.ID, request)
		require.Equal(t, "unavailable", errorCode(err))
		var parentRevision, childrenChanged, eventsCreated, bindingsChanged int
		require.NoError(t, store.database().QueryRowContext(ctx, `SELECT
 (SELECT body->>'$.revision' FROM issues WHERE id='mass-i1'),
 (SELECT count(*) FROM tickets WHERE body->>'$.revision'<>1),
 (SELECT count(*) FROM internal_events WHERE NOT requires_delivery),
 (SELECT count(*) FROM session_bindings WHERE role IN ('issue','ticket') AND (state='dormant' OR body->'$.stop' IS NOT NULL OR body->'$.archive' IS NOT NULL))`).Scan(
			&parentRevision, &childrenChanged, &eventsCreated, &bindingsChanged,
		))
		require.Equal(t, 1, parentRevision)
		require.Zero(t, childrenChanged)
		require.Zero(t, eventsCreated)
		require.Zero(t, bindingsChanged)
		boardTestExec(t, store, "DROP TRIGGER reject_cascade")
	}
	type outcome struct {
		data json.RawMessage
		err  error
	}
	start := make(chan struct{})
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			<-start
			data, err := store.commitBoardStatus(ctx, "issue", issue.ID, request)
			results <- outcome{data, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.Equal(t, first.data, second.data)
	var receipt boardStatusResult
	require.NoError(t, json.Unmarshal(first.data, &receipt))
	require.Equal(t, "issue-binding", receipt.SessionBindingID)
	require.Len(t, receipt.AffectedTickets, 2)
	require.Equal(t, binding.ID, receipt.AffectedTickets[0].SessionBindingID)
	parent, _, err := store.bindingSnapshot(ctx, receipt.SessionBindingID)
	require.NoError(t, err)
	require.Equal(t, "dormant", parent.State)
	require.Equal(t, receipt.EventID, parent.Stop.BoardEventID)
	require.Nil(t, parent.Archive)
	require.NoError(t, scheduleFollowupArchive(ctx, store.database(), parent.ID, "late-input"))
	parent, _, err = store.bindingSnapshot(ctx, parent.ID)
	require.NoError(t, err)
	require.Nil(t, parent.Archive)
	pending, err := store.hasPendingInput(ctx, parent)
	require.NoError(t, err)
	require.False(t, pending)
	child, _, err := store.bindingSnapshot(ctx, binding.ID)
	require.NoError(t, err)
	require.Equal(t, receipt.AffectedTickets[0].EventID, child.Archive.OperationID)
	require.True(t, child.Archive.RequireStopped)
	other := request
	other.OperationID = "different-operation"
	_, err = store.commitBoardStatus(ctx, "issue", issue.ID, other)
	require.Equal(t, "conflict", errorCode(err))
	request.Confirmation = "01234567890123456789012345678901"
	_, err = store.commitBoardStatus(ctx, "issue", issue.ID, request)
	require.ErrorContains(t, err, "operationId already used")
}
