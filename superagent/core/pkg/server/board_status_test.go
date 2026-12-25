package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func boardTestExec(t *testing.T, store *Store, statement string, args ...any) {
	t.Helper()
	_, err := store.database().ExecContext(t.Context(), statement, args...)
	require.NoError(t, err)
}

func seedBoardStatusTest(t *testing.T, store *Store, issueStatus, ticketStatus string) {
	t.Helper()
	boardTestExec(t, store, `INSERT INTO issues(created_at,body,creation_key,creation_digest)
 VALUES(?1,json_object('id','mass-i1','status',?2,'revision',1,'createdAt',?1),'issue','')`, model.Now(), issueStatus)
	boardTestExec(t, store, `INSERT INTO tickets(issue_id,number,created_at,body,creation_key,creation_digest)
 VALUES('mass-i1',1,?1,json_object('id','mass-i1-t1','issueId','mass-i1','status',?2,'revision',1,'createdAt',?1,
 'statusContent',json('{"type":"markdown","data":{"text":"previous explanation"}}')),'ticket','')`, model.Now(), ticketStatus)
}

func TestBoardStatusSameOriginAndInvalidRequests(t *testing.T) {
	server, endpoint := startCoreResourceFixture(t)
	server.config.ReadAllowedHosts = []string{"observer.test"}
	seedBoardStatusTest(t, server.store, "completed", "canceled")
	post := func(path, host, origin, fetchSite, body string) (int, string) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint.URL+APIPrefix+"/"+path+"/status", strings.NewReader(body))
		require.NoError(t, err)
		request.Host = host
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", origin)
		request.Header.Set("Sec-Fetch-Site", fetchSite)
		response, err := endpoint.Client().Do(request)
		require.NoError(t, err)
		defer func() { require.NoError(t, response.Body.Close()) }()
		data, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, string(data)
	}
	const active = `{"targetStatus":"active","expectedRevision":1,"operationId":"active"}`
	const issuePath = "issues/mass-i1"
	status, _ := post(issuePath, "observer.test", "http://observer.test", "same-origin", active)
	require.Equal(t, 403, status)
	status, _ = post(issuePath, "", "http://foreign.test", "", active)
	require.Equal(t, 403, status)
	status, _ = post(issuePath, "", "", "cross-site", active)
	require.Equal(t, 403, status)
	for _, field := range []string{`"reason":"external"`, `"refs":[]`, `"content":{}`} {
		status, _ = post(issuePath, "", endpoint.URL, "same-origin", strings.TrimSuffix(active, "}")+","+field+"}")
		require.Equal(t, 400, status)
	}
	status, _ = post(issuePath, "", endpoint.URL, "same-origin", strings.Replace(active, "active", "completed", 1))
	require.Equal(t, 400, status)
	status, _ = post(issuePath, "", endpoint.URL, "same-origin", strings.Replace(active, "active", "blocked", 1))
	require.Equal(t, 409, status)
	status, body := post("tickets/mass-i1-t1", "", endpoint.URL, "same-origin", active)
	require.Equal(t, 409, status, "%s", body)
	require.Contains(t, body, "parent Issue")
	status, body = post(issuePath, "", endpoint.URL, "same-origin", active)
	require.Equal(t, 200, status, "%s", body)
	status, body = post(issuePath, "", endpoint.URL, "same-origin", `{"targetStatus":"active","expectedRevision":2,"operationId":"no-op"}`)
	require.Equal(t, 409, status, "%s", body)
	var eventCount int
	require.NoError(t, server.store.database().QueryRowContext(t.Context(), "SELECT count(*) FROM internal_events").Scan(&eventCount))
	require.Equal(t, 1, eventCount)
	status, _, bodyBytes := resourceRequest(t, endpoint.URL, http.MethodGet, APIPrefix+"/tickets/mass-i1-t1")
	require.Equal(t, 200, status)
	require.Contains(t, string(bodyBytes), `"status":"canceled"`)
}

