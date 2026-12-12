package claude

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
)

type pendingInteractionSession struct {
	agent.Session
	request agent.Event
	fail    chan struct{}
}

func (s *pendingInteractionSession) ID() string                         { return s.request.SessionID }
func (*pendingInteractionSession) Err() error                           { return nil }
func (s *pendingInteractionSession) Events() (agent.EventStream, error) { return s, nil }
func (s *pendingInteractionSession) PendingInteractions() ([]agent.Event, error) {
	return []agent.Event{s.request}, nil
}

func (s *pendingInteractionSession) Next(ctx context.Context) (agent.Event, error) {
	select {
	case <-s.fail:
		return agent.Event{}, &agent.Error{Code: agent.ErrorUnavailable, Reason: "test_relay_failure"}
	case <-ctx.Done():
		return agent.Event{}, ctx.Err()
	}
}

func TestDriverPendingInteractionsFencesRunAndObservation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	native := &pendingInteractionSession{
		fail: make(chan struct{}),
		request: agent.Event{
			SessionID: "native", EventID: uuid.NewString(), ItemID: "item", Time: time.Now().UTC(),
			Payload: agent.InteractionRequestedPayload{
				Interaction: "approval", Request: agent.InteractionRequest{
					Kind: agent.InteractionForm, Message: "Question", RequestedSchema: map[string]any{"type": "object"},
				},
			},
		},
	}
	s := &session{native: native, address: runtime.Address{Namespace: "one", SessionName: "chat"}, source: events.NewSource()}
	driver := &Driver{sessions: map[string]*session{native.ID(): s}}
	driver.life = ctx
	require.NoError(t, driver.startRelay(s, nil))
	t.Cleanup(func() { s.relay.Close(); <-s.relay.Done() })

	want, err := agentrelay.MapEvent(s.address, s.source, native.request)
	require.NoError(t, err)
	got, supported, err := driver.PendingInteractions(native.ID(), s.source)
	require.NoError(t, err)
	require.True(t, supported)
	require.Equal(t, []events.SessionEvent{want}, got)
	got, supported, err = driver.PendingInteractions(native.ID(), events.NewSource())
	require.NoError(t, err)
	require.True(t, supported)
	require.Empty(t, got)

	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	got, _, err = driver.PendingInteractions(native.ID(), s.source)
	require.ErrorIs(t, err, runtime.ErrSessionUnavailable)
	require.Empty(t, got)
	s.mu.Lock()
	s.closing = false
	s.mu.Unlock()
	close(native.fail)
	select {
	case <-s.relay.Done():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.err != nil
	}, time.Second, time.Millisecond)
	got, _, err = driver.PendingInteractions(native.ID(), s.source)
	require.EqualError(t, err, "unavailable: test_relay_failure")
	require.Empty(t, got)
}
