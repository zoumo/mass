package session

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestClassifyAttemptKeepsAcceptanceAndDurableOutcome(t *testing.T) {
	sent := true
	accepted := true
	result := ClassifyAttempt(Attempt{ID: "attempt"}, runtime.Acceptance{Sent: &sent, NativeAccepted: &accepted}, "applied", true, nil)

	require.Equal(t, "attempt", result.ID)
	require.Equal(t, "delivered", result.Status)
	require.Empty(t, result.ErrorCode)
	require.Same(t, &sent, result.Acceptance.Sent)
}

func TestClassifyAttemptMarksUnconfirmedTransport(t *testing.T) {
	result := ClassifyAttempt(Attempt{ID: "attempt"}, runtime.Acceptance{}, "", true,
		&runtime.OperationError{Code: "outcome_unknown", Reason: "operation_unconfirmed"})

	require.Equal(t, "transport_unknown", result.Status)
	require.Equal(t, "massd_receipt_unconfirmed", result.ObservationGap)
}

func TestClassifyAttemptDistinguishesDeliveryBackpressureFromUnknownCapacityFailure(t *testing.T) {
	rejected := ClassifyAttempt(Attempt{}, runtime.Acceptance{}, "", true, runtime.Exhausted("session_delivery_backpressure"))
	require.Equal(t, "pending", rejected.Status)
	require.Equal(t, "resource_exhausted", rejected.ErrorCode)
	require.Empty(t, rejected.ObservationGap)

	unconfirmed := ClassifyAttempt(Attempt{}, runtime.Acceptance{}, "", true, runtime.Exhausted("provider_capacity"))
	require.Equal(t, "blocked_unknown", unconfirmed.Status)
	require.Equal(t, "missing_submission_evidence", unconfirmed.ObservationGap)
}

func TestPermanentHandshakeRejection(t *testing.T) {
	require.True(t, PermanentHandshakeRejection(errors.New("WebSocket handshake failed: 401 Unauthorized")))
	require.False(t, PermanentHandshakeRejection(errors.New("WebSocket handshake failed: 429 Too Many Requests")))
	require.False(t, PermanentHandshakeRejection(nil))
}
