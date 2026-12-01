package file

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestHistorySnapshotCapacityAndAppend(t *testing.T) {
	st, err := Open(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })

	event := func(session, text string) events.SessionEvent {
		e, err := events.NewEvent(events.EventBase{
			EventID: uuid.NewString(), Namespace: "default", SessionName: session,
			SessionID: session, Time: time.Now().UTC(), ItemID: "message",
		}, events.AgentMessage{MessageID: "message", Content: []events.ContentBlock{events.Text(text)}}, events.NewSource())
		require.NoError(t, err)
		return e
	}
	one, two, three := event("export", "one"), event("export", "two"), event("export", "three")
	_, err = st.Append("export", []events.SessionEvent{one, two, three})
	require.NoError(t, err)
	q := store.HistoryQuery{Limit: 2}
	snap, err := st.readHistory("export", q, 2, maxHistoryBytes)
	require.NoError(t, err)
	require.Len(t, snap.payloads, 2)

	// The raw page is still waiting to be decoded. Writers can commit and the
	// original page will retain the cursor and progress of its own snapshot.
	other := event("other", "independent append")
	progress, err := st.Append("other", []events.SessionEvent{other})
	require.NoError(t, err)
	require.Equal(t, &other.EventID, progress)
	four := event("export", "four")
	_, err = st.Append("export", []events.SessionEvent{four})
	require.NoError(t, err)
	pageBytes := int64(len(snap.payloads[0]) + len(snap.payloads[1]))
	page, err := snap.decode()
	require.NoError(t, err)
	require.Equal(t, one.EventID, page.Events[0].EventID)
	require.Equal(t, two.EventID, page.Events[1].EventID)
	require.Equal(t, &three.EventID, page.SyncedEventID)
	require.NotEmpty(t, page.Next)

	_, err = st.readHistory("export", q, 2, pageBytes)
	require.NoError(t, err)
	for _, tc := range []struct {
		name  string
		rows  int
		bytes int64
	}{
		{"row capacity", 1, pageBytes},
		{"byte capacity", 2, pageBytes - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rejected, err := st.readHistory("export", q, tc.rows, tc.bytes)
			var op *runtime.OperationError
			require.ErrorAs(t, err, &op)
			require.Equal(t, "resource_exhausted", op.Code)
			require.Equal(t, "history_page_capacity", op.Reason)
			require.Empty(t, rejected.payloads)
			require.Empty(t, rejected.next)
		})
	}

	// Even an event larger than the byte budget can be exported on its own.
	tail, err := st.readHistory("export", store.HistoryQuery{After: page.Next, Limit: 1}, 1, 1)
	require.NoError(t, err)
	retry, err := tail.decode()
	require.NoError(t, err)
	require.Len(t, retry.Events, 1)
	require.Equal(t, three.EventID, retry.Events[0].EventID)
	require.NotEmpty(t, retry.Next)

	// A large requested limit with only one matching event still fits.
	last, err := st.readHistory("export", store.HistoryQuery{After: retry.Next, Limit: 100}, 1, 1)
	require.NoError(t, err)
	end, err := last.decode()
	require.NoError(t, err)
	require.Len(t, end.Events, 1)
	require.Equal(t, four.EventID, end.Events[0].EventID)
	require.Equal(t, &four.EventID, end.SyncedEventID)
	require.Empty(t, end.Next)

	progress, err = st.Append("other", []events.SessionEvent{event("other", "after capacity error")})
	require.NoError(t, err)
	require.NotNil(t, progress)
}
