package componentintegration_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest"
	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest/runtimefixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
)

type defaultsLoadDriver struct {
	pipe  *runtimefixture.Outputs
	specs chan runtime.SessionSpec
}

func (d *defaultsLoadDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (*defaultsLoadDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}
func (*defaultsLoadDriver) CloseSession(context.Context, string) error { return nil }
func (*defaultsLoadDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}
func (*defaultsLoadDriver) CancelHistoryLoad(context.Context, string, string) error { return nil }
func (d *defaultsLoadDriver) Stop(context.Context) error {
	d.pipe.End(nil)
	return nil
}

func (d *defaultsLoadDriver) Replay(ctx context.Context, id string, address runtime.Address, spec runtime.SessionSpec, loadID string) error {
	d.specs <- spec
	source := events.NewSource()
	resumed := &events.ResumedSession{SessionID: id, EffectiveTools: agent.EffectiveTools{Elicitation: spec.SDKOpenOptions().Tools.ElicitationEnabled()}}
	control := events.LoadControl{Namespace: address.Namespace, SessionName: address.SessionName, SessionID: id, Source: source, LoadID: loadID, Phase: "started", ResumedSession: resumed}
	if err := d.pipe.SendLoadControl(ctx, control); err != nil {
		return err
	}
	control.Phase = "native_completed"
	return d.pipe.SendLoadControl(ctx, control)
}

type defaultsLoadFactory struct{ driver *defaultsLoadDriver }

func (defaultsLoadFactory) Validate(runtime.Config) error { return nil }

func (defaultsLoadFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f defaultsLoadFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.driver), nil
}

func TestRuntimeDefaultsAreAppliedToHistoryLoad(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	driver := &defaultsLoadDriver{pipe: runtimefixture.NewOutputs(16), specs: make(chan runtime.SessionSpec, 1)}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": defaultsLoadFactory{driver: driver}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	_, err = svc.CreateRuntime(resource.Runtime{
		Metadata: resource.Metadata{Name: "agent"},
		Spec: resource.RuntimeSpec{
			Type:   "fixture",
			Config: runtime.Config{},
			Tools:  &runtime.ToolOptions{Elicitation: runtime.Bool(true)},
			MCPServers: &[]runtime.MCPServer{{
				Name: "stale", Type: "http", URL: "https://example.invalid/stale",
			}},
		},
	})
	require.NoError(t, err)
	_, err = svc.StartRuntime(context.Background(), "agent")
	require.NoError(t, err)
	_, err = svc.UpdateRuntime("agent", resource.RuntimeSpec{
		Type:   "fixture",
		Config: runtime.Config{},
		Tools:  &runtime.ToolOptions{Elicitation: runtime.Bool(false), DisableSubagents: runtime.Bool(true)},
		MCPServers: &[]runtime.MCPServer{{
			Name: "runtime", Type: "http", URL: "https://example.invalid/runtime",
		}},
	})
	require.NoError(t, err)
	overrides := []runtime.MCPServer{
		{Name: "session", Type: "http", URL: "https://example.invalid/session"},
	}
	accepted, err := svc.LoadSession(context.Background(), resource.SessionLoad{
		Metadata:   resource.Metadata{Namespace: "one", Name: "loaded"},
		RuntimeRef: "agent",
		Cwd:        "/work",
		SessionID:  "native-load",
		Tools:      &runtime.ToolOptions{Elicitation: runtime.Bool(true)},
		MCPServers: &overrides,
	})
	require.NoError(t, err)
	select {
	case spec := <-driver.specs:
		require.True(t, spec.SDKOpenOptions().Tools.ElicitationEnabled())
		require.True(t, spec.SDKOpenOptions().Tools.DisableSubagents)
		require.Equal(t, []runtime.MCPServer{
			{Name: "runtime", Type: "http", URL: "https://example.invalid/runtime"},
			{Name: "session", Type: "http", URL: "https://example.invalid/session"},
		}, *spec.MCPServers)
	case <-time.After(time.Second):
		t.Fatal("history loader did not receive Session defaults")
	}
	require.Eventually(t, func() bool {
		session, getErr := svc.GetSession(resource.SessionRef{SessionID: accepted.Session.Status.SessionID})
		return getErr == nil && session.Status.HistoryLoad != nil && session.Status.HistoryLoad.Phase == "completed"
	}, time.Second, time.Millisecond)
	saved, err := svc.GetSession(resource.SessionRef{SessionID: accepted.Session.Status.SessionID})
	require.NoError(t, err)
	require.NotNil(t, saved.Spec.Tools)
	require.Nil(t, saved.Spec.Tools.DisableSubagents, "inherited defaults must not become Session overrides")
}
