package agentrelay

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

type canceledResumeProvider struct {
	agent.Core
	cancel context.CancelFunc
}

func (p canceledResumeProvider) Resume(context.Context, agent.ResumeOptions) (agent.Session, error) {
	p.cancel()
	return nil, &agent.Error{
		Code:   agent.ErrorOutcomeUnknown,
		Reason: "resume_outcome_unknown",
		Cause:  context.Canceled,
	}
}

func TestCanceledResumeRetainsUnknownResumeOwnership(t *testing.T) {
	read, cancel := context.WithCancel(t.Context())
	defer cancel()
	driver := NewCore(canceledResumeProvider{cancel: cancel}, Options{Prepare: func(runtime.SessionSpec, *agent.OpenOptions) error { return nil }})
	driver.started = true
	session := driver.NewSession(runtime.Address{Namespace: "one", SessionName: "loaded"})
	_, err := session.Open(read, runtime.OpenRequest{Spec: runtime.SessionSpec{Cwd: t.TempDir()}, ResumeID: "native"})
	require.ErrorIs(t, err, context.Canceled)
	var operation *runtime.OperationError
	require.ErrorAs(t, err, &operation)
	require.Equal(t, "outcome_unknown", operation.Code)
	require.Error(t, session.Close(t.Context()))
	require.Error(t, driver.Stop(t.Context()))
}
