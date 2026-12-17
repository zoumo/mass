package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOperatorRecoveryAdmission(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(ctx, testStoreConfig(t), TelemetryOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	var id string
	require.NoError(t, store.db.QueryRowContext(ctx, "SELECT id FROM session_bindings WHERE role='router'").Scan(&id))
	request := RecoveryRequest{
		SessionBindingID: id, OperationID: "first", Mode: "replace",
		Reconciliation: "reviewed", AcceptPossibleDuplicate: true,
	}
	first, _, _, err := store.beginRecovery(ctx, request)
	require.NoError(t, err)
	first.Status = "blocked"
	require.NoError(t, store.saveRecoveryFailure(ctx, first))
	resumed, _, _, err := store.beginRecovery(ctx, request)
	require.NoError(t, err)
	require.Equal(t, first, resumed)

	next := request
	next.OperationID = "second"
	operation, binding, _, err := store.beginRecovery(ctx, next)
	require.NoError(t, err)
	_, _, _, err = store.beginRecovery(ctx, request)
	require.Equal(t, "stale_binding", errorCode(err))
	request.StopRuntime = true
	_, _, _, err = store.beginRecovery(ctx, request)
	require.Equal(t, "conflict", errorCode(err))

	// A concurrent request already passed its HTTP lookup before completion.
	operation.Close = &BindingClose{At: now(), Method: "preparation_never_started"}
	completed, err := store.completeRecovery(ctx, binding, operation)
	require.NoError(t, err)
	require.NotEmpty(t, completed.ReplacementSessionBindingID)
	replayed, _, _, err := store.beginRecovery(ctx, next)
	require.NoError(t, err)
	require.Equal(t, completed, replayed)
}
