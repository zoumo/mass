package componentintegration_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/zoumo/agent-sdk-go/agent"

	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/runtimefixture"
)

// Contract fault fixture, not native Agent evidence: a Driver returns an illegal
// restore identity and fails its first release. Observe settlement via Service.
type invalidRestoreDriver struct {
	pipe          *runtimefixture.Outputs
	id            string
	releaseFailed bool
}

func (d *invalidRestoreDriver) Outputs() *runtimefixture.Outputs { return d.pipe }
func (d *invalidRestoreDriver) Start(context.Context) (agent.Capabilities, error) {
	return agent.Capabilities{}, nil
}

func (d *invalidRestoreDriver) ResumeSession(context.Context, string, runtime.Address, runtime.SessionSpec) (runtime.SessionInfo, error) {
	return runtime.SessionInfo{SessionID: d.id}, nil
}

func (d *invalidRestoreDriver) CloseSession(_ context.Context, id string) error {
	if id != d.id {
		return errors.New("wrong cleanup identity")
	}
	if !d.releaseFailed {
		d.releaseFailed = true
		return errors.New("injected unknown release")
	}
	return nil
}

func (*invalidRestoreDriver) Cancel(context.Context, string) (runtime.CancelReceipt, error) {
	return runtime.CancelReceipt{Result: "noActiveWork"}, nil
}
func (d *invalidRestoreDriver) Stop(context.Context) error { d.pipe.End(nil); return nil }

type invalidRestoreFactory struct{ driver *invalidRestoreDriver }

func (f invalidRestoreFactory) Validate(runtime.Config) error { return nil }

func (invalidRestoreFactory) ValidateInitialInput(runtime.Input) error { return runtime.Unsupported() }

func (f invalidRestoreFactory) New(string, runtime.Config) (runtime.Core, error) {
	return runtimefixture.New(f.driver), nil
}

func TestInvalidRestoreIdentityRetainsRetryableCleanup(t *testing.T) {
	for _, id := range []string{".", ".."} {
		t.Run(id, func(t *testing.T) {
			c, cancel := context.WithTimeout(context.Background(), time.Second*5)
			defer cancel()
			st, err := massdtest.OpenFileStores(t.TempDir(), false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, st.Close()) })
			driver := &invalidRestoreDriver{pipe: runtimefixture.NewOutputs(1), id: id}
			svc := service.NewWithOptions(
				st.Meta, st.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"fault": invalidRestoreFactory{driver}}),
				service.Options{SessionIdleTimeout: service.DefaultSessionIdleTimeout},
			)
			t.Cleanup(func() {
				cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancelCleanup()
				err := svc.Shutdown(cleanupCtx)
				driver.pipe.End(nil)
				require.NoError(t, err)
			})
			owner, err := svc.CreateRuntime(resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: resource.RuntimeSpec{Type: "fault", Config: runtime.Config{}}})
			require.NoError(t, err)
			original, err := st.Meta.CreateSession(resource.Session{
				Metadata: resource.Metadata{Namespace: "one", Name: "demo"},
				Spec:     resource.SessionSpec{RuntimeRef: "agent", SessionSpec: runtime.SessionSpec{Cwd: "/remote"}},
				Status:   resource.SessionStatus{SessionID: uuid.NewString(), NativeID: "original", State: "offline"},
				Recovery: resource.SessionRecovery{RuntimeUID: owner.Metadata.UID},
			})
			require.NoError(t, err)
			_, err = svc.StartRuntime(c, "agent")
			require.NoError(t, err)
			_, err = svc.ResumeSession(c, resource.SessionRef{SessionID: original.Status.SessionID})
			var public *runtime.OperationError
			require.ErrorAs(t, err, &public)
			require.Equal(t, "outcome_unknown", public.Code)
			require.NoError(t, svc.ReconcileOpening(c, "agent", runtime.Address{Namespace: "one", SessionName: "demo"}))
			unchanged, err := svc.GetSession(resource.SessionRef{SessionID: original.Status.SessionID})
			require.NoError(t, err)
			require.Equal(t, original.Status, unchanged.Status)
			require.Equal(t, original.Spec, unchanged.Spec)
			require.Equal(t, original.Metadata.UID, unchanged.Metadata.UID)
			require.Equal(t, original.Metadata.CreatedAt, unchanged.Metadata.CreatedAt)
			require.Equal(t, original.Metadata.Generation, unchanged.Metadata.Generation)
			_, err = svc.StopRuntime(c, "agent")
			require.NoError(t, err)
		})
	}
}

func (d *invalidRestoreDriver) Open(ctx context.Context, address runtime.Address, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	if request.ResumeID != "" {
		return d.ResumeSession(ctx, request.ResumeID, address, request.Spec)
	}
	return runtime.SessionInfo{}, runtime.Unsupported()
}
