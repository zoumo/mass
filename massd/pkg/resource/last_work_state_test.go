package resource_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

func TestSessionStatusLastWorkStateValidationAndJSON(t *testing.T) {
	for _, valid := range []events.SessionState{"", events.Running, events.RequiresAction} {
		require.NoError(t, resource.ValidateLastWorkState(valid), "state=%q", valid)
	}
	for _, invalid := range []events.SessionState{events.Idle, "offline", "opening", "closing", events.Unknown, "archived", "bogus"} {
		err := resource.ValidateLastWorkState(invalid)
		require.ErrorIs(t, err, runtime.ErrInvalidArgument, "state=%q", invalid)
	}

	for _, tc := range []struct {
		name           string
		effectiveTools *agent.EffectiveTools
	}{
		{name: "without effective tools"},
		{name: "with effective tools", effectiveTools: &agent.EffectiveTools{Elicitation: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			emptyStatus := resource.SessionStatus{
				SessionID:      "native-empty",
				State:          events.Unknown,
				EffectiveTools: tc.effectiveTools,
			}
			raw, err := json.Marshal(emptyStatus)
			require.NoError(t, err)
			require.NotContains(t, string(raw), "lastWorkState")

			var decoded resource.SessionStatus
			require.NoError(t, json.Unmarshal(raw, &decoded))
			require.Empty(t, decoded.LastWorkState)

			for _, workState := range []events.SessionState{events.Running, events.RequiresAction} {
				status := emptyStatus
				status.LastWorkState = workState
				encoded, err := json.Marshal(status)
				require.NoError(t, err)
				require.Contains(t, string(encoded), `"lastWorkState":"`+string(workState)+`"`)

				var roundTrip resource.SessionStatus
				require.NoError(t, json.Unmarshal(encoded, &roundTrip))
				require.Equal(t, workState, roundTrip.LastWorkState)
			}

			var legacy resource.SessionStatus
			require.NoError(t, json.Unmarshal([]byte(`{"sessionId":"legacy","state":"offline"}`), &legacy))
			require.Empty(t, legacy.LastWorkState)
			legacyRaw, err := json.Marshal(legacy)
			require.NoError(t, err)
			require.NotContains(t, string(legacyRaw), "lastWorkState")
		})
	}
}
