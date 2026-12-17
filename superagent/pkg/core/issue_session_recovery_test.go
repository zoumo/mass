package core

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestIssueSessionOwnerResumeDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result runtime.OperationError
		want   ResumeDiagnostic
	}{
		{
			name: "capacity", result: runtime.OperationError{Code: "conflict", Reason: runtime.ResumeReasonCapacity},
			want: ResumeDiagnostic{Classification: "temporarily_unavailable", Code: "conflict", Reason: runtime.ResumeReasonCapacity},
		},
		{
			name: "runtime unavailable", result: runtime.OperationError{Code: "conflict", Reason: runtime.ResumeReasonRuntimeUnavailable},
			want: ResumeDiagnostic{Classification: "temporarily_unavailable", Code: "conflict", Reason: runtime.ResumeReasonRuntimeUnavailable},
		},
		{
			name: "legacy native failure", result: runtime.OperationError{Code: "conflict", Reason: "native_open_failed"},
			want: ResumeDiagnostic{Classification: "failed", Code: "conflict", Reason: "native_open_failed"},
		},
		{
			name: "unknown reason", result: runtime.OperationError{Code: "conflict", Reason: "future_reason"},
			want: ResumeDiagnostic{Classification: "failed", Code: "conflict", Reason: "future_reason"},
		},
		{
			name: "wrong code", result: runtime.OperationError{Code: "future_code", Reason: runtime.ResumeReasonRecoveryMaterialMissing},
			want: ResumeDiagnostic{Classification: "failed", Code: "future_code", Reason: runtime.ResumeReasonRecoveryMaterialMissing},
		},
		{
			name: "reason containing a path", result: runtime.OperationError{Code: "conflict", Reason: "/private/provider/material.json"},
			want: ResumeDiagnostic{Classification: "failed", Code: "conflict"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, &tc.want, resumeDiagnostic(&tc.result))
		})
	}
}
