package service

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
)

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
			require.ErrorIs(t, svc.publishCoverageGap(active, reason), flushErr)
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
			require.NoError(t, svc.publishCoverageGap(active, reason))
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
