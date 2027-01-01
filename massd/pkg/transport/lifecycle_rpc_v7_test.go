package transport

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	rpc2 "github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	"github.com/zoumo/agent-sdk-go/mcp"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type lifecycleV7Driver struct {
	*promptV7TestDriver
	requests chan runtime.OpenRequest
}

func (driver *lifecycleV7Driver) SessionStatus(string, events.Source) agent.SessionStatus {
	return agent.SessionStatus{State: events.Idle}
}

func (driver *lifecycleV7Driver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	driver.requests <- request
	return driver.promptV7TestDriver.Open(ctx, address, request)
}

type lifecycleV7Factory struct{ driver *lifecycleV7Driver }

func (factory lifecycleV7Factory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(factory.driver), nil
}

func (lifecycleV7Factory) Validate(runtime.Config) error { return nil }

func (lifecycleV7Factory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func TestSessionV7LifecycleDoesNotSend(t *testing.T) {
	driver, endpoint, api := openLifecycleV7Fixture(t)
	raw := dialPromptV7Test(t, endpoint)
	for _, field := range []string{`"initialInput":{}`, `"prompt":null`, `"input":{}`} {
		create := sessionV7CreateParams("review", "agent")
		reply := callPromptV7Test(t, raw, "session/create", create[:len(create)-1]+","+field+"}")
		require.NotNil(t, reply.Error, field)
		require.EqualValues(t, rpc2.CodeInvalidParams, reply.Error.Code)
	}
	require.Zero(t, driver.opens.Load())

	ws := newLifecycleV7Client(t, endpoint)
	ctx := t.Context()
	named := resource.SessionRef{Namespace: "demo", Name: "review"}
	native := resource.SessionRef{NativeID: "original"}
	created, err := ws.CreateSessionV7(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: named.Namespace, Name: named.Name},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote", SystemPrompt: "saved"}},
	})
	require.NoError(t, err)
	require.Equal(t, events.Idle, created.Status.State)
	require.Equal(t, "original", created.Status.Agent.SessionID)
	require.EqualValues(t, 1, driver.opens.Load())
	require.Zero(t, driver.Calls.Load())
	first := nextLifecycleV7Open(t, driver)
	require.Empty(t, first.ResumeID)
	require.Nil(t, first.InitialInput)

	input := runtime.Input{InputID: "earlier", Content: []events.ContentBlock{events.Text("previous input")}}
	receipt, err := ws.SendPromptFromSessionV7(ctx, created, input)
	require.NoError(t, err)
	require.Equal(t, input.InputID, receipt.PromptID)
	require.EqualValues(t, 1, driver.Calls.Load())
	closed := callPromptV7Test(t, raw, "session/close", "{"+promptV7Native+"}")
	require.Nil(t, closed.Error)
	require.Contains(t, string(closed.Result), `"state":"offline"`)

	for _, params := range []string{
		"{" + promptV7Native + `,"prompt":{"inputId":"earlier","content":[{"type":"text","text":"previous input"}]}}`,
		"{" + promptV7Native + `,"initialInput":null}`,
		"{" + promptV7Native + `,"input":{}}`,
		"{" + promptV7Native + `,"systemPrompt":null}`,
		"{" + promptV7Native + `,"SystemPrompt":""}`,
		"{" + promptV7Native + `,"systemPrompt":"\u0000"}`,
		`{"session":{"sessionId":"original"}}`,
		`{"sessionRef":{"sessionId":"original","name":"review"}}`,
	} {
		reply := callPromptV7Test(t, raw, "session/resume", params)
		require.NotNil(t, reply.Error, params)
		require.EqualValues(t, rpc2.CodeInvalidParams, reply.Error.Code, params)
	}
	require.EqualValues(t, 1, driver.opens.Load())
	require.EqualValues(t, 1, driver.Calls.Load())
	saved, err := api.GetSession(named)
	require.NoError(t, err)
	require.EqualValues(t, "offline", saved.Status.State)

	resumed, err := ws.ResumeSessionV7(ctx, native, resource.SessionResumeV7{SystemPrompt: new("")})
	require.NoError(t, err)
	require.Equal(t, events.Idle, resumed.Status.State)
	require.Equal(t, created.Status.Agent, resumed.Status.Agent)
	require.Equal(t, "saved", resumed.Spec.SystemPrompt)
	reopened := nextLifecycleV7Open(t, driver)
	require.True(t, reopened.OverridePrompt)
	require.Empty(t, reopened.Spec.SystemPrompt)
	require.Equal(t, "original", reopened.ResumeID)
	require.Nil(t, reopened.InitialInput)
	require.EqualValues(t, 2, driver.opens.Load())
	require.EqualValues(t, 1, driver.Calls.Load())

	reused := callPromptV7Test(t, raw, "session/resume", "{"+promptV7Named+`,"systemPrompt":"ignored"}`)
	require.Nil(t, reused.Error)
	var view rpcwire.SessionV7
	require.NoError(t, rpcwire.DecodeFixed(reused.Result, &view))
	require.Equal(t, resumed, view)
	require.NotContains(t, string(reused.Result), saved.Metadata.UID)
	require.EqualValues(t, 2, driver.opens.Load())
	require.EqualValues(t, 1, driver.Calls.Load())
}

