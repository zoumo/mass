package replaybridge

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEffortObservationPreservesSetterResponse(t *testing.T) {
	const update = `{"type":"control_request","request_id":"set","request":{"subtype":"apply_flag_settings","settings":{"effortLevel":"high","ultracode":false}}}` + "\n"
	const ack = `{"type":"control_response","response":{"request_id":"set","subtype":"success"}}` + "\n"
	const rejected = `{"type":"control_response","response":{"request_id":"set","subtype":"error","error":"effort rejected"}}` + "\n"
	const read = `{"request":{"subtype":"get_settings"},"request_id":"mass-effort-readback-set","type":"control_request"}` + "\n"
	const observed = `{"type":"control_response","response":{"request_id":"mass-effort-readback-set","subtype":"success","response":{"applied":{"effort":"high","ultracode":false}}}}` + "\n"
	const readRejected = `{"type":"control_response","response":{"request_id":"mass-effort-readback-set","subtype":"error","error":"settings unavailable"}}` + "\n"

	for _, test := range []struct {
		name       string
		input      string
		wantNative string
		wantClient string
	}{
		{name: "readback", input: ack + observed, wantNative: update + read, wantClient: ack},
		{name: "readback rejected", input: ack + readRejected, wantNative: update + read, wantClient: ack},
		{name: "setter rejected", input: rejected, wantNative: update, wantClient: rejected},
		{name: "missing readback", input: ack, wantNative: update + read},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := NewEffortObservation()
			var native, client bytes.Buffer
			require.NoError(t, observation.ForwardInput(strings.NewReader(update), &native))
			err := observation.ForwardOutput(strings.NewReader(test.input), &client)
			if test.wantClient == "" {
				require.ErrorContains(t, err, "settings response missing")
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, test.wantNative, native.String())
			require.Equal(t, test.wantClient, client.String())
		})
	}
}
