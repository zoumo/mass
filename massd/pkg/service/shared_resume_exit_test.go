package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type sharedFailedResumeDriver struct {
	*sharedProcessDriver
	native          runtime.SessionInfo
	fact            events.SessionEvent
	closeBeforeExit bool
	resumeSucceeds  bool
}

func (*sharedFailedResumeDriver) ValidateInitialInput(runtime.Input) error { return nil }

func (d *sharedFailedResumeDriver) openRestore(ctx context.Context, _ string, _ runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	if err := d.pipe.Send(ctx, d.fact); err != nil {
		return d.native, err
	}
	if err := d.pipe.Flush(ctx); err != nil {
		return d.native, err
	}
	if d.resumeSucceeds {
		return d.native, nil
	}
	return d.native, &runtime.OperationError{Code: "outcome_unknown", Reason: "operation_unconfirmed"}
}

func (d *sharedFailedResumeDriver) CloseSession(ctx context.Context, id string) error {
	if d.closeBeforeExit {
		return d.pendingCloseDriver.CloseSession(ctx, id)
	}
	select {
	case <-d.exit:
		return d.pendingCloseDriver.CloseSession(ctx, id)
	default:
		return errors.New("native process still settling")
	}
}

func TestStopRuntimeRetriesSharedExitPendingResumeHistory(t *testing.T) {
	t.Run("original binding still owned", func(t *testing.T) {
		testStopRuntimeRetriesSharedExitPendingResumeHistory(t, false, false)
	})
	t.Run("original binding already released", func(t *testing.T) {
		testStopRuntimeRetriesSharedExitPendingResumeHistory(t, true, false)
	})
}

func TestStopRuntimeRetriesSharedExitAfterResumeBindingWriteFails(t *testing.T) {
	t.Run("original binding still owned", func(t *testing.T) {
		testStopRuntimeRetriesSharedExitPendingResumeHistory(t, false, true)
	})
	t.Run("original binding already released", func(t *testing.T) {
		testStopRuntimeRetriesSharedExitPendingResumeHistory(t, true, true)
	})
}

type failResumeBindingStore struct {
	metastore.MetaStore
	sessionID string
	err       error
}

func (s failResumeBindingStore) UpdateSession(r resource.Session) (resource.Session, error) {
	// An opening can already have a foreground snapshot when the binding is saved.
	if r.Status.SessionID == s.sessionID && r.Status.AppliedGeneration != 0 {
		return resource.Session{}, s.err
	}
	return s.MetaStore.UpdateSession(r)
}

func testStopRuntimeRetriesSharedExitPendingResumeHistory(t *testing.T, closeBeforeExit, bindingWriteFails bool) {
	t.Helper()
	const id = "thread-original"
	d := &sharedFailedResumeDriver{
		sharedProcessDriver: &sharedProcessDriver{
			pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)}, exit: make(chan struct{}), release: make(chan struct{}),
		},
		native:          runtime.SessionInfo{SessionID: id, Source: events.NewSource()},
		closeBeforeExit: closeBeforeExit,
		resumeSucceeds:  bindingWriteFails,
	}
	d.fact = acceptedExitFact(t, id, "original", d.native.Source)
	appendErr := errors.New("opening history write unavailable")
	var fault atomic.Bool
	fault.Store(true)
	bindingErr := errors.New("injected resume binding write failure")
	svc, ctx := newProcessServiceWithMeta(t, d, func(history EventStore) EventStore {
		return retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
			if fault.Load() {
				return nil, appendErr
			}
			return history.Append(id, batch)
		}}
	}, func(meta metastore.MetaStore) metastore.MetaStore {
		if bindingWriteFails {
			return failResumeBindingStore{MetaStore: meta, sessionID: serviceTestSessionID(id), err: bindingErr}
		}
		return meta
	})
	_, err := svc.meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
		Status:   resource.SessionStatus{SessionID: serviceTestSessionID(id), NativeID: id, State: "offline"},
		Recovery: serviceTestRecovery(t, svc),
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: serviceTestSessionID(id)}
	t.Cleanup(func() {
		fault.Store(false)
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = svc.ReconcileHistory(cleanup, ref)
	})
	_, err = svc.ResumeSessionWithOptions(ctx, ref, resource.SessionResume{InitialInput: &runtime.Input{Content: []events.ContentBlock{events.Text("new input")}}})
	require.ErrorContains(t, err, "outcome_unknown")
	if bindingWriteFails {
		require.ErrorIs(t, err, bindingErr)
	}
	close(d.release)
	close(d.exit)
	_, err = svc.StopRuntime(ctx, "agent")
	require.Error(t, err)
	page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
	require.NoError(t, err)
	require.Empty(t, page.Events)
	fault.Store(false)
	stopped, err := svc.StopRuntime(ctx, "agent")
	require.NoError(t, err, "a public Stop retry must re-commit the retained opening fact after storage recovers")
	require.Equal(t, "stopped", stopped.Status.State)
	_, err = svc.StopRuntime(ctx, "agent")
	require.NoError(t, err)
	current, readErr := svc.GetSession(ref)
	require.NoError(t, readErr)
	require.Equal(t, events.SessionState("offline"), current.Status.State)
	require.EqualValues(t, 1, d.closes.Load())
	awaitOnlyProjectedFact(t, svc, ref, d.fact.EventID)
}

func (d *sharedFailedResumeDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID != "" {
		return d.openRestore(ctx, request.ResumeID, address, request.Spec)
	}
	return d.sharedProcessDriver.Open(ctx, address, request)
}

func TestLateExitAndCloseCannotRetireResumedLane(t *testing.T) {
	svc, ctx, d, original, release := plainResumeFixture(t)
	release()
	ref := resource.SessionRef{SessionID: original.Status.SessionID}
	first, err := svc.ResumeSession(ctx, ref)
	require.NoError(t, err)
	svc.mu.Lock()
	run := svc.runs["agent"]
	old := run.lanes[ref.SessionID]
	svc.mu.Unlock()
	_, err = svc.CloseSession(ctx, ref)
	require.NoError(t, err)
	second, err := svc.ResumeSession(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, first.Metadata.UID, second.Metadata.UID)
	svc.releaseExitedSession(ctx, run, old, ref.SessionID, old.source)
	svc.observationLost(run, old, runtime.SessionInfo{SessionID: ref.SessionID, Source: old.source})
	_, err = svc.closeOverloadedSession(ctx, ref, run, old.source)
	require.ErrorIs(t, err, errSessionOperationGuardRejected, "late close admitted")
	current, err := svc.ResumeSession(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, second, current)
	require.EqualValues(t, 2, d.opens.Load())
	require.EqualValues(t, 1, d.closes.Load())
}
