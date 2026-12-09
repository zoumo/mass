package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

type sharedFailedResumeDriver struct {
	*sharedProcessDriver
	native          runtime.DriverSession
	fact            events.SessionEvent
	closeBeforeExit bool
}

func (*sharedFailedResumeDriver) ValidateInitialInput(runtime.Input) error { return nil }

func (d *sharedFailedResumeDriver) ResumeSessionWithInput(ctx context.Context, _ string, _ runtime.Address, _ runtime.SessionSpec, _ runtime.Input) (runtime.DriverSession, error) {
	if err := d.pipe.Send(ctx, d.fact); err != nil {
		return d.native, err
	}
	if err := d.pipe.Flush(ctx); err != nil {
		return d.native, err
	}
	return d.native, &runtime.OperationError{Code: "outcome_unknown", Reason: "resume_input_unverified"}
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
		testStopRuntimeRetriesSharedExitPendingResumeHistory(t, false)
	})
	t.Run("original binding already released", func(t *testing.T) {
		testStopRuntimeRetriesSharedExitPendingResumeHistory(t, true)
	})
}

func testStopRuntimeRetriesSharedExitPendingResumeHistory(t *testing.T, closeBeforeExit bool) {
	t.Helper()
	const id = "thread-original"
	d := &sharedFailedResumeDriver{
		sharedProcessDriver: &sharedProcessDriver{
			pendingCloseDriver: &pendingCloseDriver{pipe: events.NewEventPipe(8)}, exit: make(chan struct{}), release: make(chan struct{}),
		},
		native:          runtime.DriverSession{SessionID: id, Source: events.NewSource()},
		closeBeforeExit: closeBeforeExit,
	}
	d.fact = acceptedExitFact(t, id, "original", d.native.Source)
	appendErr := errors.New("opening history write unavailable")
	var fault atomic.Bool
	fault.Store(true)
	svc, ctx := newProcessService(t, d, func(history EventStore) EventStore {
		return retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
			if fault.Load() {
				return nil, appendErr
			}
			return history.Append(id, batch)
		}}
	})
	_, err := svc.meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "original"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
		Status:   resource.SessionStatus{SessionID: id, State: "offline"},
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: id}
	t.Cleanup(func() {
		fault.Store(false)
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = svc.ReconcileHistory(cleanup, ref)
	})
	_, err = svc.ResumeSessionWithInput(ctx, ref, runtime.Input{Content: []events.ContentBlock{events.Text("new input")}})
	require.ErrorContains(t, err, "outcome_unknown")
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
	page, readErr = svc.ListHistoryEvents(ref, store.HistoryQuery{})
	require.NoError(t, readErr)
	require.Len(t, page.Events, 1)
	require.Equal(t, d.fact.EventID, page.Events[0].EventID)
}
