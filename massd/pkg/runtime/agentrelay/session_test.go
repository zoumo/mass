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
	interruptTarget  string
	interruptFailure *agent.InterruptReceipt
	onStart          func()
	onInterrupt      func()
}

func (s *receiptSession) StartOrSteer(context.Context, agent.Input) (agent.InputReceipt, error) {
	if s.onStart != nil {
		s.onStart()
	}
	return s.receipt, s.err
}

func (s *receiptSession) Interrupt(context.Context, agent.InterruptOptions) (agent.InterruptReceipt, error) {
	s.interrupts++
	if s.onInterrupt != nil {
		s.onInterrupt()
	}
	if s.interruptFailure != nil {
		return *s.interruptFailure, &agent.Error{Code: agent.ErrorUnavailable}
	}
	target := s.interruptTarget
	if target == "" {
		target = "original-work"
	}
	return agent.InterruptReceipt{Target: target, Result: agent.InterruptAcknowledged}, nil
}

func TestCancelAcrossAnonymousWork(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		idle       string
		rejected   bool
		wantTarget string
		calls      int
	}{
		{"append", "", false, "first", 1},
		{"rejected append", "", true, "first", 1},
		{"child work", "child", false, "first", 1},
		{"idle before submit", "before", false, "next", 2},
		{"idle during submit", "during", false, "next", 2},
		{"idle then cancel during submit", "early cancel", false, "next", 2},
		{"idle during rejected submit", "during", true, "", 1},
		{"idle after append", "after", false, "", 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			native := &receiptSession{
				receipt: agent.InputReceipt{
					Submission: "input-1", Result: agent.InputAppliedBestEffort,
					Acceptance: agent.Acceptance{Sent: runtime.Bool(true)},
				},
				interruptTarget: "first",
			}
			session := &Session{native: native, relay: &Relay{done: make(chan struct{})}, pipe: events.NewEventPipe(1)}
			input := runtime.Input{Content: []events.ContentBlock{events.Text("prompt")}}
			_, err := session.SendPrompt(t.Context(), input)
			require.NoError(t, err)
			first, err := session.Cancel(t.Context())
			require.NoError(t, err)
			require.Equal(t, "first", first.Target)
			idle := func() {
				t.Helper()
				event := testEvent(t)
				event.ItemID = ""
				event.Work = &agent.WorkEvidence{Status: agent.WorkInactive}
				if scenario.idle == "child" {
					event.Work = &agent.WorkEvidence{ID: "child", Child: true}
				}
				state := agent.StateIdle
				event.Payload = agent.StateUpdatePayload{PreviousState: agent.StateRunning, State: &state}
				mapped, err := MapEvent(runtime.Address{Namespace: "one", SessionName: "demo"}, events.NewSource(), event)
				require.NoError(t, err)
				require.NoError(t, session.send(t.Context(), mapped))
			}
			native.receipt.Submission = "input-2"
			native.interruptTarget = "next"
			if scenario.rejected {
				native.receipt = agent.InputReceipt{Result: agent.InputNotApplied, Acceptance: agent.Acceptance{Sent: runtime.Bool(false)}}
			}
			switch scenario.idle {
			case "before":
				idle()
			case "child", "during":
				native.onStart = idle
			case "early cancel":
				native.onStart = func() {
					idle()
					early, err := session.Cancel(t.Context())
					require.NoError(t, err)
					require.Equal(t, "next", early.Target)
				}
			}
			_, err = session.SendPrompt(t.Context(), input)
			require.NoError(t, err)
			if scenario.idle == "after" {
				idle()
			}
			for range 2 {
				receipt, err := session.Cancel(t.Context())
				require.NoError(t, err)
				require.Equal(t, scenario.wantTarget, receipt.Target)
				if scenario.wantTarget == "" {
					require.Equal(t, "noActiveWork", receipt.Result)
					require.Equal(t, runtime.Bool(false), receipt.Acceptance.Sent)
				}
			}
			require.Equal(t, scenario.calls, native.interrupts)
		})
	}
}

