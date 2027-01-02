package transport

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

func openSessionV7Service(t *testing.T, dir string, factories map[string]runtime.CoreFactory) (*rpcConnection, backend.Store, func()) {
	t.Helper()
	return openSessionV7ServiceWithBackend(t, dir, "", factories)
}

func openSessionV7ServiceWithBackend(t *testing.T, dir, metadataBackend string, factories map[string]runtime.CoreFactory) (*rpcConnection, backend.Store, func()) {
	t.Helper()
	metadata, err := backend.Open(dir, metastore.Config{Backend: metadataBackend}, false)
	require.NoError(t, err)
	history, err := eventfile.Open(dir, false)
	require.NoError(t, err)
	svc := service.NewWithOptions(metadata, history, runtime.NewCoreRegistry(factories), service.Options{})
	closed := false
	closeService := func() {
		if closed {
			return
		}
		closed = true
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, errors.Join(svc.Shutdown(ctx), history.Close(), metadata.Close()))
	}
	t.Cleanup(closeService)
	require.NoError(t, svc.Prepare(t.Context()))
	return &rpcConnection{api: svc}, metadata, closeService
}

func callSessionV7(t *testing.T, connection *rpcConnection, method, params string) (any, error) {
	t.Helper()
	raw := json.RawMessage(params)
	call, handled, err := connection.prepareSessionV7Call(method, &raw)
	require.True(t, handled)
	if err != nil {
		return nil, err
	}
	return call(t.Context())
}

func sessionV7CreateParams(name, target string) string {
	payload, err := json.Marshal(map[string]any{
		"metadata": map[string]string{"namespace": "demo", "name": name},
		"spec":     map[string]any{"cwd": "/remote", "runtimeRef": map[string]string{"name": target}},
	})
	if err != nil {
		panic(err)
	}
	return string(payload)
}

func TestSessionV7IdentityLifecycle(t *testing.T) {
	dir := t.TempDir()
	driver := &fixture.WorkDriver{Pipe: runtimefixture.NewOutputs(16)}
	connection, metadata, shutdown := openSessionV7Service(t, dir, map[string]runtime.CoreFactory{"fixture": fixture.WorkFactory{Driver: driver}})
	_, err := connection.api.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	const named = `{"sessionRef":{"namespace":"demo","name":"named"}}`
	const native = `{"sessionRef":{"sessionId":"original"}}`
	create := sessionV7CreateParams("named", "agent")
	created, err := callSessionV7(t, connection, "session/create", create)
	require.NoError(t, err)
	snapshot := created.(rpcwire.SessionV7)
	require.Equal(t, "original", snapshot.Status.Agent.SessionID)
	require.Equal(t, "agent", snapshot.Status.Agent.RuntimeRef.Name)
	require.Equal(t, snapshot.Status.Agent.RuntimeRef, snapshot.Spec.RuntimeRef)
	byName, err := callSessionV7(t, connection, "session/get", named)
	require.NoError(t, err)
	byNative, err := callSessionV7(t, connection, "session/get", native)
	require.NoError(t, err)
	require.Equal(t, byName, byNative)
	require.Equal(t, snapshot.Metadata, byNative.(rpcwire.SessionV7).Metadata)

	saved, err := metadata.GetSession(resource.SessionRef{NativeID: "original"})
	require.NoError(t, err)
	for _, view := range []any{created, byName, byNative} {
		payload, err := json.Marshal(view)
		require.NoError(t, err)
		require.NotContains(t, string(payload), saved.Metadata.UID)
		require.NotContains(t, string(payload), `"uid"`)
		require.NotContains(t, string(payload), `"nativeId"`)
	}
	renamed := saved
	renamed.Metadata.Name = "renamed"
	_, err = metadata.UpdateSession(renamed)
	require.Error(t, err)
	for _, unknown := range []string{"named", "Original", saved.Metadata.UID} {
		params := `{"sessionRef":{"sessionId":"` + unknown + `"}}`
		_, err := callSessionV7(t, connection, "session/get", params)
		require.ErrorIs(t, err, store.ErrNotFound)
	}
	_, err = callSessionV7(t, connection, "session/get", `{"sessionRef":{"namespace":"demo","name":"original"}}`)
	require.ErrorIs(t, err, store.ErrNotFound)

	closed, err := callSessionV7(t, connection, "session/close", native)
	require.NoError(t, err)
	require.EqualValues(t, "offline", closed.(rpcwire.SessionV7).Status.State)
	archived, err := callSessionV7(t, connection, "session/archive", named)
	require.NoError(t, err)
	require.True(t, archived.(rpcwire.SessionV7).Spec.Archived)
	got, err := callSessionV7(t, connection, "session/get", native)
	require.NoError(t, err)
	require.Equal(t, archived, got)
	shutdown()

	reopened, _, _ := openSessionV7Service(t, dir, nil)
	for _, ref := range []string{named, native} {
		persisted, readErr := callSessionV7(t, reopened, "session/get", ref)
		require.NoError(t, readErr)
		require.Equal(t, archived, persisted)
	}
	unarchived, err := callSessionV7(t, reopened, "session/unarchive", native)
	require.NoError(t, err)
	require.False(t, unarchived.(rpcwire.SessionV7).Spec.Archived)
	require.Equal(t, "original", unarchived.(rpcwire.SessionV7).Status.Agent.SessionID)
	got, err = callSessionV7(t, reopened, "session/get", named)
	require.NoError(t, err)
	require.Equal(t, unarchived, got)
	_, err = callSessionV7(t, reopened, "session/create", create)
	require.ErrorIs(t, err, store.ErrConflict)
	require.Zero(t, driver.Calls.Load())
}

