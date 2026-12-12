package service_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"
	"github.com/zoumo/agent-sdk-go/mcp"

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/internal/massdtest/runtimefixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
)

type defaultsDriver struct {
	pipe *runtimefixture.Outputs

	mu      sync.Mutex
	starts  int
	opens   []runtime.SessionSpec
	resumes []runtime.SessionSpec
	next    int
}

func (d *defaultsDriver) Outputs() *runtimefixture.Outputs { return d.pipe }

func (d *defaultsDriver) Start(context.Context) (agent.Capabilities, error) {
	d.mu.Lock()
	d.starts++
	d.mu.Unlock()
	return agent.Capabilities{}, nil
}

func (d *defaultsDriver) OpenSession(_ context.Context, a runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.mu.Lock()
	d.next++
	id := fmt.Sprintf("native-%d", d.next)
	d.opens = append(d.opens, spec)
	d.mu.Unlock()
	return runtime.SessionInfo{
		SessionID:      id,
		Capabilities:   agent.Capabilities{},
		EffectiveTools: agent.EffectiveTools{Elicitation: spec.SDKOpenOptions().Tools.ElicitationEnabled()},
		Source:         events.NewSource(),
	}, nil
}

func (d *defaultsDriver) ResumeSession(_ context.Context, id string, _ runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.mu.Lock()
	d.resumes = append(d.resumes, spec)
	d.mu.Unlock()
	return runtime.SessionInfo{
		SessionID:      id,
		Capabilities:   agent.Capabilities{},
		EffectiveTools: agent.EffectiveTools{Elicitation: spec.SDKOpenOptions().Tools.ElicitationEnabled()},
		Source:         events.NewSource(),
	}, nil
}

func (*defaultsDriver) CloseSession(context.Context, string) error { return nil }
func (*defaultsDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}

func (d *defaultsDriver) Stop(context.Context) error {
	d.pipe.End(nil)
	return nil
}

type defaultsFactory struct{ driver *defaultsDriver }

func (defaultsFactory) Validate(runtime.Config) error { return nil }
func (f defaultsFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.driver), nil
}

func newDefaultsFixture(t *testing.T) (*service.Service, *defaultsDriver, *massdtest.FileStores) {
	t.Helper()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	driver := &defaultsDriver{pipe: runtimefixture.NewOutputs(32)}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": defaultsFactory{driver: driver}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	tools := &runtime.ToolOptions{Elicitation: runtime.Bool(false)}
	servers := []runtime.MCPServer{{
		Name:    "runtime",
		Type:    "http",
		URL:     "https://example.invalid/runtime",
		Headers: []mcp.NamedValue{mcp.Literal("Authorization", "Bearer ${TOKEN}")},
	}}
	_, err = svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec: resource.RuntimeSpec{
			Type: "fixture", Config: runtime.Config{}, Tools: tools, MCPServers: &servers,
		},
	})
	require.NoError(t, err)
	return svc, driver, st
}

func TestRuntimeDefaultsAreAppliedOnlyWhenSessionOpens(t *testing.T) {
	svc, driver, _ := newDefaultsFixture(t)
	_, err := svc.StartRuntime(context.Background(), "agent")
	require.NoError(t, err)
	driver.mu.Lock()
	require.Equal(t, 1, driver.starts)
	require.Empty(t, driver.opens)
	driver.mu.Unlock()

	updatedServers := []runtime.MCPServer{{
		Name: "updated",
		Type: "http",
		URL:  "https://example.invalid/updated",
	}}
	_, err = svc.UpdateRuntime("agent", resource.RuntimeSpec{
		Type: "fixture", Config: runtime.Config{},
		Tools:      &runtime.ToolOptions{Elicitation: runtime.Bool(true), RestrictLocal: runtime.Bool(true), DisableSubagents: runtime.Bool(false)},
		MCPServers: &updatedServers,
	})
	require.NoError(t, err)

	inherited, err := svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "inherited"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
	})
	require.NoError(t, err)
	require.Nil(t, inherited.Spec.Tools)
	require.Nil(t, inherited.Spec.MCPServers)

	finalServers := []runtime.MCPServer{
		{Name: "updated", Type: "http", URL: "https://example.invalid/final"},
		{Name: "default", Type: "http", URL: "https://example.invalid/default"},
	}
	_, err = svc.UpdateRuntime("agent", resource.RuntimeSpec{
		Type: "fixture", Config: runtime.Config{},
		Tools:      &runtime.ToolOptions{Elicitation: runtime.Bool(false), RestrictLocal: runtime.Bool(true), DisableSubagents: runtime.Bool(true)},
		MCPServers: &finalServers,
	})
	require.NoError(t, err)

	sessionServers := []runtime.MCPServer{
		{Name: "updated", Type: "stdio", Command: "/session-updated"},
		{Name: "session", Type: "http", URL: "https://example.invalid/session"},
	}
	overridden, err := svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "overridden"},
		Spec: resource.SessionSpec{
			RuntimeRef: "agent",
			SessionSpec: runtime.SessionSpec{
				Cwd:        "/work",
				Tools:      &runtime.ToolOptions{Elicitation: runtime.Bool(true), RestrictLocal: runtime.Bool(false), DisableSubagents: runtime.Bool(false)},
				MCPServers: &sessionServers,
			},
		},
	})
	require.NoError(t, err)
	require.True(t, *overridden.Spec.Tools.Elicitation)
	require.NotNil(t, overridden.Spec.Tools.DisableSubagents)
	require.False(t, *overridden.Spec.Tools.DisableSubagents)
	require.Equal(t, sessionServers, *overridden.Spec.MCPServers)

	next, err := svc.CreateSession(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "inherited-after-update"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
	})
	require.NoError(t, err)
	require.Nil(t, next.Spec.Tools)

	driver.mu.Lock()
	opens := append([]runtime.SessionSpec(nil), driver.opens...)
	starts := driver.starts
	driver.mu.Unlock()
	require.Len(t, opens, 3)
	first, second := opens[0], opens[1]
	require.True(t, opens[2].SDKOpenOptions().Tools.DisableSubagents)
	require.True(t, first.SDKOpenOptions().Tools.ElicitationEnabled())
	require.True(t, first.SDKOpenOptions().Tools.RestrictLocal)
	require.False(t, first.SDKOpenOptions().Tools.DisableSubagents)
	require.Equal(t, updatedServers, *first.MCPServers)
	require.True(t, second.SDKOpenOptions().Tools.ElicitationEnabled())
	require.False(t, second.SDKOpenOptions().Tools.RestrictLocal)
	require.False(t, second.SDKOpenOptions().Tools.DisableSubagents)
	require.Equal(t, []runtime.MCPServer{
		{Name: "updated", Type: "stdio", Command: "/session-updated"},
		{Name: "default", Type: "http", URL: "https://example.invalid/default"},
		{Name: "session", Type: "http", URL: "https://example.invalid/session"},
	}, *second.MCPServers)
	require.Equal(t, 1, starts)
}

