package agentrelay

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

type canceledReplayProvider struct {
	agent.Core
	cancel context.CancelFunc
}

func (p canceledReplayProvider) ResumeWithReplay(context.Context, agent.ResumeOptions) (agent.ReplaySession, error) {
	p.cancel()
	return nil, &agent.Error{
		Code:   agent.ErrorOutcomeUnknown,
		Reason: "resume_outcome_unknown",
		Cause:  context.Canceled,
	}
}

func TestCanceledLoadRetainsUnknownResumeOwnership(t *testing.T) {
	read, cancel := context.WithCancel(t.Context())
	defer cancel()
	driver := NewCore(canceledReplayProvider{cancel: cancel}, Options{Prepare: func(runtime.SessionSpec, *agent.OpenOptions) error { return nil }})
	driver.started = true
	session := driver.NewSession(runtime.Address{Namespace: "one", SessionName: "loaded"})
	_, err := session.Open(read, runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: t.TempDir()}, ResumeID: "native", LoadID: "load"})
	require.ErrorIs(t, err, context.Canceled)
	var operation *runtime.OperationError
	require.ErrorAs(t, err, &operation)
	require.Equal(t, "outcome_unknown", operation.Code)
	require.Error(t, session.CancelHistoryLoad(t.Context()))
	require.Error(t, driver.Stop(t.Context()))
}
