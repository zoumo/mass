package corefixture

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/superagent/core/pkg/model"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
	ticketpkg "github.com/zoumo/mass/superagent/core/pkg/ticket"
)

func TicketLifecycle(op string, t ticketpkg.Ticket) ticketpkg.TicketRequest {
	return ticketpkg.TicketRequest{OperationID: op, TicketID: t.ID, ExpectedRevision: t.Revision, Content: WorkContent(op)}
}

func StartRequest(op string, t ticketpkg.Ticket) ticketpkg.TicketRequest {
	return ticketpkg.TicketRequest{OperationID: op, TicketID: t.ID, ExpectedRevision: t.Revision, Content: WorkContent("Run the checks and record exact output.")}
}

func RecoverRoleBinding(t *testing.T, p *Process, operatorFile string, req sessionpkg.RecoveryRequest) sessionpkg.Recovery {
	t.Helper()
	args := []string{
		"recover-input", req.SessionBindingID, "--endpoint", p.Endpoint, "--operator-token-file", operatorFile,
		"--mode", req.Mode, "--operation-id", req.OperationID, "--reconciliation", req.Reconciliation, "--accept-possible-duplicate",
	}
	if req.StopRuntime {
		args = append(args, "--stop-runtime")
	}
	binary := BuildCoreWithGates(t)
	deadline := time.Now().Add(8 * time.Second)
	out, err := Command(t.Context(), binary, args...).CombinedOutput()
	for err != nil && recoveryContention(out) != "" && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
		out, err = Command(t.Context(), binary, args...).CombinedOutput()
	}
	require.NoError(t, err, "%s", out)
	var recovery sessionpkg.Recovery
	require.NoError(t, json.Unmarshal(out, &recovery))
	require.Equal(t, "completed", recovery.Status)
	require.Equal(t, req.SessionBindingID, recovery.SessionBindingID)
	return recovery
}

// RecoveryContention returns the message for temporary Core operation conflicts.
func RecoveryContention(status int, body []byte) string {
	if status != http.StatusConflict {
		return ""
	}
	return recoveryContention(body)
}

func recoveryContention(body []byte) string {
	var response struct {
		Error model.Error `json:"error"`
	}
	if json.Unmarshal(body, &response) != nil || response.Error.Code != "conflict" {
		return ""
	}
	switch response.Error.Message {
	case "binding has a Core operation in flight", "Core has conflicting Runtime operations", "Session has input or cancellation in flight":
		return response.Error.Message
	default:
		return ""
	}
}

func RecoveryFor(op, mode, bindingID string) sessionpkg.RecoveryRequest {
	return sessionpkg.RecoveryRequest{
		OperationID: op, SessionBindingID: bindingID, Mode: mode,
		Reconciliation: "Inspected the original binding and native ownership", AcceptPossibleDuplicate: true,
	}
}

func WaitObservedStop(t *testing.T, p *Process, collection, id string) sessionpkg.StopRequest {
	t.Helper()
	var result struct{ Stop *sessionpkg.StopRequest }
	require.Eventually(t, func() bool {
		result = ReadRecord[struct{ Stop *sessionpkg.StopRequest }](t, p, collection+"/"+id)
		return result.Stop != nil && result.Stop.Status == "observed"
	}, 8*time.Second, 25*time.Millisecond)
	return *result.Stop
}
