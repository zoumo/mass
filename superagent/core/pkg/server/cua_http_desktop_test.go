package server

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
)

func TestCUAHTTPStaticDesktopTools(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGP4z8AAAAMBAQDJ/pLvAAAAAElFTkSuQmCC")
	require.NoError(t, err)
	var twoOnline atomic.Bool
	var directoryCalls atomic.Int32
	var driverCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/prefix/relay/v1/machines" {
			directoryCalls.Add(1)
			assert.Equal(t, http.MethodGet, req.Method)
			assert.Equal(t, []string{"Bearer " + cuaTestAdminToken}, req.Header.Values("Authorization"))
			if twoOnline.Load() {
				_, _ = io.WriteString(w, `[{"id":"mac-node-a"},{"id":"mac-node-b"}]`)
			} else {
				_, _ = io.WriteString(w, `[{"id":"mac-node-a","url":"https://wrong.example/machine"}]`)
			}
			return
		}
		machine := strings.TrimPrefix(req.URL.Path, "/prefix/m/")
		machine, valid := strings.CutSuffix(machine, "/cua.env.v1.DriverService/CallTool")
		if !assert.True(t, valid && (machine == "mac-node-a" || machine == "mac-node-b"), "%s", req.URL.Path) {
			http.NotFound(w, req)
			return
		}
		driverCalls.Add(1)
		assert.Equal(t, http.MethodPost, req.Method)
		assert.Equal(t, "application/grpc-web+proto", req.Header.Get("Content-Type"))
		assert.Equal(t, []string{"Bearer " + cuaTestAccessToken}, req.Header.Values("Authorization"))
		name, args := readDriverTestCall(t, req)
		assert.NotContains(t, args, "computer_id")
		if raw, ok := args["app"]; ok {
			switch string(raw) {
			case `"no-driver"`:
				writeDriverTestReply(w, connect.CodeFailedPrecondition, nil)
				return
			case `"permission-denied"`:
				writeDriverTestReply(w, connect.CodePermissionDenied, nil)
				return
			case `"bad-access-token"`:
				writeDriverTestReply(w, connect.CodeUnauthenticated, nil)
				return
			case `"disconnected"`:
				writeDriverTestReply(w, connect.CodeUnavailable, nil)
				return
			case `"redirect"`:
				http.Redirect(w, req, "/unexpected-redirect", http.StatusTemporaryRedirect)
				return
			case `"unsafe-result"`:
				writeDriverTestReply(w, 0, driverTestString(nil, 2, `{"secret":"`+cuaTestAccessToken+`"}`))
				return
			case `"mixed-content"`:
				message := driverTestText(nil, "auxiliary Driver output")
				part := driverTestString(nil, 3, `{"type":"resource_link","name":"notes","uri":"file:///driver-notes"}`)
				message = protowire.AppendBytes(protowire.AppendTag(message, 1, protowire.BytesType), part)
				writeDriverTestReply(w, 0, message)
				return
			}
		}
		message := driverTestText(nil, name)
		switch name {
		case "list_windows":
			assert.Empty(t, args)
			message = driverTestString(message, 2, `{"windows":[{"pid":501,"window_id":724}]}`)
		case "get_window_state":
			assert.EqualValues(t, "501", args["pid"])
			assert.EqualValues(t, "724", args["window_id"])
			assert.EqualValues(t, `"work"`, args["session"])
			assert.Len(t, args, 3)
			image := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), png)
			image = driverTestString(image, 2, "image/png")
			part := protowire.AppendBytes(protowire.AppendTag(nil, 2, protowire.BytesType), image)
			message = protowire.AppendBytes(protowire.AppendTag(message, 1, protowire.BytesType), part)
			message = driverTestString(message, 2, `{"element_token":"`+machine+`:11","ui_tree_revision":18446744073709551615}`)
		case "click", "type_text", "press_key":
			assert.EqualValues(t, `"work"`, args["session"])
			assert.EqualValues(t, "501", args["pid"])
			assert.EqualValues(t, "724", args["window_id"])
			if string(args["element_token"]) != `"`+machine+`:11"` {
				message = driverTestText(nil, "Element token belongs to another snapshot or session")
				message = driverTestString(message, 2, `{"code":"stale_element_token"}`)
				message = protowire.AppendVarint(protowire.AppendTag(message, 3, protowire.VarintType), 1)
				break
			}
			switch name {
			case "click":
				assert.EqualValues(t, "18446744073709551615", args["ui_tree_revision"])
				assert.EqualValues(t, `"press"`, args["action"])
			case "type_text":
				assert.EqualValues(t, `"literal text\n第二行"`, args["text"])
			case "press_key":
				assert.EqualValues(t, `"return"`, args["key"])
				assert.JSONEq(t, `["shift"]`, string(args["modifiers"]))
			}
			message = driverTestString(message, 2, `{"effect":"confirmed"}`)
		default:
			t.Errorf("unexpected DriverService tool %q", name)
		}
		writeDriverTestReply(w, 0, message)
	}))
	t.Cleanup(upstream.Close)

	server, _ := startCUACoreWithRelay(t, upstream.URL+"/prefix", 0)
	endpoint := server.Endpoint()
	list := cuaDesktopHTTPResult(t, endpoint, "issue", "tools/list", "", "")
	var tools mcp.ListToolsResult
	require.NoError(t, json.Unmarshal(list, &tools))
	wantRequired := map[string][]any{
		"list_windows": nil, "get_window_state": {"pid", "window_id"},
		"click": nil, "type_text": {"text"}, "press_key": {"key"},
	}
	for _, tool := range tools.Tools {
		switch tool.Name {
		case "list_computers", "space_bash", "pty_start", "pty_read", "pty_write", "pty_stop":
			continue
		}
		want, known := wantRequired[tool.Name]
		require.True(t, known, "unexpected tool %q", tool.Name)
		delete(wantRequired, tool.Name)
		schema := tool.InputSchema.(map[string]any)
		assert.Equal(t, false, schema["additionalProperties"])
		required, _ := schema["required"].([]any)
		assert.ElementsMatch(t, want, required)
		computerID := schema["properties"].(map[string]any)["computer_id"].(map[string]any)
		assert.Equal(t, "string", computerID["type"])
		assert.NotContains(t, computerID, "enum")
	}
	require.Empty(t, wantRequired)
	assert.Zero(t, directoryCalls.Load())
	assert.Zero(t, driverCalls.Load())

	req := newCUAToolRequest(t, t.Context(), endpoint, "issue", "open_app", map[string]any{})
	status, _, body := sendCUA(t, req)
	require.Equal(t, http.StatusBadRequest, status, "%s", body)
	require.Equal(t, rpc2.CodeInvalidParams, decodeMCPError(t, body).Code)
	assert.Zero(t, directoryCalls.Load())
	assert.Zero(t, driverCalls.Load())

	call := func(role, name, args string) (*mcp.CallToolResult, json.RawMessage) {
		raw := cuaDesktopHTTPResult(t, endpoint, role, "tools/call", name,
			`"name":"`+name+`","arguments":`+args)
		var result mcp.CallToolResult
		require.NoError(t, json.Unmarshal(raw, &result))
		return &result, raw
	}
	windows, windowsBody := call("issue", "list_windows", `{}`)
	require.False(t, windows.IsError, "%s", windowsBody)
	assert.Equal(t, "list_windows", windows.Content[0].(*mcp.TextContent).Text)
	window := windows.StructuredContent.(map[string]any)["windows"].([]any)[0].(map[string]any)
	assert.EqualValues(t, 501, window["pid"])
	assert.EqualValues(t, 724, window["window_id"])

	twoOnline.Store(true)
	state, stateBody := call("issue", "get_window_state", `{"computer_id":"mac-node-a","pid":501,"window_id":724,"session":"work"}`)
	require.False(t, state.IsError, "%s", stateBody)
	require.Len(t, state.Content, 2)
	assert.Equal(t, "get_window_state", state.Content[0].(*mcp.TextContent).Text)
	image, ok := state.Content[1].(*mcp.ImageContent)
	require.True(t, ok)
	assert.Equal(t, png, image.Data)
	assert.Equal(t, "image/png", image.MIMEType)
	assert.Contains(t, string(stateBody), `"ui_tree_revision":18446744073709551615`)
	token := state.StructuredContent.(map[string]any)["element_token"].(string)
	assert.Equal(t, "mac-node-a:11", token)

	for _, action := range []struct{ name, extra string }{
		{"click", `,"action":"press","ui_tree_revision":18446744073709551615`},
		{"type_text", `,"text":"literal text\n第二行"`},
		{"press_key", `,"key":"return","modifiers":["shift"]`},
	} {
		result, raw := call("issue", action.name,
			`{"computer_id":"mac-node-a","session":"work","pid":501,"window_id":724,"element_token":"`+token+`"`+action.extra+`}`)
		require.False(t, result.IsError, "%s", raw)
		assert.Equal(t, action.name, result.Content[0].(*mcp.TextContent).Text)
		assert.Equal(t, "confirmed", result.StructuredContent.(map[string]any)["effect"])
	}
	stale, _ := call("ticket", "click", `{"computer_id":"mac-node-b","session":"work","pid":501,"window_id":724,"element_token":"`+token+`"}`)
	require.True(t, stale.IsError)
	assert.Equal(t, "stale_element_token", stale.StructuredContent.(map[string]any)["code"])
	assert.Equal(t, "Element token belongs to another snapshot or session", stale.Content[0].(*mcp.TextContent).Text)

	for _, failure := range []struct{ args, want string }{
		{`{}`, "computer_id is required"},
		{`{"computer_id":"offline"}`, "unknown or offline"},
		{`{"computer_id":null}`, "computer_id must be a string"},
		{`{"computer_id":"mac-node-a","url":"https://wrong.example"}`, "unknown argument"},
		{`{"computer_id":"mac-node-a","socket":"/tmp/override.sock"}`, "unknown argument"},
	} {
		result, _ := call("ticket", "list_windows", failure.args)
		require.True(t, result.IsError)
		assert.Contains(t, result.Content[0].(*mcp.TextContent).Text, failure.want)
	}
	assert.EqualValues(t, 6, driverCalls.Load())
	for _, failure := range []struct{ app, want string }{
		{"no-driver", "does not provide Cua DriverService"},
		{"permission-denied", "permission denied for desktop access"},
		{"bad-access-token", "rejected the Relay access credential"},
		{"disconnected", "offline or unreachable"},
		{"redirect", "request to Cua DriverService failed"},
		{"unsafe-result", "unsafe or unusable result"},
	} {
		result, raw := call("ticket", "list_windows", `{"computer_id":"mac-node-b","app":"`+failure.app+`"}`)
		require.True(t, result.IsError)
		assert.Contains(t, result.Content[0].(*mcp.TextContent).Text, failure.want)
		assert.NotContains(t, string(raw), cuaTestAccessToken)
		assert.NotContains(t, string(raw), cuaTestAdminToken)
	}
	mixed, raw := call("ticket", "list_windows", `{"computer_id":"mac-node-b","app":"mixed-content"}`)
	require.False(t, mixed.IsError, "%s", raw)
	require.Len(t, mixed.Content, 2)
	link, ok := mixed.Content[1].(*mcp.ResourceLink)
	require.True(t, ok)
	assert.Equal(t, "file:///driver-notes", link.URI)
	twoOnline.Store(true)
	require.Contains(t, cuaToolError(t, callCUAProcess(t, endpoint, "issue", "pty_start", cuaStartArgs())), "computer_id is required")
	require.Zero(t, cuaBindingCount(server))
}

