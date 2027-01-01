package componentintegration_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type (
	configDispatch struct {
		change runtime.ConfigChange
		done   chan configDispatchResult
	}
	configDispatchResult struct {
		receipt runtime.ConfigReceipt
		updated resource.ConfigUpdated
		err     error
	}
	liveConfigDriver struct {
		*closeDriver
		requests chan configDispatch
		calls    atomic.Int32
		resumed  chan runtime.SessionSpec
	}
)

func (d *liveConfigDriver) ResumeSession(ctx context.Context, id string, address runtime.Address, spec runtime.SessionSpec) (runtime.SessionInfo, error) {
	if d.resumed != nil {
		d.resumed <- spec
	}
	return d.closeDriver.ResumeSession(ctx, id, address, spec)
}

func (d *liveConfigDriver) SetSessionConfig(ctx context.Context, _ string, change runtime.ConfigChange) (runtime.ConfigReceipt, error) {
	d.calls.Add(1)
	request := configDispatch{change: change, done: make(chan configDispatchResult, 1)}
	select {
	case d.requests <- request:
	case <-ctx.Done():
		return runtime.ConfigReceipt{}, ctx.Err()
	}
	select {
	case result := <-request.done:
		return result.receipt, result.err
	case <-ctx.Done():
		return runtime.ConfigReceipt{}, ctx.Err()
	}
}

type liveConfigFactory struct{ runtimefixture.Scenario }

func (liveConfigFactory) Validate(runtime.Config) error { return nil }

func (liveConfigFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f liveConfigFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.Scenario), nil
}

func newLiveConfigService(t *testing.T, optional bool, options ...service.Options) (*service.Service, *massdtest.FileStores, *liveConfigDriver, resource.SessionRef) {
	t.Helper()
	st, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	driver := &liveConfigDriver{closeDriver: &closeDriver{pipe: runtimefixture.NewOutputs(64)}, requests: make(chan configDispatch, 16)}
	var selected runtimefixture.Scenario = driver
	if !optional {
		selected = driver.closeDriver
	}
	registry := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": liveConfigFactory{selected}})
	svc := service.NewWithOptions(
		st.Meta, st.Events, registry,
		service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
	)
	if len(options) > 0 {
		svc = service.NewWithOptions(st.Meta, st.Events, registry, options[0])
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
	})
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	created, err := svc.CreateSession(t.Context(), resource.Session{Metadata: resource.Metadata{Namespace: "one", Name: "configured"}, Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote", Config: &runtime.InitialSessionConfig{Model: "initial/model", Effort: "initial/effort"}}}})
	require.NoError(t, err)
	return svc, st, driver, resource.SessionRef{SessionID: created.Status.SessionID}
}

func configRequest(t *testing.T, d *liveConfigDriver) configDispatch {
	t.Helper()
	select {
	case request := <-d.requests:
		return request
	case <-t.Context().Done():
		t.Fatal("missing Driver request")
		return configDispatch{}
	}
}

func acceptedConfig(change runtime.ConfigChange) runtime.ConfigReceipt {
	return runtime.ConfigReceipt{
		Change:      change,
		Acceptance:  runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true)},
		Persistence: runtime.ConfigPersistenceNotAttempted,
	}
}

