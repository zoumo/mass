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
	receipt agent.InputReceipt
	err     error
	onStart func()
	control agent.InterruptReceipt
	failure error
	options []agent.InterruptOptions
}

func (s *receiptSession) StartOrSteer(context.Context, agent.Input) (agent.InputReceipt, error) {
	if s.onStart != nil {
		s.onStart()
	}
	return s.receipt, s.err
}

func (s *receiptSession) Interrupt(_ context.Context, options agent.InterruptOptions) (agent.InterruptReceipt, error) {
	s.options = append(s.options, options)
	return s.control, s.failure
}

func TestForceArchiveInterruptAfterUserCancel(t *testing.T) {
	native := &receiptSession{failure: io.ErrClosedPipe}
	session := &Session{native: native, relay: &Relay{done: make(chan struct{})}}
	_, err := session.Cancel(t.Context())
	require.Error(t, err)
	session.InterruptForArchive(t.Context())
	require.Equal(t, []agent.InterruptOptions{{OncePerTarget: true}, {}}, native.options)
}

func TestCancelUsesInterruptEvidenceForRetry(t *testing.T) {
	native := &receiptSession{failure: &agent.Error{Code: agent.ErrorUnavailable}}
	session := &Session{native: native, relay: &Relay{done: make(chan struct{})}}
	for _, sent := range []*bool{new(false), nil, new(true)} {
		native.control = agent.InterruptReceipt{Acceptance: agent.Acceptance{Sent: sent}}
		got, err := session.Cancel(t.Context())
		require.Equal(t, sent, got.Acceptance.Sent)
		if sent != nil && !*sent {
			require.ErrorContains(t, err, "not_sent")
		} else {
			require.ErrorContains(t, err, "outcome_unknown")
		}
	}
}

func TestSessionPreservesEverySDKInputResult(t *testing.T) {
	for _, result := range []agent.InputResult{agent.InputApplied, agent.InputNotApplied} {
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

func (*receiptSession) Status() agent.SessionStatus { return (agent.SessionStatus{}).Clone() }

func (*relaySession) Status() agent.SessionStatus { return (agent.SessionStatus{}).Clone() }