func TestSessionV7CredentialRotation(t *testing.T) {
	driver, endpoint, _ := openLifecycleV7Fixture(t)
	raw := dialPromptV7Test(t, endpoint)
	ws := newLifecycleV7Client(t, endpoint)
	ctx := t.Context()
	name := resource.SessionRef{Namespace: "demo", Name: "review"}
	previous := resource.CredentialBinding{ID: "first", Generation: 1}
	next := resource.CredentialBinding{ID: "second", Generation: 2}
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	path := filepath.Join(dir, previous.FileName(name.Namespace, name.Name))
	target := filepath.Join(dir, next.FileName(name.Namespace, name.Name))
	require.NoError(t, os.WriteFile(path, []byte("AUTHORIZATION=fixture"), 0o600))
	require.NoError(t, os.WriteFile(target, []byte("AUTHORIZATION=fixture"), 0o600))
	spec := runtime.SessionSpec{
		Cwd: "/remote",
		MCPServers: &[]runtime.MCPServer{{
			Name: "role", Type: runtime.MCPTransportHTTP, URL: "https://example.invalid/role",
			Headers: []mcp.NamedValue{{
				Name: "Authorization", ValueFrom: &mcp.ValueSource{FileKeyRef: &mcp.FileKeyRef{Path: path, Key: "AUTHORIZATION"}},
			}},
		}},
	}
	created, err := ws.CreateSessionV7(ctx, resource.Session{
		Metadata: resource.Metadata{Namespace: name.Namespace, Name: name.Name},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: spec},
	})
	require.NoError(t, err)
	nextLifecycleV7Open(t, driver)
	closed := callPromptV7Test(t, raw, "session/close", "{"+promptV7Native+"}")
	require.Nil(t, closed.Error)
	var offline rpcwire.SessionV7
	require.NoError(t, rpcwire.DecodeFixed(closed.Result, &offline))
	require.NotEqual(t, created.Metadata.ResourceVersion, offline.Metadata.ResourceVersion)
	rotation := resource.CredentialRotationV7{
		ResourceVersion: created.Metadata.ResourceVersion, PreviousPath: path, Previous: previous, Next: next,
	}
	_, err = ws.ResumeSessionV7(ctx, name, resource.SessionResumeV7{CredentialRotation: &rotation})
	var conflict *runtime.OperationError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, runtime.ResumeReasonOwnerConflict, conflict.Reason)
	require.EqualValues(t, 1, driver.opens.Load())
	require.Zero(t, driver.Calls.Load())

	rotation.ResourceVersion = offline.Metadata.ResourceVersion
	value, err := json.Marshal(rotation)
	require.NoError(t, err)
	for _, params := range []string{
		"{" + promptV7Native + `,"credentialRotation":` + string(value) + "}",
		"{" + promptV7Named + `,"systemPrompt":"","credentialRotation":` + string(value) + "}",
		"{" + promptV7Named + `,"credentialRotation":{"sessionUid":"old",` + string(value[1:]) + "}",
		"{" + promptV7Named + `,"credentialRotation":null}`,
	} {
		reply := callPromptV7Test(t, raw, "session/resume", params)
		require.NotNil(t, reply.Error, params)
		require.EqualValues(t, rpc2.CodeInvalidParams, reply.Error.Code, params)
	}
	require.EqualValues(t, 1, driver.opens.Load())
	resumed, err := ws.ResumeSessionV7(ctx, name, resource.SessionResumeV7{CredentialRotation: &rotation})
	require.NoError(t, err)
	require.Equal(t, created.Status.Agent, resumed.Status.Agent)
	require.Equal(t, events.Idle, resumed.Status.State)
	require.Equal(t, offline.Metadata.Generation+1, resumed.Metadata.Generation)
	require.Equal(t, target, (*resumed.Spec.MCPServers)[0].Headers[0].ValueFrom.FileKeyRef.Path)
	request := nextLifecycleV7Open(t, driver)
	require.Equal(t, target, (*request.Spec.MCPServers)[0].Headers[0].ValueFrom.FileKeyRef.Path)
	require.Nil(t, request.InitialInput)

	rotation.ResourceVersion = resumed.Metadata.ResourceVersion
	rotation.Previous, rotation.PreviousPath = next, target
	rotation.Next = resource.CredentialBinding{ID: "third", Generation: 3}
	_, err = ws.ResumeSessionV7(ctx, name, resource.SessionResumeV7{CredentialRotation: &rotation})
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, runtime.ResumeReasonOwnerConflict, conflict.Reason)
	require.EqualValues(t, 2, driver.opens.Load())
	require.Zero(t, driver.Calls.Load())
}

func openLifecycleV7Fixture(t *testing.T) (*lifecycleV7Driver, string, API) {
	t.Helper()
	driver := &lifecycleV7Driver{promptV7TestDriver: newPromptV7TestDriver("original"), requests: make(chan runtime.OpenRequest, 8)}
	connection, _, _ := openSessionV7Service(t, t.TempDir(), map[string]runtime.CoreFactory{"agent": lifecycleV7Factory{driver}})
	addPromptV7TestRuntime(t, connection.api, "agent", "agent")
	return driver, servePromptV7Test(t, connection.api), connection.api
}

func newLifecycleV7Client(t *testing.T, endpoint string) *client.Client {
	t.Helper()
	ws, err := client.New(endpoint, "", client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ws.Close()) })
	return ws
}

func nextLifecycleV7Open(t *testing.T, driver *lifecycleV7Driver) runtime.OpenRequest {
	t.Helper()
	select {
	case request := <-driver.requests:
		return request
	default:
		t.Fatal("expected one native open")
		return runtime.OpenRequest{}
	}
}
