package core_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/client"
	"github.com/zoumo/mass/massd/pkg/events"
	eventfile "github.com/zoumo/mass/massd/pkg/eventstore/file"
	"github.com/zoumo/mass/massd/pkg/metastore"
	"github.com/zoumo/mass/massd/pkg/metastore/backend"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/codex"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/transport"
	sessionpkg "github.com/zoumo/mass/superagent/core/pkg/session"
)

type recoveryFactory struct {
	codex.Factory
	missing atomic.Pointer[missingRecoveryTarget]
}

type missingRecoveryTarget struct {
	sessionpkg.SessionBinding
	nativeID string
}

func (factory *recoveryFactory) markMissing(t *testing.T, mass *client.Client, binding sessionpkg.SessionBinding) {
	t.Helper()
	factory.missing.Store(&missingRecoveryTarget{SessionBinding: binding, nativeID: massNativeID(t, mass, binding.SessionID)})
}

func (factory *recoveryFactory) New(name string, config runtime.Config) (runtime.Core, error) {
	provider, err := factory.Factory.New(name, config)
	if err != nil {
		return nil, err
	}
	return recoveryCore{Core: provider, factory: factory}, nil
}

type recoveryCore struct {
	runtime.Core
	factory *recoveryFactory
}

func (provider recoveryCore) NewSession(address runtime.Address) runtime.Session {
	session := provider.Core.NewSession(address)
	if target := provider.factory.missing.Load(); target != nil && target.Namespace == address.Namespace && target.Name == address.SessionName {
		return missingSession{Session: session, id: target.nativeID, pipe: events.NewEventPipe(1)}
	}
	return session
}

type missingSession struct {
	runtime.Session
	id   string
	pipe *events.EventPipe
}

func (session missingSession) Events() events.Stream { return session.pipe }
func (session missingSession) Open(_ context.Context, request runtime.OpenRequest) (runtime.SessionInfo, error) {
	session.pipe.End(nil)
	if request.ResumeID != session.id {
		return runtime.SessionInfo{}, errors.New("unexpected recovery identity")
	}
	return runtime.SessionInfo{}, errors.Join(runtime.ErrResourcesReleased, runtime.ErrRecoveryMaterialMissing)
}

func startRecoveryMASS(t *testing.T, data, token string, spec *resource.RuntimeSpec) (string, *client.Client, *recoveryFactory) {
	t.Helper()
	meta, err := backend.Open(data, metastore.Config{}, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, meta.Close()) })
	history, err := eventfile.Open(data, false)
	require.NoError(t, err)
	factory := new(recoveryFactory)
	svc := service.NewWithOptions(meta, history, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"codex": factory}), service.Options{})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, svc.Shutdown(ctx))
		require.NoError(t, history.Close())
	})
	require.NoError(t, svc.Prepare(t.Context()))
	api, err := transport.New(svc, transport.Options{FixtureV7Methods: true, Token: token, WriteTimeout: time.Second, ServerVersion: "controlled-recovery"})
	require.NoError(t, err)
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	t.Cleanup(func() { api.Shutdown() })
	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/jsonrpc"
	mass, err := client.New(endpoint, token, client.Options{WriteTimeout: time.Second, SubscriptionQueueCapacity: 8})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mass.Close()) })
	if spec != nil {
		require.NoError(t, mass.CreateRuntime(t.Context(), resource.Runtime{Metadata: resource.Metadata{Name: "agent"}, Spec: *spec}, nil))
	}
	return endpoint, mass, factory
}