func TestLiveSessionConfigurationServiceAdmission(t *testing.T) {
	svc, st, d, ref := newLiveConfigService(t, true)
	change := runtime.ConfigChange{ID: agent.ConfigModel, Value: "literal"}
	for _, state := range []events.SessionState{"offline", "opening", "closing"} {
		r, err := svc.GetSession(ref)
		require.NoError(t, err)
		r.Status.State = state
		_, err = st.Meta.UpdateSession(r)
		require.NoError(t, err)
		receipt, err := svc.SetSessionConfig(t.Context(), ref, change)
		require.Error(t, err)
		require.Equal(t, change, receipt.Receipt.Change)
	}
	require.Zero(t, d.calls.Load())
	expired, cancel := context.WithDeadline(t.Context(), time.Unix(1, 0))
	defer cancel()
	receipt, err := svc.SetSessionConfig(expired, ref, change)
	var deadline *runtime.OperationError
	require.ErrorAs(t, err, &deadline)
	require.Equal(t, "deadline_exceeded", deadline.Code)
	require.Equal(t, runtime.Bool(false), receipt.Receipt.Acceptance.Sent)
	require.Zero(t, d.calls.Load())
	require.Zero(t, d.resumes.Load())
	for _, state := range []events.SessionState{events.Unknown, events.Idle, events.Running, events.RequiresAction} {
		r, err := svc.GetSession(ref)
		require.NoError(t, err)
		r.Status.State = state
		_, err = st.Meta.UpdateSession(r)
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { _, err := svc.SetSessionConfig(t.Context(), ref, change); done <- err }()
		request := configRequest(t, d)
		request.done <- configDispatchResult{receipt: acceptedConfig(change)}
		require.NoError(t, <-done)
	}
	for _, bad := range []runtime.ConfigChange{{ID: "future", Value: "x"}, {ID: agent.ConfigModel}, {ID: agent.ConfigEffort, Value: "bad\x00"}, {ID: agent.ConfigModel, Value: string([]byte{0xff})}} {
		_, err := svc.SetSessionConfig(t.Context(), ref, bad)
		require.Error(t, err)
	}
	require.EqualValues(t, 4, d.calls.Load())
	require.NoError(t, func() error { _, err := svc.CloseSession(t.Context(), ref); return err }())
	_, err = svc.SetSessionConfig(t.Context(), ref, change)
	require.Error(t, err)
	require.EqualValues(t, 4, d.calls.Load())
	require.Zero(t, d.resumes.Load())
	// A process with durable unknown but no live binding cannot auto-resume.
	r, err := svc.GetSession(ref)
	require.NoError(t, err)
	r.Status.State = events.Unknown
	_, err = st.Meta.UpdateSession(r)
	require.NoError(t, err)
	_, err = svc.SetSessionConfig(t.Context(), ref, change)
	require.Error(t, err)
	require.Zero(t, d.resumes.Load())
}

func TestLiveSessionConfigurationPublicReceiptsAndErrors(t *testing.T) {
	svc, _, d, ref := newLiveConfigService(t, true)
	h, err := transport.New(svc, transport.Options{WriteTimeout: time.Second})
	require.NoError(t, err)
	defer h.Shutdown()
	server := httptest.NewServer(h)
	defer server.Close()
	c, err := client.New("ws"+strings.TrimPrefix(server.URL, "http")+"/jsonrpc", "", client.Options{
		WriteTimeout:              time.Second,
		SubscriptionQueueCapacity: 1,
	})
	require.NoError(t, err)
	defer c.Close()
	cases := []struct {
		code       string
		acceptance runtime.Acceptance
	}{
		{"", runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(true), NativeRecorded: runtime.Bool(true)}},
		{"native_rejected", runtime.Acceptance{Sent: runtime.Bool(true), NativeAccepted: runtime.Bool(false)}},
		{"unsupported", runtime.Acceptance{Sent: runtime.Bool(false)}},
		{"conflict", runtime.Acceptance{Sent: runtime.Bool(false)}},
		{"deadline_exceeded", runtime.Acceptance{Sent: runtime.Bool(false)}},
		{"outcome_unknown", runtime.Acceptance{Sent: runtime.Bool(true)}},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%d_%s", i, tc.code), func(t *testing.T) {
			change := runtime.ConfigChange{ID: agent.ConfigEffort, Value: " Native Effort "}
			receipt := runtime.ConfigReceipt{Change: change, Acceptance: tc.acceptance, Persistence: runtime.ConfigPersistenceNotAttempted}
			var failure error
			if tc.code != "" {
				failure = &runtime.OperationError{Code: tc.code, Reason: "sdk_reason", Message: "safe"}
			}
			// Go callers retain the receipt even on failure.
			done := make(chan configDispatchResult, 1)
			go func() {
				r, err := svc.SetSessionConfig(t.Context(), ref, change)
				done <- configDispatchResult{updated: r, err: err}
			}()
			request := configRequest(t, d)
			request.done <- configDispatchResult{receipt: receipt, err: failure}
			result := <-done
			require.Equal(t, receipt.Change, result.updated.Receipt.Change)
			require.Equal(t, receipt.Acceptance, result.updated.Receipt.Acceptance)
			require.Equal(t, failure, result.err)
			if failure == nil {
				require.Equal(t, runtime.ConfigPersistenceCommitted, result.updated.Receipt.Persistence)
			}
			type rpcConfigResult struct {
				updated rpcwire.ConfigUpdatedV7
				err     error
			}
			rpcDone := make(chan rpcConfigResult, 1)
			go func() {
				var got rpcwire.ConfigUpdatedV7
				err := c.SetSessionConfigV7(t.Context(), rpcwire.SessionRefV7{Namespace: "one", Name: "configured"}, change, &got)
				rpcDone <- rpcConfigResult{updated: got, err: err}
			}()
			request = configRequest(t, d)
			request.done <- configDispatchResult{receipt: receipt, err: failure}
			res := <-rpcDone
			if failure != nil {
				var public *runtime.OperationError
				require.ErrorAs(t, res.err, &public)
				require.Equal(t, tc.code, public.Code)
				require.Equal(t, "sdk_reason", public.Reason)
				require.Equal(t, "safe", public.Message)
			} else {
				require.NoError(t, res.err)
				require.Equal(t, change, res.updated.Receipt.Change)
				require.Equal(t, rpcwire.NewDispatchEvidence(tc.acceptance), res.updated.Receipt.Evidence)
				require.Equal(t, runtime.ConfigPersistenceUnchanged, res.updated.Receipt.Persistence)
				require.Equal(t, change.Value, res.updated.Session.Spec.Config.Effort)
			}
		})
	}
}

