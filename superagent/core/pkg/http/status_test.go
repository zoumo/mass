package http

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestStatusContractsKeepWireFields(t *testing.T) {
	observed := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	value := WatchdogSnapshot{
		Enabled: true,
		Running: false,
		Latest:  &WatchdogCheck{ObservedAt: observed, Status: "no_finding", Reason: "clear"},
	}
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	require.JSONEq(t, `{"enabled":true,"running":false,"latest":{"observedAt":"2026-12-21T00:00:00Z","status":"no_finding","reason":"clear"}}`, string(raw))
}