func TestCancelAcrossClaudeTargets(t *testing.T) {
	for _, timing := range []string{"before", "during", "after", "no idle yet", "append", "append settled", "already idle", "no target"} {
		t.Run(timing, func(t *testing.T) {
			native := &receiptSession{interruptTarget: "A"}
			session := &Session{native: native, relay: &Relay{done: make(chan struct{})}, pipe: events.NewEventPipe(4)}
			idle := func(id string) {
				t.Helper()
				event := testEvent(t)
				event.ItemID = ""
				event.Work = &agent.WorkEvidence{ID: id, Status: agent.WorkInactive}
				event.Payload = agent.StateUpdatePayload{PreviousState: agent.StateRunning, State: new(agent.StateIdle)}
				mapped, err := MapEvent(runtime.Address{Namespace: "one", SessionName: "demo"}, events.NewSource(), event)
				require.NoError(t, err)
				require.NoError(t, session.send(t.Context(), mapped))
			}
			submit := func(submission, work string) {
				t.Helper()
				native.receipt = agent.InputReceipt{Submission: submission, WorkID: work, Result: agent.InputAppliedBestEffort}
				got, err := session.SendPrompt(t.Context(), runtime.Input{Content: []events.ContentBlock{events.Text("prompt")}})
				require.NoError(t, err)
				require.Equal(t, work, got.WorkID)
			}
			submit("one", "A")
			first, err := session.Cancel(t.Context())
			require.NoError(t, err)
			require.Equal(t, "A", first.Target)
			work, want, calls := "B", "B", 2
			switch timing {
			case "before":
				idle("A")
			case "during":
				native.onStart = func() { idle("A") }
			case "append":
				work, want, calls = "A", "A", 1
			case "append settled":
				work, want, calls = "A", "", 1
				native.onStart = func() { idle("A") }
			case "already idle":
				want, calls = "", 1
				native.onStart = func() { idle("A"); idle("B") }
			case "no target":
				work, want, calls = "", "", 1
			}
			native.interruptTarget = work
			submit("two", work)
			if timing == "after" {
				idle("A")
			}
			for range 2 {
				got, err := session.Cancel(t.Context())
				require.NoError(t, err)
				require.Equal(t, want, got.Target)
			}
			if want != "" {
				idle(want)
			}
			got, err := session.Cancel(t.Context())
			require.NoError(t, err)
			require.Equal(t, "noActiveWork", got.Result)
			require.Equal(t, runtime.Bool(false), got.Acceptance.Sent)
			require.Equal(t, calls, native.interrupts)
		})
	}
}

func TestCancelAcrossStartupIdle(t *testing.T) {
	for _, timing := range []string{"during submission", "after receipt", "after interrupt", "after early interrupt"} {
		t.Run(timing, func(t *testing.T) {
			const target = "original-work"
			native := &receiptSession{receipt: agent.InputReceipt{WorkID: target, Result: agent.InputAppliedNewWork}}
			session := &Session{native: native, relay: &Relay{done: make(chan struct{})}, pipe: events.NewEventPipe(3)}
			observe := func(id string, status agent.WorkStatus) {
				t.Helper()
				event := testEvent(t)
				event.ItemID = ""
				event.Work = &agent.WorkEvidence{ID: id, Status: status}
				state := agent.StateIdle
				if status == agent.WorkActive {
					state = agent.StateRunning
				}
				event.Payload = agent.StateUpdatePayload{State: &state}
				mapped, err := MapEvent(runtime.Address{Namespace: "one", SessionName: "demo"}, events.NewSource(), event)
				require.NoError(t, err)
				require.NoError(t, session.send(t.Context(), mapped))
			}
			if timing == "during submission" {
				native.onStart = func() { observe("", agent.WorkInactive) }
			}
			if timing == "after early interrupt" {
				native.onStart = func() {
					got, err := session.Cancel(t.Context())
					require.NoError(t, err)
					require.Equal(t, target, got.Target)
					observe("", agent.WorkInactive)
				}
			}
			_, err := session.SendPrompt(t.Context(), runtime.Input{Content: []events.ContentBlock{events.Text("work")}})
			require.NoError(t, err)
			if timing == "after receipt" {
				observe("", agent.WorkInactive)
			}
			first, err := session.Cancel(t.Context())
			require.NoError(t, err)
			require.Equal(t, target, first.Target)
			if timing == "after interrupt" {
				observe("", agent.WorkInactive)
			}
			observe(target, agent.WorkActive)
			second, err := session.Cancel(t.Context())
			require.NoError(t, err)
			require.Equal(t, first, second)
			observe("", agent.WorkInactive)
			idle, err := session.Cancel(t.Context())
			require.NoError(t, err)
			require.Equal(t, "noActiveWork", idle.Result)
			require.Equal(t, 1, native.interrupts)
		})
	}
}

