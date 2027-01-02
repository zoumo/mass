package componentintegration_test

import (
	"context"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	"github.com/zoumo/mass/massd/pkg/runtime"
	"github.com/zoumo/mass/massd/pkg/runtime/claude"
	"github.com/zoumo/mass/massd/pkg/service"
	"github.com/zoumo/mass/massd/pkg/store"
	"github.com/zoumo/mass/massd/pkg/transport"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest"
	"github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
)

type forwardingNotificationFactory struct {
	runtime.CoreFactory
	release <-chan struct{}
}

func (f forwardingNotificationFactory) New(name string, config runtime.Config) (runtime.Core, error) {
	driver, err := f.CoreFactory.New(name, config)
	if err != nil {
		return nil, err
	}
	return forwardingNotificationCore{Core: driver, release: f.release}, nil
}

type forwardingNotificationCore struct {
	runtime.Core
	release <-chan struct{}
}

func (d forwardingNotificationCore) NewSession(address runtime.Address) runtime.Session {
	return &forwardingNotificationSession{d.Core.NewSession(address), d}
}

type forwardingNotificationSession struct {
	runtime.Session
	owner forwardingNotificationCore
}

func (session *forwardingNotificationSession) Events() events.Stream {
	d := session.owner
	stream := session.Session.Events()
	return forwardingNotificationStream{Stream: stream, release: d.release}
}

type forwardingNotificationStream struct {
	events.Stream
	release <-chan struct{}
}

func (s forwardingNotificationStream) Next(ctx context.Context) (events.StreamItem, error) {
	event, err := s.Stream.Next(ctx)
	if err != nil {
		return event, err
	}
	select {
	case <-s.release:
		return event, nil
	case <-ctx.Done():
		return events.StreamItem{}, ctx.Err()
	}
}

func TestClaudeAssignedRootForwardingGapSurvivesRPCNotifications(t *testing.T) {
	authority, err := massdtest.OpenFileStores(t.TempDir(), false)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, authority.Close()) })
	releaseEvents := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseEvents) })
	defer release()
	factory := forwardingNotificationFactory{CoreFactory: claude.Factory{}, release: releaseEvents}
	svc := service.NewWithOptions(
		authority.Meta, authority.Events, runtime.NewCoreRegistry(map[string]runtime.CoreFactory{"claude": factory}),
		service.Options{
			SessionIdleTimeout: service.DefaultSessionIdleTimeout,
			InteractionPolicy:  approveFixtureToolCall,
		},
	)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, svc.Shutdown(cleanup))
	})
	handler, err := transport.New(svc, withTestWriteTimeout(transport.Options{}))
	require.NoError(t, err)
	t.Cleanup(handler.Shutdown)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := fixture.NewRPCClient(t, server.URL, "", 64)
	opened := openNative(t, svc, "claude", "basic", "forwarding")
	_, err = uuid.Parse(opened.Status.SessionID)
	require.NoError(t, err)
	ref := resource.SessionRef{SessionID: opened.Status.SessionID}
	wireRef := resource.SessionRef{NativeID: opened.Status.NativeID}
	observer, err := client.Subscribe(fixture.Context(t), wireRef)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, observer.Close()) })
	release()
	event, err := observer.Next(fixture.Context(t))
	require.NoError(t, err)
	require.Equal(t, "session.error", event.Type())
	require.Equal(t, opened.Metadata.Namespace+"/"+opened.Metadata.Name, event.SessionID)
	require.Equal(t, opened.Metadata.Namespace, event.Namespace)
	require.Equal(t, opened.Metadata.Name, event.SessionName)
	require.NotEmpty(t, event.EventID)
	require.Equal(t, events.Source{}, event.Source())
	fixture.RequireClaudeForwardingGap(t, event)
	page, err := svc.ListHistoryEvents(ref, store.HistoryQuery{})
	require.NoError(t, err)
	require.Empty(t, page.Events)
	var receipt rpcwire.PromptReceipt
	require.NoError(t, fixture.SaveResult(&receipt)(client.SendPromptV7(fixture.Context(t), wireRef, (runtime.PromptInput{Content: []events.ContentBlock{events.Text("hello")}}).WithID(), nil)))
	require.Equal(t, rpcwire.EvidenceYes, receipt.Evidence.Sent)
	answered := false
	for {
		event, err = observer.Next(fixture.Context(t))
		require.NoError(t, err)
		if event.Type() == "agent.message" {
			answered = true
		}
		if state, ok := event.Payload().(events.StateUpdate); ok && state.State == events.Idle && answered {
			break
		}
	}
	require.Eventually(t, func() bool {
		page, err = svc.ListHistoryEvents(ref, store.HistoryQuery{Types: []string{"agent.message"}})
		return err == nil && len(page.Events) > 0
	}, 5*time.Second, time.Millisecond)
	require.NoError(t, fixture.DiscardResult(client.CloseSessionV7(fixture.Context(t), wireRef, nil)))
}
