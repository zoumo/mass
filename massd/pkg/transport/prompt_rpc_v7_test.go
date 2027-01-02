package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type promptV7TestHandler struct{ connection *rpcConnection }

func (handler promptV7TestHandler) Handle(ctx context.Context, conn *rpc2.Conn, request *rpc2.Request) {
	connection := handler.connection
	if request.Method == "initialize" || !connection.initialized {
		connection.handle(ctx, conn, request)
		return
	}
	call, known, err := connection.prepareSessionV7Call(request.Method, request.Params)
	switch {
	case !known:
		_ = conn.ReplyWithError(ctx, request.ID, &rpc2.Error{Code: rpc2.CodeMethodNotFound, Message: "Method not found"})
	case err != nil:
		_ = conn.ReplyWithError(ctx, request.ID, &rpc2.Error{Code: rpc2.CodeInvalidParams, Message: "Invalid params"})
	default:
		connection.dispatchCall(ctx, conn, request, call)
	}
}

type promptV7TestDriver struct {
	*fixture.WorkDriver
	nativeID string
	opens    atomic.Int32
	send     func(runtime.Input) (runtime.InputReceipt, error)
}

func (driver *promptV7TestDriver) Open(_ context.Context, _ runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	driver.opens.Add(1)
	if request.ResumeID != "" && request.ResumeID != driver.nativeID {
		return runtime.SessionInfo{}, runtime.FailedPrecondition("fixture target mismatch")
	}
	return runtime.SessionInfo{SessionID: driver.nativeID, Source: events.NewSource()}, nil
}

func (driver *promptV7TestDriver) SendPrompt(_ context.Context, _ string, input runtime.Input) (runtime.InputReceipt, error) {
	driver.Calls.Add(1)
	if driver.send != nil {
		return driver.send(input)
	}
	return promptV7TestApplied(), nil
}

func promptV7TestApplied() runtime.InputReceipt {
	return runtime.InputReceipt{
		Result: agent.InputApplied, Submission: "native-submission",
		Acceptance: runtime.Acceptance{Sent: new(true), NativeAccepted: new(true), NativeRecorded: new(true)},
	}
}

type promptV7TestFactory struct{ driver *promptV7TestDriver }

func (factory promptV7TestFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(factory.driver), nil
}

func (promptV7TestFactory) Validate(runtime.Config) error { return nil }

func newPromptV7TestDriver(nativeID string) *promptV7TestDriver {
	return &promptV7TestDriver{nativeID: nativeID, WorkDriver: &fixture.WorkDriver{Pipe: runtimefixture.NewOutputs(16)}}
}

func servePromptV7Test(t *testing.T, api API) string {
	t.Helper()
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		upgrader := websocket.Upgrader{}
		socket, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer socket.Close()
		stream, err := rpcwire.NewStream(socket, rpcwire.RoleServer, time.Second)
		if err != nil {
			t.Error(err)
			return
		}
		connection := &rpcConnection{api: api, stream: stream, inflight: map[string]struct{}{}, serverVersion: "test"}
		peer := rpc2.NewConn(req.Context(), stream, promptV7TestHandler{connection})
		<-peer.DisconnectNotify()
	}))
	t.Cleanup(endpoint.Close)
	return "ws" + strings.TrimPrefix(endpoint.URL, "http") + rpcwire.WebSocketPath
}

type promptV7TestReply struct {
	ID     json.RawMessage   `json:"id"`
	Result json.RawMessage   `json:"result"`
	Error  *rpcwire.RPCError `json:"error"`
}

func sendPromptV7TestRequest(t *testing.T, socket *websocket.Conn, method, params string) string {
	t.Helper()
	requestID := uuid.NewString()
	require.NoError(t, socket.SetWriteDeadline(time.Now().Add(3*time.Second)))
	require.NoError(t, socket.WriteMessage(websocket.TextMessage, fmt.Appendf(nil,
		`{"jsonrpc":"2.0","id":%q,"method":%q,"params":%s}`, requestID, method, params)))
	return requestID
}

func callPromptV7Test(t *testing.T, socket *websocket.Conn, method, params string) promptV7TestReply {
	t.Helper()
	requestID := sendPromptV7TestRequest(t, socket, method, params)
	return readPromptV7TestReply(t, socket, method, fmt.Sprintf("%q", requestID))
}

