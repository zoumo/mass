package server

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func TestInternalEventMixed200k(t *testing.T) {
	ctx := t.Context()
	s, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	var b sessionpkg.SessionBinding
	tx, err := s.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	require.NoError(t, readJSON(ctx, tx, "SELECT body FROM session_bindings WHERE role='router'", &b))
	b.State, b.SessionID, b.SessionUID = "ready", "r", "r"
	require.NoError(t, saveBinding(ctx, tx, b))
	// Same timestamp throughout. Every 1000th row exercises the participant,
	// including overlap on both sides. Most records belong to unrelated owners.
	_, err = tx.ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<200000)
 INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,internal_info)
 SELECT 'evt-'||i,CASE WHEN i%2000=0 THEN 'routed_message' WHEN i%1000=0 THEN 'route_request'
 WHEN i%3=0 THEN 'ticket_created' ELSE 'ticket_session_started' END,
 CASE WHEN i%2000=0 THEN 'router' ELSE 'issue' END,CASE WHEN i%2000=0 THEN 'router' ELSE 'i'||i END,
 CASE WHEN i%2000=1000 OR i%5000=0 THEN 'router' WHEN i%2000=0 THEN 'issue' ELSE 'ticket' END,
 CASE WHEN i%2000=1000 OR i%5000=0 THEN 'router' WHEN i%2000=0 THEN 'i'||i ELSE 't'||i END,
 '2026-12-16',i%3<>0 OR i%1000=0,CASE WHEN i%3=0 AND i%1000<>0 THEN NULL WHEN i%101=0 THEN 'pending' WHEN i%103=0 THEN 'dispatching' ELSE 'sent' END,
 '{"private":"diagnostic"}' FROM n`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	plan := func(query string, args ...any) string {
		rows, err := s.database().QueryContext(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		require.NoError(t, err)
		defer rows.Close()
		var result []string
		for rows.Next() {
			var id, parent, aux int
			var detail string
			require.NoError(t, rows.Scan(&id, &parent, &aux, &detail))
			result = append(result, detail)
		}
		require.NoError(t, rows.Err())
		details := strings.Join(result, "\n")
		t.Log(details)
		require.NotContains(t, details, "SCAN internal_events")
		return details
	}
	planText := plan(participantEventsSQL, "router", "router", 100001, 6)
	require.Contains(t, planText, "internal_events_sender (sender_kind=? AND sender_id=? AND seq<?)")
	require.Contains(t, planText, "internal_events_receiver (receiver_kind=? AND receiver_id=? AND seq<?)")
	activityPlan := plan(activityPage+"NULL"+activityFrom, sql.Named("issue", "i1"), sql.Named("view", ""), sql.Named("filter", "ticket"), sql.Named("event", ""), sql.Named("before", 100001), sql.Named("limit", 6))
	ticketPlan := plan("SELECT seq FROM internal_events WHERE seq<=?"+ticketEventPageSQL(" DESC"), 200000, sql.Named("ticket", "t1"), sql.Named("lower", 1), sql.Named("upper", 100000), sql.Named("limit", 6))
	for _, details := range []string{activityPlan, ticketPlan} {
		require.Contains(t, details, "internal_events_sender")
		require.Contains(t, details, "internal_events_receiver")
	}
	require.Contains(t, plan(eventCandidatesSQL, model.Now(), 0, reconciliationPageSize, 0, after(-stopReadbackDelay), allEventSequences), "internal_events_pending")
	var token string
	count := 0
	for {
		result, err := s.queryEvents(ctx, b, "", eventListArgs{Cursor: eventSelector(token), Limit: 5})
		require.NoError(t, err)
		page := result.(eventPage)
		require.Len(t, page.Events, 5)
		for _, raw := range page.Events {
			var row struct{ Seq int }
			require.NoError(t, json.Unmarshal(raw, &row))
			require.Equal(t, 200000-count*1000, row.Seq)
			require.NotContains(t, string(raw), "diagnostic")
			count++
		}
		if count == 5 {
			_, err = s.database().ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status)
 VALUES('new','route_request','core','core','router','router','2026-12-16',1,'pending')`)
			require.NoError(t, err)
		}
		token = page.NextCursor
		if token == "" {
			break
		}
	}
	require.Equal(t, 200, count)
	t.Logf("200000 mixed events, %d matching rows, %d pages", count, count/5)
}