func TestSessionV7IdentityRejectsInvalidWireShapes(t *testing.T) {
	connection := &rpcConnection{}
	for _, method := range []string{"session/get", "session/close", "session/archive", "session/unarchive"} {
		for _, params := range []string{
			`{}`, `{"sessionRef":null}`, `{"sessionRef":{}}`, `{"sessionRef":{"sessionId":null}}`,
			`{"sessionRef":{"sessionId":""}}`, `{"sessionRef":{"namespace":"demo"}}`,
			`{"sessionRef":{"namespace":"","name":"demo"}}`, `{"sessionRef":{"name":"demo"}}`,
			`{"sessionRef":{"namespace":"demo","name":null}}`, `{"sessionRef":{"sessionId":"native","name":""}}`,
			`{"sessionRef":{"sessionId":"native","namespace":"demo","name":"demo"}}`,
			`{"sessionRef":{"uid":"private"}}`, `{"sessionRef":{"sessionId":"one","sessionId":"two"}}`,
			`{"sessionRef":{"sessionId":"one","sessionid":"two"}}`, `{"session":{"sessionId":"native"}}`,
		} {
			_, err := callSessionV7(t, connection, method, params)
			require.ErrorIs(t, err, errInvalidRPCParams, "%s %s", method, params)
		}
	}
	for _, params := range []string{
		`{"input":{"metadata":{"namespace":"demo","name":"demo"},"spec":{}}}`,
		`{"metadata":{"namespace":"demo","name":"demo","uid":"private"},"spec":{"cwd":"/","runtimeRef":{"name":"agent"}}}`,
		`{"metadata":{"namespace":"demo","name":"demo"},"spec":{"cwd":"/","runtimeRef":"agent"}}`,
		`{"metadata":{"namespace":"demo","name":"demo"},"spec":{"cwd":"/","runtimeRef":{"name":"agent"},"archived":false}}`,
		`{"metadata":{"namespace":"demo","name":"demo"},"spec":{"cwd":"/","runtimeRef":{"name":"agent"}},"initialInput":null}`,
	} {
		_, err := callSessionV7(t, connection, "session/create", params)
		require.ErrorIs(t, err, errInvalidRPCParams, "%s", params)
	}
}

func TestSessionV7ConcurrentIdentityPublication(t *testing.T) {
	for _, test := range []struct {
		label, secondName string
	}{
		{"same name", "first"},
		{"same native ID across runtimes", "second"},
	} {
		t.Run(test.label, func(t *testing.T) {
			factories := map[string]runtime.CoreFactory{}
			for _, name := range []string{"left", "right"} {
				factories[name] = fixture.WorkFactory{Driver: &fixture.WorkDriver{Pipe: runtimefixture.NewOutputs(16)}}
			}
			connection, metadata, _ := openSessionV7Service(t, t.TempDir(), factories)
			for _, name := range []string{"left", "right"} {
				_, err := connection.api.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: name}, Spec: resource.RuntimeSpec{Type: name, Config: runtime.Config{}}})
				require.NoError(t, err)
			}
			type result struct {
				view any
				err  error
			}
			start := make(chan struct{})
			results := make(chan result, 2)
			for _, params := range []string{sessionV7CreateParams("first", "left"), sessionV7CreateParams(test.secondName, "right")} {
				raw := json.RawMessage(params)
				call, handled, err := connection.prepareSessionV7Call("session/create", &raw)
				require.True(t, handled)
				require.NoError(t, err)
				go func() {
					<-start
					view, err := call(t.Context())
					results <- result{view, err}
				}()
			}
			close(start)
			first, second := <-results, <-results
			if first.err != nil {
				first, second = second, first
			}
			require.NoError(t, first.err)
			require.ErrorIs(t, second.err, store.ErrConflict)
			require.Nil(t, second.view)
			page, err := metadata.ListSessions(resource.SessionQuery{})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			require.Equal(t, first.view, rpcwire.NewSessionV7(page.Items[0]))
		})
	}
}
