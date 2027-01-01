package componentintegration_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestCommittedSessionNameRetainsBroadcastIdentity(t *testing.T) {
	for _, authority := range []string{"sqlite", "file"} {
		t.Run(authority, func(t *testing.T) {
			meta, err := backend.Open(t.TempDir(), metastore.Config{Backend: authority}, false)
			require.NoError(t, err)
			defer meta.Close()
			history, err := eventfile.Open(t.TempDir(), false)
			require.NoError(t, err)
			defer history.Close()
			svc := service.NewWithOptions(
				meta, history, runtime.NewCoreRegistry(nil),
				service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
			)
			defer func() { require.NoError(t, svc.Shutdown(context.Background())) }()
			named := resource.SessionRef{Namespace: "one", Name: "demo"}
			candidate := resource.Session{
				Metadata: resource.Metadata{Namespace: named.Namespace, Name: named.Name},
				Spec:     resource.SessionSpec{RuntimeRef: "unstarted"},
				Status:   resource.SessionStatus{SessionID: uuid.NewString(), NativeID: "original", State: "offline"},
			}
			saved, err := meta.CreateSession(candidate)
			require.NoError(t, err)
			broadcast, err := svc.EventBroadcast(named)
			require.NoError(t, err)
			subscription, err := svc.SubscribeEvents(named)
			require.NoError(t, err)
			defer subscription.Close()
			require.ErrorIs(t, meta.DeleteSession(named, saved.Metadata.ResourceVersion), runtime.ErrFailedPrecondition)
			candidate.Status.SessionID, candidate.Status.NativeID = uuid.NewString(), "replacement"
			_, err = meta.CreateSession(candidate)
			require.ErrorIs(t, err, store.ErrConflict)
			byID, err := svc.EventBroadcast(resource.SessionRef{SessionID: saved.Status.SessionID})
			require.NoError(t, err)
			require.Same(t, broadcast, byID)
			fact, err := events.NewEvent(events.EventBase{EventID: uuid.NewString(), Namespace: named.Namespace, SessionName: named.Name, SessionID: saved.Status.SessionID, Time: time.Now().UTC()}, events.SessionError{Message: "offline realtime probe"}, events.Source{})
			require.NoError(t, err)
			require.NoError(t, byID.Publish(fact))
			select {
			case got := <-subscription.Events():
				require.Equal(t, fact.EventID, got.EventID)
			default:
				t.Fatal("synchronous publish did not admit its own event")
			}
		})
	}
}