func TestSessionDefaultsAreReappliedOnResume(t *testing.T) {
	svc, driver, st := newDefaultsFixture(t)

	_, err := svc.StartRuntime(context.Background(), "agent")
	require.NoError(t, err)
	servers := []runtime.MCPServer{{Name: "runtime", Type: "stdio", Command: "/runtime-mcp"}}
	_, err = svc.UpdateRuntime("agent", resource.RuntimeSpec{
		Type: "fixture", Config: runtime.Config{},
		Tools:      &runtime.ToolOptions{Elicitation: runtime.Bool(false), RestrictLocal: runtime.Bool(true), DisableSubagents: runtime.Bool(true)},
		MCPServers: &servers,
	})
	require.NoError(t, err)
	original, err := st.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "resume"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
		Status:   resource.SessionStatus{SessionID: "native-resume", State: "offline"},
	})
	require.NoError(t, err)

	resumed, err := svc.ResumeSession(context.Background(), resource.SessionRef{SessionID: original.Status.SessionID})
	require.NoError(t, err)
	require.Nil(t, resumed.Spec.Tools)
	require.Nil(t, resumed.Spec.MCPServers)

	driver.mu.Lock()
	require.Len(t, driver.resumes, 1)
	spec := driver.resumes[0]
	driver.mu.Unlock()
	require.False(t, spec.SDKOpenOptions().Tools.ElicitationEnabled())
	require.True(t, spec.SDKOpenOptions().Tools.RestrictLocal)
	require.True(t, spec.SDKOpenOptions().Tools.DisableSubagents)
	require.Equal(t, "runtime", (*spec.MCPServers)[0].Name)
}

func TestInvalidSessionMCPRejectedBeforeRuntimeStarts(t *testing.T) {
	svc, driver, _ := newDefaultsFixture(t)
	_, err := svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "invalid"},
		Spec: resource.SessionSpec{
			RuntimeRef:  "agent",
			SessionSpec: runtime.SessionSpec{Cwd: "/work", MCPServers: &[]runtime.MCPServer{{Name: "bad", Type: "stdio"}}},
		},
	})
	require.ErrorIs(t, err, runtime.ErrInvalidArgument)
	driver.mu.Lock()
	require.Zero(t, driver.starts)
	driver.mu.Unlock()
}

func TestRuntimeEmptyMCPListExcludesAmbientWhileSessionEmptyIsNoOverride(t *testing.T) {
	svc, driver, _ := newDefaultsFixture(t)
	_, err := svc.StartRuntime(context.Background(), "agent")
	require.NoError(t, err)

	empty := []runtime.MCPServer{}
	_, err = svc.UpdateRuntime("agent", resource.RuntimeSpec{
		Type: "fixture", Config: runtime.Config{}, MCPServers: &empty,
	})
	require.NoError(t, err)
	_, err = svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "runtime-empty"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
	})
	require.NoError(t, err)

	_, err = svc.UpdateRuntime("agent", resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}})
	require.NoError(t, err)
	_, err = svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "session-empty"},
		Spec: resource.SessionSpec{
			RuntimeRef: "agent",
			SessionSpec: runtime.SessionSpec{
				Cwd:        "/work",
				MCPServers: &empty,
			},
		},
	})
	require.NoError(t, err)
	_, err = svc.CreateSession(context.Background(), resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "undeclared"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/work"}},
	})
	require.NoError(t, err)

	driver.mu.Lock()
	defer driver.mu.Unlock()
	require.Len(t, driver.opens, 3)
	require.NotNil(t, driver.opens[0].MCPServers)
	require.Empty(t, *driver.opens[0].MCPServers)
	require.Nil(t, driver.opens[1].MCPServers)
	require.Nil(t, driver.opens[2].MCPServers)
}

func (d *defaultsDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
}