func readPromptV7TestReply(t *testing.T, socket *websocket.Conn, method, wantID string) promptV7TestReply {
	t.Helper()
	require.NoError(t, socket.SetReadDeadline(time.Now().Add(3*time.Second)))
	var reply promptV7TestReply
	require.NoError(t, socket.ReadJSON(&reply), "%s", method)
	require.Equal(t, wantID, string(reply.ID), "%s response ID", method)
	return reply
}

func dialPromptV7Test(t *testing.T, endpoint string) *websocket.Conn {
	t.Helper()
	socket, response, err := websocket.DefaultDialer.Dial(endpoint, nil)
	if response != nil {
		_ = response.Body.Close()
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = socket.Close() })
	initialized := callPromptV7Test(t, socket, "initialize", fmt.Sprintf(`{"protocolVersion":%q}`, rpcwire.Version))
	require.Nil(t, initialized.Error)
	var result rpcwire.Initialized
	require.NoError(t, rpcwire.DecodeFixed(initialized.Result, &result))
	require.Equal(t, rpcwire.Version, result.ProtocolVersion)
	require.Equal(t, rpcwire.ServerName, result.ServerInfo.Name)
	require.NotEmpty(t, result.ServerInfo.Version)
	return socket
}

func promptV7Success(t *testing.T, reply promptV7TestReply, promptID string) rpcwire.PromptReceipt {
	t.Helper()
	require.Nil(t, reply.Error)
	var receipt rpcwire.PromptReceipt
	require.NoError(t, rpcwire.DecodeFixed(reply.Result, &receipt))
	if promptID == "" {
		require.True(t, runtime.ValidInputID(receipt.PromptID))
	} else {
		require.Equal(t, promptID, receipt.PromptID)
	}
	require.Equal(t, "native-submission", receipt.Submission)
	require.Equal(t, rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceYes}, receipt.Evidence)
	return receipt
}

func promptV7Failure(t *testing.T, reply promptV7TestReply, code, reason, promptID string, evidence rpcwire.DispatchEvidence) {
	t.Helper()
	require.Empty(t, reply.Result)
	require.NotNil(t, reply.Error)
	require.Equal(t, rpcwire.CodeServiceError, reply.Error.Code)
	var failure struct {
		runtime.OperationError
		Receipt rpcwire.PromptReceipt `json:"receipt"`
	}
	require.NoError(t, rpcwire.DecodeFixed(reply.Error.Data, &failure))
	require.Equal(t, code, failure.Code)
	require.Equal(t, reason, failure.Reason)
	require.Equal(t, promptID, failure.Receipt.PromptID)
	require.Equal(t, evidence, failure.Receipt.Evidence)
}

const (
	promptV7Named   = `"sessionRef":{"namespace":"demo","name":"review"}`
	promptV7Native  = `"sessionRef":{"sessionId":"original"}`
	promptV7Content = `"content":[{"type":"text","text":"same text"}]`
)

func promptV7Params(ref, id string) string {
	return fmt.Sprintf(`{%s,"promptId":%q,%s}`, ref, id, promptV7Content)
}

func addPromptV7TestRuntime(t *testing.T, api API, name, provider string) {
	t.Helper()
	_, err := api.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: name}, Spec: resource.RuntimeSpec{Type: provider, Config: runtime.Config{}}})
	require.NoError(t, err)
}

