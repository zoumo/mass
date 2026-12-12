package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLegacyThreadRead(t *testing.T) {
	const start = `{"id":3,"method":"thread/start","params":{"approvalPolicy":"on-request","approvalsReviewer":"auto_review","sandbox":"workspace-write"}}` + "\n"
	const turn = `{"id":4,"method":"turn/start","params":{"threadId":"opened","input":[]}}` + "\n"
	const opened = `{"id":3,"result":{"thread":{"id":"opened"},"approvalPolicy":"on-request","approvalsReviewer":"user","sandbox":{"type":"readOnly"}}}` + "\n"
	const read = `{"id":"mass-legacy-thread-read","result":{"thread":{"id":"opened","status":{"type":"idle"}}}}` + "\n"
	const reply = `{"id":4,"result":{"turn":{"id":"work"}}}` + "\n"

	for _, test := range []struct {
		name     string
		response string
	}{
		{"valid", read},
		{"missing", ""},
		{"duplicate", read + read},
		{"wrong thread", strings.Replace(read, "opened", "other", 1)},
		{"active", strings.Replace(read, "idle", "active", 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			var exchange permissionExchange
			var native, client bytes.Buffer
			require.NoError(t, exchange.forwardInput(strings.NewReader(start+turn), &native))
			lines := strings.Split(native.String(), "\n")
			require.Len(t, lines, 4)
			require.JSONEq(t, `{"id":"mass-legacy-thread-read","method":"thread/read","params":{"threadId":"opened","includeTurns":false}}`, lines[1])
			require.Equal(t, turn, lines[2]+"\n")
			err := exchange.forwardOutput(strings.NewReader(opened+test.response+reply), &client)
			if test.name != "valid" {
				require.ErrorContains(t, err, "thread/read")
				return
			}
			require.NoError(t, err)
			require.NotContains(t, client.String(), readID)
			require.True(t, strings.HasSuffix(client.String(), reply))
		})
	}
}
