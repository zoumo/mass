package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type loadExitDriver struct{ *failedResumeDriver }

type waitForLoadExitPublication struct {
	err    error
	exited <-chan struct{}
}

func (h *waitForLoadExitPublication) Handle(events.SessionEvent) error {
	<-h.exited
	return h.err
}

func (*waitForLoadExitPublication) Required() bool { return true }
func (*waitForLoadExitPublication) Close() error   { return nil }

func (d *loadExitDriver) Replay(ctx context.Context, id string, address runtime.Address, _ runtime.SessionSpec, loadID string) error {
	route := events.StreamRoute{SessionID: id, Namespace: address.Namespace, SessionName: address.SessionName, Source: d.native.Source}
	err := d.pipe.SendLoadControl(ctx, events.LoadControl{
		StreamRoute:    route,
		LoadID:         loadID,
		Phase:          "started",
		ResumedSession: &events.ResumedSession{SessionID: id},
	})
	if err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func (d *loadExitDriver) ReplaySource() events.Source { return d.native.Source }
func startLoadWithPausedExitWatcher(t *testing.T, ctx context.Context, svc *Service, d *loadExitDriver) resource.SessionLoadAccepted {
	t.Helper()
	accepted, err := svc.LoadSession(ctx, resource.SessionLoad{
		Metadata:   resource.Metadata{Namespace: "one", Name: "original"},
		RuntimeRef: "agent", SessionID: d.native.SessionID, Cwd: t.TempDir(),
	})
	require.NoError(t, err)
	select {
	case <-d.watcherEntered:
	case <-ctx.Done():
		t.Fatal("watcher did not bind")
	}
	return accepted
}

func TestStopRuntimeRetainsLoadExitPublicationFailure(t *testing.T) {
	const id = "thread-original"
	releaseErr := errors.New("load process release incomplete")
	driver := &loadExitDriver{&failedResumeDriver{
		pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
		native:             runtime.SessionInfo{SessionID: id, Source: events.NewSource()},
		exit:               make(chan struct{}),
		watcherEntered:     make(chan struct{}),
		watcherReady:       make(chan struct{}),
		releaseErr:         releaseErr,
	}}
	exit := sync.OnceFunc(func() { close(driver.exit) })
	driver.duringClose = exit
	svc, ctx := newProcessService(t, driver, nil)
	defer exit()
	// The cleanup call observes the exit even though its initial probe and
	// the paused watcher have not supplied any exit evidence.
	defer close(driver.watcherReady)
	accepted := startLoadWithPausedExitWatcher(t, ctx, svc, driver)
	ref := resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
	publicationErr := errors.New("required load publication fails")
	broadcast, err := svc.EventBroadcast(ref)
	require.NoError(t, err)
	require.NoError(t, broadcast.AddHandler(&waitForLoadExitPublication{err: publicationErr, exited: driver.exit}))
	svc.mu.Lock()
	l := svc.runs["agent"].lanes[ref.SessionID]
	svc.mu.Unlock()
	t.Cleanup(func() {
		svc.mu.Lock()
		l.publicationErr = nil
		svc.mu.Unlock()
	})
	fact := acceptedExitFact(t, id, "original", driver.native.Source)
	require.NoError(t, driver.pipe.Send(ctx, fact))
	_, err = svc.StopRuntime(ctx, "agent")
	require.ErrorIs(t, err, releaseErr)
	for range 2 {
		_, err = svc.StopRuntime(ctx, "agent")
		require.ErrorIs(t, err, publicationErr)
	}
	require.EqualValues(t, 2, driver.releases.Load(), "stop only retries unconfirmed release")
	current, err := svc.GetRuntime("agent")
	require.NoError(t, err)
	require.Equal(t, "stopping", current.Status.State)
	session, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("closing"), session.Status.State)
	require.True(t, session.Status.HistoryLoad.CleanupCompleted)
	awaitOnlyProjectedFact(t, svc, ref, fact.EventID)
}

