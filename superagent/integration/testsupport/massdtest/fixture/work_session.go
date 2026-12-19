package fixture

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest"
	"github.com/zoumo/mass/superagent/integration/testsupport/massdtest/runtimefixture"
	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
)

type WorkDriver struct {
	ShutdownError error
	Pipe          *runtimefixture.Outputs
	Entered       chan context.Context
	Release       chan struct{}
	Calls         atomic.Int32
	Source        events.Source
	OnFinish      func() error
	CancelBlock   atomic.Bool
}

func (d *WorkDriver) Outputs() *runtimefixture.Outputs { return d.Pipe }
func (d *WorkDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *WorkDriver) OpenSession(context.Context, runtime.Address, runtime.SessionSpec) (runtime.SessionInfo, error) {
	d.Source = events.NewSource()
	return runtime.SessionInfo{SessionID: "original", Source: d.Source}, nil
}
func (d *WorkDriver) CloseSession(context.Context, string) error { return nil }
func (d *WorkDriver) Stop(context.Context) error                 { d.Pipe.End(nil); return nil }
func (d *WorkDriver) SendPrompt(ctx context.Context, id string, in runtime.Input) (runtime.InputReceipt, error) {
	d.Calls.Add(1)
	d.Entered <- ctx
	select {
	case <-d.Release:
	case <-ctx.Done():
		return runtime.InputReceipt{}, ctx.Err()
	}
	if d.OnFinish != nil {
		if err := d.OnFinish(); err != nil {
			return runtime.InputReceipt{}, err
		}
	}
	no := false
	return runtime.InputReceipt{Submission: "work-1", Result: agent.InputApplied, Acceptance: runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: &no}}, nil
}

type WorkFactory struct{ Driver *WorkDriver }

func (f WorkFactory) Validate(runtime.Config) error { return nil }

func (WorkFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f WorkFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.Driver), nil
}

func (d *WorkDriver) AnswerInteraction(ctx context.Context, id, ref string, answer any) (runtime.Acceptance, error) {
	receipt, err := d.SendPrompt(ctx, id, runtime.Input{})
	return receipt.Acceptance, err
}

func (d *WorkDriver) Cancel(ctx context.Context, id string) (runtime.CancelReceipt, error) {
	if !d.CancelBlock.Load() {
		return runtime.CancelReceipt{Result: "noActiveWork"}, nil
	}
	_, err := d.SendPrompt(ctx, id, runtime.Input{})
	return runtime.CancelReceipt{Result: "controlAcknowledged"}, err
}

func OpenWorkSession(t *testing.T, options service.Options) (*service.Service, *WorkDriver, resource.SessionRef) {
	t.Helper()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	d := &WorkDriver{Pipe: runtimefixture.NewOutputs(16), Entered: make(chan context.Context, 64), Release: make(chan struct{})}
	svc := service.NewWithOptions(st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": WorkFactory{Driver: d}}), options)
	t.Cleanup(func() {
		select {
		case <-d.Release:
		default:
			close(d.Release)
		}
		d.CancelBlock.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.ErrorIs(t, svc.Shutdown(ctx), d.ShutdownError)
	})
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(context.Background(), "agent")
	require.NoError(t, err)
	r, err := svc.CreateSession(context.Background(), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "demo"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}}})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: r.Status.SessionID}
	idle := events.Idle
	event, err := events.NewEvent(events.EventBase{
		EventID:     uuid.NewString(),
		Namespace:   "one",
		SessionName: "demo",
		SessionID:   "original",
		Time:        time.Now().UTC(),
	}, events.StateUpdate{State: idle}, d.Source)
	require.NoError(t, err)
	require.NoError(t, d.Pipe.Send(context.Background(), event))
	require.Eventually(t, func() bool {
		current, getErr := svc.GetSession(ref)
		return getErr == nil && current.Status.State == events.Idle
	}, time.Second, time.Millisecond)
	return svc, d, ref
}

func (d *WorkDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID == "" {
		return d.OpenSession(ctx, address, request.Spec)
	}
	return runtime.SessionInfo{}, runtime.Unsupported()
}
