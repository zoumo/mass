package service

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
)

type eofObservationSession struct{ agent.Session }

func (eofObservationSession) Events() (agent.EventStream, error) { return eofObservationSession{}, nil }

func (eofObservationSession) Next(context.Context) (agent.Event, error) { return agent.Event{}, io.EOF }

func TestUnexpectedRelayEOFIsolatesOriginalSession(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	saved, err := st.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "failed"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent"},
		Status: resource.SessionStatus{
			SessionID: serviceTestSessionID("failed"), NativeID: "failed", State: events.Idle, AppliedGeneration: 1, RuntimeGeneration: 1,
		},
	})
	require.NoError(t, err)
	source := events.NewSource()
	relay, err := agentrelay.Start(t.Context(), agentrelay.Config{
		Session: eofObservationSession{}, Address: runtime.Address{Namespace: "one", SessionName: "failed"}, Source: source,
		ExpectedEOF: func() bool { return false }, Sink: func(context.Context, events.SessionEvent) error {
			t.Error("EOF must not synthesize an event")
			return nil
		},
	})
	require.NoError(t, err)
	l := &lane{source: source, session: saved, done: make(chan struct{})}
	sibling := &lane{}
	run := &runBinding{done: make(chan struct{}), lanes: map[string]*lane{saved.Status.SessionID: l, "healthy": sibling}}
	s := &Service{meta: st.Meta, runs: map[string]*runBinding{"agent": run}, sessionOps: map[string]*sessionOperation{}}

	<-relay.Done()
	l.binding = &sessionBinding{sessionID: saved.Status.SessionID}
	s.streamEnded(t.Context(), run, l.binding, relay.Err())
	require.Eventually(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return l.err != nil }, time.Second, time.Millisecond)
	require.Eventually(t, func() bool {
		current, readErr := s.GetSession(resource.SessionRef{SessionID: saved.Status.SessionID})
		return readErr == nil && current.Status.State == events.Unknown && current.Status.Reason == sessionObservationLost
	}, time.Second, time.Millisecond)
	handler := s.newStateHandler(saved, time.Second)
	defer func() { require.NoError(t, handler.Close()) }()
	require.NoError(t, handler.update(stateObservation{source: source, state: events.Idle}))
	current, err := s.GetSession(resource.SessionRef{SessionID: saved.Status.SessionID})
	require.NoError(t, err)
	require.Equal(t, events.Unknown, current.Status.State)
	s.mu.Lock()
	defer s.mu.Unlock()
	var operation *runtime.OperationError
	require.ErrorAs(t, l.err, &operation)
	require.Equal(t, "outcome_unknown", operation.Code)
	require.Equal(t, "session_observation_eof", operation.Reason)
	require.NoError(t, run.err)
	require.NoError(t, sibling.err)
}

func TestStateObservationIsBoundToItsOriginalSource(t *testing.T) {
	svc, _, lane, native := exitFixture(t, &exitFixtureDriver{})
	handler := svc.newStateHandler(lane.session, time.Second)
	t.Cleanup(func() { require.NoError(t, handler.Close()) })
	ref := resource.SessionRef{SessionID: native.SessionID}
	prior, err := svc.meta.GetSession(ref)
	require.NoError(t, err)
	previous := stateObservation{source: native.Source, state: events.Idle}
	replacement := events.NewSource()
	svc.mu.Lock()
	lane.source = replacement
	svc.mu.Unlock()

	require.NoError(t, handler.update(previous))
	saved, err := svc.meta.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, prior, saved, "foreign state persisted")
	require.NoError(t, handler.update(stateObservation{source: replacement, state: events.Idle}))
	saved, err = svc.meta.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.Idle, saved.Status.State)
}

func TestObservationLossCannotOverwriteCloseOrReplacement(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	saved, err := st.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent"},
		Status:   resource.SessionStatus{SessionID: serviceTestSessionID("original"), NativeID: "original", State: events.Idle, AppliedGeneration: 1},
	})
	require.NoError(t, err)
	source := events.NewSource()
	original := &lane{source: source, session: saved}
	run := &runBinding{lanes: map[string]*lane{saved.Status.SessionID: original}}
	svc := &Service{meta: st.Meta, runs: map[string]*runBinding{"agent": run}, sessionOps: map[string]*sessionOperation{}}
	for _, state := range []events.SessionState{"closing", "offline", events.Idle} {
		current, err := st.Meta.GetSession(resource.SessionRef{SessionID: saved.Status.SessionID})
		require.NoError(t, err)
		current.Status.State = state
		_, err = st.Meta.UpdateSession(current)
		require.NoError(t, err)
		if state == events.Idle {
			run.lanes[saved.Status.SessionID] = &lane{source: events.NewSource(), session: saved}
		}
		svc.observationLost(run, original, runtime.SessionInfo{SessionID: saved.Status.SessionID, Source: source})
		current, err = st.Meta.GetSession(resource.SessionRef{SessionID: saved.Status.SessionID})
		require.NoError(t, err)
		require.Equal(t, state, current.Status.State)
		require.Empty(t, current.Status.Reason)
	}
}
