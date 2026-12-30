package componentintegration_test

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

func TestIllegalNativeIdentityNeverBecomesPersistentSession(t *testing.T) {
	for _, id := range []string{".", ".."} {
		t.Run(id, func(t *testing.T) {
			svc, _ := lifecycleService(t, t.TempDir())
			path, work := fixture.CodexIdentityScenario(t, id)
			var err error
			_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{"executable": mock, "scenario": path}}}})
			require.NoError(t, err)
			_, err = svc.StartRuntime(fixture.Context(t), "agent")
			require.NoError(t, err)
			_, err = svc.CreateSession(fixture.Context(t), resource.Session{Metadata: resource.Metadata{Namespace: "default", Name: "demo"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}}})
			var public *runtime.OperationError
			require.ErrorAs(t, err, &public)
			require.Equal(t, "invalid_session_id", public.Reason)
			page, err := svc.ListSessions(resource.SessionQuery{})
			require.NoError(t, err)
			require.Empty(t, page.Items)
			_, err = svc.StopRuntime(fixture.Context(t), "agent")
			require.NoError(t, err, "invalid open resource and reservation must be released")
		})
	}
}

func TestRPCCreateWaitsForIdentityAndSeparatesNativeID(t *testing.T) {
	const nativeID = "a/b %空间"
	c := fixture.Context(t)
	dir := t.TempDir()
	st, err := massdtest.OpenFileStores(dir, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	gate := &identityGate{MetaStore: st.Meta, entered: make(chan struct{}), release: make(chan struct{})}
	svc := service.NewWithOptions(
		gate, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"codex": codex.Factory{}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() { require.NoError(t, svc.Shutdown(fixture.Context(t))) })
	path, work := fixture.CodexIdentityScenario(t, nativeID)
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "codex", Config: runtime.Config{"launch": map[string]any{"executable": mock, "scenario": path}}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(c, "agent")
	require.NoError(t, err)
	h, err := transport.New(svc, withTestWriteTimeout(transport.Options{Token: "test-token"}))
	require.NoError(t, err)
	defer h.Shutdown()
	server := httptest.NewServer(h)
	defer server.Close()
	type result struct {
		session resource.SessionCreated
		err     error
	}
	rpcClient := fixture.NewRPCClient(t, server.URL, "test-token")
	released := false
	defer func() {
		if !released {
			close(gate.release)
		}
	}()
	done := make(chan result, 1)
	go func() {
		var created resource.SessionCreated
		err := rpcClient.CreateSession(c, resource.Session{
			Metadata: resource.Metadata{Namespace: "one", Name: "demo"},
			Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: work}},
		}, &created)
		done <- result{session: created, err: err}
	}()
	select {
	case <-gate.entered:
	case <-c.Done():
		t.Fatal(c.Err())
	}
	select {
	case <-done:
		t.Fatal("creation returned before identity commit")
	case <-time.After(30 * time.Millisecond):
	}
	_, err = svc.GetSession(resource.SessionRef{Namespace: "one", Name: "demo"})
	require.Error(t, err)
	close(gate.release)
	released = true
	var out result
	select {
	case out = <-done:
	case <-c.Done():
		t.Fatal(c.Err())
	}
	require.NoError(t, out.err)
	require.NoError(t, uuid.Validate(out.session.Status.SessionID))
	require.Equal(t, out.session.Metadata.UID, out.session.Status.SessionID)
	require.Equal(t, nativeID, out.session.Status.NativeID)
	for _, ref := range []resource.SessionRef{
		{SessionID: out.session.Status.SessionID},
		{Namespace: "one", Name: "demo"},
	} {
		var found resource.Session
		require.NoError(t, rpcClient.GetSession(c, ref, &found))
		require.Equal(t, out.session.Status.SessionID, found.Status.SessionID)
		require.Equal(t, nativeID, found.Status.NativeID)
	}
	require.NoError(t, rpcClient.CloseSession(c, resource.SessionRef{Namespace: "one", Name: "demo"}, nil))
}
