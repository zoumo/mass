package agentrelay

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	nativeclaude "github.com/zoumo/agent-sdk-go/client/claude"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type receiptSession struct {
	agent.Session
	receipt          agent.InputReceipt
	err              error
	interrupts       int
	interruptFailure *agent.InterruptReceipt
}

func (s *receiptSession) StartOrSteer(context.Context, agent.Input) (agent.InputReceipt, error) {
	return s.receipt, s.err
}

func (s *receiptSession) Interrupt(context.Context, agent.InterruptOptions) (agent.InterruptReceipt, error) {
	s.interrupts++
	if s.interruptFailure != nil {
		return *s.interruptFailure, &agent.Error{Code: agent.ErrorUnavailable}
	}
	return agent.InterruptReceipt{Target: "original-work", Result: agent.InterruptAcknowledged}, nil
}

func TestCancelUsesInterruptEvidenceForRetry(t *testing.T) {
	failure := &agent.InterruptReceipt{Acceptance: agent.Acceptance{Sent: runtime.Bool(false)}}
	native := &receiptSession{interruptFailure: failure}
	session := &Session{native: native, core: &Core{}, relay: &Relay{done: make(chan struct{})}}
	unsent, err := session.Cancel(t.Context())
	require.Error(t, err)
	require.Equal(t, runtime.Bool(false), unsent.Acceptance.Sent)
	failure.Acceptance.Sent = runtime.Bool(true)
	for range 2 {
		unknown, err := session.Cancel(t.Context())
		require.Error(t, err)
		require.Equal(t, runtime.Bool(true), unknown.Acceptance.Sent)
		require.Nil(t, unknown.Acceptance.NativeAccepted)
	}
	require.Equal(t, 2, native.interrupts)
}

func TestNotAppliedInputDoesNotRedispatchInterrupt(t *testing.T) {
	native := &receiptSession{receipt: agent.InputReceipt{Result: agent.InputNotApplied}}
	session := &Session{native: native, core: &Core{}, relay: &Relay{done: make(chan struct{})}}
	first, err := session.Cancel(t.Context())
	require.NoError(t, err)
	require.Equal(t, "controlAcknowledged", first.Result)
	require.Equal(t, "original-work", first.Target)
	_, err = session.SendPrompt(t.Context(), runtime.Input{Content: []events.ContentBlock{events.Text("prompt")}})
	require.NoError(t, err)
	second, err := session.Cancel(t.Context())
	require.NoError(t, err)
	require.Equal(t, first, second)
	require.Equal(t, 1, native.interrupts)
}

func TestSessionPreservesEverySDKInputResult(t *testing.T) {
	for _, result := range []agent.InputResult{agent.InputAppliedCurrentWork, agent.InputAppliedNewWork, agent.InputAppliedBestEffort, agent.InputNotApplied} {
		t.Run(string(result), func(t *testing.T) {
			sent := result != agent.InputNotApplied
			native := &receiptSession{receipt: agent.InputReceipt{Result: result, Acceptance: agent.Acceptance{Sent: &sent}}}
			session := &Session{native: native, core: &Core{}, relay: &Relay{done: make(chan struct{})}}
			receipt, err := session.SendPrompt(t.Context(), runtime.Input{Content: []events.ContentBlock{events.Text("prompt")}})
			require.NoError(t, err)
			require.Equal(t, result, receipt.Result)
			require.Equal(t, &sent, receipt.Acceptance.Sent)
			require.Nil(t, receipt.Acceptance.NativeAccepted)
		})
	}
}

func TestClaudePromptFailurePreservesDispatchEvidence(t *testing.T) {
	cases := []struct {
		name     string
		code     agent.ErrorCode
		dispatch *nativeclaude.DispatchError
		sent     *bool
		wantSent *bool
	}{
		{
			name: "outbound frame rejected before write", code: agent.ErrorResourceExhausted,
			dispatch: &nativeclaude.DispatchError{
				Op: "submit", State: nativeclaude.NotSent,
				Err: &nativeclaude.ResourceLimitError{Resource: "outbound frame bytes", Limit: 4 << 20},
			},
			sent: runtime.Bool(false), wantSent: runtime.Bool(false),
		},
		{
			name: "uncertain dispatch", code: agent.ErrorOutcomeUnknown,
			dispatch: &nativeclaude.DispatchError{Op: "submit", State: nativeclaude.OutcomeUnknown, Err: io.ErrShortWrite},
		},
		{
			name: "observed write with uncertain outcome", code: agent.ErrorOutcomeUnknown,
			sent: runtime.Bool(true), wantSent: runtime.Bool(true),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sdkErr := &agent.Error{Code: tc.code, Reason: "start_or_steer_failed", Message: "Prompt failed"}
			if tc.dispatch != nil {
				sdkErr.Cause = tc.dispatch
			}
			native := &receiptSession{receipt: agent.InputReceipt{Acceptance: agent.Acceptance{Sent: tc.sent}}, err: sdkErr}
			session := &Session{native: native, core: &Core{}, relay: &Relay{done: make(chan struct{})}}
			receipt, err := session.SendPrompt(t.Context(), runtime.Input{Content: []events.ContentBlock{events.Text("prompt")}})
			var public *runtime.OperationError
			require.ErrorAs(t, err, &public)
			require.Equal(t, string(tc.code), public.Code)
			require.Equal(t, runtime.InputReceipt{Acceptance: runtime.Acceptance{Sent: tc.wantSent}}, receipt)
		})
	}
}

type relaySession struct {
	agent.Session
	events chan agent.Event
}

func (*relaySession) Wait(context.Context) error { return nil }
func (*relaySession) ID() string                 { return "healthy" }

func (s *relaySession) Events() (agent.EventStream, error) { return s, nil }
func (s *relaySession) Next(ctx context.Context) (agent.Event, error) {
	select {
	case e, ok := <-s.events:
		if !ok {
			return agent.Event{}, io.EOF
		}
		return e, nil
	case <-ctx.Done():
		return agent.Event{}, ctx.Err()
	}
}
