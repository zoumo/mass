package service_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
)

func TestStateProjectionFollowsSessionReattachment(t *testing.T) {
	for _, backend := range []string{"file", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			meta, history := openContextUsageBackend(t, t.TempDir(), backend)
			t.Cleanup(func() {
				require.NoError(t, history.Close())
				require.NoError(t, meta.Close())
			})
			svc, driver, ref := newContextUsageService(t, meta, history)
			t.Cleanup(func() { shutdownContextUsage(t, svc, true) })
			sub, err := svc.SubscribeEvents(ref)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sub.Close()) })

			assertProjection := func(state events.SessionState) {
				t.Helper()
				require.NoError(t, driver.send(t, ref, events.StateUpdate{State: &state}, driver.currentSource()))
				select {
				case event, ok := <-sub.Events():
					require.True(t, ok)
					require.Equal(t, "one", event.Namespace)
					require.Equal(t, "demo", event.SessionName)
					require.Equal(t, ref.SessionID, event.SessionID)
					require.Equal(t, state, *event.Payload().(events.StateUpdate).State)
					require.Equal(t, events.Source{}, event.Source())
				case <-time.After(time.Second):
					t.Fatal("state notification not delivered")
				}
				require.Eventually(t, func() bool {
					current, err := svc.GetSession(ref)
					return err == nil && current.Status.State == state
				}, time.Second, time.Millisecond)
			}

			first := driver.currentSource()
			assertProjection(events.Running)
			closed, err := svc.CloseSession(t.Context(), ref)
			require.NoError(t, err)
			require.Equal(t, events.SessionState("offline"), closed.Status.State)

			resumed, err := svc.ResumeSession(t.Context(), ref)
			require.NoError(t, err)
			require.Equal(t, closed.Metadata.UID, resumed.Metadata.UID)
			require.Equal(t, ref.SessionID, resumed.Status.SessionID)
			require.False(t, first.SameRun(driver.currentSource()))
			require.Equal(t, events.Unknown, resumed.Status.State)
			assertProjection(events.Idle)
			assertProjection(events.Running)
		})
	}
}
