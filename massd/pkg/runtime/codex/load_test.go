package codex

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	sdk "github.com/zoumo/agent-sdk-go/client/codex"

	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/internal/recovery"
)

func TestResumeOutcomeUnknownUsesSDKDispatchEvidence(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"classified outcome unknown": {
			err:  &agent.Error{Code: agent.ErrorOutcomeUnknown},
			want: true,
		},
		"dispatched call wrapped by another classification": {
			err: &agent.Error{
				Code:  agent.ErrorInvalidArgument,
				Cause: &sdk.CallError{Dispatch: sdk.OutcomeUnknown},
			},
			want: true,
		},
		"explicit not sent": {
			err:  &sdk.CallError{Dispatch: sdk.NotSent},
			want: false,
		},
		"unclassified": {
			err:  errors.New("local validation failed"),
			want: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, resumeOutcomeUnknown(tc.err))
		})
	}
}

type canceledReplayProvider struct {
	agent.Core
	cancel context.CancelFunc
}

func (p canceledReplayProvider) ResumeWithReplay(context.Context, agent.ResumeOptions) (agent.Session, agent.HistoryReader, error) {
	p.cancel()
	return nil, nil, &agent.Error{
		Code:   agent.ErrorOutcomeUnknown,
		Reason: "resume_outcome_unknown",
		Cause:  context.Canceled,
	}
}

func TestCanceledLoadRetainsUnknownResumeOwnership(t *testing.T) {
	read, cancel := context.WithCancel(t.Context())
	defer cancel()
	driver := newDriver(recovery.Vault{Dir: t.TempDir(), Owner: "codex"}, options{}, canceledReplayProvider{cancel: cancel}, nil)
	driver.life = t.Context()
	driver.providerReady = true

	err := driver.LoadSession(read, "native", runtime.Address{Namespace: "one", SessionName: "loaded"}, runtime.SessionSpec{Cwd: t.TempDir()}, "load")
	require.ErrorIs(t, err, context.Canceled)
	var operation *runtime.OperationError
	require.ErrorAs(t, err, &operation)
	require.Equal(t, "outcome_unknown", operation.Code)
	stream, err := driver.Events()
	require.NoError(t, err)
	item, err := stream.Next(t.Context())
	require.NoError(t, err)
	require.NotNil(t, item.Control)
	require.Equal(t, "canceled", item.Control.Phase)
	require.ErrorContains(t, driver.CancelHistoryLoad(t.Context(), "native", "load"), "native resume outcome unknown")
}
