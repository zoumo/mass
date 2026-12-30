package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type closeDeliveryDriver struct {
	*pendingCloseDriver
	source  events.Source
	tail    events.SessionEvent
	receipt func(events.Source) events.Source
}

func (driver *closeDeliveryDriver) OpenSession(_ context.Context, address runtime.Address, _ runtime.SessionSpec) (runtime.SessionInfo, error) {
	driver.source = events.NewSource()
	return runtime.SessionInfo{SessionID: address.SessionName, Source: driver.source}, nil
}

func (driver *closeDeliveryDriver) CloseSession(ctx context.Context, _ string) error {
	if err := driver.pipe.Send(ctx, driver.tail); err != nil {
		return err
	}
	if err := driver.pipe.Flush(ctx); err != nil {
		return err
	}
	return nil
}

func TestCloseReclaimsOnlyProvenDelivery(t *testing.T) {
	for _, test := range []struct {
		name    string
		receipt func(events.Source) events.Source
	}{
		{name: "matching source", receipt: func(source events.Source) events.Source { return source }},
		{name: "no receipt", receipt: func(events.Source) events.Source { return events.Source{} }},
		{name: "different source", receipt: func(events.Source) events.Source { return events.NewSource() }},
	} {
		t.Run(test.name, func(t *testing.T) {
			driver := &closeDeliveryDriver{
				pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
				receipt:            test.receipt,
			}
			svc, ctx := newProcessService(t, driver, nil)
			svc.mu.Lock()
			run := svc.runs["agent"]
			svc.mu.Unlock()
			for _, name := range []string{"first", "second", "third"} {
				session, err := svc.CreateSession(ctx, resource.Session{
					Metadata: resource.Metadata{Namespace: "one", Name: name},
					Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
				})
				require.NoError(t, err)
				ref := resource.SessionRef{SessionID: session.Status.SessionID}
				sub, err := svc.SubscribeEvents(ref)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, sub.Close()) })
				svc.mu.Lock()
				owner := run.lanes[ref.SessionID]
				svc.mu.Unlock()
				driver.tail = acceptedExitFact(t, session.Status.NativeID, name, owner.source)

				closed, err := svc.CloseSession(ctx, ref)
				require.NoError(t, err)
				require.Equal(t, events.SessionState("offline"), closed.Status.State)
				select {
				case event := <-sub.Events():
					require.Equal(t, driver.tail.EventID, event.EventID)
				default:
					t.Fatal("close completed before tail publication")
				}
				awaitServiceHistory(t, svc, ref, driver.tail)

				svc.mu.Lock()
				current := svc.runs["agent"]
				active := len(run.lanes)
				svc.mu.Unlock()
				require.Same(t, run, current)
				require.Zero(t, active)
				select {
				case <-owner.done:
				default:
					t.Fatal("reader EOF and publication must precede offline")
				}
			}
		})
	}
}

func TestCloseRetryReclaimsOnlySettledDelivery(t *testing.T) {
	for _, test := range []struct {
		name            string
		proven          bool
		otherFault      error
		faultAfterWrite bool
	}{
		{name: "recovered write", proven: true},
		{name: "other fault remains", proven: true, otherFault: errors.New("observation lost")},
		{name: "joined fault remains", proven: true, otherFault: errors.New("observation lost"), faultAfterWrite: true},
		{name: "no delivery proof"},
	} {
		t.Run(test.name, func(t *testing.T) {
			driver := &closeDeliveryDriver{
				pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
				receipt: func(source events.Source) events.Source {
					if test.proven {
						return source
					}
					return events.Source{}
				},
			}
			writeErr := errors.New("history write unavailable")
			var writeFailing atomic.Bool
			writeFailing.Store(true)
			svc, ctx := newProcessService(t, driver, func(history EventStore) EventStore {
				return retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
					if writeFailing.Load() {
						return nil, writeErr
					}
					return history.Append(id, batch)
				}}
			})
			t.Cleanup(func() { writeFailing.Store(false) })
			session, err := svc.CreateSession(ctx, resource.Session{
				Metadata: resource.Metadata{Namespace: "one", Name: "target"},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
			})
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: session.Status.SessionID}
			sub, err := svc.SubscribeEvents(ref)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, sub.Close()) })
			svc.mu.Lock()
			run := svc.runs["agent"]
			owner := run.lanes[ref.SessionID]
			svc.mu.Unlock()
			if test.otherFault != nil && !test.faultAfterWrite {
				svc.fail(owner, test.otherFault)
			}
			driver.tail = acceptedExitFact(t, session.Status.NativeID, "target", owner.source)

			_, err = svc.CloseSession(ctx, ref)
			require.Error(t, err)
			closing, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, events.SessionState("closing"), closing.Status.State)
			svc.mu.Lock()
			active, commitErr := run.lanes[ref.SessionID], owner.commitErr
			svc.mu.Unlock()
			require.Same(t, owner, active)
			require.ErrorIs(t, commitErr, writeErr)

			if test.faultAfterWrite {
				svc.mu.Lock()
				owner.err = errors.Join(owner.err, test.otherFault)
				svc.mu.Unlock()
			}
			writeFailing.Store(false)
			closed, err := svc.CloseSession(ctx, ref)
			require.NoError(t, err)
			require.Equal(t, events.SessionState("offline"), closed.Status.State)
			select {
			case event := <-sub.Events():
				require.Equal(t, driver.tail.EventID, event.EventID)
			default:
				t.Fatal("close completed before tail publication")
			}
			awaitServiceHistory(t, svc, ref, driver.tail)

			svc.mu.Lock()
			current := svc.runs["agent"]
			laneErr := owner.err
			svc.mu.Unlock()
			require.Same(t, run, current)
			select {
			case <-owner.done:
			default:
				t.Fatal("delivery worker still running")
			}
			if test.otherFault != nil {
				require.ErrorIs(t, laneErr, test.otherFault)
			}
		})
	}
}

func (driver *closeDeliveryDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return driver.OpenSession(ctx, address, request.Spec)
	}
	return driver.pendingCloseDriver.Open(ctx, address, request)
}
