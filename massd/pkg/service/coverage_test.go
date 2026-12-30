package service

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

func TestUnexpectedEOFCommitsGapAfterFullLane(t *testing.T) {
	driver := &chatTestDriver{pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)}}
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	var blockFirst sync.Once
	svc, ctx := newProcessService(t, driver, func(history EventStore) EventStore {
		return retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
			blockFirst.Do(func() {
				close(entered)
				<-release
			})
			return history.Append(id, batch)
		}}
	})
	t.Cleanup(unblock)
	session, err := svc.CreateSession(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "full"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: session.Status.SessionID}
	svc.mu.Lock()
	active := svc.runs["agent"].lanes[ref.SessionID]
	svc.mu.Unlock()
	var expected []string
	for index := range queueCapacity + 1 {
		event := acceptedExitFact(t, ref.SessionID, session.Metadata.Name, active.source)
		expected = append(expected, event.EventID)
		svc.mu.Lock()
		accepted := active.offer(delivery{item: events.StreamItem{Event: event}, business: true})
		svc.mu.Unlock()
		require.True(t, accepted)
		if index == 0 {
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("first append did not block")
			}
		}
	}
	queued, _ := active.queue.depth()
	require.Equal(t, queueCapacity, queued)
	driver.pipe.End(nil)
	select {
	case <-active.binding.readerDone:
	case <-ctx.Done():
		t.Fatal("the stream reader did not retain the EOF gap ahead of closure")
	}
	unblock()
	var page store.HistoryPage
	require.Eventually(t, func() bool {
		page, err = svc.ListHistoryEvents(ref, store.HistoryQuery{Limit: queueCapacity + 2})
		return err == nil && len(page.Events) == queueCapacity+2
	}, 3*time.Second, 10*time.Millisecond)
	for index, id := range expected {
		require.Equal(t, id, page.Events[index].EventID)
	}
	gap := page.Events[len(expected)]
	require.Equal(t, events.HistoryCoverage{Status: agent.HistoryCoverageGap, Reason: "observation_interrupted"}, gap.Payload())
	position, err := svc.history.CommittedPosition(ref.SessionID, gap.EventID)
	require.NoError(t, err)
	require.EqualValues(t, queueCapacity+2, position)
}

func TestHistoryCoverageGapPublishesOnlyAfterCommit(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		t.Run(backendName, func(t *testing.T) {
			dir := t.TempDir()
			meta, err := backend.Open(dir, metastore.Config{Backend: backendName}, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, meta.Close()) })
			history, err := eventfile.Open(dir, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, history.Close()) })
			session, err := meta.CreateSession(resource.Session{
				Metadata: resource.Metadata{Namespace: "demo", Name: "review"},
				Spec:     resource.SessionSpec{RuntimeRef: "agent"},
				Status:   resource.SessionStatus{SessionID: dialogueCrashID, NativeID: "native", State: "offline"},
				Recovery: resource.SessionRecovery{RuntimeUID: uuid.NewString()},
			})
			require.NoError(t, err)
			active := &lane{session: session, source: events.NewSource()}
			flushErr := errors.New("coverage write not durably acknowledged")
			reject := true
			var attempted events.SessionEvent
			wrapped := retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
				if batch[0].Type() == events.HistoryCoverageType {
					attempted = batch[0]
					if reject {
						return nil, flushErr
					}
				}
				return history.Append(id, batch)
			}}
			svc := NewWithOptions(meta, wrapped, nil, Options{})
			t.Cleanup(func() { require.NoError(t, svc.Shutdown(t.Context())) })
			fact, err := events.NewEvent(dialogueBase(session, uuid.NewString(), "first"), events.AgentMessage{
				MessageID: "first", Content: []events.ContentBlock{events.Text("existing output")},
			}, active.source)
			require.NoError(t, err)
			require.NoError(t, svc.commitHistory(fact))
			ref := resource.SessionRef{SessionID: session.Status.SessionID}
			watch, err := svc.SubscribeEvents(ref)
			require.NoError(t, err)
			defer watch.Close()

			const reason = "delivery_boundary_unverified"
			gap, err := coverageGap(active, reason)
			require.NoError(t, err)
			require.ErrorIs(t, svc.commitHistory(gap), flushErr)
			require.NotEmpty(t, attempted.EventID)
			require.Empty(t, watch.Events())
			_, tail, err := history.CommittedBounds(ref.SessionID, "")
			require.NoError(t, err)
			require.EqualValues(t, 1, tail)
			preserved, err := history.ReadCommitted(ref.SessionID, tail)
			require.NoError(t, err)
			require.Equal(t, fact.EventID, preserved.EventID)
			current, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Nil(t, current.Recovery.Anchor)

			reject = false
			require.NoError(t, svc.commitHistory(gap))
			require.NoError(t, svc.publish(session, gap))
			select {
			case event := <-watch.Events():
				require.Equal(t, attempted.EventID, event.EventID)
				require.Equal(t, events.HistoryCoverage{Status: agent.HistoryCoverageGap, Reason: reason}, event.Payload())
				position, err := history.CommittedPosition(ref.SessionID, event.EventID)
				require.NoError(t, err)
				require.EqualValues(t, 2, position)
			default:
				t.Fatal("committed coverage gap was not published")
			}
		})
	}
}
