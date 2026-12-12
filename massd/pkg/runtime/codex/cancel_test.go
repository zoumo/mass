package codex

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type cancelSDKSession struct {
	agent.Session
	updates    chan agent.Event
	entered    chan struct{}
	reply      chan struct{}
	first      agent.InterruptReceipt
	second     agent.InterruptReceipt
	interrupts int
}

func (*cancelSDKSession) ID() string                 { return "native-thread" }
func (*cancelSDKSession) Wait(context.Context) error { return nil }

func (native *cancelSDKSession) Events() (agent.EventStream, error) { return native, nil }

func (native *cancelSDKSession) Next(ctx context.Context) (agent.Event, error) {
	select {
	case event := <-native.updates:
		return event, nil
	case <-ctx.Done():
		return agent.Event{}, ctx.Err()
	}
}

func (native *cancelSDKSession) Interrupt(ctx context.Context, _ agent.InterruptOptions) (agent.InterruptReceipt, error) {
	native.interrupts++
	if native.interrupts > 1 {
		return native.second, nil
	}
	close(native.entered)
	select {
	case <-native.reply:
		return native.first, nil
	case <-ctx.Done():
		return agent.InterruptReceipt{}, ctx.Err()
	}
}

func TestCancelDoesNotReviveCompletedTurn(t *testing.T) {
	const originalTurn, nextTurn = "original-turn", "next-turn"
	originalAck := agent.InterruptReceipt{Target: originalTurn, Result: agent.InterruptAcknowledged}
	nextAck := agent.InterruptReceipt{Target: nextTurn, Result: agent.InterruptAcknowledged}
	originalReceipt := runtime.CancelReceipt{Target: originalTurn, Result: "controlAcknowledged"}
	nextReceipt := runtime.CancelReceipt{Target: nextTurn, Result: "controlAcknowledged"}
	idleReceipt := runtime.CancelReceipt{Result: "noActiveWork", Acceptance: runtime.Acceptance{Sent: runtime.Bool(false)}}

	for _, test := range []struct {
		name             string
		completeOriginal bool
		nextState        agent.SessionState
		first            agent.InterruptReceipt
		firstReceipt     runtime.CancelReceipt
		wantActive       string
		wantReceipt      runtime.CancelReceipt
		wantInterrupts   int
	}{
		{"completion first", true, "", originalAck, originalReceipt, "", idleReceipt, 1},
		{"acknowledgment first", false, "", originalAck, originalReceipt, originalTurn, originalReceipt, 1},
		{"new turn active", true, agent.StateRunning, originalAck, originalReceipt, nextTurn, nextReceipt, 2},
		{"new turn completed", true, agent.StateIdle, originalAck, originalReceipt, "", idleReceipt, 1},
		{"no active work on original turn", false, "", agent.InterruptReceipt{Result: agent.InterruptNoActiveWork, Acceptance: agent.Acceptance{Sent: runtime.Bool(false)}}, idleReceipt, "", idleReceipt, 1},
		{"no active work before new turn", true, agent.StateRunning, agent.InterruptReceipt{Result: agent.InterruptNoActiveWork, Acceptance: agent.Acceptance{Sent: runtime.Bool(false)}}, idleReceipt, nextTurn, nextReceipt, 2},
		{"acknowledgment targets another turn", false, "", nextAck, nextReceipt, originalTurn, originalReceipt, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			native := &cancelSDKSession{
				updates: make(chan agent.Event, 1),
				entered: make(chan struct{}),
				reply:   make(chan struct{}),
				first:   test.first,
				second:  originalAck,
			}
			if test.nextState != "" {
				native.second = nextAck
			}
			driver := &Driver{sessions: make(map[string]*session), life: ctx, pipe: events.NewEventPipe(4)}
			binding, err := driver.bindSession(native, runtime.Address{Namespace: "one", SessionName: "cancel"}, events.NewSource(), nil)
			require.NoError(t, err)
			t.Cleanup(func() { <-binding.relay.Done() })
			stream, err := driver.Events()
			require.NoError(t, err)
			observe := func(turn, method string, state agent.SessionState) {
				t.Helper()
				native.updates <- agent.Event{
					EventID: uuid.NewString(), SessionID: native.ID(), Time: time.Now(),
					Meta:    map[string]any{"codex": map[string]any{"method": method, "turnId": turn}},
					Payload: agent.StateUpdatePayload{State: &state},
				}
				item, err := stream.Next(ctx)
				require.NoError(t, err)
				require.Equal(t, turn, item.Event.Source().Work())
				require.Equal(t, method == "turn/completed", item.Event.Source().WorkTerminal())
			}
			observe(originalTurn, "turn/started", agent.StateRunning)

			type outcome struct {
				receipt runtime.CancelReceipt
				err     error
			}
			returned := make(chan outcome, 1)
			go func() {
				receipt, err := driver.Cancel(ctx, native.ID())
				returned <- outcome{receipt, err}
			}()
			select {
			case <-native.entered:
			case <-ctx.Done():
				t.Fatalf("Cancel did not enter native Interrupt: %v", ctx.Err())
			}

			if test.completeOriginal {
				observe(originalTurn, "turn/completed", agent.StateIdle)
			}
			if test.nextState != "" {
				observe(nextTurn, "turn/started", agent.StateRunning)
			}
			if test.nextState == agent.StateIdle {
				observe(nextTurn, "turn/completed", agent.StateIdle)
			}
			close(native.reply)
			select {
			case got := <-returned:
				require.NoError(t, got.err)
				require.Equal(t, test.firstReceipt, got.receipt)
			case <-ctx.Done():
				t.Fatalf("Cancel did not return the released Interrupt receipt: %v", ctx.Err())
			}

			for range 2 {
				receipt, err := driver.Cancel(ctx, native.ID())
				require.NoError(t, err)
				require.Equal(t, test.wantReceipt, receipt)
				require.Equal(t, test.wantInterrupts, native.interrupts)
			}
			if test.wantActive != "" {
				observe(test.wantActive, "turn/completed", agent.StateIdle)
				receipt, err := driver.Cancel(ctx, native.ID())
				require.NoError(t, err)
				require.Equal(t, idleReceipt, receipt)
				require.Equal(t, test.wantInterrupts, native.interrupts)
			}
		})
	}
}