func TestLiveSessionConfigurationOptionalDriver(t *testing.T) {
	svc, _, d, ref := newLiveConfigService(t, false)
	change := runtime.ConfigChange{ID: agent.ConfigModel, Value: "model"}
	receipt, err := svc.SetSessionConfig(t.Context(), ref, change)
	var public *runtime.OperationError
	require.ErrorAs(t, err, &public)
	require.Equal(t, "unsupported", public.Code)
	require.Equal(t, change, receipt.Receipt.Change)
	require.Equal(t, runtime.Bool(false), receipt.Receipt.Acceptance.Sent)
	require.Zero(t, d.calls.Load())
}

func TestLiveSessionConfigurationSurvivesReopenedStore(t *testing.T) {
	dir := t.TempDir()
	open := func() (*service.Service, *liveConfigDriver, func()) {
		st, err := massdtest.OpenFileStores(dir, false)
		require.NoError(t, err)
		driver := &liveConfigDriver{
			closeDriver: &closeDriver{pipe: runtimefixture.NewOutputs(64)},
			requests:    make(chan configDispatch, 1),
			resumed:     make(chan runtime.SessionSpec, 1),
		}
		registry := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": liveConfigFactory{driver}})
		svc := service.NewWithOptions(st.Meta, st.Events, registry, service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout})
		shutdown := sync.OnceFunc(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, svc.Shutdown(ctx))
			require.NoError(t, st.Close())
		})
		t.Cleanup(shutdown)
		return svc, driver, shutdown
	}
	svc, driver, shutdown := open()
	_, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	created, err := svc.CreateSession(t.Context(), resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "configured"},
		Spec: resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{
			Cwd: "/remote", Config: &runtime.InitialSessionConfig{Model: "initial/model", PermissionPreset: agent.PermissionPreset("manualReview")},
		}},
	})
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: created.Status.SessionID}
	for _, change := range []runtime.ConfigChange{{ID: agent.ConfigModel, Value: "saved/model"}, {ID: agent.ConfigEffort, Value: "saved/effort"}} {
		done := make(chan configDispatchResult, 1)
		go func() {
			updated, err := svc.SetSessionConfig(t.Context(), ref, change)
			done <- configDispatchResult{updated: updated, err: err}
		}()
		request := configRequest(t, driver)
		request.done <- configDispatchResult{receipt: acceptedConfig(change)}
		result := <-done
		require.NoError(t, result.err)
		require.Equal(t, runtime.ConfigPersistenceCommitted, result.updated.Receipt.Persistence)
	}
	_, err = svc.CloseSession(t.Context(), ref)
	require.NoError(t, err)
	shutdown()

	reopened, driver, _ := open()
	resumed, err := reopened.ResumeSession(t.Context(), ref)
	require.NoError(t, err)
	require.Equal(t, created.Status.SessionID, resumed.Status.SessionID)
	require.Equal(t, created.Metadata.UID, resumed.Metadata.UID)
	require.Equal(t, created.Metadata.Generation+2, resumed.Metadata.Generation)
	require.Equal(t, &runtime.InitialSessionConfig{
		Model: "saved/model", Effort: "saved/effort", PermissionPreset: agent.PermissionPreset("manualReview"),
	}, resumed.Spec.Config)
	select {
	case spec := <-driver.resumed:
		require.Equal(t, resumed.Spec.SessionSpec, spec)
	default:
		t.Fatal("Driver did not resume the saved Session")
	}
}

