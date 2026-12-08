package claude

import (
	"fmt"
	"io/fs"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	agentclaude "github.com/zoumo/agent-sdk-go/agent/claude"
)

func TestClaudeRecoveryMissingUsesSDKReason(t *testing.T) {
	for _, test := range []struct {
		name    string
		reason  string
		cause   error
		missing bool
	}{
		{name: "missing in selected scope", reason: agentclaude.ErrorReasonResumePreflightMissing, cause: fs.ErrNotExist, missing: true},
		{name: "invalid scope", reason: agentclaude.ErrorReasonResumePreflightQueryFailed, cause: fs.ErrNotExist},
		{name: "permission denied", reason: agentclaude.ErrorReasonResumePreflightQueryFailed, cause: fs.ErrPermission},
		{name: "identity mismatch", reason: agentclaude.ErrorReasonResumePreflightIdentityMismatch},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := fmt.Errorf("wrapped SDK error: %w", &agent.Error{
				Code:   agent.ErrorFailedPrecondition,
				Reason: test.reason,
				Cause:  &agentclaude.ResumePreflightError{Cause: test.cause},
			})
			require.Equal(t, test.missing, claudeRecoveryMissing(err))
		})
	}
	require.False(t, claudeRecoveryMissing(fs.ErrNotExist))
}
