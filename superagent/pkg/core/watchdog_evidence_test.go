package core

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWatchdogDeliveryAgeAndOrder(t *testing.T) {
	s, _ := startCoreResourceFixture(t)
	cutoff := time.Date(2026, 1, 15, 9, 0, 0, 1, time.UTC)
	for _, row := range []struct{ id, at string }{
		{"after", "2026-01-15T09:00:00.000000002Z"},
		{"cutoff", "2026-01-15T09:00:00.000000001Z"},
		{"b", "2026-01-15T09:00:00Z"},
		{"a", "2026-01-15T10:00:00.000+01:00"},
	} {
		_, err := s.store.db.ExecContext(t.Context(), `INSERT INTO internal_events(event_id,kind,sender_kind,sender_id,receiver_kind,receiver_id,requires_delivery,refs,created_at,delivery_status,sent_at)
 VALUES(?1,'report_submitted','ticket','ticket','issue','issue',1,
 json_array(json_object('kind','report','id',?1,'ticket_id','ticket','goal_revision',1)),?2,'sent',?2)`, row.id, row.at)
		require.NoError(t, err)
	}
	deliveries, err := s.store.watchdogDeliveries(t.Context(), cutoff)
	require.NoError(t, err)
	var ids []string
	for _, delivery := range deliveries {
		ids = append(ids, delivery.ReportID)
	}
	require.Equal(t, []string{"a", "b", "cutoff"}, ids)
}
