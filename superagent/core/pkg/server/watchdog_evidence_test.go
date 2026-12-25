package server

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWatchdogDeliveryAgeAndOrder(t *testing.T) {
	s, _ := startCoreResourceFixture(t)
	cutoff := time.Date(2026, 1, 15, 9, 0, 0, 1, time.UTC)
	_, err := s.store.database().ExecContext(t.Context(), `INSERT INTO work_items(type,title,workspace,status,revision,created_at,updated_at,creation_key) VALUES('issue','Issue','','active',1,'now','now','watchdog')`)
	require.NoError(t, err)
	for i, row := range []struct{ id, at string }{
		{"after", "2026-01-15T09:00:00.000000002Z"},
		{"cutoff", "2026-01-15T09:00:00.000000001Z"},
		{"b", "2026-01-15T09:00:00Z"},
		{"a", "2026-01-15T10:00:00.000+01:00"},
	} {
		_, err := s.store.database().ExecContext(t.Context(), `INSERT INTO work_items(type,parent_id,title,workspace,status,revision,created_at,updated_at,creation_key) VALUES('ticket','mass-i1','','','active',1,?1,?1,?2)`, row.at, row.id)
		require.NoError(t, err)
		_, err = s.store.database().ExecContext(t.Context(), `INSERT INTO session_bindings(id,role,owner_id,generation,created_at,token,spec,state,body)
 VALUES(?1,'ticket','mass-i1-t'||?2,1,'now',?1,'{}','ready',json_object('sessionId',?1,'sessionUid',?1))`, row.id, i+2)
		require.NoError(t, err)
		_, err = s.store.database().ExecContext(t.Context(), `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,created_at,delivery_status,attempts)
 VALUES('dispatch-'||?1,'ticket_session_started','issue','mass-i1','ticket','mass-i1-t'||?2,1,'now','sent',json_array(json_object('bindingId',?1)))`, row.id, i+2)
		require.NoError(t, err)
		_, err = s.store.database().ExecContext(t.Context(), `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,internal_info,created_at,delivery_status,sent_at)
 VALUES(?1,'ticket_reply','ticket','mass-i1-t'||?3,'issue','mass-i1',1,json_object('sessionBindingId',?1,'dispatchEventId','dispatch-'||?1),?2,'sent',?2)`, row.id, row.at, i+2)
		require.NoError(t, err)
	}
	deliveries, err := s.store.watchdogDeliveries(t.Context(), cutoff)
	require.NoError(t, err)
	var ids []string
	for _, delivery := range deliveries {
		ids = append(ids, delivery.EventID)
	}
	require.Equal(t, []string{"a", "b", "cutoff"}, ids)
	_, err = s.store.database().ExecContext(t.Context(), `UPDATE work_items SET status='blocked' WHERE type='issue' AND id='mass-i1'`)
	require.NoError(t, err)
	blocked, err := s.store.watchdogDeliveries(t.Context(), cutoff)
	require.NoError(t, err)
	require.Equal(t, deliveries, blocked)

	_, err = s.store.database().ExecContext(t.Context(), `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,created_at,delivery_status)
 VALUES('new-work','ticket_session_update','issue','mass-i1','ticket','mass-i1-t5',1,'now','pending'),
 ('extra','context_supplement','issue','mass-i1','ticket','mass-i1-t4',1,'now','pending')`)
	require.NoError(t, err)
	selected, err := s.collectWatchdogEvidence(t.Context(), cutoff.Add(watchdogReplyAge))
	require.NoError(t, err)
	require.NotNil(t, selected)
	require.Equal(t, "b", selected.Delivery.EventID)
	_, err = s.store.database().ExecContext(t.Context(), `UPDATE internal_events SET delivery_status='sent' WHERE event_id='new-work'`)
	require.NoError(t, err)
	selected, err = s.collectWatchdogEvidence(t.Context(), cutoff.Add(watchdogReplyAge))
	require.NoError(t, err)
	require.NotNil(t, selected)
	require.Equal(t, "b", selected.Delivery.EventID)
}