func TestLiveSessionConfigurationIncompleteLoadAndObservedUnknown(t *testing.T) {
	svc, st, d, ref := newLiveConfigService(t, true)
	loaded, err := st.Meta.CreateSession(resource.Session{
		Metadata: resource.Metadata{Namespace: "one", Name: "imported"},
		Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
		Status: resource.SessionStatus{
			SessionID: uuid.NewString(), NativeID: "loaded-native", State: events.Idle,
			HistoryLoad: &resource.HistoryLoadStatus{LoadID: "old-load", Phase: "replaying"},
		},
	})
	require.NoError(t, err)
	change := runtime.ConfigChange{ID: agent.ConfigModel, Value: "literal"}
	_, err = svc.SetSessionConfig(t.Context(), resource.SessionRef{SessionID: loaded.Status.SessionID}, change)
	require.Error(t, err)
	require.Zero(t, d.calls.Load())
	legacy := resource.SessionRef{SessionID: loaded.Status.SessionID}
	_, err = svc.CloseSession(t.Context(), legacy)
	var release *runtime.OperationError
	require.ErrorAs(t, err, &release)
	require.Equal(t, "session_close_failed", release.Reason)
	require.Equal(t, loaded.Status.HistoryLoad, mustSession(t, svc, legacy).Status.HistoryLoad)
	require.Zero(t, d.closes.Load())
	// An explicit unknown observation removes the pre-observation live exception.
	event, err := events.NewEvent(events.EventBase{EventID: uuid.NewString(), Namespace: "one", SessionName: "configured", SessionID: mustSession(t, svc, ref).Status.NativeID, Time: time.Now()}, events.StateUpdate{State: events.Unknown}, d.source)
	require.NoError(t, err)
	subscription, err := svc.SubscribeEvents(ref)
	require.NoError(t, err)
	defer subscription.Close()
	require.NoError(t, d.pipe.Send(t.Context(), event))
	require.NoError(t, d.pipe.Flush(t.Context()))
	select {
	case observed := <-subscription.Events():
		require.Equal(t, event.EventID, observed.EventID)
	case <-t.Context().Done():
		t.Fatal("unknown observation missing")
	}
	_, err = svc.SetSessionConfig(t.Context(), ref, change)
	require.Error(t, err)
	require.Zero(t, d.calls.Load())
}

func TestLiveSessionConfigurationRearmsIdle(t *testing.T) {
	clock := newManualClock()
	svc, _, d, ref := newLiveConfigService(t, true, service.Options{SessionIdleTimeout: time.Minute, Clock: clock})
	require.NoError(t, d.emitIdle(t.Context(), runtime.Address{Namespace: "one", SessionName: "configured"}, mustSession(t, svc, ref).Status.NativeID, d.source))
	require.Eventually(t, func() bool { return clock.Active() == 1 }, time.Second, time.Millisecond)
	result := make(chan error, 1)
	change := runtime.ConfigChange{ID: agent.ConfigModel, Value: "literal"}
	go func() { _, err := svc.SetSessionConfig(t.Context(), ref, change); result <- err }()
	request := configRequest(t, d)
	require.Zero(t, clock.Active())
	request.done <- configDispatchResult{receipt: acceptedConfig(change)}
	require.NoError(t, <-result)
	require.Equal(t, 1, clock.Active())
}

func (d *liveConfigDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID != "" {
		return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
	}
	return d.closeDriver.Open(ctx, address, request)
}
