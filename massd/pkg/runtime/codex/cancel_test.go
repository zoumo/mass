package codex

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/agentrelay"
)

type cancelCore struct {
	agent.Core
	native agent.Session
}

func (*cancelCore) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (core *cancelCore) Open(context.Context, agent.OpenOptions) (agent.Session, error) {
	return core.native, nil
}

type cancelSDKSession struct {
	agent.Session
	updates chan agent.Event
	entered chan struct{}

	reply      chan struct{}
	first      agent.InterruptReceipt
	second     agent.InterruptReceipt
	interrupts int
}

func (*cancelSDKSession) Capabilities() agent.Capabilities     { return agent.Capabilities{} }
func (*cancelSDKSession) EffectiveTools() agent.EffectiveTools { return agent.EffectiveTools{} }
func (*cancelSDKSession) Close(context.Context) error          { return nil }

func (*cancelSDKSession) ID() string                 { return "native-thread" }
func (*cancelSDKSession) Wait(context.Context) error { return nil }

func (native *cancelSDKSession) Events() (agent.EventStream, error) { return native, nil }

func (native *cancelSDKSession) Next(ctx context.Context) (agent.Event, error) {
	select {
	case event, ok := <-native.updates:
		if !ok {
			return agent.Event{}, io.EOF
		}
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
			provider := &cancelCore{native: native}
			core := agentrelay.NewCore(provider, agentrelay.Options{Prepare: func(runtime.SessionSpec, *agent.OpenOptions) error { return nil }})
			_, err := core.Start(ctx)
			require.NoError(t, err)
			session := core.NewSession(runtime.Address{Namespace: "one", SessionName: "cancel"})
			stream := session.Events()
			_, err = session.Open(ctx, runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: t.TempDir()}})
			require.NoError(t, err)
			t.Cleanup(func() {
				close(native.updates)
				_, _ = stream.Next(context.Background())
				require.NoError(t, session.Close(context.Background()))
			})
			observe := func(turn string, status agent.WorkStatus, state agent.SessionState) {
				t.Helper()
				native.updates <- agent.Event{
					EventID: uuid.NewString(), SessionID: native.ID(), Time: time.Now(),
					Work:    &agent.WorkEvidence{ID: turn, Status: status},
					Payload: agent.StateUpdatePayload{State: &state},
				}
				item, err := stream.Next(ctx)
				require.NoError(t, err)
				require.Equal(t, turn, item.Event.Source().Work())
				require.Equal(t, status == agent.WorkTerminal, item.Event.Source().WorkTerminal())
			}
			observe(originalTurn, agent.WorkActive, agent.StateRunning)
			idle := agent.StateIdle
			for _, evidence := range []*agent.WorkEvidence{nil, {ID: originalTurn, Child: true}, {ID: originalTurn}} {
				native.updates <- agent.Event{
					EventID: uuid.NewString(), SessionID: native.ID(), Time: time.Now(),
					Work: evidence, Payload: agent.StateUpdatePayload{State: &idle},
				}
				_, err := stream.Next(ctx)
				require.NoError(t, err)
			}

			type outcome struct {
				receipt runtime.CancelReceipt
				err     error
			}
			returned := make(chan outcome, 1)
			go func() {
				receipt, err := session.Cancel(ctx)
				returned <- outcome{receipt, err}
			}()
			select {
			case <-native.entered:
			case <-ctx.Done():
				t.Fatalf("Cancel did not enter native Interrupt: %v", ctx.Err())
			}

			if test.completeOriginal {
				observe(originalTurn, agent.WorkTerminal, agent.StateIdle)
			}
			if test.nextState != "" {
				observe(nextTurn, agent.WorkActive, agent.StateRunning)
				observe(originalTurn, agent.WorkTerminal, agent.StateIdle)
			}
			if test.nextState == agent.StateIdle {
				observe(nextTurn, agent.WorkTerminal, agent.StateIdle)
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
				receipt, err := session.Cancel(ctx)
				require.NoError(t, err)
				require.Equal(t, test.wantReceipt, receipt)
				require.Equal(t, test.wantInterrupts, native.interrupts)
			}
			if test.wantActive != "" {
				work := test.wantActive
				if work == nextTurn {
					work = ""
				}
				observe(work, agent.WorkInactive, agent.StateIdle)
				receipt, err := session.Cancel(ctx)
				require.NoError(t, err)
				require.Equal(t, idleReceipt, receipt)
				require.Equal(t, test.wantInterrupts, native.interrupts)
			}
		})
	}
}