func TestPromptV7WireValidationAndDeduplication(t *testing.T) {
	driver := newPromptV7TestDriver("original")
	target := newPromptV7TestDriver("next")
	separate := newPromptV7TestDriver("separate")
	connection, metadata, _ := openSessionV7Service(t, t.TempDir(), map[string]runtime.CoreFactory{
		"agent": promptV7TestFactory{driver}, "claude": promptV7TestFactory{target},
		"separate": promptV7TestFactory{separate},
	})
	addPromptV7TestRuntime(t, connection.api, "agent", "agent")
	addPromptV7TestRuntime(t, connection.api, "target", "claude")
	socket := dialPromptV7Test(t, servePromptV7Test(t, connection.api))
	require.Nil(t, callPromptV7Test(t, socket, "session/create", sessionV7CreateParams("review", "agent")).Error)
	for _, fields := range []string{
		`"promptId":""`, `"promptId":null`, `"promptId":17`, `"promptId":"bad id"`,
		`"promptId":"` + strings.Repeat("a", 129) + `"`,
		`"purpose":""`, `"purpose":null`, `"purpose":"User"`, `"purpose":"invented"`,
		`"purpose":"user"`, `"purpose":"internal"`, `"purpose":"command"`, `"purpose":"context"`,
		`"input":{}`, `"promptid":"wrong-case"`, `"precondition":null`, `"precondition":{}`,
		`"promptId":"correct","promptid":"wrong-case"`, `"promptid":"wrong-case","promptId":"correct"`,
		`"precondition":{"namespace":"demo","name":"review","agent":{"runtimeRef":{"name":"agent"},"sessionId":"original"}}`,
		`"precondition":{"sessionId":""}`, `"precondition":{"sessionId":null}`,
		`"precondition":{"sessionId":"original","resourceVersion":"1"}`, `"precondition":{"SessionId":"original"}`,
	} {
		reply := callPromptV7Test(t, socket, "session/prompt", "{"+promptV7Named+","+promptV7Content+","+fields+"}")
		require.NotNil(t, reply.Error, fields)
		require.EqualValues(t, rpc2.CodeInvalidParams, reply.Error.Code, fields)
	}
	for _, fields := range []string{
		`"sessionRef":{"namespace":"demo","name":"review","sessionId":"original"}`,
		`"sessionRef":{"namespace":"demo"}`, `"sessionRef":{"sessionId":""}`, `"sessionRef":null`,
		`"session":{"namespace":"demo","name":"review"}`,
	} {
		reply := callPromptV7Test(t, socket, "session/prompt", "{"+fields+","+promptV7Content+"}")
		require.NotNil(t, reply.Error, fields)
		require.EqualValues(t, rpc2.CodeInvalidParams, reply.Error.Code, fields)
	}
	for _, value := range []string{`null`, `[]`, `[{"type":"text","Text":"wrong-case"}]`} {
		reply := callPromptV7Test(t, socket, "session/prompt", "{"+promptV7Named+",\"content\":"+value+"}")
		require.NotNil(t, reply.Error)
		require.EqualValues(t, rpc2.CodeInvalidParams, reply.Error.Code)
	}
	require.Zero(t, driver.Calls.Load())

	before := callPromptV7Test(t, socket, "session/history", "{"+promptV7Named+"}")
	require.Nil(t, before.Error)
	var rejectedHistory struct {
		Events []events.SessionEvent `json:"events"`
	}
	require.NoError(t, json.Unmarshal(before.Result, &rejectedHistory))
	require.Empty(t, rejectedHistory.Events)

	const precondition = `,"precondition":{"sessionId":"original"}`
	original := promptV7Params(promptV7Named, "fixed")
	first := promptV7Success(t, callPromptV7Test(t, socket, "session/prompt", strings.TrimSuffix(original, "}")+precondition+"}"), "fixed")
	current, err := metadata.GetSession(resource.SessionRef{Namespace: "demo", Name: "review"})
	require.NoError(t, err)
	current.Spec.SystemPrompt = "configuration-only change"
	updated, err := metadata.UpdateSession(current)
	require.NoError(t, err)
	require.Greater(t, updated.Metadata.Generation, current.Metadata.Generation)
	require.Equal(t, current.Status.NativeID, updated.Status.NativeID)
	retry := promptV7Params(promptV7Native, "fixed")
	require.Equal(t, first, promptV7Success(t, callPromptV7Test(t, socket, "session/prompt", retry), "fixed"))
	notSent := rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceNo, Accepted: rpcwire.EvidenceUnknown}
	changed := strings.ReplaceAll(original, "same text", "different text")
	promptV7Failure(t, callPromptV7Test(t, socket, "session/prompt", changed), "conflict", "input_identity_conflict", "fixed", notSent)
	stale := strings.ReplaceAll(precondition, `"original"`, `"next"`)
	query := strings.TrimSuffix(promptV7Params(promptV7Native, "not-yet-sent"), "}") + stale + "}"
	promptV7Failure(t, callPromptV7Test(t, socket, "session/prompt", query), "conflict", "prompt_precondition_failed", "not-yet-sent", notSent)
	require.EqualValues(t, 1, driver.Calls.Load())
	allocated := promptV7Success(t, callPromptV7Test(t, socket, "session/prompt", "{"+promptV7Named+","+promptV7Content+"}"), "")
	require.NotEqual(t, first.PromptID, allocated.PromptID)
	require.EqualValues(t, 2, driver.Calls.Load(), "ordinary configuration change does not fence new input")

	require.Nil(t, callPromptV7Test(t, socket, "session/handoff", `{"sessionRef":{"namespace":"demo","name":"review"},"target":{"runtimeRef":{"name":"target"}}}`).Error)
	promptV7Failure(t, callPromptV7Test(t, socket, "session/prompt", original), "conflict", "input_identity_conflict", "fixed", notSent)
	promptV7Failure(t, callPromptV7Test(t, socket, "session/prompt", strings.TrimSuffix(promptV7Params(promptV7Named, "fresh"), "}")+precondition+"}"),
		"conflict", "prompt_precondition_failed", "fresh", notSent)
	require.Zero(t, target.Calls.Load())
	promptV7Success(t, callPromptV7Test(t, socket, "session/prompt", promptV7Params(`"sessionRef":{"sessionId":"next"}`, "fresh")), "fresh")
	require.EqualValues(t, 1, target.Calls.Load())

	addPromptV7TestRuntime(t, connection.api, "separate", "separate")
	require.Nil(t, callPromptV7Test(t, socket, "session/create", sessionV7CreateParams("another", "separate")).Error)
	promptV7Success(t, callPromptV7Test(t, socket, "session/prompt", promptV7Params(`"sessionRef":{"sessionId":"separate"}`, "fixed")), "fixed")
	require.EqualValues(t, 1, separate.Calls.Load(), "another MASS Session has its own ID namespace")

	for _, method := range []string{"session/inputEvidence", "session/promptEvidence"} {
		reply := callPromptV7Test(t, socket, method, original)
		require.NotNil(t, reply.Error)
		require.EqualValues(t, rpc2.CodeMethodNotFound, reply.Error.Code)
	}
}

