package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

func TestExitedSessionRetainsHistoryFailureUntilExplicitClose(t *testing.T) {
	driver := &turnReconciliationDriver{}
	svc, run, lane, native := turnReconciliationFixture(t, driver)
	ref := resource.SessionRef{SessionID: native.SessionID}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	history := svc.history
	var fault atomic.Bool
	fault.Store(true)
	svc.history = retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
		if fault.Load() {
			return nil, errors.New("injected history write failure")
		}
		return history.Append(id, batch)
	}}
	fact, err := events.NewEvent(events.EventBase{
		EventID: uuid.NewString(), SessionID: native.SessionID, Namespace: "one", SessionName: "original",
		ItemID: "accepted", Time: time.Now().UTC(),
	}, events.AgentMessage{MessageID: "accepted", Content: []events.ContentBlock{events.Text("already accepted")}}, native.Source)
	require.NoError(t, err)
	lane.queue <- delivery{item: events.StreamItem{Event: fact}}
	t.Cleanup(func() {
		fault.Store(false)
		svc.mu.Lock()
		blocked := lane.commitErr != nil
		svc.mu.Unlock()
		if blocked {
			cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			require.NoError(t, svc.ReconcileHistory(cleanup, ref))
		}
	})
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return lane.commitErr != nil
	}, time.Second, time.Millisecond)
	svc.releaseExitedSession(ctx, run, lane, native.SessionID, native.Source)
	current, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("closing"), current.Status.State)
	require.Equal(t, sessionCloseFailed, current.Status.Reason)
	_, err = svc.ResumeSession(ctx, ref)
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)
	_, err = svc.SendPrompt(ctx, ref, runtime.Input{Content: []events.ContentBlock{events.Text("must not send")}})
	require.ErrorIs(t, err, runtime.ErrFailedPrecondition)

	fault.Store(false)
	require.NoError(t, svc.ReconcileHistory(ctx, ref))
	svc.releaseExitedSession(ctx, run, lane, native.SessionID, native.Source)
	current, err = svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("closing"), current.Status.State)
	offline, err := svc.CloseSession(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, events.SessionState("offline"), offline.Status.State)
	require.Equal(t, resource.SessionReasonOwnerReleased, offline.Status.Reason)
	require.EqualValues(t, 1, driver.closes.Load())
	got, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
	require.NoError(t, err)
	require.Len(t, got.Events, 1)
	require.Equal(t, fact.EventID, got.Events[0].EventID)
}

type blockingExitCloseDriver struct {
	runtime.Driver
	called chan struct{}
	finish chan struct{}
	closes atomic.Int32
}

func (d *blockingExitCloseDriver) CloseSession(ctx context.Context, _ string) error {
	if d.closes.Add(1) == 1 {
		close(d.called)
	}
	select {
	case <-d.finish:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestExitedSessionSharesManualCloseAndIgnoresLateNotification(t *testing.T) {
	driver := &blockingExitCloseDriver{called: make(chan struct{}), finish: make(chan struct{})}
	svc, run, lane, native := turnReconciliationFixture(t, driver)
	ref := resource.SessionRef{SessionID: native.SessionID}
	var unblock sync.Once
	finish := func() { unblock.Do(func() { close(driver.finish) }) }
	defer finish()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	explicit := make(chan error, 1)
	go func() {
		_, err := svc.closeSession(ctx, ref, nil)
		explicit <- err
	}()
	select {
	case <-driver.called:
	case <-ctx.Done():
		t.Fatal("manual close did not reach the Driver")
	}
	automatic := make(chan struct{})
	go func() {
		svc.releaseExitedSession(ctx, run, lane, native.SessionID, native.Source)
		close(automatic)
	}()
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		return lane.processExited
	}, time.Second, time.Millisecond)
	svc.releaseExitedSession(ctx, run, lane, native.SessionID, native.Source)
	finish()
	require.NoError(t, <-explicit)
	<-automatic
	offline, err := svc.GetSession(ref)
	require.NoError(t, err)
	require.Equal(t, resource.SessionReasonOwnerReleased, offline.Status.Reason)

	replacement := events.NewSource()
	svc.mu.Lock()
	lane.source = replacement
	lane.closing = false
	lane.releasing = false
	lane.processExited = false
	run.lanes[native.SessionID] = lane
	svc.mu.Unlock()
	svc.releaseExitedSession(ctx, run, lane, native.SessionID, native.Source)
	svc.mu.Lock()
	fenced := lane.releasing || lane.processExited
	svc.mu.Unlock()
	require.False(t, fenced)
	require.EqualValues(t, 1, driver.closes.Load())
}