func cuaDesktopHTTPResult(t *testing.T, endpoint, role, method, name, fields string) json.RawMessage {
	t.Helper()
	payload := strings.NewReader(cuaRequestBody(method, fields))
	req := newCUARequest(t, t.Context(), endpoint, http.MethodPost, role, method, name, payload)
	status, _, body := sendCUA(t, req)
	require.Equal(t, http.StatusOK, status, "%s", body)
	var envelope struct {
		Result json.RawMessage `json:"result"`
	}
	require.NoError(t, json.Unmarshal(body, &envelope))
	require.NotEmpty(t, envelope.Result, "%s", body)
	return envelope.Result
}

// Decode the DriverService request independently of the production bindings.
func readDriverTestCall(t *testing.T, req *http.Request) (string, map[string]json.RawMessage) {
	t.Helper()
	frame, err := io.ReadAll(req.Body)
	if err != nil {
		t.Errorf("read DriverService request: %v", err)
		return "", nil
	}
	if !assert.GreaterOrEqual(t, len(frame), 5) {
		return "", nil
	}
	if !assert.Zero(t, frame[0]) || !assert.EqualValues(t, len(frame)-5, binary.BigEndian.Uint32(frame[1:5])) {
		return "", nil
	}
	var name string
	var args map[string]json.RawMessage
	for message := frame[5:]; len(message) > 0; {
		number, kind, n := protowire.ConsumeTag(message)
		if !assert.Positive(t, n) || !assert.Equal(t, protowire.BytesType, kind) {
			return "", nil
		}
		value, size := protowire.ConsumeBytes(message[n:])
		if !assert.GreaterOrEqual(t, size, 0) {
			return "", nil
		}
		switch number {
		case 1:
			name = string(value)
		case 2:
			if err := json.Unmarshal(value, &args); err != nil {
				t.Errorf("decode DriverService arguments: %v", err)
				return "", nil
			}
		case 3:
			assert.NotEmpty(t, value)
		default:
			t.Errorf("unexpected DriverService request field %d", number)
		}
		message = message[n+size:]
	}
	assert.NotNil(t, args)
	return name, args
}

func driverTestString(message []byte, field protowire.Number, value string) []byte {
	return protowire.AppendString(protowire.AppendTag(message, field, protowire.BytesType), value)
}

func driverTestText(message []byte, value string) []byte {
	part := driverTestString(nil, 1, value)
	return protowire.AppendBytes(protowire.AppendTag(message, 1, protowire.BytesType), part)
}

func writeDriverTestReply(w http.ResponseWriter, code connect.Code, message []byte) {
	w.Header().Set("Content-Type", "application/grpc-web+proto")
	if code != 0 {
		w.Header().Set("Grpc-Status", strconv.Itoa(int(code)))
		w.Header().Set("Grpc-Message", "remote%20detail%20desktop-access-fixture")
		return
	}
	_, _ = w.Write(driverTestFrame(0, message))
	_, _ = w.Write(driverTestFrame(0x80, []byte("grpc-status: 0\r\n")))
}

func driverTestFrame(flags byte, data []byte) []byte {
	frame := binary.BigEndian.AppendUint32([]byte{flags}, uint32(len(data)))
	return append(frame, data...)
}
