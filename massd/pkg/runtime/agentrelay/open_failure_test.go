package agentrelay

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	agentclaude "github.com/zoumo/agent-sdk-go/agent/claude"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

type openingFailureProvider struct {
	agent.Core
	err error
}

func (provider openingFailureProvider) Open(context.Context, agent.OpenOptions) (agent.Session, error) {
	return nil, provider.err
}

func (provider openingFailureProvider) Resume(context.Context, agent.ResumeOptions) (agent.Session, error) {
	return nil, provider.err
}

func (provider openingFailureProvider) ResumeWithReplay(context.Context, agent.ResumeOptions) (agent.ReplaySession, error) {
	return nil, provider.err
}

func TestOpenFailureRequiresIndependentSDKEvidence(t *testing.T) {
	for _, test := range []struct {
		name                               string
		code                               agent.ErrorCode
		reason                             string
		cause                              error
		withoutEvidence, released, missing bool
	}{
		{name: "missing in selected scope", code: agent.ErrorFailedPrecondition, released: true, missing: true},
		{name: "missing reason without evidence", code: agent.ErrorFailedPrecondition, reason: agentclaude.ErrorReasonResumePreflightMissing, cause: fs.ErrNotExist, withoutEvidence: true},
		{name: "invalid scope", code: agent.ErrorFailedPrecondition, reason: agentclaude.ErrorReasonResumePreflightQueryFailed, cause: fs.ErrNotExist, released: true},
		{name: "permission denied", code: agent.ErrorFailedPrecondition, reason: agentclaude.ErrorReasonResumePreflightQueryFailed, cause: fs.ErrPermission, released: true},
		{name: "identity mismatch", code: agent.ErrorNativeRejected, reason: agentclaude.ErrorReasonResumePreflightIdentityMismatch, released: true},
		{name: "unconfirmed rejection", code: agent.ErrorNativeRejected},
		{name: "unknown outcome with release", code: agent.ErrorOutcomeUnknown, released: true},
		{name: "unknown outcome without release", code: agent.ErrorOutcomeUnknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			var cause error = &agent.Error{Code: test.code, Reason: test.reason, Cause: test.cause}
			if !test.withoutEvidence {
				cause = &agent.OpenFailure{Cause: cause, Released: test.released, RecoveryMaterialMissing: test.missing}
			}
			provider := openingFailureProvider{err: fmt.Errorf("wrapped SDK error: %w", cause)}
			core := NewCore(provider, Options{Prepare: func(runtime.SessionSpec, *agent.OpenOptions) error { return nil }})
			core.started = true
			requests := []runtime.OpenRequest{{ResumeID: "existing"}, {ResumeID: "existing", LoadID: "load"}}
			if !test.missing {
				requests = append(requests, runtime.OpenRequest{})
			}
			for _, request := range requests {
				request.Spec.Cwd = t.TempDir()
				session := core.NewSession(runtime.Address{Namespace: "one", SessionName: "original"})
				_, err := session.Open(t.Context(), request)
				require.Error(t, err)
				require.Equal(t, test.released, errors.Is(err, runtime.ErrResourcesReleased))
				require.Equal(t, test.missing, errors.Is(err, runtime.ErrRecoveryMaterialMissing))
				if test.cause != nil {
					require.ErrorIs(t, err, test.cause)
				}
				var operation *runtime.OperationError
				require.ErrorAs(t, err, &operation)
				require.Equal(t, test.reason, operation.Reason)
				require.Equal(t, test.released, session.Close(t.Context()) == nil)
			}
		})
	}
}
