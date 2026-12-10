package core

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestIssueResumeDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result issueOwnerRetryResult
		want   IssueResumeDiagnostic
	}{
		{
			name: "capacity", result: issueOwnerRetryResult{Outcome: issueOwnerRetryFailed, ErrorCode: "conflict", ErrorReason: runtime.ResumeReasonCapacity},
			want: IssueResumeDiagnostic{Classification: "temporarily_unavailable", Code: "conflict", Reason: runtime.ResumeReasonCapacity},
		},
		{
			name: "runtime unavailable", result: issueOwnerRetryResult{Outcome: issueOwnerRetryFailed, ErrorCode: "conflict", ErrorReason: runtime.ResumeReasonRuntimeUnavailable},
			want: IssueResumeDiagnostic{Classification: "temporarily_unavailable", Code: "conflict", Reason: runtime.ResumeReasonRuntimeUnavailable},
		},
		{
			name: "legacy native failure", result: issueOwnerRetryResult{Outcome: issueOwnerRetryFailed, ErrorCode: "conflict", ErrorReason: "native_open_failed"},
			want: IssueResumeDiagnostic{Classification: "failed", Code: "conflict", Reason: "native_open_failed"},
		},
		{
			name: "unknown reason", result: issueOwnerRetryResult{Outcome: issueOwnerRetryFailed, ErrorCode: "conflict", ErrorReason: "future_reason"},
			want: IssueResumeDiagnostic{Classification: "failed", Code: "conflict", Reason: "future_reason"},
		},
		{
			name: "wrong code", result: issueOwnerRetryResult{Outcome: issueOwnerRetryFailed, ErrorCode: "future_code", ErrorReason: runtime.ResumeReasonRecoveryMaterialMissing},
			want: IssueResumeDiagnostic{Classification: "failed", Code: "future_code", Reason: runtime.ResumeReasonRecoveryMaterialMissing},
		},
		{
			name: "reason containing a path", result: issueOwnerRetryResult{Outcome: issueOwnerRetryFailed, ErrorCode: "conflict", ErrorReason: "/private/provider/material.json"},
			want: IssueResumeDiagnostic{Classification: "failed", Code: "conflict"},
		},
		{
			name: "wait for observation", result: issueOwnerRetryResult{Outcome: issueOwnerRetryAccepted},
			want: IssueResumeDiagnostic{Classification: "waiting_online"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding := SessionBinding{Role: "issue", SessionID: "original", SessionUID: "original-uid"}
			state := issueOwnerRecheckState{
				SessionBinding: binding,
				Retry:          &issueOwnerUnknownRetry{SessionID: "original", SessionUID: "original-uid", issueOwnerRetryResult: tc.result},
			}
			require.Equal(t, &tc.want, inspectIssueResume(state))
			state.SessionUID = "different-uid"
			require.Nil(t, inspectIssueResume(state))
		})
	}
}

func TestIssueOwnerRebuildEligibility(t *testing.T) {
	failed := func(code, reason string) issueOwnerRetryResult {
		return issueOwnerRetryResult{Outcome: issueOwnerRetryFailed, ErrorCode: code, ErrorReason: reason}
	}
	for _, tc := range []struct {
		name   string
		result issueOwnerRetryResult
		want   bool
	}{
		{name: "known missing material", result: failed("conflict", resource.SessionReasonRecoveryMissing), want: true},
		{name: "resume missing material", result: failed("conflict", runtime.ResumeReasonRecoveryMaterialMissing), want: true},
		{name: "capacity", result: failed("conflict", runtime.ResumeReasonCapacity)},
		{name: "runtime unavailable", result: failed("conflict", runtime.ResumeReasonRuntimeUnavailable)},
		{name: "owner conflict", result: failed("conflict", runtime.ResumeReasonOwnerConflict)},
		{name: "native open failed", result: failed("conflict", "native_open_failed")},
		{name: "native resume rejected", result: failed("native_rejected", "resume_native_rejected")},
		{name: "unknown reason", result: failed("conflict", "future_reason")},
		{name: "wrong error code", result: failed("internal", resource.SessionReasonRecoveryMissing)},
		{name: "accepted", result: issueOwnerRetryResult{Outcome: issueOwnerRetryAccepted}},
		{name: "unconfirmed", result: issueOwnerRetryResult{Outcome: issueOwnerRetryUnconfirmed, ErrorCode: "outcome_unknown", ErrorReason: "operation_unconfirmed"}},
		{name: "settled", result: issueOwnerRetryResult{Outcome: issueOwnerRetrySettled}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retry := issueOwnerUnknownRetry{
				SessionID: "original", SessionUID: "original-uid",
				issueOwnerRetryResult: tc.result,
			}
			require.Equal(t, tc.want, issueOwnerRebuildEligible(&retry))
			require.False(t, issueOwnerRebuildEligible(nil))
		})
	}
}
