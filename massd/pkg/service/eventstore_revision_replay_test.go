package service

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestServiceEventStoreRevisionReplay(t *testing.T) {
	const session = "service-revision-replay"
	const native = "native-revision-replay"
	dir := t.TempDir()
	history, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	defer history.Close()
	svc := NewWithOptions(nil, history, nil, Options{})
	defer svc.Shutdown(context.Background())
	l := &lane{
		session: resource.Session{
			Metadata: resource.Metadata{Namespace: "default", Name: "revision"},
			Spec:     resource.SessionSpec{RuntimeRef: "agent"},
			Status:   resource.SessionStatus{SessionID: session, NativeID: native},
		},
		source: events.NewSource(),
		queue:  newDeliveryQueue(laneRetentionCapacity),
		done:   make(chan struct{}),
	}
	svc.mu.Lock()
	owned, err := svc.sessionBroadcastLocked(l.session)
	svc.mu.Unlock()
	require.NoError(t, err)
	sub, err := owned.broadcast.Subscribe()
	require.NoError(t, err)
	defer sub.Close()

	fact := func(item string, timestamp int64) events.SessionEvent {
		e, err := events.NewEvent(events.EventBase{
			EventID: uuid.NewString(), Namespace: "default", SessionName: "revision", SessionID: native,
			Time: time.Unix(timestamp, 0).UTC(), ItemID: item,
		}, events.AgentMessage{MessageID: item, Content: []events.ContentBlock{events.Text("revision")}}, l.source)
		require.NoError(t, err)
		return e
	}
	first, second, revision := fact("a", 2), fact("b", 3), fact("a", 1)
	push := func(batch ...events.SessionEvent) {
		for _, e := range batch {
			l.queue.push(svc.admitDeliveryLocked(l, events.StreamItem{Event: e}))
		}
	}
	push(first, first, second)
	l.queue.push(delivery{barrier: make(chan struct{})})
	push(revision, first, second)
	l.queue.close()
	go svc.process(t.Context(), &runBinding{}, l)
	awaitBatch(t, l.done)
	require.NoError(t, l.err)
	var delivered []string
	for len(sub.Events()) > 0 {
		id := awaitBatch(t, sub.Events()).EventID
		require.NotContains(t, delivered, id, "duplicate live delivery %s", id)
		delivered = append(delivered, id)
	}
	require.Equal(t, []string{first.EventID, second.EventID, revision.EventID}, delivered)

	checkSnapshot := func(st *eventfile.Store) {
		t.Helper()
		require.Eventually(t, func() bool {
			got, err := st.GetSyncProgress(session)
			return err == nil && got != nil && *got == revision.EventID
		}, 5*time.Second, 5*time.Millisecond)
		page, err := st.ListHistory(session, store.HistoryQuery{})
		require.NoError(t, err)
		require.Len(t, page.Events, 2)
		require.Equal(t, revision.EventID, page.Events[0].EventID)
		require.Equal(t, second.EventID, page.Events[1].EventID)
		for _, event := range page.Events {
			require.Equal(t, &events.AgentOrigin{RuntimeName: "agent", SessionID: native}, event.Agent)
		}
		require.Equal(t, &revision.EventID, page.SyncedEventID)
	}
	require.NoError(t, history.FlushHistory(session))
	checkSnapshot(history)
	require.NoError(t, history.Close())
	reopened, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	defer reopened.Close()
	checkSnapshot(reopened)
}
