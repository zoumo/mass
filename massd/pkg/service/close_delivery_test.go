package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

func TestDialogueWriteFailureFencesCloseAndRetriesOriginalEvent(t *testing.T) {
	for _, submitted := range []bool{false, true} {
		name := "native-user"
		if submitted {
			name = "sdk-submitted"
		}
		t.Run(name, func(t *testing.T) {
			var failing atomic.Bool
			failing.Store(true)
			attempts := make(chan string, 8)
			writeErr := errors.New("projected user WAL unavailable")
			driver := &closeDeliveryDriver{
				pendingCloseDriver: &pendingCloseDriver{pipe: runtimefixture.NewOutputs(8)},
				receipt:            func(source events.Source) events.Source { return source },
			}
			svc, ctx := newProcessService(t, driver, func(history EventStore) EventStore {
				return retryHistory{EventStore: history, append: func(id string, batch []events.SessionEvent) (*string, error) {
					if batch[0].Type() == events.DialogueUserType {
						attempts <- batch[0].EventID
						if failing.Load() {
							return nil, writeErr
						}
					}
					return history.Append(id, batch)
				}}
			})
			t.Cleanup(func() { failing.Store(false) })
			session, err := svc.CreateSession(ctx, resource.Session{
				Metadata: resource.Metadata{Namespace: "one", Name: "native"},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: t.TempDir()}},
			})
			require.NoError(t, err)
			ref := resource.SessionRef{SessionID: session.Status.SessionID}
			sub, err := svc.SubscribeEvents(ref)
			require.NoError(t, err)
			defer sub.Close()
			svc.mu.Lock()
			active := svc.runs["agent"].lanes[ref.SessionID]
			svc.mu.Unlock()
			driver.tail = acceptedExitFact(t, session.Status.NativeID, session.Metadata.Name, active.source)
			eventID := uuid.NewString()
			if submitted {
				input := agent.UserSubmitRequest{
					InputID: "prepared-input", AttemptID: uuid.NewString(), Purpose: agent.UserInputPurposeUser,
					Original: []agent.ContentBlock{events.Text("same source fact")},
				}
				peer := dialogueSubmitter{factID: eventID, sent: func(agent.UserSubmitRequest) {}}
				result, err := peer.SubmitUserInput(ctx, input)
				require.NoError(t, err)
				journal := events.InputJournal{Request: input, NativeID: session.Status.NativeID, Generation: session.Metadata.Generation, Result: &result.Receipt, Submitted: result.Submitted}
				_, err = svc.writeInputJournal(session, journal)
				require.NoError(t, err)
				active.queue.push(delivery{submitted: &journal})
			} else {
				base := dialogueBase(session, eventID, "user-one")
				base.SessionID = session.Status.NativeID
				event, err := events.NewEvent(base, events.UserMessage{MessageID: base.ItemID, Content: []events.ContentBlock{events.Text("same source fact")}}, active.source)
				require.NoError(t, err)
				require.NoError(t, driver.pipe.Send(ctx, event))
				require.NoError(t, driver.pipe.Flush(ctx))
			}
			select {
			case id := <-attempts:
				require.Equal(t, eventID, id)
			case <-ctx.Done():
				t.Fatal("projected user observation was not attempted")
			}
			_, err = svc.CloseSession(ctx, ref)
			require.Error(t, err)
			require.Empty(t, sub.Events(), "later assistant output cannot overtake the failed user write")
			closing, err := svc.GetSession(ref)
			require.NoError(t, err)
			require.Equal(t, events.SessionState("closing"), closing.Status.State)
			failing.Store(false)
			closed, err := svc.CloseSession(ctx, ref)
			require.NoError(t, err)
			require.Equal(t, events.SessionState("offline"), closed.Status.State)
			require.NotEmpty(t, attempts)
			for len(attempts) > 0 {
				require.Equal(t, eventID, <-attempts)
			}
			require.Len(t, sub.Events(), 2)
			require.Equal(t, eventID, (<-sub.Events()).EventID)
			require.Equal(t, driver.tail.EventID, (<-sub.Events()).EventID)
			require.Eventually(t, func() bool {
				page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
				return err == nil && len(page.Events) == 2 && page.Events[0].EventID == eventID &&
					page.Events[1].EventID == driver.tail.EventID
			}, time.Second, 10*time.Millisecond)
		})
	}
}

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
