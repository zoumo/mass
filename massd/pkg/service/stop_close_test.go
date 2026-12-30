package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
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
				Status: resource.SessionStatus{SessionID: serviceTestSessionID("original"), NativeID: "original", State: "closing"},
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

type stopCloseDriver struct {
	*sharedProcessDriver
	exposeExit atomic.Bool
	open       func(context.Context, runtime.Address, runtime.SessionSpec) (runtime.SessionInfo, error)
	close      func(context.Context, string) error
}

func (d *stopCloseDriver) LocalProcess() (agent.LocalProcess, bool) {
	return d.sharedProcessDriver, d.exposeExit.Load()
}

func (d *stopCloseDriver) OpenSession(ctx context.Context, address runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
	if d.open != nil {
		return d.open(ctx, address, spec)
	}
	return d.sharedProcessDriver.OpenSession(ctx, address, spec)
}

func (*stopCloseDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (d *stopCloseDriver) CloseSession(ctx context.Context, id string) error {
	return d.close(ctx, id)
}

func stopCloseSession(t *testing.T, name string) resource.Session {
	t.Helper()
	return resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: name},
		Spec: resource.SessionSpec{
			RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()},
		},
	}
}

func TestStopSharesInFlightCloseRelease(t *testing.T) {
	businessErr := errors.New("native operation failed after release")
	for _, tc := range []struct {
		name        string
		err         error
		stopRetry   bool
		repeatClose bool
	}{
		{name: "released"},
		{name: "released_with_error", err: errors.Join(businessErr, runtime.ErrResourcesReleased)},
		{name: "released_with_error_before_stop", err: errors.Join(businessErr, runtime.ErrResourcesReleased), repeatClose: true},
		{name: "unconfirmed", err: errors.New("native release result unconfirmed"), stopRetry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &stopCloseDriver{sharedProcessDriver: &sharedProcessDriver{
				pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
			}}
			svc, ctx := newProcessService(t, d, nil)
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			t.Cleanup(unblock)
			var targetCalls, siblingCalls atomic.Int32
			var fact events.SessionEvent
			d.close = func(ctx context.Context, id string) error {
				if id != "target" {
					siblingCalls.Add(1)
					return nil
				}
				if targetCalls.Add(1) != 1 {
					return nil
				}
				if err := d.pipe.Send(ctx, fact); err != nil {
					return err
				}
				if err := d.pipe.Flush(ctx); err != nil {
					return err
				}
				close(entered)
				<-release
				return tc.err
			}
			target, err := svc.CreateSession(ctx, stopCloseSession(t, "target"))
			require.NoError(t, err)
			_, err = svc.CreateSession(ctx, stopCloseSession(t, "sibling"))
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: target.Status.SessionID}
			svc.mu.Lock()
			run := svc.runs["agent"]
			source := run.lanes[ref.SessionID].source
			svc.mu.Unlock()
			fact = acceptedExitFact(t, target.Status.NativeID, "target", source)

			closeDone, stopDone := make(chan error, 1), make(chan error, 1)
			go func() { _, err := svc.CloseSession(ctx, ref); closeDone <- err }()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("Close did not start native release")
			}
			if !tc.repeatClose {
				go func() { _, err := svc.StopRuntime(ctx, "agent"); stopDone <- err }()
				require.Eventually(t, func() bool {
					r, err := svc.GetRuntime("agent")
					return err == nil && r.Status.State == "stopping"
				}, time.Second, time.Millisecond)
			}
			unblock()

			closeErr := <-closeDone
			if tc.err == nil {
				require.NoError(t, closeErr)
			} else {
				require.Equal(t, closeOperationError(), closeErr)
			}
			if tc.repeatClose {
				_, err := svc.CloseSession(ctx, ref)
				require.Equal(t, closeErr, err)
				require.EqualValues(t, 1, targetCalls.Load())
				go func() { _, err := svc.StopRuntime(ctx, "agent"); stopDone <- err }()
			}

			stopErr := <-stopDone
			require.EqualValues(t, 1, targetCalls.Load(), "Stop must use the first native release result")
			if tc.stopRetry {
				require.Equal(t, closeErr, stopErr)
				require.Zero(t, siblingCalls.Load())
				_, err = svc.StopRuntime(ctx, "agent")
				require.NoError(t, err, "a later Stop may retry the original release")
				require.EqualValues(t, 2, targetCalls.Load())
			} else {
				require.NoError(t, stopErr)
			}
			stopped, err := svc.GetRuntime("agent")
			require.NoError(t, err)
			require.Equal(t, "stopped", stopped.Status.State)
			require.EqualValues(t, 1, siblingCalls.Load())
			for _, name := range []string{"target", "sibling"} {
				r, err := svc.GetSession(resource.SessionRef{Namespace: "one", Name: name})
				require.NoError(t, err)
				require.EqualValues(t, "offline", r.Status.State)
			}
			awaitOnlyProjectedFact(t, svc, ref, fact.EventID)
		})
	}
}

