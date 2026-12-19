package componentintegration_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
)

func TestClosedSessionsReleaseAdmission(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	svc, driver := ticket06FaultService(t, st.Meta, st.Events, func(opts *service.Options) { opts.ObserverCapacity = 1 })
	create := func(name string) (resource.Session, error) {
		return svc.CreateSession(t.Context(), resource.Session{
			Metadata: resource.Metadata{Namespace: "one", Name: name},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
		})
	}
	var watched resource.SessionRef
	var broadcast *events.EventBroadcast
	var subscription *events.Subscription
	handled := make(chan events.SessionEvent, 8)
	for i := range 4 {
		session, err := create(fmt.Sprintf("past-%d", i))
		require.NoError(t, err)
		ref := resource.SessionRef{SessionID: session.Status.SessionID}
		require.Eventually(t, func() bool {
			r, err := svc.GetSession(ref)
			return err == nil && r.Status.State == events.Idle
		}, time.Second, time.Millisecond)
		if i == 0 {
			watched = ref
			broadcast, err = svc.EventBroadcast(ref)
			require.NoError(t, err)
			subscription, err = svc.SubscribeEvents(ref)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, subscription.Close()) })
			require.NoError(t, broadcast.AddHandler(&observingHandler{handle: func(e events.SessionEvent) error { handled <- e; return nil }}))
		} else {
			_, err = svc.SubscribeEvents(ref)
			require.ErrorIs(t, err, events.ErrObserverCapacity)
		}
		closed, err := svc.CloseSession(t.Context(), ref)
		require.NoError(t, err)
		require.Equal(t, events.SessionState("offline"), closed.Status.State)
	}
	_, err = create("next")
	require.NoError(t, err)
	receipt, binding := ticket06FaultLoad(t, svc, driver)
	require.NoError(t, driver.marker(t.Context(), binding, "native_completed"))
	require.Eventually(t, func() bool {
		r, err := svc.GetSession(resource.SessionRef{SessionID: receipt.Session.Status.SessionID})
		return err == nil && r.Status.HistoryLoad.Phase == "completed"
	}, time.Second, time.Millisecond)
	_, err = svc.ResumeSession(t.Context(), watched)
	require.NoError(t, err)
	again, err := svc.EventBroadcast(resource.SessionRef{Namespace: "one", Name: "past-0"})
	require.NoError(t, err)
	require.Same(t, broadcast, again)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	got, err := nextSubscription(subscription, ctx)
	require.NoError(t, err)
	select {
	case event := <-handled:
		require.Equal(t, got.EventID, event.EventID)
		require.Equal(t, watched.SessionID, event.SessionID)
	case <-ctx.Done():
		t.Fatal("external handler missed the resumed session's idle event")
	}
}