func TestBoardConcurrentReplayAndAtomicEventFailure(t *testing.T) {
	server, _ := startCoreResourceFixture(t)
	store := server.store
	seedBoardStatusTest(t, store, "active", "pending")
	boardTestExec(t, store, `CREATE TRIGGER reject_board_event BEFORE INSERT ON internal_events
 WHEN NEW.kind='ticket_activated' BEGIN SELECT raise(ABORT, 'board event write failed'); END`)
	request := boardStatusRequest{TargetStatus: "active", ExpectedRevision: 1, OperationID: "winner"}
	_, err := store.commitBoardStatus(t.Context(), "ticket", "mass-i1-t1", request)
	require.Equal(t, "unavailable", errorCode(err))
	var status string
	var revision int
	require.NoError(t, store.database().QueryRowContext(t.Context(), "SELECT body->>'$.status', body->>'$.revision' FROM tickets").Scan(&status, &revision))
	require.Equal(t, "pending", status)
	require.Equal(t, 1, revision)
	boardTestExec(t, store, "DROP TRIGGER reject_board_event")

	type outcome struct {
		data json.RawMessage
		err  error
	}
	start := make(chan struct{})
	results := make(chan outcome, 8)
	for range 8 {
		go func() {
			<-start
			data, err := store.commitBoardStatus(t.Context(), "ticket", "mass-i1-t1", request)
			results <- outcome{data, err}
		}()
	}
	close(start)
	first := <-results
	require.NoError(t, first.err)
	for range 7 {
		next := <-results
		require.NoError(t, next.err)
		require.True(t, bytes.Equal(first.data, next.data))
	}
	var count int
	require.NoError(t, store.database().QueryRowContext(t.Context(), "SELECT count(*) FROM internal_events WHERE attempts='[]' AND NOT requires_delivery").Scan(&count))
	require.Equal(t, 1, count)
	for _, op := range []boardStatusRequest{
		{TargetStatus: "blocked", ExpectedRevision: 1, OperationID: "winner"},
		{TargetStatus: "blocked", ExpectedRevision: 1, OperationID: "stale"},
	} {
		_, err := store.commitBoardStatus(t.Context(), "ticket", "mass-i1-t1", op)
		require.Equal(t, "conflict", errorCode(err))
	}
	second := make(chan outcome, 2)
	for _, id := range []string{"block-a", "block-b"} {
		go func() {
			data, err := store.commitBoardStatus(t.Context(), "ticket", "mass-i1-t1", boardStatusRequest{TargetStatus: "blocked", ExpectedRevision: 2, OperationID: id})
			second <- outcome{data, err}
		}()
	}
	require.ElementsMatch(t, []string{"", "conflict"}, []string{errorCode((<-second).err), errorCode((<-second).err)})
	require.NoError(t, store.database().QueryRowContext(t.Context(), "SELECT count(*) FROM internal_events").Scan(&count))
	require.Equal(t, 2, count)
}

func TestBoardActivationFencesPersistedWorkAndCleanup(t *testing.T) {
	server, binding := readyReminderTicket(t)
	store := server.store
	boardTestExec(t, store, `UPDATE tickets SET body=json_set(body,'$.status','blocked','$.revision',1)`)
	activate := func(ctx context.Context) error {
		_, err := store.commitBoardStatus(ctx, "ticket", "mass-i1-t1", boardStatusRequest{TargetStatus: "active", ExpectedRevision: 1, OperationID: "activation"})
		return err
	}
	err := activate(t.Context())
	require.Equal(t, "conflict", errorCode(err))
	require.ErrorContains(t, err, "reply reminder")
	boardTestExec(t, store, `UPDATE internal_events SET delivery_status='pending' WHERE event_id='B'`)
	require.ErrorContains(t, activate(t.Context()), "prior Session input")
	boardTestExec(t, store, `UPDATE internal_events SET delivery_status='dispatching' WHERE event_id='B'`)
	require.ErrorContains(t, activate(t.Context()), "prior Session input")
	boardTestExec(t, store, `UPDATE internal_events SET delivery_status='superseded' WHERE event_id='B'`)
	for _, inFlight := range []func(*sessionpkg.SessionBinding){
		func(next *sessionpkg.SessionBinding) { next.Stop = &sessionpkg.StopRequest{Status: "dispatching"} },
		func(next *sessionpkg.SessionBinding) {
			next.Archive = &sessionpkg.BindingArchive{OperationID: "archive"}
		},
		func(next *sessionpkg.SessionBinding) { next.Recovery = &sessionpkg.Recovery{Status: "observing"} },
		func(next *sessionpkg.SessionBinding) { next.ReplacementStarted = true },
	} {
		current := binding
		inFlight(&current)
		raw, err := json.Marshal(current)
		require.NoError(t, err)
		boardTestExec(t, store, "UPDATE session_bindings SET body=?", string(raw))
		require.ErrorContains(t, activate(t.Context()), "has not settled")
		var retained string
		require.NoError(t, store.database().QueryRowContext(t.Context(), "SELECT body FROM session_bindings").Scan(&retained))
		require.Equal(t, string(raw), retained)
	}
	boardTestExec(t, store, `UPDATE tickets SET body=json_set(body,'$.status','completed')`)
	binding.State, binding.LastError, binding.HandoffPending = "dormant", "session_archived", true
	binding.Stop = &sessionpkg.StopRequest{Status: "observed", ObservationGap: "idle_observed"}
	raw, err := json.Marshal(binding)
	require.NoError(t, err)
	boardTestExec(t, store, "UPDATE session_bindings SET state='dormant', body=?", string(raw))
	require.NoError(t, activate(t.Context()))
	var retained string
	require.NoError(t, store.database().QueryRowContext(t.Context(), "SELECT body FROM session_bindings").Scan(&retained))
	require.Equal(t, string(raw), retained)
	var pending, records int
	require.NoError(t, store.database().QueryRowContext(t.Context(), `SELECT count(*) FILTER(WHERE delivery_status IN ('pending','dispatching')),
 count(*) FILTER(WHERE kind='ticket_reopened' AND NOT requires_delivery AND attempts='[]') FROM internal_events`).Scan(&pending, &records))
	require.Zero(t, pending)
	require.Equal(t, 1, records)
}

