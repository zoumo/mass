package agentrelay

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	sdk "github.com/zoumo/agent-sdk-go/client/codex"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

type promptSDKSession struct {
	configSDKSession
	promptReceipt agent.InputReceipt
	promptErr     error
}

func (s *promptSDKSession) StartOrSteer(context.Context, agent.Input) (agent.InputReceipt, error) {
	return s.promptReceipt, s.promptErr
}

func TestPromptFailurePreservesDispatchEvidence(t *testing.T) {
	cases := []struct {
		name     string
		code     agent.ErrorCode
		dispatch sdk.DispatchState
		cause    error
		sent     *bool
		wantSent *bool
	}{
		{
			name: "outbound frame rejected before write", code: agent.ErrorUnavailable,
			dispatch: sdk.NotSent, cause: sdk.ErrFrameTooLarge, sent: runtime.Bool(false), wantSent: runtime.Bool(false),
		},
		{
			name: "uncertain dispatch", code: agent.ErrorOutcomeUnknown,
			dispatch: sdk.OutcomeUnknown, cause: context.DeadlineExceeded,
		},
		{
			name: "observed write with uncertain outcome", code: agent.ErrorOutcomeUnknown,
			dispatch: sdk.OutcomeUnknown, cause: context.DeadlineExceeded, sent: runtime.Bool(true), wantSent: runtime.Bool(true),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sdkErr := &agent.Error{
				Code: tc.code, Reason: "start_or_steer_failed", Message: "Prompt failed",
				Cause: &sdk.CallError{Method: "turn/start", Dispatch: tc.dispatch, Cause: tc.cause},
			}
			native := &promptSDKSession{
				promptReceipt: agent.InputReceipt{Acceptance: agent.Acceptance{Sent: tc.sent}},
				promptErr:     sdkErr,
			}
			relay, err := Start(t.Context(), Config{
				Session: native,
				Address: runtime.Address{Namespace: "one", SessionName: "prompt"},
				Sink:    func(context.Context, events.SessionEvent) error { return nil },
			})
			require.NoError(t, err)
			t.Cleanup(func() { relay.Close(); <-relay.Done() })
			session := &Session{core: &Core{options: Options{EventSource: func(event events.SessionEvent) events.Source { return event.Source() }}}, native: native, relay: relay}
			receipt, err := session.SendPrompt(t.Context(), runtime.Input{Content: []events.ContentBlock{events.Text("prompt")}})
			var public *runtime.OperationError
			require.ErrorAs(t, err, &public)
			require.Equal(t, string(tc.code), public.Code)
			require.ErrorIs(t, err, tc.cause)
			require.Equal(t, runtime.InputReceipt{Acceptance: runtime.Acceptance{Sent: tc.wantSent}}, receipt)
		})
	}
}

func TestPromptReturnsAssociationForIdentifiedTurn(t *testing.T) {
	for _, tc := range []struct {
		result agent.InputResult
		work   string
	}{
		{result: agent.InputAppliedNewWork, work: "turn-id"},
		{result: agent.InputAppliedCurrentWork, work: "turn-id"},
		{result: agent.InputAppliedBestEffort},
	} {
		t.Run(string(tc.result), func(t *testing.T) {
			native := &promptSDKSession{promptReceipt: agent.InputReceipt{
				Submission: "turn-id",
				Result:     tc.result,
				Acceptance: agent.Acceptance{Sent: runtime.Bool(true)},
			}}
			relay, err := Start(t.Context(), Config{
				Session: native,
				Address: runtime.Address{Namespace: "one", SessionName: "prompt"},
				Sink:    func(context.Context, events.SessionEvent) error { return nil },
			})
			require.NoError(t, err)
			t.Cleanup(func() { relay.Close(); <-relay.Done() })
			session := &Session{core: &Core{options: Options{EventSource: func(event events.SessionEvent) events.Source { return event.Source() }}}, native: native, relay: relay}
			receipt, err := session.SendPrompt(t.Context(), runtime.Input{Content: []events.ContentBlock{events.Text("prompt")}})
			require.NoError(t, err)
			require.Equal(t, tc.work, receipt.Work)
			wire, err := json.Marshal(receipt)
			require.NoError(t, err)
			expected, err := json.Marshal(MapInputReceipt(native.promptReceipt))
			require.NoError(t, err)
			require.JSONEq(t, string(expected), string(wire))
		})
	}
}
