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
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/runtime"
)

const readySession = `{"metadata":{"namespace":"demo","name":"review"},"spec":{"runtimeRef":{"name":"agent"}},"status":{"state":"idle","agent":{"runtimeRef":{"name":"agent"},"sessionId":"original"}}}`

func TestResumeCLIPromptID(t *testing.T) {
	const content = `"content":[{"type":"text","text":"once"}]`
	const file = "--input-file=-"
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
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			endpoint := newRPCService(t, "", func(call *rpcTestCall) {
				switch calls.Add(1) {
				case 1:
					assert.Equal(t, "session/resume", call.Method)
					assert.JSONEq(t, `{"sessionRef":{"sessionId":"original"}}`, string(call.Params))
					call.respond(json.RawMessage(readySession))
				case 2:
					assert.Equal(t, "session/prompt", call.Method)
					var params struct{ PromptID string }
					require.NoError(t, json.Unmarshal(call.Params, &params))
					assert.True(t, runtime.ValidInputID(params.PromptID))
					if test.id != "generated" {
						assert.Equal(t, test.id, params.PromptID)
					}
					assert.JSONEq(t, fmt.Sprintf(`{"sessionRef":{"namespace":"demo","name":"review"},"promptId":%q,%s,"precondition":{"sessionId":"original"}}`, params.PromptID, content), string(call.Params))
					call.respond(rpcwire.PromptReceipt{PromptID: params.PromptID, Evidence: rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes}})
				default:
					t.Error("unexpected additional RPC")
				}
			})
			args := []string{"--url", endpoint, "-o", "json", "session", "resume", "original"}
			var out, stderr bytes.Buffer
			code := subcommand.Run(t.Context(), append(args, test.flags...), strings.NewReader(test.stdin), &out, &stderr)
			if test.error != "" {
				assert.Zero(t, calls.Load(), "invalid input reached a business RPC")
				assert.Equal(t, 2, code)
				assert.Empty(t, out.String())
				assert.Contains(t, stderr.String(), test.error)
				return
			}
			if test.id == "" {
				require.EqualValues(t, 1, calls.Load())
				require.Empty(t, stderr.String())
			} else {
				require.EqualValues(t, 2, calls.Load())
				require.Contains(t, stderr.String(), `"sent":"yes","accepted":"yes"`)
			}
			require.Zero(t, code, stderr.String())
			require.Contains(t, out.String(), "original")
		})
	}
}

func TestSessionLifecycleCLIRejectsLegacyPromptPurpose(t *testing.T) {
	for _, command := range []struct{ action, target string }{{"create", "review"}, {"resume", "original"}} {
		for _, purpose := range []string{"user", "internal", "command", "context"} {
			t.Run(command.action+"/"+purpose, func(t *testing.T) {
				var calls atomic.Int32
				endpoint := newRPCService(t, "", func(call *rpcTestCall) {
					calls.Add(1)
					call.respond(json.RawMessage(readySession))
				})
				args := []string{"--url", endpoint, "-o", "json", "session", command.action, command.target, "--input-file=-"}
				if command.action == "create" {
					args = append(args, "--namespace=demo", "--runtime=agent", "--cwd=/work")
				}
				input := fmt.Sprintf(`{"purpose":%q,"content":[{"type":"text","text":"not public work"}]}`, purpose)
				var out, stderr bytes.Buffer
				code := subcommand.Run(t.Context(), args, strings.NewReader(input), &out, &stderr)
				require.Equal(t, 2, code, stderr.String())
				require.Contains(t, stderr.String(), "Invalid SessionInput")
				require.Empty(t, out.String())
				require.Zero(t, calls.Load(), "legacy input reached a business RPC")
			})
		}
	}
}

func TestResumeCLISeparatesSnapshotAndPromptEvidence(t *testing.T) {
	for _, test := range []struct{ name, receipt, reason string }{
		{"missing", `{}`, "operation_unconfirmed"},
		{"unknown", `{"promptId":"once","evidence":{"sent":"unknown","accepted":"unknown"}}`, ""},
		{"rejected", "", "rejected"},
		{"accepted", `{"promptId":"once","evidence":{"sent":"yes","accepted":"yes"}}`, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			endpoint := newRPCService(t, "", func(call *rpcTestCall) {
				switch calls.Add(1) {
				case 1:
					assert.Equal(t, "session/resume", call.Method)
					assert.JSONEq(t, `{"sessionRef":{"sessionId":"original"}}`, string(call.Params))
					call.respond(json.RawMessage(readySession))
				case 2:
					assert.Equal(t, "session/prompt", call.Method)
					if test.receipt == "" {
						call.fail(runtime.OperationError{Code: "native_rejected", Reason: "rejected", Message: "Rejected"})
						return
					}
					call.respond(json.RawMessage(test.receipt))
				default:
					t.Error("unexpected additional RPC")
				}
			})
			var out, stderr bytes.Buffer
			args := []string{"--url", endpoint, "-o", "json", "session", "resume", "original", "--text", "once", "--input-id", "once"}
			code := subcommand.Run(t.Context(), args, unreadableInput{}, &out, &stderr)
			require.EqualValues(t, 2, calls.Load())
			require.Contains(t, out.String(), "original")
			require.NotContains(t, out.String(), "evidence")
			if test.reason == "" {
				require.Zero(t, code, stderr.String())
				require.Contains(t, stderr.String(), test.receipt)
			} else {
				require.Equal(t, 1, code)
				require.Contains(t, stderr.String(), test.reason)
				require.Contains(t, stderr.String(), "retrying only the prompt")
			}
		})
	}
}

func TestHandoffCLIRejectsCombinedInput(t *testing.T) {
	var calls atomic.Int32
	endpoint := newRPCService(t, "", func(*rpcTestCall) { calls.Add(1) })
	for _, flags := range [][]string{{"--text", "once"}, {"--input-file", "-"}, {"--input-id", "once"}, {"--without-history"}} {
		var out, stderr bytes.Buffer
		args := []string{"--url", endpoint, "-o", "json", "session", "handoff", "original", "-n", "demo", "--to", "target"}
		require.Equal(t, 2, subcommand.Run(t.Context(), append(args, flags...), unreadableInput{}, &out, &stderr))
		require.Empty(t, out.String())
	}
	require.Zero(t, calls.Load())
}
