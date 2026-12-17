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

func TestCancelUsesSDKTargetAcrossWorkConfirmation(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		input    agent.InputReceipt
		observed agent.WorkEvidence
		target   string
	}{
		{"anonymous append", agent.InputReceipt{Result: agent.InputAppliedBestEffort}, agent.WorkEvidence{}, "A"},
		{"not applied", agent.InputReceipt{Result: agent.InputNotApplied}, agent.WorkEvidence{}, "A"},
		{"startup idle", agent.InputReceipt{WorkID: "B", Result: agent.InputAppliedNewWork}, agent.WorkEvidence{Status: agent.WorkInactive}, "B"},
		{"old idle", agent.InputReceipt{WorkID: "B", Result: agent.InputAppliedBestEffort}, agent.WorkEvidence{ID: "A", Status: agent.WorkInactive}, "B"},
		{"child", agent.InputReceipt{WorkID: "A", Result: agent.InputAppliedCurrentWork}, agent.WorkEvidence{ID: "child", Child: true}, "A"},
		{"already idle", agent.InputReceipt{WorkID: "B", Result: agent.InputAppliedBestEffort}, agent.WorkEvidence{ID: "B", Status: agent.WorkInactive}, ""},
		{"terminal reuse", agent.InputReceipt{WorkID: "A", Result: agent.InputAppliedNewWork}, agent.WorkEvidence{ID: "A", Status: agent.WorkTerminal}, "A"},
		{"late receipt", agent.InputReceipt{WorkID: "A", Result: agent.InputAppliedNewWork}, agent.WorkEvidence{ID: "B", Status: agent.WorkActive}, "B"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			native := &receiptSession{receipt: scenario.input, control: agent.InterruptReceipt{Target: "A", Acceptance: agent.Acceptance{Sent: new(true)}}, failure: &agent.Error{Code: agent.ErrorOutcomeUnknown}}
			session := &Session{native: native, relay: &Relay{done: make(chan struct{})}}
			first, err := session.Cancel(t.Context())
			require.ErrorContains(t, err, "outcome_unknown")
			require.Equal(t, "A", first.Target)
			reuse := scenario.target == first.Target && scenario.observed.Status != agent.WorkTerminal
			check := func() {
				t.Helper()
				got, err := session.Cancel(t.Context())
				if reuse {
					require.ErrorContains(t, err, "outcome_unknown")
					require.Equal(t, first, got)
					return
				}
				require.NoError(t, err)
				require.Equal(t, scenario.target, got.Target)
				if scenario.target == "" {
					require.Equal(t, "noActiveWork", got.Result)
					require.Equal(t, new(false), got.Acceptance.Sent)
				} else {
					require.Equal(t, "controlAcknowledged", got.Result)
				}
			}
			native.onStart = func() {
				if !reuse {
					native.failure = nil
					native.control = agent.InterruptReceipt{Target: scenario.target, Result: agent.InterruptAcknowledged, Acceptance: agent.Acceptance{Sent: new(true)}}
				}
				if scenario.target == "" {
					native.control = agent.InterruptReceipt{Result: agent.InterruptNoActiveWork, Acceptance: agent.Acceptance{Sent: new(false)}}
				}
				check()
				if scenario.observed != (agent.WorkEvidence{}) {
					event := testEvent(t)
					event.Work = &scenario.observed
					if !scenario.observed.Child {
						event.ItemID = ""
						state := agent.StateIdle
						if scenario.observed.Status == agent.WorkActive {
							state = agent.StateRunning
						}
						event.Payload = agent.StateUpdatePayload{State: state}
					}
					mapped, err := MapEvent(runtime.Address{Namespace: "one", SessionName: "demo"}, events.NewSource(), event)
					require.NoError(t, err)
					require.Equal(t, &scenario.observed, mapped.Work)
				}
			}
			_, err = session.SendPrompt(t.Context(), runtime.Input{Content: []events.ContentBlock{events.Text("work")}})
			require.NoError(t, err)
			check()
			require.Len(t, native.options, 3)
			for _, options := range native.options {
				require.True(t, options.OncePerTarget)
			}
		})
	}
}

func TestCancelUsesInterruptEvidenceForRetry(t *testing.T) {
	native := &receiptSession{failure: &agent.Error{Code: agent.ErrorUnavailable}}
	session := &Session{native: native, relay: &Relay{done: make(chan struct{})}}
	for _, sent := range []*bool{new(false), nil, new(true)} {
		native.control = agent.InterruptReceipt{Target: "A", Acceptance: agent.Acceptance{Sent: sent}}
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

func (*receiptSession) Status() agent.SessionStatus { return (agent.SessionStatus{}).Clone() }

func (*relaySession) Status() agent.SessionStatus { return (agent.SessionStatus{}).Clone() }
