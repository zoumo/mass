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
	"github.com/zoumo/mass/massd/pkg/resource"
)

func TestResumeCLIRequiresExplicitInputEvidence(t *testing.T) {
	for _, tc := range []struct{ name, fields, reason string }{
		{"missing", "", "resume_input_unverified"},
		{"unknown", `,"initialInputReceipt":{"acceptance":{"sent":true},"result":"unknown"}`, "resume_input_unverified"},
		{"rejected", `,"initialInputError":{"code":"native_rejected","reason":"rejected","message":"Rejected"}`, "rejected"},
		{"applied", `,"initialInputReceipt":{"submission":"new","result":"applied","acceptance":{"sent":true}}`, ""},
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

func TestHandoffCLIRequiresExplicitInputEvidence(t *testing.T) {
	for _, test := range []struct{ name, fields string }{
		{"missing", ""},
		{"pending", `,"initialInputReceipt":{"inputId":"once","acceptance":{"sent":true}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var handoffs atomic.Int32
			endpoint := newRPCService(t, "", func(call *rpcTestCall) {
				switch call.Method {
				case "session/get":
					call.respond(json.RawMessage(`{"metadata":{"generation":1},"status":{"sessionId":"original"}}`))
				case "session/handoff":
					handoffs.Add(1)
					call.respond(json.RawMessage(`{"metadata":{"generation":2},"status":{"sessionId":"original"},"spec":{"runtimeRef":"target"}` + test.fields + `}`))
				default:
					t.Errorf("unexpected RPC: %s", call.Method)
				}
			})
			var out, stderr bytes.Buffer
			args := []string{"--url", endpoint, "-o", "json", "session", "handoff", "original", "--to", "target", "--text", "once", "--input-id", "once"}
			code := subcommand.Run(t.Context(), args, strings.NewReader(""), &out, &stderr)
			require.EqualValues(t, 1, handoffs.Load())
			require.Equal(t, 1, code)
			var result resource.SessionHandedOff
			require.NoError(t, json.Unmarshal(out.Bytes(), &result))
			require.Equal(t, "target", result.Spec.RuntimeRef)
			require.NotNil(t, result.InitialInputError)
			require.Equal(t, "handoff_input_unverified", result.InitialInputError.Reason)
			require.Contains(t, stderr.String(), "Check the current route and input evidence")
		})
	}
}
