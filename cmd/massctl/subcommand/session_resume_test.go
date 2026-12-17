package subcommand_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/cmd/massctl/subcommand"
)

func TestResumeCLIRequiresExplicitInputEvidence(t *testing.T) {
	for _, tc := range []struct{ name, fields, reason string }{
		{"missing", "", "resume_input_unverified"},
		{"unknown", `,"initialInputReceipt":{"acceptance":{"sent":true},"result":"unknown"}`, "resume_input_unverified"},
		{"rejected", `,"initialInputError":{"code":"native_rejected","reason":"rejected","message":"Rejected"}`, "rejected"},
		{"applied", `,"initialInputReceipt":{"submission":"new","result":"applied_new_work","acceptance":{"sent":true}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var count atomic.Int32
			endpoint := newRPCService(t, "", func(call *rpcTestCall) {
				count.Add(1)
				assert.Equal(t, "session/resume", call.Method)
				call.respond(json.RawMessage(`{"status":{"sessionId":"original"}` + tc.fields + `}`))
			})
			var out, stderr bytes.Buffer
			args := []string{"--url", endpoint, "-o", "json", "session", "resume", "original", "--text", "once"}
			code := subcommand.Run(t.Context(), args, strings.NewReader(""), &out, &stderr)
			require.EqualValues(t, 1, count.Load())
			require.Contains(t, out.String(), "original")
			if tc.reason == "" {
				require.Zero(t, code, stderr.String())
			} else {
				require.Equal(t, 1, code)
				require.Contains(t, out.String(), tc.reason)
				require.Contains(t, stderr.String(), tc.reason)
			}
		})
	}
}