func TestBoardTerminalRollsBackCleanupAndFencesOldCallbacks(t *testing.T) {
	server, binding := readyReminderTicket(t)
	store := server.store
	ctx := t.Context()
	boardTestExec(t, store, `UPDATE tickets SET body=json_set(body,'$.revision',1);
 UPDATE session_bindings SET body=json_set(body,'$.preparationStarted',json('true'));
 INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status)
 VALUES('queued','reply_reminder','core','core','ticket','mass-i1-t1','now',1,'pending');
 CREATE TRIGGER reject_board_terminal BEFORE INSERT ON internal_events
 WHEN NEW.kind='ticket_completed' BEGIN SELECT raise(ABORT, 'board terminal record failed'); END`)
	finish := boardStatusRequest{TargetStatus: "completed", ExpectedRevision: 1, OperationID: "terminal"}
	_, err := store.commitBoardStatus(ctx, "ticket", binding.OwnerID, finish)
	require.Equal(t, "unavailable", errorCode(err))
	var status, queued string
	var revision int
	require.NoError(t, store.database().QueryRowContext(ctx, `SELECT body->>'$.status',body->>'$.revision',
 (SELECT delivery_status FROM internal_events WHERE event_id='queued') FROM tickets`).Scan(&status, &revision, &queued))
	require.Equal(t, "active", status)
	require.Equal(t, 1, revision)
	require.Equal(t, "pending", queued)
	current, _, err := store.bindingSnapshot(ctx, binding.ID)
	require.NoError(t, err)
	require.Equal(t, "ready", current.State)
	require.Nil(t, current.Stop)
	require.Nil(t, current.Archive)
	boardTestExec(t, store, "DROP TRIGGER reject_board_terminal")

	first, err := store.commitBoardStatus(ctx, "ticket", binding.OwnerID, finish)
	require.NoError(t, err)
	var receipt boardStatusResult
	require.NoError(t, json.Unmarshal(first, &receipt))
	require.Equal(t, binding.ID, receipt.SessionBindingID)
	current, _, err = store.bindingSnapshot(ctx, binding.ID)
	require.NoError(t, err)
	require.Equal(t, "dormant", current.State)
	require.Equal(t, "requested", current.Stop.Status)
	require.Equal(t, receipt.EventID, current.Archive.OperationID)
	require.True(t, current.Archive.RequireStopped)
	require.NoError(t, store.database().QueryRowContext(ctx, "SELECT delivery_status FROM internal_events WHERE event_id='queued'").Scan(&queued))
	require.Equal(t, "superseded", queued)
	reopen := boardStatusRequest{TargetStatus: "active", ExpectedRevision: 2, OperationID: "reopen"}
	_, err = store.commitBoardStatus(ctx, "ticket", binding.OwnerID, reopen)
	require.Equal(t, "conflict", errorCode(err))

	oldStop, err := store.claimStop(ctx, binding.ID)
	require.NoError(t, err)
	oldStop.Status = "observed"
	archived, _, err := store.bindingSnapshot(ctx, binding.ID)
	require.NoError(t, err)
	require.NoError(t, store.finishStop(ctx, binding.ID, oldStop))
	store.finishArchive(ctx, archived, "offline")
	_, err = store.commitBoardStatus(ctx, "ticket", binding.OwnerID, reopen)
	require.NoError(t, err)
	_, err = store.commitBoardStatus(ctx, "ticket", binding.OwnerID, boardStatusRequest{TargetStatus: "canceled", ExpectedRevision: 3, OperationID: "second-terminal"})
	require.NoError(t, err)
	require.NoError(t, store.finishStop(ctx, binding.ID, oldStop))
	store.finishArchive(ctx, archived, "offline")
	current, _, err = store.bindingSnapshot(ctx, binding.ID)
	require.NoError(t, err)
	require.Equal(t, "requested", current.Stop.Status)
	require.NotEqual(t, receipt.EventID, current.Archive.OperationID)
	require.Equal(t, 4, current.Archive.ExpectedRevision)
	replay, err := store.commitBoardStatus(ctx, "ticket", binding.OwnerID, finish)
	require.NoError(t, err)
	require.JSONEq(t, string(first), string(replay))
	valid, err := store.stopTargetCurrent(ctx, binding, oldStop)
	require.NoError(t, err)
	require.False(t, valid)
}
