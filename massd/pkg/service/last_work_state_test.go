package service_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
)

func TestCreateSessionRejectsLastWorkState(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	svc := service.NewWithOptions(st.Meta, st.Events, nil, service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})

	for _, state := range []events.SessionState{events.Running, events.RequiresAction, events.Idle} {
		_, err = svc.CreateSession(t.Context(), resource.Session{
			Metadata: resource.Metadata{Namespace: "default", Name: "forged"},
			Spec:     resource.SessionSpec{RuntimeRef: "missing", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
			Status:   resource.SessionStatus{LastWorkState: state},
		})
		require.ErrorIs(t, err, runtime.ErrInvalidArgument, "lastWorkState=%q", state)
		require.ErrorContains(t, err, "system status is read-only", "lastWorkState=%q", state)
	}
	page, err := svc.ListSessions(resource.SessionQuery{})
	require.NoError(t, err)
	require.Empty(t, page.Items)
}

func TestServiceLastWorkStateQueryReadback(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	svc := service.NewWithOptions(st.Meta, st.Events, nil, service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})

	seeds := []struct {
		name          string
		sessionID     string
		state         events.SessionState
		lastWorkState events.SessionState
	}{
		{name: "running-unknown", sessionID: "id-running", state: events.Unknown, lastWorkState: events.Running},
		{name: "action-offline", sessionID: "id-action", state: "offline", lastWorkState: events.RequiresAction},
		{name: "clean-offline", sessionID: "id-clean", state: "offline", lastWorkState: ""},
	}
	for _, seed := range seeds {
		_, err = st.Meta.CreateSession(resource.Session{
			Metadata: resource.Metadata{Namespace: "demo", Name: seed.name},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
			Status:   resource.SessionStatus{SessionID: serviceTestSessionID(seed.sessionID), NativeID: seed.sessionID, State: seed.state, LastWorkState: seed.lastWorkState},
		})
		require.NoError(t, err)
	}

	page, err := svc.ListSessions(resource.SessionQuery{Namespace: "demo"})
	require.NoError(t, err)
	require.Len(t, page.Items, len(seeds))

	listed := make(map[string]events.SessionState, len(page.Items))
	for _, item := range page.Items {
		listed[item.Status.SessionID] = item.Status.LastWorkState
	}
	for _, seed := range seeds {
		byID, err := svc.GetSession(resource.SessionRef{SessionID: serviceTestSessionID(seed.sessionID)})
		require.NoError(t, err)
		require.Equal(t, seed.lastWorkState, byID.Status.LastWorkState)

		byName, err := svc.GetSession(resource.SessionRef{Namespace: "demo", Name: seed.name})
		require.NoError(t, err)
		require.Equal(t, seed.lastWorkState, byName.Status.LastWorkState)

		require.Equal(t, seed.lastWorkState, listed[serviceTestSessionID(seed.sessionID)])
	}
}
