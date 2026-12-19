package service

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/store"
)

type stateConflictStore struct {
	metastore.MetaStore
	read   func(resource.SessionRef) (resource.Session, error)
	update func(resource.Session) (resource.Session, error)
}

func (s *stateConflictStore) GetSession(ref resource.SessionRef) (resource.Session, error) {
	return s.read(ref)
}

func (s *stateConflictStore) UpdateSession(session resource.Session) (resource.Session, error) {
	return s.update(session)
}

func TestStateObservationConflictRechecksSourceBeforeRetry(t *testing.T) {
	ref := resource.SessionRef{Namespace: "one", Name: "demo", SessionID: "native-1"}
	snapshot := resource.Session{
		Metadata: resource.Metadata{Namespace: ref.Namespace, Name: ref.Name, UID: "uid-1", ResourceVersion: "first"},
		Status:   resource.SessionStatus{SessionID: ref.SessionID, State: events.Unknown, AppliedGeneration: 1},
	}
	originalSource := events.NewSource()
	currentSource := originalSource
	var readVersions, checkedVersions []string
	var writes []resource.Session
	meta := &stateConflictStore{
		read: func(request resource.SessionRef) (resource.Session, error) {
			require.Equal(t, resource.SessionRef{SessionID: ref.SessionID}, request)
			readVersions = append(readVersions, snapshot.Metadata.ResourceVersion)
			return snapshot, nil
		},
		update: func(session resource.Session) (resource.Session, error) {
			writes = append(writes, session)
			if len(writes) > 1 {
				return session, nil
			}
			snapshot.Metadata.ResourceVersion = "second"
			currentSource = events.NewSource()
			return resource.Session{}, store.ErrConflict
		},
	}
	handler := &stateHandler{
		meta: meta,
		uid:  snapshot.Metadata.UID,
		ref:  ref,
		stop: make(chan struct{}),
		current: func(session resource.Session, source events.Source) bool {
			require.Equal(t, originalSource, source)
			checkedVersions = append(checkedVersions, session.Metadata.ResourceVersion)
			return currentSource.SameRun(source)
		},
	}

	require.NoError(t, handler.update(stateObservation{source: originalSource, state: events.Running}))
	require.Equal(t, []string{"first", "second"}, readVersions)
	require.Equal(t, readVersions, checkedVersions)
	require.Len(t, writes, 1)
	require.Equal(t, "first", writes[0].Metadata.ResourceVersion)
	require.Equal(t, events.Running, writes[0].Status.State)
}

func TestStateProjectionLateSourceCannotDisplacePendingIdle(t *testing.T) {
	svc, _, lane, original := exitFixture(t, &exitFixtureDriver{})
	ref := resource.SessionRef{SessionID: original.SessionID}
	_, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	entered := make(chan struct{})
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	blockFirstRead := sync.OnceFunc(func() {
		close(entered)
		<-release
	})
	projection := svc.broadcasts[ref.SessionID].projection
	projection.meta = &stateConflictStore{
		read: func(ref resource.SessionRef) (resource.Session, error) {
			blockFirstRead()
			return svc.meta.GetSession(ref)
		},
		update: func(session resource.Session) (resource.Session, error) {
			if session.Status.State != events.Idle {
				t.Errorf("obsolete state reached metadata write: %s", session.Status.State)
			}
			return svc.meta.UpdateSession(session)
		},
	}
	publish := func(source events.Source, state events.SessionState) {
		t.Helper()
		event, err := events.NewEvent(events.EventBase{
			EventID: uuid.NewString(), Namespace: lane.session.Metadata.Namespace, SessionName: lane.session.Metadata.Name,
			SessionID: ref.SessionID, Time: time.Now(),
		}, events.StateUpdate{State: state}, source)
		require.NoError(t, err)
		require.NoError(t, svc.publish(lane.session, event))
	}
	publish(original.Source, events.Running)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("projection did not start")
	}
	replacement := events.NewSource()
	svc.mu.Lock()
	lane.source = replacement
	svc.mu.Unlock()
	publish(replacement, events.Running)
	publish(replacement, events.Idle)
	publish(original.Source, events.Running)
	unblock()
	require.Eventually(t, projection.idle, time.Second, time.Millisecond)
	saved, err := svc.meta.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.Idle, saved.Status.State)
}
