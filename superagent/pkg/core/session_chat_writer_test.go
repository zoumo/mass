package core

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSessionChatWriterRelease(t *testing.T) {
	for _, tc := range chatControls {
		t.Run(tc.method, func(t *testing.T) {
			s, peer := newChatHandoff(t, tc.method, tc.method == "session/resume")
			ctx := t.Context()
			b, err := s.store.readyTicketBinding(ctx, "old")
			require.NoError(t, err)
			_, err = s.store.db.ExecContext(ctx, `UPDATE tickets SET body=json_set(body,'$.status','active');
 INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES('work','ticket_session_started','issue','mass-i1','ticket','mass-i1-t1','now',1,'sent',
 '[{"id":"first","bindingId":"old","sessionId":"native","sessionUid":"uid","outcome":"delivered"}]')`)
			require.NoError(t, err)
			b.WorkObservation = &WorkObservation{
				SessionBindingID: b.ID, Generation: b.Generation, SessionID: b.SessionID, SessionUID: b.SessionUID,
				WorkEventID: "work", ExecutionEventID: "work", AttemptID: "first", ReplyState: "received",
				State: "ended", Continuous: true, End: &WorkEnd{EventID: "idle"},
			}
			tx, err := s.store.db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			require.NoError(t, saveBindingBody(ctx, tx, b))
			require.NoError(t, tx.Commit())
			require.True(t, s.store.writerReleased(ctx, b))
			done := make(chan int, 1)
			go func() { done <- chatControl(t, s, b.ID, tc.body) }()
			select {
			case <-peer.paused:
			case <-time.After(3 * time.Second):
				t.Fatal("control did not reach MASS")
			}
			allowed := tc.method == "session/cancel"
			during := s.store.writerReleased(ctx, b)
			close(peer.resume)
			require.Equal(t, http.StatusOK, <-done)
			require.Equal(t, allowed, during, "before the receipt")
			saved, err := s.store.readyTicketBinding(ctx, b.ID)
			require.NoError(t, err)
			require.Equal(t, allowed, s.store.writerReleased(ctx, saved), "after the receipt")

			// A subsequent independent request can supply a new continuous end.
			_, err = s.store.db.ExecContext(ctx, `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status,attempts)
 VALUES('update','ticket_session_update','issue','mass-i1','ticket','mass-i1-t1','now',1,'dispatching',
 '[{"id":"fresh","bindingId":"old","sessionId":"native","sessionUid":"uid"}]')`)
			require.NoError(t, err)
			watch := &ticketWatch{evidence: WorkObservation{
				SessionBindingID: b.ID, Generation: b.Generation, SessionID: b.SessionID, SessionUID: b.SessionUID,
				ExecutionEventID: "update", AttemptID: "fresh", State: "observing", Continuous: true,
			}}
			batch := internalEventBatch{items: []internalEvent{{ID: "update"}}}
			require.NoError(t, s.store.finishInternalBatch(ctx, batch, Attempt{ID: "fresh", Status: "delivered"}, watch))
			watch.evidence.State, watch.evidence.End = "ended", &WorkEnd{EventID: "new-idle"}
			require.NoError(t, s.store.recordTicketObservation(ctx, b, watch.evidence))
			saved, err = s.store.readyTicketBinding(ctx, b.ID)
			require.NoError(t, err)
			require.True(t, s.store.writerReleased(ctx, saved))
		})
	}
}

func TestTicketWriterReleaseWithConcurrentAnswer(t *testing.T) {
	for _, first := range []string{"answer", "dispatch"} {
		t.Run(first, func(t *testing.T) {
			s, peer := newChatHandoff(t, "session/answer", false)
			ctx := t.Context()
			b, err := s.store.readyTicketBinding(ctx, "old")
			require.NoError(t, err)
			_, err = s.store.db.ExecContext(ctx, `UPDATE tickets SET body=json_set(body,'$.status','active');
 INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,created_at,requires_delivery,delivery_status)
 VALUES('work','ticket_session_started','issue','mass-i1','ticket','mass-i1-t1','now',1,'pending')`)
			require.NoError(t, err)
			batch := internalEventBatch{items: []internalEvent{{ID: "work", Kind: "ticket_session_started", Recipient: eventIdentity{Kind: "ticket", TicketID: b.OwnerID}, deliveryStatus: "pending", attempts: "[]"}}}
			if first == "dispatch" {
				require.NoError(t, s.store.admitInternalBatch(ctx, b, batch, "attempt"))
			}
			done := make(chan int, 1)
			go func() {
				done <- chatControl(t, s, b.ID, `{"action":"answer","interaction":"permission","answer":true}`)
			}()
			select {
			case <-peer.paused:
			case <-time.After(3 * time.Second):
				t.Fatal("answer did not reach MASS")
			}
			if first == "answer" {
				require.NoError(t, s.store.admitInternalBatch(ctx, b, batch, "attempt"))
			}
			watch := &ticketWatch{evidence: WorkObservation{
				SessionBindingID: b.ID, Generation: b.Generation, SessionID: b.SessionID, SessionUID: b.SessionUID,
				ExecutionEventID: "work", AttemptID: "attempt", State: "observing", Continuous: true,
			}}
			require.NoError(t, s.store.finishInternalBatch(ctx, batch, Attempt{ID: "attempt", Status: "delivered"}, watch))
			close(peer.resume)
			require.Equal(t, http.StatusOK, <-done)
			watch.evidence.State, watch.evidence.End = "ended", &WorkEnd{EventID: "late-idle"}
			require.NoError(t, s.store.recordTicketObservation(ctx, b, watch.evidence))
			saved, err := s.store.readyTicketBinding(ctx, b.ID)
			require.NoError(t, err)
			require.Equal(t, "ended", saved.WorkObservation.State)
			require.False(t, s.store.writerReleased(ctx, saved))
		})
	}
}
