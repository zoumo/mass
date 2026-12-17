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
	const read = `{"id":"mass-legacy-thread-read1","result":{"thread":{"id":"opened","status":{"type":"idle"}}}}` + "\n"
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
			var exchange legacyExchange
			var native, client bytes.Buffer
			require.NoError(t, exchange.forwardInput(strings.NewReader(start+turn), &native))
			lines := strings.Split(native.String(), "\n")
			require.Len(t, lines, 4)
			require.JSONEq(t, `{"id":"mass-legacy-thread-read1","method":"thread/read","params":{"threadId":"opened","includeTurns":false}}`, lines[1])
			if got := lines[2] + "\n"; got != turn {
				t.Fatalf("forwarded turn/start = %q, want %q", got, turn)
			}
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

func TestBehaviorReadsOncePerBinding(t *testing.T) {
	const start = `{"id":1,"method":"thread/start","params":{"approvalPolicy":"never"}}` + "\n"
	const settings = `{"id":2,"method":"thread/settings/update","params":{"threadId":"opened"}}` + "\n"
	const turn = `{"id":3,"method":"turn/start","params":{"threadId":"opened"}}` + "\n"
	const resume = `{"id":4,"method":"thread/resume","params":{"threadId":"opened"}}` + "\n"
	const inject = `{"id":5,"method":"thread/inject_items","params":{"threadId":"opened"}}` + "\n"
	const read = `{"id":"mass-legacy-thread-read1","method":"thread/read","params":{"includeTurns":false,"threadId":"opened"}}` + "\n"
	const response = `{"id":"mass-legacy-thread-read1","result":{"thread":{"id":"opened","status":{"type":"idle"}}}}` + "\n"
	const reply = `{"id":3,"result":{"turn":{"id":"work"}}}` + "\n"
	var native, client bytes.Buffer
	exchange := legacyExchange{behaviorThread: "opened", client: &client}
	require.NoError(t, exchange.forwardInput(strings.NewReader(start+settings+turn+resume+inject+turn), &native))
	require.Equal(t, start+read+settings+turn+resume+inject+strings.Replace(read, "read1", "read2", 1)+turn, native.String())
	require.NoError(t, exchange.forwardOutput(strings.NewReader(response+reply+strings.Replace(response, "read1", "read2", 1)), &client))
	if got := client.String(); got != reply {
		t.Fatalf("forwarded reply = %q, want %q", got, reply)
	}
}

func TestArchiveProbeUsesRecordedIdleMetadata(t *testing.T) {
	var native, client bytes.Buffer
	exchange := legacyExchange{behaviorThread: "opened", client: &client}
	exchange.reads.Store(1)
	const reply = `{"id":"mass-legacy-thread-read1","result":{"thread":{"id":"opened","status":{"type":"idle"}}}}`
	require.NoError(t, exchange.forwardOutput(strings.NewReader(reply+"\n"), &client))
	const closeFrame = `{"id":10,"method":"thread/unsubscribe","params":{"threadId":"opened"}}` + "\n"
	const read = `{"id":11,"method":"thread/read","params":{"threadId":"opened","includeTurns":false}}` + "\n"
	require.NoError(t, exchange.forwardInput(strings.NewReader(closeFrame+read), &native))
	require.JSONEq(t, closeFrame, native.String())
	require.JSONEq(t, strings.Replace(reply, `"mass-legacy-thread-read1"`, "11", 1), client.String())
}