func TestPromptV7LostReplyAndRestart(t *testing.T) {
	for _, backendName := range []string{"file", "sqlite"} {
		t.Run(backendName, func(t *testing.T) { testPromptV7LostReplyAndRestart(t, backendName) })
	}
}

func testPromptV7LostReplyAndRestart(t *testing.T, backendName string) {
	t.Helper()
	dir := t.TempDir()
	driver := newPromptV7TestDriver("original")
	entered, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	driver.send = func(runtime.Input) (runtime.InputReceipt, error) {
		close(entered)
		<-release
		return promptV7TestApplied(), nil
	}
	connection, _, shutdown := openSessionV7ServiceWithBackend(t, dir, backendName, map[string]runtime.CoreFactory{"agent": promptV7TestFactory{driver}})
	t.Cleanup(func() { unblock.Do(func() { close(release) }) })
	addPromptV7TestRuntime(t, connection.api, "agent", "agent")
	endpoint := servePromptV7Test(t, connection.api)
	socket := dialPromptV7Test(t, endpoint)
	require.Nil(t, callPromptV7Test(t, socket, "session/create", sessionV7CreateParams("review", "agent")).Error)

	query := promptV7Params(promptV7Named, "lost")
	sendPromptV7TestRequest(t, socket, "session/prompt", query)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("prompt did not reach the controlled target")
	}
	require.NoError(t, socket.Close())
	retry := dialPromptV7Test(t, endpoint)
	unknown := rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceUnknown, Accepted: rpcwire.EvidenceUnknown}
	promptV7Failure(t, callPromptV7Test(t, retry, "session/prompt", query), "outcome_unknown", "input_unverified", "lost", unknown)
	require.EqualValues(t, 1, driver.Calls.Load())
	unblock.Do(func() { close(release) })
	var result promptV7TestReply
	require.Eventually(t, func() bool {
		result = callPromptV7Test(t, retry, "session/prompt", query)
		return result.Error == nil
	}, 3*time.Second, 10*time.Millisecond)
	receipt := promptV7Success(t, result, "lost")
	require.EqualValues(t, 1, driver.Calls.Load())
	require.NoError(t, retry.Close())
	shutdown()

	restartedDriver := newPromptV7TestDriver("original")
	restarted, _, _ := openSessionV7ServiceWithBackend(t, dir, backendName, map[string]runtime.CoreFactory{"agent": promptV7TestFactory{restartedDriver}})
	socket = dialPromptV7Test(t, servePromptV7Test(t, restarted.api))
	replay := promptV7Params(promptV7Native, "lost")
	promptV7Failure(t, callPromptV7Test(t, socket, "session/prompt", replay), "conflict", "session_resume_required", "lost",
		rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceNo, Accepted: rpcwire.EvidenceUnknown})
	missing := promptV7Params(promptV7Native, "unrecorded")
	promptV7Failure(t, callPromptV7Test(t, socket, "session/prompt", missing), "conflict", "session_resume_required", "unrecorded",
		rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceNo, Accepted: rpcwire.EvidenceUnknown})
	require.Zero(t, restartedDriver.opens.Load(), "offline prompt must not attach")
	require.Zero(t, restartedDriver.Calls.Load())

	require.Nil(t, callPromptV7Test(t, socket, "session/resume", `{"sessionRef":{"sessionId":"original"}}`).Error)
	require.EqualValues(t, 1, restartedDriver.opens.Load())
	require.Zero(t, restartedDriver.Calls.Load(), "explicit resume does not replay a prompt")
	require.Equal(t, receipt, promptV7Success(t, callPromptV7Test(t, socket, "session/prompt", replay), "lost"))
	require.EqualValues(t, 1, restartedDriver.Calls.Load(), "the same ID is dispatched again after process restart")
	promptV7Success(t, callPromptV7Test(t, socket, "session/prompt", missing), "unrecorded")
	require.EqualValues(t, 2, restartedDriver.Calls.Load())
}

