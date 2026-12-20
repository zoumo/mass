package corefixture

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func TicketLifecycle(op string, t ticketpkg.Ticket) ticketpkg.TicketRequest {
	return ticketpkg.TicketRequest{OperationID: op, TicketID: t.ID, ExpectedRevision: t.Revision, Content: WorkContent(op)}
}

func StartRequest(op string, t ticketpkg.Ticket) ticketpkg.TicketRequest {
	return ticketpkg.TicketRequest{OperationID: op, TicketID: t.ID, ExpectedRevision: t.Revision, Content: WorkContent("Run the checks and record exact output.")}
}

func RecoverRoleBinding(t *testing.T, p *Process, operatorFile string, req core.RecoveryRequest) core.Recovery {
	t.Helper()
	args := []string{
		"recover-input", req.SessionBindingID, "--endpoint", p.Endpoint, "--operator-token-file", operatorFile,
		"--mode", req.Mode, "--operation-id", req.OperationID, "--reconciliation", req.Reconciliation, "--accept-possible-duplicate",
	}
	if req.StopRuntime {
		args = append(args, "--stop-runtime")
	}
	out, err := Command(t.Context(), BuildCoreWithGates(t), args...).CombinedOutput()
	require.NoError(t, err, "%s", out)
	var recovery core.Recovery
	require.NoError(t, json.Unmarshal(out, &recovery))
	require.Equal(t, "completed", recovery.Status)
	require.Equal(t, req.SessionBindingID, recovery.SessionBindingID)
	return recovery
}

func RecoveryFor(op, mode, bindingID string) core.RecoveryRequest {
	return core.RecoveryRequest{
		OperationID: op, SessionBindingID: bindingID, Mode: mode,
		Reconciliation: "Inspected the original binding and native ownership", AcceptPossibleDuplicate: true,
	}
}

func WaitObservedStop(t *testing.T, p *Process, collection, id string) core.StopRequest {
	t.Helper()
	var result struct{ Stop *core.StopRequest }
	require.Eventually(t, func() bool {
		result = ReadRecord[struct{ Stop *core.StopRequest }](t, p, collection+"/"+id)
		return result.Stop != nil && result.Stop.Status == "observed"
	}, 8*time.Second, 25*time.Millisecond)
	return *result.Stop
}
