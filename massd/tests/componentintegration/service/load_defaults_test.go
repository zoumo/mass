package componentintegration_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/internal/massdtest"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
)

type defaultsLoadDriver struct {
	runtime.Driver
	pipe  *events.EventPipe
	specs chan runtime.SessionSpec
}

func (d *defaultsLoadDriver) Events() (events.Stream, error) { return d.pipe, nil }
func (*defaultsLoadDriver) Start(context.Context) (runtime.Capabilities, error) {
	return runtime.Capabilities{}, nil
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

func (d *defaultsLoadDriver) LoadSession(ctx context.Context, id string, address runtime.Address, spec runtime.SessionSpec, loadID string) error {
	d.specs <- spec
	source := events.NewSource()
	for _, payload := range []events.Payload{
		events.HistoryReplay{
			LoadID:        loadID,
			Phase:         "started",
			RetainedScope: "all_retained_main_history",
			ResumedSession: &events.ResumedSession{
				SessionID:         id,
				Capabilities:      runtime.Capabilities{},
				EffectiveFeatures: events.ResumedSessionFeatures{AgentQuestions: spec.Features.AgentQuestionsEnabled()},
			},
		},
		events.HistoryReplay{
			LoadID:        loadID,
			Phase:         "native_completed",
			RetainedScope: "all_retained_main_history",
			ResumedSession: &events.ResumedSession{
				SessionID:         id,
				Capabilities:      runtime.Capabilities{},
				EffectiveFeatures: events.ResumedSessionFeatures{AgentQuestions: spec.Features.AgentQuestionsEnabled()},
			},
		},
	} {
		event, err := events.NewEvent(events.EventBase{
			EventID:     uuid.NewString(),
			Namespace:   address.Namespace,
			SessionName: address.SessionName,
			SessionID:   id,
			Time:        time.Now(),
			ItemID:      "replay",
			Replay:      &events.ReplaySource{LoadID: loadID, NativeRecordID: "replay", NativeParentID: "turn"},
		}, payload, source)
		if err != nil {
			return err
		}
		if err := d.pipe.Send(ctx, event); err != nil {
			return err
		}
	}
	return nil
}

type defaultsLoadFactory struct{ driver *defaultsLoadDriver }

func (defaultsLoadFactory) Validate(runtime.Config) error { return nil }
func (f defaultsLoadFactory) New(string, runtime.Config) (runtime.Driver, error) {
	return f.driver, nil
}

func TestRuntimeDefaultsAreAppliedToHistoryLoad(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	driver := &defaultsLoadDriver{pipe: events.NewEventPipe(16), specs: make(chan runtime.SessionSpec, 1)}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewRegistry(map[string]runtime.Factory{"fixture": defaultsLoadFactory{driver: driver}}),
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
			Type:     "fixture",
			Config:   runtime.Config{},
			Features: &runtime.SessionFeatures{AgentQuestions: runtime.Bool(true)},
			MCPServers: &[]runtime.MCPServer{{
				Name: "stale", Type: "http", URL: "https://example.invalid/stale",
			}},
		},
	})
	require.NoError(t, err)
	_, err = svc.StartRuntime(context.Background(), "agent")
	require.NoError(t, err)
	_, err = svc.UpdateRuntime("agent", resource.RuntimeSpec{
		Type:     "fixture",
		Config:   runtime.Config{},
		Features: &runtime.SessionFeatures{AgentQuestions: runtime.Bool(false)},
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
		Features:   &runtime.SessionFeatures{AgentQuestions: runtime.Bool(true)},
		MCPServers: &overrides,
	})
	require.NoError(t, err)
	select {
	case spec := <-driver.specs:
		require.True(t, spec.Features.AgentQuestionsEnabled())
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
}
