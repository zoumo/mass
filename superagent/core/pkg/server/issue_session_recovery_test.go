package server

import (
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestIssueSessionOwnerResumeDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result runtime.OperationError
		want   sessionpkg.ResumeDiagnostic
	}{
		{
			name: "capacity", result: runtime.OperationError{Code: "conflict", Reason: runtime.ResumeReasonCapacity},
			want: sessionpkg.ResumeDiagnostic{Classification: "temporarily_unavailable", Code: "conflict", Reason: runtime.ResumeReasonCapacity},
		},
		{
			name: "runtime unavailable", result: runtime.OperationError{Code: "conflict", Reason: runtime.ResumeReasonRuntimeUnavailable},
			want: sessionpkg.ResumeDiagnostic{Classification: "temporarily_unavailable", Code: "conflict", Reason: runtime.ResumeReasonRuntimeUnavailable},
		},
		{
			name: "legacy native failure", result: runtime.OperationError{Code: "conflict", Reason: "native_open_failed"},
			want: sessionpkg.ResumeDiagnostic{Classification: "failed", Code: "conflict", Reason: "native_open_failed"},
		},
		{
			name: "unknown reason", result: runtime.OperationError{Code: "conflict", Reason: "future_reason"},
			want: sessionpkg.ResumeDiagnostic{Classification: "failed", Code: "conflict", Reason: "future_reason"},
		},
		{
			name: "wrong code", result: runtime.OperationError{Code: "future_code", Reason: runtime.ResumeReasonRecoveryMaterialMissing},
			want: sessionpkg.ResumeDiagnostic{Classification: "failed", Code: "future_code", Reason: runtime.ResumeReasonRecoveryMaterialMissing},
		},
		{
			name: "reason containing a path", result: runtime.OperationError{Code: "conflict", Reason: "/private/provider/material.json"},
			want: sessionpkg.ResumeDiagnostic{Classification: "failed", Code: "conflict"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, &tc.want, resumeDiagnostic(&tc.result))
		})
	}
}
