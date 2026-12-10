package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestHistoryBatchOrdersPublicationAndReconcilesOriginalIDs(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		name := "successful"
		if unknown {
			name = "unknown with durable prefix"
		}
		t.Run(name, func(t *testing.T) {
			path := t.TempDir()
			history, err := eventfile.Open(path, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, history.Close()) })
			src := events.NewSource().WithWork("work")
			build := func(item string, p events.Payload) events.SessionEvent {
				e, err := events.NewEvent(events.EventBase{SessionID: "native", Namespace: "default", SessionName: "demo", EventID: uuid.NewString(), ItemID: item, Time: time.Now()}, p, src)
				require.NoError(t, err)
				return e
			}
			preview := func(id string) events.SessionEvent {
				return build(id, events.MessageChunk{MessageID: id, Content: []events.ContentBlock{events.Text("preview")}})
			}
			fact := func(id string) events.SessionEvent {
				return build(id, events.AgentMessage{MessageID: id, Content: []events.ContentBlock{events.Text("complete")}})
			}
			lead, a, middle, b, c := preview("a"), fact("a"), preview("b"), fact("b"), fact("c")
			calls := make(chan []events.SessionEvent, 4)
			unblock := make(chan struct{})
			attempt := 0
			wrapper := retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
				attempt++
				calls <- slices.Clone(batch)
				if attempt == 1 {
					select {
					case <-unblock:
					case <-t.Context().Done():
						return nil, t.Context().Err()
					}
					if unknown {
						if _, err := history.Append(id, batch[:1]); err != nil {
							return nil, err
						}
						return nil, errors.New("append outcome unknown")
					}
				}
				return history.Append(id, batch)
			}}
			svc := NewWithOptions(nil, wrapper, nil, Options{})
			t.Cleanup(func() { require.NoError(t, svc.Shutdown(context.Background())) })
			l := &lane{session: resource.Session{Metadata: resource.Metadata{Namespace: "default", Name: "demo"}, Status: resource.SessionStatus{SessionID: "native"}}, source: src, queue: make(chan delivery, laneRetentionCapacity), done: make(chan struct{})}
			run := &runBinding{}
			svc.mu.Lock()
			owned, err := svc.sessionBroadcastLocked(l.session)
			svc.mu.Unlock()
			require.NoError(t, err)
			sub, err := owned.broadcast.Subscribe()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sub.Close()) })
			push := func(e events.SessionEvent) { l.queue <- delivery{item: events.StreamItem{Event: e}} }
			for _, e := range []events.SessionEvent{lead, a, middle, b} {
				push(e)
			}
			barrier := make(chan struct{})
			l.queue <- delivery{barrier: barrier}
			push(c)
			close(l.queue)
			go svc.process(t.Context(), run, l)
			require.Equal(t, []events.SessionEvent{a, b}, awaitBatch(t, calls))
			require.Equal(t, lead.EventID, awaitBatch(t, sub.Events()).EventID)
			require.Empty(t, sub.Events(), "later preview may not overtake an uncommitted fact")
			svc.mu.Lock()
			queued := l.queuedDelivery()
			svc.mu.Unlock()
			require.Equal(t, 4, queued, "followers and the barrier still occupy queue slots")
			close(unblock)
			if unknown {
				require.Eventually(t, func() bool { svc.mu.Lock(); defer svc.mu.Unlock(); return l.commitErr != nil }, time.Second, time.Millisecond)
				require.Empty(t, sub.Events(), "an unknown append must not publish any part of the new batch")
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				require.NoError(t, svc.retryLaneHistory(ctx, l))
				cancel()
				require.Equal(t, []events.SessionEvent{a, b}, awaitBatch(t, calls))
			}
			for _, want := range []events.SessionEvent{a, middle, b} {
				e := awaitBatch(t, sub.Events())
				require.Equal(t, want.EventID, e.EventID)
			}
			awaitBatch(t, barrier)
			require.Equal(t, []events.SessionEvent{c}, awaitBatch(t, calls))
			require.Equal(t, c.EventID, awaitBatch(t, sub.Events()).EventID)
			awaitBatch(t, l.done)
			page, err := history.ListHistory("native", store.HistoryQuery{})
			require.NoError(t, err)
			require.Len(t, page.Events, 3)
			for i, e := range []events.SessionEvent{a, b, c} {
				require.Equal(t, e.EventID, page.Events[i].EventID)
			}
			require.Equal(t, c.EventID, *page.SyncedEventID)
			require.NoError(t, history.Close())
			reopened, err := eventfile.Open(path, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			pageAfterReopen, err := reopened.ListHistory("native", store.HistoryQuery{})
			require.NoError(t, err)
			require.Equal(t, page, pageAfterReopen)
		})
	}
}

func awaitBatch[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("waiting for history batch did not settle")
		var v T
		return v
	}
}
