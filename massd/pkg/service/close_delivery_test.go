package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
)

type closeDeliveryDriver struct {
	*pendingCloseDriver
	source  events.Source
	tail    events.SessionEvent
	receipt func(events.Source) events.Source
}

func (driver *closeDeliveryDriver) OpenSession(_ context.Context, address runtime.Address, _ runtime.SessionSpec) (runtime.DriverSession, error) {
	driver.source = events.NewSource()
	return runtime.DriverSession{SessionID: address.SessionName, Source: driver.source}, nil
}

func (driver *closeDeliveryDriver) CloseSessionWithDelivery(ctx context.Context, _ string) (events.Source, error) {
	if err := driver.pipe.Send(ctx, driver.tail); err != nil {
		return events.Source{}, err
	}
	if err := driver.pipe.Flush(ctx); err != nil {
		return events.Source{}, err
	}
	return driver.receipt(driver.source), nil
}

func TestCloseReclaimsOnlyProvenDelivery(t *testing.T) {
	for _, test := range []struct {
		name    string
		receipt func(events.Source) events.Source
		reclaim bool
	}{
		{name: "matching source", receipt: func(source events.Source) events.Source { return source }, reclaim: true},
		{name: "no receipt", receipt: func(events.Source) events.Source { return events.Source{} }},
		{name: "different source", receipt: func(events.Source) events.Source { return events.NewSource() }},
	} {
		t.Run(test.name, func(t *testing.T) {
			driver := &closeDeliveryDriver{
				pendingCloseDriver: &pendingCloseDriver{pipe: events.NewEventPipe(8)},
				receipt:            test.receipt,
			}
			svc, ctx := newProcessService(t, driver, nil)
			svc.mu.Lock()
			run := svc.runs["agent"]
			svc.mu.Unlock()
			for index, name := range []string{"first", "second", "third"} {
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
				driver.tail = acceptedExitFact(t, ref.SessionID, name, owner.source)

				closed, err := svc.CloseSession(ctx, ref)
				require.NoError(t, err)
				require.Equal(t, events.SessionState("offline"), closed.Status.State)
				history, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
				require.NoError(t, err)
				require.Len(t, history.Events, 1)
				require.Equal(t, driver.tail.EventID, history.Events[0].EventID)
				select {
				case event := <-sub.Events():
					require.Equal(t, driver.tail.EventID, event.EventID)
				default:
					t.Fatal("close completed before tail publication")
				}

				svc.mu.Lock()
				current := svc.runs["agent"]
				active, retired := len(run.lanes), len(run.retired)
				svc.mu.Unlock()
				require.Same(t, run, current)
				require.Zero(t, active)
				if test.reclaim {
					require.Zero(t, retired)
					select {
					case <-owner.done:
					default:
						t.Fatal("delivery worker still running")
					}
				} else {
					require.Equal(t, index+1, retired)
					select {
					case <-owner.done:
						t.Fatal("delivery worker released without proof")
					default:
					}
				}
			}
		})
	}
}
