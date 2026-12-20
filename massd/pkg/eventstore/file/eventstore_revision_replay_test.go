package file

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/store"
)

// TestEventStoreRevisionReplay exercises the public file Store across append,
// flush, reopen and replay boundaries in one deterministic scenario.
func TestEventStoreRevisionReplay(t *testing.T) {
	const session = "revision-replay"
	dir := t.TempDir()
	st, err := Open(dir, false)
	require.NoError(t, err)

	first := historyFact(t, session, 1, historyMessage())
	second := historyFact(t, session, 2, historyMessage())
	third := historyFact(t, session, 3, historyMessage())
	fourth := historyFact(t, session, 4, historyMessage())
	appendFacts(t, st, session, first)
	require.NoError(t, st.FlushHistory(session))
	awaitProjectedOrError(t, st, session, first.EventID, "lost flush")
	appendFacts(t, st, session, second)
	_, durable, err := st.CommittedBounds(session, "")
	require.NoError(t, err)
	require.EqualValues(t, uint64(2), durable, "lost flush")
	awaitProjectedOrError(t, st, session, second.EventID, "projection did not settle before close")
	require.NoError(t, st.Close())

	reopened, err := Open(dir, false)
	require.NoError(t, err)
	defer reopened.Close()
	appendFacts(t, reopened, session, second)
	require.NoError(t, reopened.FlushHistory(session))
	awaitProjectedOrError(t, reopened, session, second.EventID, "projection did not settle after replay")

	added, err := reopened.AppendLive(session, []events.SessionEvent{third, fourth})
	require.NoError(t, err)
	require.Len(t, added, 2, "duplicate replay")
	require.NoError(t, reopened.FlushHistory(session))
	awaitProjectionPosition(t, reopened, session, 4, "revision rollback")

	page := readHistoryPage(t, reopened, session, store.HistoryQuery{})
	require.Len(t, page.Events, 4, "duplicate replay")
	require.Equal(t, first.EventID, page.Events[0].EventID)
	require.Equal(t, second.EventID, page.Events[1].EventID, "projection ahead")
	require.Equal(t, third.EventID, page.Events[2].EventID)
	require.Equal(t, fourth.EventID, page.Events[3].EventID, "projection ahead")
	require.Equal(t, &fourth.EventID, page.SyncedEventID, "old state overwrite")

	_, end, err := reopened.CommittedBounds(session, "")
	require.NoError(t, err)
	require.EqualValues(t, uint64(4), end, "duplicate replay")
	got, err := reopened.ReadCommitted(session, 4)
	require.NoError(t, err)
	require.Equal(t, fourth.EventID, got.EventID, "old state overwrite")
}

func awaitProjectionPosition(t *testing.T, st *Store, session string, want uint64, message string) {
	t.Helper()
	require.Eventually(t, func() bool {
		tx, err := st.readProjection()
		if err != nil {
			return false
		}
		defer tx.Rollback()
		_, position, err := historyProgress(tx, session)
		return err == nil && position == want
	}, 5*time.Second, 5*time.Millisecond, message)
}

func awaitProjectedOrError(t *testing.T, st *Store, session, want, message string) {
	t.Helper()
	var projectionErr error
	require.Eventually(t, func() bool {
		got, err := st.GetSyncProgress(session)
		if err != nil {
			projectionErr = err
			return true
		}
		if got != nil && *got == want {
			return true
		}
		status, err := st.ProjectionStatus(session)
		if err != nil {
			projectionErr = err
			return true
		}
		if status.LastError != nil {
			projectionErr = status.LastError
			return true
		}
		return false
	}, 5*time.Second, 5*time.Millisecond, message)
	require.NoError(t, projectionErr, message)
}
