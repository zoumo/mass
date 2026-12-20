package service

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
)

// TestServiceEventStoreRevisionReplay exercises the service-owned persistence
// path through a real file EventStore, including live admission, projection,
// restart and replay deduplication.
func TestServiceEventStoreRevisionReplay(t *testing.T) {
	const session = "service-revision-replay"
	dir := t.TempDir()
	stores, err := massdtest.OpenFileStores(dir, false)
	require.NoError(t, err)

	first := serviceHistoryFact(t, session, 1)
	second := serviceHistoryFact(t, session, 2)
	live, err := stores.Events.AppendLive(session, []events.SessionEvent{first, second})
	require.NoError(t, err)
	require.Len(t, live, 2, "live stream duplicate")
	require.NoError(t, stores.Events.FlushHistory(session))
	awaitServiceProjection(t, stores.Events, session, second.EventID)
	page, err := stores.Events.ListHistory(session, store.HistoryQuery{})
	require.NoError(t, err)
	require.Len(t, page.Events, 2, "history duplicate")
	require.Equal(t, &second.EventID, page.SyncedEventID, "snapshot latest")
	require.NoError(t, stores.Close())

	reopened, err := massdtest.OpenFileStores(dir, false)
	require.NoError(t, err)
	defer reopened.Close()
	live, err = reopened.Events.AppendLive(session, []events.SessionEvent{second})
	require.NoError(t, err)
	require.Empty(t, live, "replay reapplied event")
	require.NoError(t, reopened.Events.FlushHistory(session))
	awaitServiceProjection(t, reopened.Events, session, second.EventID)
	page, err = reopened.Events.ListHistory(session, store.HistoryQuery{})
	require.NoError(t, err)
	require.Len(t, page.Events, 2, "restart history duplicate")
	require.Equal(t, second.EventID, page.Events[len(page.Events)-1].EventID, "restart latest regressed")
}

func serviceHistoryFact(t *testing.T, session string, revision uint64) events.SessionEvent {
	t.Helper()
	event, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), Namespace: "default", SessionName: "revision", SessionID: session,
		Time: time.Unix(int64(revision), 0).UTC(), ItemID: "item-" + string(rune('0'+revision)),
	}, events.AgentMessage{MessageID: "message", Content: []events.ContentBlock{events.Text("revision")}}, events.NewSource())
	require.NoError(t, err)
	return event
}

func awaitServiceProjection(t *testing.T, eventStore interface{ GetSyncProgress(string) (*string, error) }, session, eventID string) {
	t.Helper()
	require.Eventually(t, func() bool {
		got, err := eventStore.GetSyncProgress(session)
		return err == nil && got != nil && *got == eventID
	}, 5*time.Second, 5*time.Millisecond)
}
