package componentintegration_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type loadDriver struct {
	pipe    *runtimefixture.Outputs
	entered chan context.Context
	release chan struct{}
}

func (d *loadDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (*loadDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}
func (*loadDriver) CloseSession(context.Context, string) error { return nil }
func (*loadDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}
func (*loadDriver) CancelHistoryLoad(context.Context, string, string) error { return nil }
func (d *loadDriver) Stop(context.Context) error                            { d.pipe.End(nil); return nil }

func (d *loadDriver) Replay(ctx context.Context, id string, a runtime.Address, _ runtime.SessionSpec, loadID string) error {
	d.entered <- ctx
	<-d.release
	source := events.NewSource()
	resumed := &events.ResumedSession{SessionID: id}
	control := events.LoadControl{Namespace: a.Namespace, SessionName: a.SessionName, SessionID: id, Source: source, LoadID: loadID, Phase: "started", ResumedSession: resumed}
	if err := d.pipe.SendLoadControl(ctx, control); err != nil {
		return err
	}
	payload := events.UserMessage{MessageID: "first", Content: []events.ContentBlock{events.Text("saved input")}}
	event, err := events.NewEvent(events.EventBase{EventID: uuid.NewString(), Namespace: a.Namespace, SessionName: a.SessionName, SessionID: id, Time: time.Now(), ItemID: "first", Replay: &events.ReplaySource{LoadID: loadID, NativeRecordID: "first", NativeParentID: "turn"}}, payload, source)
	if err != nil {
		return err
	}
	if err := d.pipe.Send(ctx, event); err != nil {
		return err
	}
	control.Phase = "native_completed"
	return d.pipe.SendLoadControl(ctx, control)
}

type loadFactory struct{ d *loadDriver }

func (loadFactory) Validate(runtime.Config) error { return nil }

func (loadFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f loadFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.d), nil
}

func TestLoadAcceptedBeforeNativeReadAndOutlivesRequest(t *testing.T) {
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	d := &loadDriver{pipe: runtimefixture.NewOutputs(16), entered: make(chan context.Context, 1), release: make(chan struct{})}
	svc := service.NewWithOptions(
		st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": loadFactory{d}}),
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(context.Background(), "agent")
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	receipt, err := svc.LoadSession(ctx, resource.SessionLoad{Metadata: resource.Metadata{Namespace: "one", Name: "imported"}, RuntimeRef: "agent", Cwd: "/remote", SessionID: "native"})
	require.NoError(t, err)
	require.NotEmpty(t, receipt.LoadID)
	require.Equal(t, "accepted", receipt.Session.Status.HistoryLoad.Phase)
	require.Nil(t, receipt.Session.Status.Capabilities)
	require.Nil(t, receipt.Session.Status.EffectiveTools)
	select {
	case owner := <-d.entered:
		cancel()
		require.NoError(t, owner.Err())
	case <-time.After(time.Second):
		t.Fatal("no native load")
	}
	_, err = svc.SendPrompt(context.Background(), resource.SessionRef{SessionID: receipt.Session.Status.SessionID}, runtime.Input{Content: []events.ContentBlock{events.Text("too soon")}})
	require.Error(t, err)
	close(d.release)
	require.Eventually(t, func() bool {
		r, e := svc.GetSession(resource.SessionRef{SessionID: receipt.Session.Status.SessionID})
		if e == nil && r.Status.HistoryLoad.Phase == "failed" {
			t.Logf("load failure: %+v", r.Status.HistoryLoad)
		}
		return e == nil && r.Status.HistoryLoad.Phase == "completed"
	}, time.Second, time.Millisecond)
	ref := resource.SessionRef{SessionID: receipt.Session.Status.SessionID}
	loaded, err := svc.GetSession(ref)
	require.NoError(t, err)
	page := fixture.AwaitHistory(t, loaded.Status.HistoryLoad.LastCommittedEventID, func(page *store.HistoryPage) error {
		var err error
		*page, err = svc.ListHistoryEvents(ref, store.HistoryQuery{})
		return err
	})
	require.Len(t, page.Events, 1)
	require.Equal(t, events.Text("saved input"), page.Events[0].Payload().(agent.DialogueUser).Content[0])
	require.Equal(t, &agent.Capabilities{}, loaded.Status.Capabilities)
	require.Equal(t, &agent.EffectiveTools{}, loaded.Status.EffectiveTools)
}