type uncertainOpeningStore struct {
	metastore.MetaStore
	err error
}

func (m uncertainOpeningStore) CreateSession(r resource.Session) (resource.Session, error) {
	saved, err := m.MetaStore.CreateSession(r)
	if err == nil && r.Metadata.Name == "target" {
		return resource.Session{}, m.err
	}
	return saved, err
}

func TestCloseSharesStopOpeningResultAfterSiblingFails(t *testing.T) {
	commitErr := errors.New("opening write acknowledgement unavailable")
	siblingErr := errors.New("sibling release result unconfirmed")
	d := &stopCloseDriver{sharedProcessDriver: &sharedProcessDriver{
		pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
		exit:               make(chan struct{}), release: make(chan struct{}),
	}}
	fact := acceptedExitFact(t, "target", "target", events.NewSource())
	d.open = func(ctx context.Context, address runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
		if address.SessionName != "target" {
			return d.sharedProcessDriver.OpenSession(ctx, address, spec)
		}
		if err := d.pipe.Send(ctx, fact); err != nil {
			return runtime.SessionInfo{}, err
		}
		return runtime.SessionInfo{SessionID: "target", Source: fact.Source()}, d.pipe.Flush(ctx)
	}
	var targetCalls, siblingCalls atomic.Int32
	d.close = func(_ context.Context, id string) error {
		if id == "target" {
			targetCalls.Add(1)
		} else if siblingCalls.Add(1) == 1 {
			return siblingErr
		}
		return nil
	}
	svc, ctx := newProcessServiceWithMeta(t, d, nil, func(meta metastore.MetaStore) metastore.MetaStore {
		return uncertainOpeningStore{MetaStore: meta, err: commitErr}
	})
	release := sync.OnceFunc(func() { close(d.release) })
	t.Cleanup(release)
	_, err := svc.CreateSession(ctx, stopCloseSession(t, "sibling"))
	require.NoError(t, err)
	_, err = svc.CreateSession(ctx, stopCloseSession(t, "target"))
	require.ErrorIs(t, err, commitErr)
	original, err := svc.GetSession(resource.SessionRef{Namespace: "one", Name: "target"})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: original.Status.SessionID}
	require.EqualValues(t, 1, targetCalls.Load())
	broadcast, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	entered := make(chan struct{})
	require.NoError(t, broadcast.AddHandler(&firstFactGate{first: fact.EventID, wait: d.release, entered: entered}))
	svc.mu.Lock()
	run := svc.runs["agent"]
	svc.mu.Unlock()

	// Expose the retained exit to public Stop after starting the fixture.
	close(d.exit)
	d.exposeExit.Store(true)
	stopDone := make(chan error, 1)
	go func() { _, err := svc.StopRuntime(ctx, "agent"); stopDone <- err }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("Stop did not reach the retained opening fact")
	}
	svc.mu.Lock()
	ownsSessions := run.stopInProgressLocked() && run.stop.ownsSessions
	svc.mu.Unlock()
	require.True(t, ownsSessions)

	type result struct {
		session resource.Session
		err     error
	}
	closeDone := make(chan result, 1)
	go func() { r, err := svc.CloseSession(ctx, ref); closeDone <- result{r, err} }()
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return run.historyChanged != nil
	}, time.Second, time.Millisecond, "Close must be waiting before opening settlement")
	release()
	require.ErrorIs(t, <-stopDone, siblingErr)
	closed := <-closeDone
	require.NoError(t, closed.err)
	saved, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, original.Metadata.UID, saved.Metadata.UID)
	require.Equal(t, saved, closed.session)
	require.EqualValues(t, "offline", saved.Status.State)
	require.EqualValues(t, 1, targetCalls.Load())
	require.EqualValues(t, 1, siblingCalls.Load())
	awaitOnlyProjectedFact(t, svc, ref, fact.EventID)

	_, err = svc.StopRuntime(ctx, "agent")
	require.NoError(t, err)
	require.EqualValues(t, 1, targetCalls.Load())
	require.EqualValues(t, 2, siblingCalls.Load())
	sibling, err := svc.GetSession(resource.SessionRef{Namespace: "one", Name: "sibling"})
	require.NoError(t, err)
	require.EqualValues(t, "offline", sibling.Status.State)
}

func (d *stopCloseDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.sharedProcessDriver.Open(ctx, address, request)
}
