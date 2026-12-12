package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/store"
)

type retryHistory struct {
	EventStore
	append func(string, []events.SessionEvent) (*string, error)
}

func (h retryHistory) Append(id string, batch []events.SessionEvent) (*string, error) {
	return h.append(id, batch)
}

func TestHistoryRetryKeepsOriginalFactWithinBudget(t *testing.T) {
	event, err := events.NewEvent(events.EventBase{
		SessionID: "native", Namespace: "default", SessionName: "demo", EventID: uuid.NewString(), ItemID: "item", Time: time.Now().UTC(),
	}, events.AgentMessage{MessageID: "item", Content: []events.ContentBlock{events.Text("original fact")}}, events.NewSource())
	require.NoError(t, err)
	for _, fault := range []error{store.ErrReplicaNotReady, errors.New("unconfirmed file write")} {
		t.Run(fault.Error(), func(t *testing.T) {
			attempts := 0
			history := retryHistory{append: func(id string, batch []events.SessionEvent) (*string, error) {
				attempts++
				require.Equal(t, event.SessionID, id)
				require.Equal(t, []events.SessionEvent{event}, batch)
				return nil, fault
			}}
			svc := NewWithOptions(nil, history, nil, Options{})
			require.ErrorIs(t, svc.commitHistory(event), fault)
			want := 1
			if errors.Is(fault, store.ErrReplicaNotReady) {
				want += historyRetryAttempts
			}
			require.Equal(t, want, attempts)
		})
	}
}

func TestHistoryRetryBackoffCancelsAtShutdownDeadline(t *testing.T) {
	attempted := make(chan struct{}, historyRetryAttempts+1)
	history := retryHistory{append: func(string, []events.SessionEvent) (*string, error) {
		attempted <- struct{}{}
		return nil, store.ErrReplicaNotReady
	}}
	svc := NewWithOptions(nil, history, nil, Options{})
	result := make(chan error, 1)
	go func() { result <- svc.commitHistory(events.SessionEvent{}) }()
	select {
	case <-attempted:
	case <-time.After(time.Second):
		t.Fatal("initial append never attempted")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, svc.Shutdown(ctx))
	select {
	case err := <-result:
		require.ErrorIs(t, err, store.ErrReplicaNotReady)
	case <-time.After(time.Second):
		t.Fatal("shutdown did not cancel history retry")
	}
	require.Less(t, len(attempted), historyRetryAttempts)
}
