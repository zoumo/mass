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
		func(attempt *eventAttempt) { attempt.ErrorReason = promptSendUnconfirmed },
		func(attempt *eventAttempt) { attempt.RetryApproved = true },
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
	noResponse := &runtime.OperationError{Code: "outcome_unknown", Reason: "operation_unconfirmed"}
	unverified := &runtime.OperationError{Code: "outcome_unknown", Reason: "input_unverified"}
	written := rpcwire.PromptReceipt{PromptID: attempt.PromptID, Evidence: rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceUnknown}}
	accepted := rpcwire.PromptReceipt{PromptID: attempt.PromptID, Evidence: rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes}}
	for _, test := range []struct {
		name     string
		receipt  rpcwire.PromptReceipt
		err      error
		rejected bool
	}{
		{name: "no receipt", err: noResponse},
		{name: "unknown error with write evidence", receipt: written, err: unverified},
		{name: "failure with accepted evidence", receipt: accepted, err: unverified},
		{name: "unknown write", receipt: rpcwire.PromptReceipt{PromptID: attempt.PromptID, Evidence: rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceUnknown, Accepted: rpcwire.EvidenceYes}}},
		{name: "missing receipt evidence", receipt: rpcwire.PromptReceipt{PromptID: attempt.PromptID, Evidence: rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes}}},
		{name: "rejected", receipt: rpcwire.PromptReceipt{PromptID: attempt.PromptID, Evidence: rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceNo}}, rejected: true},
		{name: "other prompt", receipt: rpcwire.PromptReceipt{PromptID: "other-prompt", Evidence: rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			settled := classifyPromptAttempt(attempt, test.receipt, test.err)
			require.NotEqual(t, "delivered", settled.Status)
			require.Equal(t, acceptance(test.receipt.Evidence), settled.Acceptance)
			if !test.rejected {
				require.NotEmpty(t, settled.ObservationGap)
			}
		})
	}
	require.Equal(t, "delivered", classifyPromptAttempt(attempt, accepted, nil).Status)
	settled := classifyPromptAttempt(attempt, written, nil)
	require.Equal(t, "delivered", settled.Status)
	require.Equal(t, new(true), settled.Acceptance.Sent)
	require.Nil(t, settled.Acceptance.NativeAccepted)
}