func TestHistoryLoadExitRecordedByCleanupStillAllowsWatcherSettlement(t *testing.T) {
	const id = "thread-original"
	driver := &loadExitDriver{&failedResumeDriver{
		pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
		native:             runtime.SessionInfo{SessionID: id, Source: events.NewSource()},
		exit:               make(chan struct{}),
		watcherEntered:     make(chan struct{}),
		watcherReady:       make(chan struct{}),
	}}
	exit := sync.OnceFunc(func() { close(driver.exit) })
	driver.duringClose = exit
	svc, ctx := newProcessService(t, driver, nil)
	defer exit()
	unblock := sync.OnceFunc(func() { close(driver.watcherReady) })
	defer unblock()
	accepted := startLoadWithPausedExitWatcher(t, ctx, svc, driver)
	ref := resource.SessionRef{SessionID: accepted.Session.Status.SessionID}
	_, err := svc.CancelHistoryLoad(ctx, ref, accepted.LoadID)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		current, err := svc.GetSession(ref)
		return err == nil && current.Status.HistoryLoad != nil && current.Status.HistoryLoad.CleanupCompleted
	}, time.Second, time.Millisecond)
	unblock()
	require.Eventually(t, func() bool {
		current, err := svc.GetSession(ref)
		return err == nil && current.Status.State == "offline" && current.Status.Reason == resource.SessionReasonOwnerReleased
	}, time.Second, time.Millisecond)
	require.EqualValues(t, 1, driver.releases.Load())
}

type lateLoadExitDriver struct {
	*loadExitDriver
	exitBeforeStarted bool
	watcherFound      chan bool
}

func (d *lateLoadExitDriver) Replay(ctx context.Context, id string, address runtime.Address, spec runtime.SessionSpec, loadID string) error {
	if !d.exitBeforeStarted {
		return d.loadExitDriver.Replay(ctx, id, address, spec, loadID)
	}
	route := events.StreamRoute{SessionID: id, Namespace: address.Namespace, SessionName: address.SessionName, Source: d.native.Source}
	err := d.pipe.SendLoadControl(ctx, events.LoadControl{StreamRoute: route, LoadID: loadID, Phase: "failed"})
	return errors.Join(err, errors.New("native process exited before started marker"))
}

func (d *lateLoadExitDriver) Await(ctx context.Context, _ string, _ events.Source) (bool, error) {
	close(d.watcherEntered)
	select {
	case <-d.watcherReady:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	found := !d.released.Load()
	d.watcherFound <- found
	return found, nil
}

func TestHistoryLoadCleanupSettlesExitWithoutWatcher(t *testing.T) {
	for _, phase := range []string{"canceled", "failed"} {
		t.Run(phase, func(t *testing.T) {
			const id = "thread-original"
			driver := &lateLoadExitDriver{
				loadExitDriver: &loadExitDriver{&failedResumeDriver{
					pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
					native:             runtime.SessionInfo{SessionID: id, Source: events.NewSource()},
					exit:               make(chan struct{}),
					watcherEntered:     make(chan struct{}),
					watcherReady:       make(chan struct{}),
				}},
				exitBeforeStarted: phase == "failed",
				watcherFound:      make(chan bool, 1),
			}
			svc, ctx := newProcessService(t, driver, nil)
			unblock := sync.OnceFunc(func() { close(driver.watcherReady) })
			defer unblock()
			close(driver.exit)
			var ref resource.SessionRef
			if driver.exitBeforeStarted {
				accepted, err := svc.LoadSession(ctx, resource.SessionLoad{
					Metadata: resource.Metadata{Namespace: "one", Name: "original"}, RuntimeRef: "agent", SessionID: id, Cwd: t.TempDir(),
				})
				require.NoError(t, err)
				ref.SessionID = accepted.Session.Status.SessionID
			} else {
				accepted := startLoadWithPausedExitWatcher(t, ctx, svc, driver.loadExitDriver)
				ref.SessionID = accepted.Session.Status.SessionID
				_, err := svc.CancelHistoryLoad(ctx, ref, accepted.LoadID)
				require.NoError(t, err)
			}

			// Require the durable terminal state while the watcher's lookup
			// is paused, or before any watcher could have started.
			require.Eventually(t, func() bool {
				current, err := svc.GetSession(ref)
				return err == nil && current.Status.State == "offline" && current.Status.Reason == resource.SessionReasonOwnerReleased
			}, time.Second, time.Millisecond)
			current, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, phase, current.Status.HistoryLoad.Phase)
			require.True(t, current.Status.HistoryLoad.CleanupCompleted)
			require.False(t, current.Status.HistoryLoad.NativeCompleted)
			require.NotNil(t, current.Status.HistoryLoad.Error)
			require.EqualValues(t, 1, driver.releases.Load())
			if driver.exitBeforeStarted {
				select {
				case <-driver.watcherEntered:
					t.Fatal("an exit watcher started without a started marker")
				default:
				}
			} else {
				unblock()
				select {
				case found := <-driver.watcherFound:
					require.False(t, found)
				case <-ctx.Done():
					t.Fatal("watcher did not finish its lookup")
				}
			}
		})
	}
}
