package server

import (
	"testing"

	"github.com/stretchr/testify/require"

	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/runtime"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

func TestPromptRecoveryRequiresOriginalTarget(t *testing.T) {
	binding := sessionpkg.SessionBinding{ID: "binding", SessionID: "native", SessionUID: "default/router", Generation: 3, StartEventID: "start"}
	original := eventAttempt{
		ID: "attempt", PromptID: "original-prompt", BindingID: binding.ID, BindingGeneration: binding.Generation,
		StartEventID: binding.StartEventID, SessionID: binding.SessionID, SessionUID: binding.SessionUID,
		Method: "start_or_steer", InputHash: "input-digest",
	}
	require.Equal(t, "original-prompt", original.recoverablePrompt(binding))
	for _, edit := range []func(*eventAttempt){
		func(attempt *eventAttempt) { attempt.BindingID = "changed" },
		func(attempt *eventAttempt) { attempt.BindingGeneration++ },
		func(attempt *eventAttempt) { attempt.BindingGeneration = 0 },
		func(attempt *eventAttempt) { attempt.SessionID = "changed" },
		func(attempt *eventAttempt) { attempt.SessionUID = "default/other" },
		func(attempt *eventAttempt) { attempt.StartEventID = "changed" },
		func(attempt *eventAttempt) { attempt.Method = "inject" },
		func(attempt *eventAttempt) { attempt.InputHash = "" },
		func(attempt *eventAttempt) { attempt.DeferredBy = "new-work" },
		func(attempt *eventAttempt) { attempt.ErrorReason = "prompt_acceptance_unconfirmed" },
	} {
		changed := original
		edit(&changed)
		require.Empty(t, changed.recoverablePrompt(binding))
	}
	original.BindingGeneration = 0
	binding.Generation = 0
	require.Empty(t, original.recoverablePrompt(binding))
}

func TestOperatorRetryRequiresCurrentBindingGeneration(t *testing.T) {
	binding := sessionpkg.SessionBinding{ID: "binding", SessionID: "native", SessionUID: "default/router", Generation: 3, StartEventID: "start"}
	attempt := eventAttempt{
		BindingID: binding.ID, StartEventID: binding.StartEventID,
		SessionID: binding.SessionID, SessionUID: binding.SessionUID, RetryApproved: true,
	}
	require.False(t, attempt.approvedRetry(binding))
	attempt.BindingGeneration = binding.Generation - 1
	require.False(t, attempt.approvedRetry(binding))
	attempt.BindingGeneration = binding.Generation
	require.True(t, attempt.approvedRetry(binding))
}

func TestPromptRecoveryDoesNotSettleUnknown(t *testing.T) {
	attempt := sessionpkg.Attempt{ID: "dispatch-attempt", PromptID: "original-prompt"}
	rejection := &runtime.OperationError{Code: "outcome_unknown", Reason: "operation_unconfirmed"}
	for _, test := range []struct {
		name    string
		receipt rpcwire.PromptReceipt
		err     error
	}{
		{name: "no receipt", err: rejection},
		{name: "unknown acceptance", receipt: rpcwire.PromptReceipt{PromptID: attempt.PromptID, Evidence: rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceUnknown}}},
		{name: "other prompt", receipt: rpcwire.PromptReceipt{PromptID: "other-prompt", Evidence: rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			settled := classifyPromptAttempt(attempt, test.receipt, test.err)
			require.NotEqual(t, "delivered", settled.Status)
			require.NotEmpty(t, settled.ObservationGap)
		})
	}
	accepted := rpcwire.PromptReceipt{PromptID: attempt.PromptID, Evidence: rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes}}
	require.Equal(t, "delivered", classifyPromptAttempt(attempt, accepted, nil).Status)
}