func TestPromptV7FailureEvidence(t *testing.T) {
	for _, test := range []struct {
		name, code, reason string
		receipt            runtime.InputReceipt
		err                error
		want               rpcwire.DispatchEvidence
	}{
		{
			"sent without confirmation", "outcome_unknown", "input_unverified",
			runtime.InputReceipt{Acceptance: runtime.Acceptance{Sent: new(true)}},
			errors.New("fixture private diagnostic"),
			rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceUnknown},
		},
		{
			"unclassified incomplete write", "outcome_unknown", "input_unverified",
			runtime.InputReceipt{Acceptance: runtime.Acceptance{Sent: new(false)}},
			errors.New("fixture partial write"),
			rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceNo, Accepted: rpcwire.EvidenceUnknown},
		},
		{
			"nil error without a confirmed result", "outcome_unknown", "input_unverified",
			runtime.InputReceipt{},
			nil,
			rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceUnknown, Accepted: rpcwire.EvidenceUnknown},
		},
		{
			"native rejection", "native_rejected", "fixture_refused",
			runtime.InputReceipt{Result: agent.InputNotApplied, Acceptance: runtime.Acceptance{Sent: new(true), NativeAccepted: new(false)}},
			&runtime.OperationError{Code: "native_rejected", Reason: "fixture_refused", Message: "Prompt was rejected"},
			rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceYes, Accepted: rpcwire.EvidenceNo},
		},
		{
			"explicit not applied", "conflict", "input_not_applied",
			runtime.InputReceipt{Result: agent.InputNotApplied, Acceptance: runtime.Acceptance{Sent: new(false), NativeAccepted: new(false)}},
			nil,
			rpcwire.DispatchEvidence{Sent: rpcwire.EvidenceNo, Accepted: rpcwire.EvidenceNo},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			driver := newPromptV7TestDriver("original")
			driver.send = func(runtime.Input) (runtime.InputReceipt, error) { return test.receipt, test.err }
			connection, _, _ := openSessionV7Service(t, t.TempDir(), map[string]runtime.CoreFactory{"agent": promptV7TestFactory{driver}})
			addPromptV7TestRuntime(t, connection.api, "agent", "agent")
			socket := dialPromptV7Test(t, servePromptV7Test(t, connection.api))
			require.Nil(t, callPromptV7Test(t, socket, "session/create", sessionV7CreateParams("review", "agent")).Error)
			for range 2 {
				reply := callPromptV7Test(t, socket, "session/prompt", promptV7Params(promptV7Named, "failed"))
				promptV7Failure(t, reply, test.code, test.reason, "failed", test.want)
				require.NotContains(t, string(reply.Error.Data), "fixture private diagnostic")
			}
			require.EqualValues(t, 1, driver.Calls.Load())
		})
	}
}
