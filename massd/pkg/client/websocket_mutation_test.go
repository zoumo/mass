package client_test

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/transport"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

type blockingMutationAPI struct {
	transport.API
	entered chan string
	release chan struct{}
}

func (a *blockingMutationAPI) wait(method string) {
	select {
	case a.entered <- method:
	default:
	}
	<-a.release
}

func (a *blockingMutationAPI) CreateSession(context.Context, resource.Session) (resource.Session, error) {
	a.wait("session/create")
	return resource.Session{}, nil
}

func (a *blockingMutationAPI) ResumeSessionV7(context.Context, resource.SessionRef, resource.SessionResumeV7) (resource.Session, error) {
	a.wait("session/resume")
	return resource.Session{}, nil
}

func (a *blockingMutationAPI) CloseSessionWithPrecondition(context.Context, resource.SessionRef, *resource.SessionClosePrecondition) (resource.Session, error) {
	a.wait("session/close")
	return resource.Session{}, nil
}

func (a *blockingMutationAPI) ImportSession(context.Context, resource.Metadata, resource.SessionSpec, string) (resource.Session, error) {
	a.wait("session/import")
	return resource.Session{}, nil
}

func (a *blockingMutationAPI) SendPromptV7(context.Context, resource.SessionRef, runtime.PromptInput, *resource.SessionPromptPrecondition) (runtime.InputReceipt, error) {
	a.wait("session/prompt")
	return runtime.InputReceipt{}, nil
}

func (a *blockingMutationAPI) Cancel(context.Context, resource.SessionRef) (runtime.CancelReceipt, error) {
	a.wait("session/cancel")
	return runtime.CancelReceipt{}, nil
}

func (a *blockingMutationAPI) CreateRuntime(resource.Runtime) (resource.Runtime, error) {
	a.wait("runtime/create")
	return resource.Runtime{}, nil
}

func (a *blockingMutationAPI) UpdateRuntime(string, resource.RuntimeSpec) (resource.Runtime, error) {
	a.wait("runtime/update")
	return resource.Runtime{}, nil
}

func (a *blockingMutationAPI) StartRuntime(context.Context, string) (resource.Runtime, error) {
	a.wait("runtime/start")
	return resource.Runtime{}, nil
}

func (a *blockingMutationAPI) StopRuntime(context.Context, string) (resource.Runtime, error) {
	a.wait("runtime/stop")
	return resource.Runtime{}, nil
}

func (a *blockingMutationAPI) DeleteRuntime(string) error {
	a.wait("runtime/delete")
	return nil
}

func newBlockingMutationClient(t *testing.T) (*client.Client, *blockingMutationAPI) {
	t.Helper()
	api := &blockingMutationAPI{entered: make(chan string, 1), release: make(chan struct{})}
	server, err := transport.New(api, withTestWriteTimeout(transport.Options{Token: "test-token"}))
	require.NoError(t, err)
	httpServer := httptest.NewServer(server)
	t.Cleanup(func() {
		close(api.release)
		server.Shutdown()
		httpServer.Close()
	})
	wsClient := newTestClient(t, websocketURL(httpServer), "test-token")
	t.Cleanup(func() { _ = wsClient.Close() })
	require.NoError(t, wsClient.Initialize(t.Context(), nil, nil))
	return wsClient, api
}

func TestClientMutatingCallWithUnconfirmedReplyIsOutcomeUnknown(t *testing.T) {
	ref := resource.SessionRef{NativeID: "native"}
	input := (runtime.PromptInput{Content: []events.ContentBlock{events.Text("mutate")}}).WithID()
	session := resource.Session{
		Metadata: resource.Metadata{Namespace: "demo", Name: "mutate"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
	}
	runSpec := resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}
	run := resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: runSpec}

	tests := []struct {
		name   string
		method string
		call   func(context.Context, *client.Client) error
	}{
		{name: "create session", method: "session/create", call: func(ctx context.Context, c *client.Client) error {
			return rpcfixture.DiscardResult(c.CreateSessionV7(ctx, session))
		}},
		{name: "resume session", method: "session/resume", call: func(ctx context.Context, c *client.Client) error {
			return rpcfixture.DiscardResult(c.ResumeSessionV7(ctx, ref, resource.SessionResumeV7{}))
		}},
		{name: "prompt", method: "session/prompt", call: func(ctx context.Context, c *client.Client) error {
			return rpcfixture.DiscardResult(c.SendPromptV7(ctx, ref, input, nil))
		}},
		{name: "close session", method: "session/close", call: func(ctx context.Context, c *client.Client) error {
			return rpcfixture.DiscardResult(c.CloseSessionV7(ctx, ref, nil))
		}},
		{name: "import session", method: "session/import", call: func(ctx context.Context, c *client.Client) error {
			return rpcfixture.DiscardResult(c.ImportSessionV7(ctx, session.Metadata, session.Spec, "native"))
		}},
		{name: "cancel work", method: "session/cancel", call: func(ctx context.Context, c *client.Client) error {
			return c.CancelV7(ctx, rpcwire.SessionRefV7{SessionID: ref.NativeID}, nil)
		}},
		{name: "create runtime", method: "runtime/create", call: func(ctx context.Context, c *client.Client) error {
			return c.CreateRuntime(ctx, run, nil)
		}},
		{name: "update runtime", method: "runtime/update", call: func(ctx context.Context, c *client.Client) error {
			return c.UpdateRuntime(ctx, "agent", runSpec, nil)
		}},
		{name: "start runtime", method: "runtime/start", call: func(ctx context.Context, c *client.Client) error {
			return c.StartRuntime(ctx, "agent", nil)
		}},
		{name: "stop runtime", method: "runtime/stop", call: func(ctx context.Context, c *client.Client) error {
			return c.StopRuntime(ctx, "agent", nil)
		}},
		{name: "delete runtime", method: "runtime/delete", call: func(ctx context.Context, c *client.Client) error {
			return c.DeleteRuntime(ctx, "agent")
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			wsClient, api := newBlockingMutationClient(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- test.call(ctx, wsClient) }()
			select {
			case method := <-api.entered:
				require.Equal(t, test.method, method)
			case <-time.After(2 * time.Second):
				t.Fatal("request was not admitted")
			}
			cancel()
			select {
			case err := <-done:
				var public *runtime.OperationError
				require.ErrorAs(t, err, &public)
				require.Equal(t, "outcome_unknown", public.Code)
				require.Equal(t, "operation_unconfirmed", public.Reason)
			case <-time.After(2 * time.Second):
				t.Fatal("canceled wait did not return")
			}
		})
	}
}

func TestClientMutatingCallRejectedBeforeDispatchStaysKnown(t *testing.T) {
	wsClient, _ := newBlockingMutationClient(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := rpcfixture.DiscardResult(wsClient.CreateSessionV7(ctx, resource.Session{Metadata: resource.Metadata{Namespace: "demo", Name: "valid"}, Spec: resource.SessionSpec{RuntimeRef: "agent", Cwd: "/work"}}))
	require.ErrorIs(t, err, context.Canceled)
	var public *runtime.OperationError
	require.NotErrorAs(t, err, &public)
}