func TestCancelDuringWorkConfirmation(t *testing.T) {
	active := agent.WorkEvidence{ID: "original-work", Status: agent.WorkActive}
	other := agent.WorkEvidence{ID: "other", Status: agent.WorkActive}
	terminal := agent.WorkEvidence{ID: active.ID, Status: agent.WorkTerminal}
	child := agent.WorkEvidence{ID: "child", Child: true}
	for _, scenario := range []struct {
		name  string
		work  []agent.WorkEvidence
		sent  bool
		reuse bool
	}{
		{"unknown", []agent.WorkEvidence{active}, true, true},
		{"child", []agent.WorkEvidence{child, active}, true, true},
		{"unsent", []agent.WorkEvidence{active}, false, false},
		{"different", []agent.WorkEvidence{other}, true, false},
		{"terminal-reuse-id", []agent.WorkEvidence{terminal, active}, true, false},
		{"replacement", []agent.WorkEvidence{other, active}, true, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			native := &receiptSession{
				receipt:          agent.InputReceipt{WorkID: active.ID, Result: agent.InputAppliedNewWork},
				interruptFailure: &agent.InterruptReceipt{Target: active.ID, Acceptance: agent.Acceptance{Sent: &scenario.sent}},
			}
			session := &Session{native: native, relay: &Relay{done: make(chan struct{})}, pipe: events.NewEventPipe(2)}
			native.onInterrupt = func() {
				for _, work := range scenario.work {
					event := testEvent(t)
					event.Work = &work
					if !work.Child {
						previous, next := agent.StateIdle, agent.StateRunning
						if work.Status == agent.WorkTerminal {
							previous, next = next, previous
						}
						event.ItemID = ""
						event.Payload = agent.StateUpdatePayload{PreviousState: previous, State: &next}
					}
					mapped, err := MapEvent(runtime.Address{Namespace: "one", SessionName: "demo"}, events.NewSource(), event)
					require.NoError(t, err)
					require.NoError(t, session.send(t.Context(), mapped))
				}
			}
			native.onStart = func() {
				first, err := session.Cancel(t.Context())
				require.Error(t, err)
				require.Equal(t, active.ID, first.Target)
				require.Equal(t, &scenario.sent, first.Acceptance.Sent)
			}
			_, err := session.SendPrompt(t.Context(), runtime.Input{Content: []events.ContentBlock{events.Text("work")}})
			require.NoError(t, err)
			native.onInterrupt = nil
			native.interruptFailure = nil
			again, err := session.Cancel(t.Context())
			if scenario.reuse {
				require.ErrorContains(t, err, "outcome_unknown")
				require.Equal(t, runtime.Bool(true), again.Acceptance.Sent)
				require.Equal(t, 1, native.interrupts)
			} else {
				require.NoError(t, err)
				require.Equal(t, "controlAcknowledged", again.Result)
				require.Equal(t, 2, native.interrupts)
			}
		})
	}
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
