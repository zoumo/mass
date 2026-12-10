package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestCloseSharesOwnedStopSessionResult(t *testing.T) {
	for _, tc := range []struct {
		name      string
		committed bool
		stopFails bool
		abandon   bool
	}{
		{name: "committed", committed: true},
		{name: "release failed", stopFails: true},
		{name: "another release failed", committed: true, stopFails: true},
		{name: "caller leaves", committed: true, abandon: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := massdtest.OpenFileStores(t.TempDir(), false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, st.Close()) })
			session, err := st.Meta.CreateSession(resource.Session{
				Metadata: resource.Metadata{Namespace: "one", Name: "demo"},
				Spec: resource.SessionSpec{
					RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()},
				},
				Status: resource.SessionStatus{SessionID: "original", State: "closing"},
			})
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: session.Status.SessionID}
			svc := NewWithOptions(st.Meta, st.Events, nil, Options{})
			t.Cleanup(func() { require.NoError(t, svc.stopContextProjection()) })
			attempt := &runtimeStop{done: make(chan struct{}), ownsSessions: true}
			run := &runBinding{
				stop: attempt, stopping: true,
				lanes: map[string]*lane{ref.SessionID: {session: session}},
			}
			svc.runs["agent"] = run
			finish := sync.OnceFunc(func() { close(attempt.done) })
			t.Cleanup(func() {
				finish()
				require.Eventually(t, func() bool {
					svc.mu.Lock()
					defer svc.mu.Unlock()
					return len(svc.sessionOps) == 0
				}, time.Second, time.Millisecond)
			})

			var closed resource.Session
			if tc.committed {
				closed = session
				offlineStatus(&closed)
				closed.Status.Reason = resource.SessionReasonOwnerReleased
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			type result struct {
				session resource.Session
				err     error
			}
			got := make(chan result, 1)
			go func() {
				r, err := svc.CloseSession(ctx, ref)
				got <- result{r, err}
			}()
			require.Eventually(t, func() bool {
				svc.mu.Lock()
				defer svc.mu.Unlock()
				return run.historyChanged != nil
			}, time.Second, time.Millisecond, "Close did not join the original Stop")

			if tc.abandon {
				cancel()
				select {
				case r := <-got:
					require.ErrorContains(t, r.err, "lifecycle_wait_abandoned")
				case <-time.After(time.Second):
					t.Fatal("Close caller did not return after canceling")
				}
				select {
				case <-attempt.done:
					t.Fatal("Close caller completed the original Stop")
				default:
				}
			}
			if tc.committed {
				closed, err = st.Meta.UpdateSession(closed)
				require.NoError(t, err)
				attempt.sessions = map[string]resource.Session{ref.SessionID: closed}
			}
			if tc.stopFails {
				attempt.err = errors.New("internal Stop error")
			}
			finish()
			if tc.abandon {
				return
			}
			select {
			case r := <-got:
				if tc.committed {
					require.NoError(t, r.err)
					require.Equal(t, closed, r.session)
				} else {
					require.ErrorContains(t, r.err, sessionCloseFailed)
					require.NotContains(t, r.err.Error(), "internal Stop error")
				}
			case <-ctx.Done():
				t.Fatal("Close did not receive the original Stop result")
			}
		})
	}
}
