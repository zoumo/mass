package componentintegration_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/events"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

type importRead func(context.Context, string, runtime.SessionSpec) (runtime.ImportHistory, error)

type importFixtureCore struct {
	runtime.Core
	read importRead
}

func (core importFixtureCore) ReadImportHistory(ctx context.Context, id string, spec runtime.SessionSpec) (runtime.ImportHistory, error) {
	return core.read(ctx, id, spec)
}

type importFixtureFactory struct {
	scenario runtimefixture.Scenario
	read     importRead
}

func (factory importFixtureFactory) New(_ string, _ runtime.Config) (runtime.Core, error) {
	core := runtimefixture.New(factory.scenario)
	if factory.read == nil {
		return core, nil
	}
	return importFixtureCore{Core: core, read: factory.read}, nil
}

func (importFixtureFactory) Validate(runtime.Config) error            { return nil }
func (importFixtureFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func newImportFixture(t *testing.T, driver runtimefixture.Scenario, read importRead, history service.EventStore, configure ...func(*service.Options)) *service.Service {
	t.Helper()
	return newImportFixtureWithShutdown(t, driver, read, history, nil, configure...)
}

func newImportFixtureWithShutdown(t *testing.T, driver runtimefixture.Scenario, read importRead, history service.EventStore, shutdownErr error, configure ...func(*service.Options)) *service.Service {
	t.Helper()
	stores, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stores.Close()) })
	if history == nil {
		history = stores.Events
	}
	options := service.Options{}
	for _, apply := range configure {
		apply(&options)
	}
	registry := runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fixture": importFixtureFactory{driver, read}})
	svc := service.NewWithOptions(stores.Meta, history, registry, options)
	_, err = svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fixture", Config: runtime.Config{}}})
	require.NoError(t, err)
	_, err = svc.StartRuntime(t.Context(), "agent")
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.ErrorIs(t, svc.Shutdown(ctx), shutdownErr)
	})
	return svc
}

func TestImportReservesBothKeysUntilOriginalReadSettles(t *testing.T) {
	for _, stopRuntime := range []bool{false, true} {
		name := "caller-cancels"
		if stopRuntime {
			name = "stop-cancels"
		}
		t.Run(name, func(t *testing.T) {
			driver := &closeDriver{pipe: runtimefixture.NewOutputs(8), emitOpenIdle: true}
			entered := make(chan runtime.SessionSpec, 1)
			var reads atomic.Int32
			read := func(ctx context.Context, id string, spec runtime.SessionSpec) (runtime.ImportHistory, error) {
				if reads.Add(1) == 1 {
					entered <- spec
					<-ctx.Done()
					return runtime.ImportHistory{}, ctx.Err()
				}
				return runtime.ImportHistory{Facts: []runtime.ImportFact{{
					RecordID: "native-record", ParentID: "turn",
					Payload: agent.AgentMessage{MessageID: "native-record", Content: []agent.ContentBlock{events.Text("retained")}},
				}}}, nil
			}
			svc := newImportFixture(t, driver, read, nil)
			current, err := svc.GetRuntime("agent")
			require.NoError(t, err)
			current.Spec.Tools = &runtime.ToolOptions{DisableSubagents: runtime.Bool(true)}
			_, err = svc.UpdateRuntime("agent", current.Spec)
			require.NoError(t, err)
			metadata := resource.Metadata{Namespace: "one", Name: "imported"}
			spec := resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote", DisableNativeEvents: true}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				_, err := svc.ImportSession(ctx, metadata, spec, "native-import")
				result <- err
			}()
			select {
			case effective := <-entered:
				require.Equal(t, "/remote", effective.Cwd)
				require.Equal(t, &runtime.ToolOptions{DisableSubagents: runtime.Bool(true)}, effective.Tools)
				require.True(t, effective.DisableNativeEvents)
			case <-time.After(5 * time.Second):
				t.Fatal("import never reached native reader")
			}
			ref := resource.SessionRef{Namespace: "one", Name: "imported"}
			_, err = svc.GetSession(ref)
			require.ErrorIs(t, err, store.ErrNotFound)
			_, err = svc.SubscribeEvents(ref)
			require.ErrorIs(t, err, store.ErrNotFound)
			_, err = svc.ImportSession(t.Context(), metadata, spec, "other-native")
			require.ErrorIs(t, err, store.ErrConflict)
			_, err = svc.ImportSession(t.Context(), resource.Metadata{Namespace: "two", Name: "second"}, spec, "native-import")
			require.ErrorIs(t, err, store.ErrConflict)
			require.EqualValues(t, 1, reads.Load())
			require.Zero(t, driver.resumes.Load())
			require.Zero(t, driver.closes.Load())
			if stopRuntime {
				stopped, err := svc.StopRuntime(t.Context(), "agent")
				require.NoError(t, err)
				require.Equal(t, "stopped", stopped.Status.State)
				_, err = svc.StartRuntime(t.Context(), "agent")
				require.NoError(t, err)
			} else {
				cancel()
			}
			require.ErrorIs(t, <-result, context.Canceled)
			_, err = svc.GetSession(resource.SessionRef{NativeID: "native-import"})
			require.ErrorIs(t, err, store.ErrNotFound)
			saved, err := svc.ImportSession(t.Context(), metadata, spec, "native-import")
			require.NoError(t, err)
			require.EqualValues(t, "offline", saved.Status.State)
			require.Nil(t, saved.Status.HistoryLoad)
			require.Nil(t, saved.Spec.Tools, "do not materialize inherited defaults")
			require.True(t, saved.Spec.DisableNativeEvents)
			page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
			require.NoError(t, err)
			require.Len(t, page.Events, 1)
			require.Equal(t, "native-record", page.Events[0].Payload().(events.AgentMessage).MessageID)
			_, err = svc.ResumeSession(t.Context(), ref)
			require.NoError(t, err)
			require.EqualValues(t, 1, driver.resumes.Load())
		})
	}
}

type oneShotAppendFailure struct {
	service.EventStore
	failed atomic.Bool
}

func (history *oneShotAppendFailure) Append(id string, records []events.SessionEvent) (*string, error) {
	if len(records) > 0 && !history.failed.Swap(true) {
		return nil, errors.New("original append unavailable")
	}
	return history.EventStore.Append(id, records)
}

var errFaultPublication = errors.New("required delivery failed")

type faultPublication struct{}

func (*faultPublication) Required() bool { return true }
func (*faultPublication) Close() error   { return nil }
func (*faultPublication) Handle(event events.SessionEvent) error {
	if message, ok := event.Payload().(events.AgentMessage); ok && message.MessageID == "failed" {
		return errFaultPublication
	}
	return nil
}
