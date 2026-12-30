package subcommand_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/cmd/massctl/subcommand"
	"github.com/zoumo/mass/massd/pkg/resource"
)

func TestTransitionCLIInputID(t *testing.T) {
	const content = `"content":[{"type":"text","text":"once"}]`
	const file = "--input-file=-"
	for _, operation := range []string{"resume", "handoff"} {
		for _, test := range []struct {
			name  string
			flags []string
			stdin string
			id    string
			error string
		}{
			{name: "no-prompt"},
			{name: "omitted-file-id", flags: []string{file}, stdin: "{" + content + "}", id: "generated"},
			{name: "omitted-flag-id", flags: []string{"--text=once"}, id: "generated"},
			{name: "valid-file-id", flags: []string{file}, stdin: `{"inputId":"File_01",` + content + "}", id: "File_01"},
			{name: "valid-flag-id", flags: []string{"--text=once", "--input-id=Flag-01"}, id: "Flag-01"},
			{name: "null-file-id", flags: []string{file}, stdin: `{"inputId":null,` + content + "}", error: "Invalid SessionInput"},
			{name: "empty-file-id", flags: []string{file}, stdin: `{"inputId":"",` + content + "}", error: "Invalid SessionInput"},
			{name: "non-string-file-id", flags: []string{file}, stdin: `{"inputId":42,` + content + "}", error: "Invalid SessionInput"},
			{name: "malformed-file-id", flags: []string{file}, stdin: `{"inputId":"bad id",` + content + "}", error: "Invalid SessionInput"},
			{name: "long-file-id", flags: []string{file}, stdin: fmt.Sprintf(`{"inputId":%q,%s}`, strings.Repeat("a", 129), content), error: "Invalid SessionInput"},
			{name: "empty-flag-id", flags: []string{"--text=once", "--input-id="}, error: "Invalid SessionInput"},
			{name: "malformed-flag-id", flags: []string{"--text=once", "--input-id=bad id"}, error: "Invalid SessionInput"},
			{name: "empty-flag-without-prompt", flags: []string{"--input-id="}, error: "--input-id requires input"},
			{name: "invalid-file-with-valid-flag", flags: []string{file, "--input-id=Flag-01"}, stdin: `{"inputId":null,` + content + "}", error: "Invalid SessionInput"},
			{name: "invalid-flag-with-valid-file", flags: []string{file, "--input-id="}, stdin: `{"inputId":"File_01",` + content + "}", error: "Invalid SessionInput"},
			{name: "invalid-file-id-before-valid", flags: []string{file}, stdin: `{"inputId":null,"inputId":"File_01",` + content + "}", error: "Invalid SessionInput"},
		} {
			t.Run(operation+"/"+test.name, func(t *testing.T) {
				var calls atomic.Int32
				var expectedPrompt string
				if test.id == "generated" {
					expectedPrompt = "{" + content + "}"
				} else if test.id != "" {
					expectedPrompt = fmt.Sprintf(`{"inputId":%q,%s}`, test.id, content)
				}
				endpoint := newRPCService(t, "", func(call *rpcTestCall) {
					calls.Add(1)
					assert.Equal(t, "session/"+operation, call.Method)
					var params struct {
						Prompt json.RawMessage `json:"prompt"`
					}
					if test.error == "" && assert.NoError(t, json.Unmarshal(call.Params, &params)) {
						if expectedPrompt == "" {
							assert.Empty(t, params.Prompt)
						} else {
							assert.JSONEq(t, expectedPrompt, string(params.Prompt))
						}
					}
					result := `{"session":{"status":{"sessionId":"original"}}`
					if len(params.Prompt) != 0 {
						result += fmt.Sprintf(`,"promptReceipt":{"inputId":%q,"submission":"new","result":"applied","acceptance":{"sent":true}}`, test.id)
					}
					call.respond(json.RawMessage(result + "}"))
				})
				args := []string{"--url", endpoint, "-o", "json", "session", operation, "original"}
				if operation == "handoff" {
					args = append(args, "--to", "target")
				}
				var out, stderr bytes.Buffer
				code := subcommand.Run(t.Context(), append(args, test.flags...), strings.NewReader(test.stdin), &out, &stderr)
				if test.error != "" {
					assert.Zero(t, calls.Load(), "invalid input reached a business RPC")
					assert.NotZero(t, code)
					assert.Empty(t, out.String())
					assert.Contains(t, stderr.String(), test.error)
					return
				}
				require.EqualValues(t, 1, calls.Load())
				require.Zero(t, code, stderr.String())
				if test.id != "" {
					var result resource.SessionTransition
					require.NoError(t, json.Unmarshal(out.Bytes(), &result))
					require.NotNil(t, result.PromptReceipt)
					require.Equal(t, test.id, result.PromptReceipt.InputID)
				}
			})
		}
	}
}

func TestResumeCLIRequiresExplicitInputEvidence(t *testing.T) {
	for _, tc := range []struct{ name, fields, reason string }{
		{"missing", "", "resume_input_unverified"},
		{"unknown", `,"promptReceipt":{"acceptance":{"sent":true},"result":"unknown"}`, "resume_input_unverified"},
		{"rejected", `,"promptError":{"code":"native_rejected","reason":"rejected","message":"Rejected"}`, "rejected"},
		{"applied", `,"promptReceipt":{"inputId":"generated","submission":"new","result":"applied","acceptance":{"sent":true}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var count atomic.Int32
			endpoint := newRPCService(t, "", func(call *rpcTestCall) {
				count.Add(1)
				assert.Equal(t, "session/resume", call.Method)
				assert.JSONEq(t, `{"session":{"sessionId":"original"},"prompt":{"content":[{"type":"text","text":"once"}]}}`, string(call.Params))
				call.respond(json.RawMessage(`{"session":{"status":{"sessionId":"original"}}` + tc.fields + `}`))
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
		{"pending", `,"promptReceipt":{"inputId":"once","acceptance":{"sent":true}}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			var handoffs atomic.Int32
			endpoint := newRPCService(t, "", func(call *rpcTestCall) {
				handoffs.Add(1)
				assert.Equal(t, "session/handoff", call.Method)
				assert.JSONEq(t, `{"session":{"namespace":"demo","name":"original"},"target":{"runtimeRef":"target"},"prompt":{"inputId":"once","content":[{"type":"text","text":"once"}]}}`, string(call.Params))
				call.respond(json.RawMessage(`{"session":{"metadata":{"generation":2},"status":{"sessionId":"original"},"spec":{"runtimeRef":"target"}}` + test.fields + `}`))
			})
			var out, stderr bytes.Buffer
			args := []string{"--url", endpoint, "-o", "json", "session", "handoff", "original", "-n", "demo", "--to", "target", "--text", "once", "--input-id", "once"}
			code := subcommand.Run(t.Context(), args, strings.NewReader(""), &out, &stderr)
			require.EqualValues(t, 1, handoffs.Load())
			require.Equal(t, 1, code)
			var result resource.SessionTransition
			require.NoError(t, json.Unmarshal(out.Bytes(), &result))
			require.Equal(t, "target", result.Spec.RuntimeRef)
			require.NotNil(t, result.PromptError)
			require.Equal(t, "handoff_input_unverified", result.PromptError.Reason)
			require.Contains(t, stderr.String(), "Check the current route and input evidence")
		})
	}
}
